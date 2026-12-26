// Package fleet 抽象"在哪台机器上执行"：本机与 ssh 两种实现，
// 以及建立在它们之上的文件读写。工具层只关心 target，不关心传输方式。
package fleet

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/noir017/runabout/internal/config"
)

// LocalTarget 是本机的默认名字，也是本机永远有效的别名（fleet.local_name 改了名字时同样认）。
const LocalTarget = "local"

// defaultLocalDesc 是没配 fleet.local_desc 时本机在 servers 里的说明。
const defaultLocalDesc = "runabout 所在的机器（本机直接执行，不经 ssh）"

// Host 是一台可操作的机器。本机也会以 Host 的形式出现在列表里。
type Host struct {
	Name     string
	Desc     string
	SSH      string
	Workdir  string
	Approval bool
	Local    bool
}

// Spec 描述一次执行请求。Target 为空表示本机。
type Spec struct {
	Target         string
	SSH            string
	Command        string
	Workdir        string
	Env            map[string]string
	Stdin          string
	MaxOutputBytes int
	// PreviewBytes 只对 Run 有效：> 0 时 MaxOutputBytes 管的是 stdout 与 stderr 的合计，
	// 合计超限就把返回内容缩到头尾共 PreviewBytes，完整内容留在落盘文件里；没能落盘时
	// 不缩，仍给足 MaxOutputBytes。0 表示两个流各自按 MaxOutputBytes 截断。
	PreviewBytes int
	// Spill 控制超限输出自动落盘；MaxBytes <= 0 时不落盘。Binary 为 true 时始终不落盘。
	Spill SpillConfig
	// MergeStderr 把 stderr 并进 stdout，后台任务按时间顺序读输出时需要。
	MergeStderr bool
	// Binary 按原始字节收集输出，不做 UTF-8 对齐；读取任意文件时用。
	Binary bool
	// Detach 只对 Run 有效：非 nil 时，ctx 因超时结束不再直接杀进程，而是先把仍在
	// 运行的进程交给它。返回 true 表示调用方接手了进程（之后由它 Wait、收尾），
	// Run 立即返回 Detached 结果，进程继续运行；返回 false 照旧杀掉。
	// ctx 被取消（而不是超时）时不调用，直接杀掉。Process.Out 是 stdout 与 stderr
	// 按到达顺序合并的输出，从进程启动起算。
	Detach func(Process) bool
	// Repeatable 表示多执行一遍也无妨，例如只读命令、写之前会核对内容的脚本。别的远端命令
	// 要先和 runabout 一问一答才开始执行（见 startMark），这类命令省掉这个来回。
	Repeatable bool

	// reconnect 报告现在能不能另开一条 ssh 去查、去终止远端命令，由 Fleet 填；nil 表示能。
	// 要审批的机器没有现成授权时不能：那会再弹一次审批。
	reconnect func(context.Context) bool
}

// Result 是一次前台执行的结果。
type Result struct {
	Stdout    string
	Stderr    string
	ExitCode  int
	Duration  time.Duration
	TimedOut  bool
	Truncated bool
	// StdoutSpill / StderrSpill 记录超限落盘信息；未落盘时 Path 为空。
	StdoutSpill SpillInfo
	StderrSpill SpillInfo
	// Canceled 表示 ctx 被取消（不是超时）而杀掉了进程，通常是调用方断开了。
	Canceled bool
	// Detached 表示超时后进程交给了 Spec.Detach，仍在运行；ExitCode 无意义。
	Detached bool
	// Lingering 表示主进程已经结束（ExitCode 有效），但它用 & 留下的子进程还占着输出。
	// 子进程继续运行，之后的输出不再收集。
	Lingering bool
	// Remote 是远端命令的下落：ssh 是我们断开的，或自己中途断了时才有内容。
	Remote Fate
}

// Process 是一个已启动、尚未结束的进程。
type Process interface {
	Pid() int
	// Out 是 MergeStderr 时的合并输出；交给 Spec.Detach 的进程是 stdout 与 stderr
	// 按到达顺序合并的一份；其余情况是 stdout。
	Out() *CapWriter
	// Wait 等进程结束、输出读完，可以多次调用。
	Wait() (int, error)
	// Lingering 在主进程已经结束、它留下的子进程还占着输出时返回主进程的退出码和 true。
	Lingering() (int, bool)
	// Fate 是远端命令的下落，含义同 Result.Remote；本机进程恒为零值。
	Fate() Fate
	// Recheck 在远端命令可能还在跑时连回去再看一眼，返回最新的下落。
	Recheck() Fate
	// Begun 报告命令是否已经开始执行；远端命令在连上之前返回 false。
	Begun() bool
	Signal(syscall.Signal) error
}

// Runner 是本机与 ssh 的公共接口。
type Runner interface {
	Run(ctx context.Context, spec Spec) (Result, error)
	Start(ctx context.Context, spec Spec) (Process, error)
}

// ConnectError 表示连不上目标机器，区别于"命令执行失败"。
type ConnectError struct {
	Host   string
	Detail string
}

func (e *ConnectError) Error() string { return e.Detail }

// Fleet 持有机器清单与两个 Runner，按 target 分发。
type Fleet struct {
	hosts         []Host
	byName        map[string]Host
	exposeLocal   bool
	localName     string
	defaultTarget string
	probeTimeout  time.Duration
	approvalCheck string
	stripEnv      []string
	local         *Local
	ssh           *SSH
}

// New 构造机群。cfg 为空时只有 local 一台，Enabled 返回 false。
// shell 提供本机 shell、注入的环境变量与要从继承环境里剔除的前缀。
func New(cfg config.Fleet, shell config.ShellCfg) *Fleet {
	exposeLocal := cfg.LocalExposed()
	localName := cfg.LocalTargetName()
	defaultTarget := cfg.CanonTarget(cfg.DefaultTarget)
	if defaultTarget == "" && exposeLocal {
		defaultTarget = localName
	}
	f := &Fleet{
		byName:        map[string]Host{},
		exposeLocal:   exposeLocal,
		localName:     localName,
		defaultTarget: defaultTarget,
		probeTimeout:  cfg.ProbeTimeout,
		approvalCheck: cfg.ApprovalCheck,
		stripEnv:      shell.EnvStripPrefixes,
		local:         NewLocal(shell.Path, shell.Env, shell.EnvStripPrefixes),
		ssh:           NewSSH(cfg.SSHCommand, shell.Env, shell.EnvStripPrefixes),
	}
	if f.probeTimeout <= 0 {
		f.probeTimeout = 10 * time.Second
	}
	if exposeLocal {
		desc := strings.TrimSpace(cfg.LocalDesc)
		if desc == "" {
			desc = defaultLocalDesc
		}
		local := Host{Name: localName, Desc: desc, Local: true}
		f.hosts = append(f.hosts, local)
		f.byName[local.Name] = local
	}
	for _, h := range cfg.Hosts {
		host := Host{Name: h.Name, Desc: h.Desc, SSH: h.SSH, Workdir: h.Workdir, Approval: h.Approval}
		if host.SSH == "" {
			host.SSH = host.Name
		}
		f.hosts = append(f.hosts, host)
		f.byName[host.Name] = host
	}
	return f
}

// Enabled 报告是否配置了远端机器。
func (f *Fleet) Enabled() bool {
	for _, h := range f.hosts {
		if !h.Local {
			return true
		}
	}
	return false
}

// ExposeLocal 报告是否暴露本机作为可操作目标。
func (f *Fleet) ExposeLocal() bool { return f.exposeLocal }

// LocalName 返回本机的 target 名（fleet.local_name，默认 local）。
func (f *Fleet) LocalName() string { return f.localName }

// DefaultTarget 返回省略 target 时的默认目标名；为空表示必须显式指定。
func (f *Fleet) DefaultTarget() string { return f.defaultTarget }

// Hosts 返回全部可用机器；若暴露本机，本机在第一位。
func (f *Fleet) Hosts() []Host { return f.hosts }

// Lookup 按名字找机器；空名字按 DefaultTarget 解析。
func (f *Fleet) Lookup(name string) (Host, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		if f.defaultTarget == "" {
			return Host{}, false
		}
		name = f.defaultTarget
	}
	if name == LocalTarget && f.exposeLocal {
		name = f.localName
	}
	h, ok := f.byName[name]
	return h, ok
}

// ProbeTimeout 是单台机器的探测超时。
func (f *Fleet) ProbeTimeout() time.Duration { return f.probeTimeout }

// Run 在 target 上执行并等待。
func (f *Fleet) Run(ctx context.Context, spec Spec) (Result, error) {
	h, ok := f.Lookup(spec.Target)
	if !ok {
		return Result{}, fmt.Errorf("未知机器 %q", spec.Target)
	}
	spec.Target = h.Name
	if h.Local {
		return f.local.Run(ctx, spec)
	}
	return f.ssh.Run(ctx, f.overSSH(h, spec))
}

// Start 在 target 上启动一个不等待的进程。
func (f *Fleet) Start(ctx context.Context, spec Spec) (Process, error) {
	h, ok := f.Lookup(spec.Target)
	if !ok {
		return nil, fmt.Errorf("未知机器 %q", spec.Target)
	}
	spec.Target = h.Name
	if h.Local {
		return f.local.Start(ctx, spec)
	}
	return f.ssh.Start(ctx, f.overSSH(h, spec))
}

func (f *Fleet) overSSH(h Host, spec Spec) Spec {
	spec.SSH = h.SSH
	if h.Approval {
		spec.reconnect = func(ctx context.Context) bool { return f.ApprovalAllowed(ctx, h.Name) }
	}
	return spec
}

// ApprovalAllowed 执行 approval_check 判断某台需审批的机器当前是否已授权。
// 没配 approval_check 时一律返回 false，调用方据此跳过探测。
func (f *Fleet) ApprovalAllowed(ctx context.Context, host string) bool {
	check := strings.TrimSpace(f.approvalCheck)
	if check == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", strings.ReplaceAll(check, "{host}", Quote(host)))
	cmd.Env = mergeEnv(f.stripEnv, nil, nil)
	return cmd.Run() == nil
}

// ---------- 远程命令拼装 ----------

// Quote 用单引号包住一段文本，供远端 shell 解析。
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// QuotePath 与 Quote 类似，但保留开头的 ~，让远端 shell 自己展开家目录。
func QuotePath(p string) string {
	switch {
	case p == "~":
		return `"$HOME"`
	case strings.HasPrefix(p, "~/"):
		rest := p[2:]
		if rest == "" {
			return `"$HOME"`
		}
		return `"$HOME"/` + Quote(rest)
	}
	return Quote(p)
}

// BuildRemoteCommand 拼出交给远端登录 shell 的一条命令字符串。
func BuildRemoteCommand(spec Spec) (string, error) {
	var b strings.Builder
	if len(spec.Env) > 0 {
		keys := make([]string, 0, len(spec.Env))
		for k := range spec.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("export")
		for _, k := range keys {
			if !validEnvName(k) {
				return "", fmt.Errorf("环境变量名 %q 不合法", k)
			}
			b.WriteString(" ")
			b.WriteString(k)
			b.WriteString("=")
			b.WriteString(Quote(spec.Env[k]))
		}
		b.WriteString("; ")
	}
	if spec.Workdir != "" {
		// 进不去就退出整个 shell，命令另起一行：写成 "cd 目录 && 命令" 的话，&& 只管到
		// 命令里第一个分号、换行或 ||，后半截会在家目录里照常执行。
		b.WriteString("cd -- ")
		b.WriteString(QuotePath(spec.Workdir))
		b.WriteString(" || exit 1\n")
	}
	b.WriteString(spec.Command)
	return b.String(), nil
}

func validEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

// mergeEnv 合并进程环境与额外变量，同名时后者覆盖前者。
// 继承自 runabout 进程的变量先剔除名字带 strip 前缀的；base 与 extra 是显式配置或
// 调用方传入的，原样保留。
func mergeEnv(strip []string, base, extra map[string]string) []string {
	m := make(map[string]string, len(base)+len(extra)+8)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && !hasAnyPrefix(k, strip) {
			m[k] = v
		}
	}
	for k, v := range base {
		m[k] = v
	}
	for k, v := range extra {
		m[k] = v
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(m))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

// hasAnyPrefix 报告 name 是否以 prefixes 中任一非空前缀开头。
func hasAnyPrefix(name string, prefixes []string) bool {
	for _, p := range prefixes {
		if p != "" && strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
