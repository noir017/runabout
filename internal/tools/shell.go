package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/policy"
)

type shellTool struct{ d *Deps }

type shellArgs struct {
	Target          string            `json:"target"`
	Command         string            `json:"command"`
	Workdir         string            `json:"workdir"`
	TimeoutMS       int               `json:"timeout_ms"`
	Stdin           string            `json:"stdin"`
	Env             map[string]string `json:"env"`
	RunInBackground bool              `json:"run_in_background"`
	Label           string            `json:"label"`
	ConfirmToken    string            `json:"confirm_token"`
}

func (t *shellTool) Definition() mcp.ToolDef {
	return t.DefinitionFor(mcp.Principal{})
}

func (t *shellTool) DefinitionFor(p mcp.Principal) mcp.ToolDef {
	cfg := t.d.Cfg.Tools.Shell
	targetDoc := ""
	if t.d.fleetEnabled() {
		var head string
		switch def := t.d.defaultTargetFor(p); def {
		case t.d.fleetOrLocal().LocalName():
			head = fmt.Sprintf("\ntarget 决定在哪台机器上执行，默认 %s（runabout 所在的机器，本机直接执行）。", def)
		case "":
			head = "\ntarget 必填，决定在哪台机器上执行。"
		default:
			head = fmt.Sprintf("\ntarget 决定在哪台机器上执行，默认 %s。", def)
		}
		shellNote := "\n远端由目标机器的登录 shell 执行，命令要保持 POSIX sh 兼容。"
		if t.d.localUsableFor(p) {
			shellNote = "\n本机用 bash；远端由目标机器的登录 shell 执行，命令要保持 POSIX sh 兼容。"
		}
		targetDoc = head + shellNote
	}
	workdirDoc := t.d.workdirDocFor(p)
	with := "用它"
	if t.d.fleetEnabled() { // 没配 fleet.hosts 时没有 servers
		with = "用它或 servers "
	}
	return mcp.ToolDef{
		Name:  "shell",
		Title: "执行 shell 命令",
		Description: fmt.Sprintf(`问到机器上的任何实际情况（进程、容器、服务、日志、磁盘、网络、配置内容），
都%s去查，不要凭印象回答。

在机器上执行一条 bash 命令，返回退出码、stdout 与 stderr。%s

用法要点：
- 支持管道、重定向、&&、for 循环等完整 bash 语法，命令在 %s -c 里执行。
- 默认工作目录：%s；可用 workdir 指定，相对路径都相对于它。
- %s
- %s
	- stdin 为空时命令的标准输入是 /dev/null，交互式命令会直接失败而不是卡住；需要喂输入就填 stdin。
	- %s

	安全策略：普通操作（rm 单个文件、git、包管理、systemctl 状态查询等）直接执行。
少数破坏性操作会被拦下：
- 直接拒绝：rm -rf /、格式化磁盘、写块设备、fork bomb 之类没有正当用途的命令。
- 需要确认：rm -rf *、清空防火墙、重启机器、curl | bash、读取私钥等。这时会返回一个
  confirm_token，命令不会执行。
  %s
	  token 一次性、限时，且只对签发它的那次调用有效：命令、workdir、target、env、stdin 都要原样不变。`,
			with, targetDoc, cfg.Path, workdirDoc, t.timeoutDoc(), t.longJobDoc(), t.outputLimitDoc(p), ConfirmRule),
		InputSchema: t.d.schemaWithTargetFor(p, map[string]any{
			"command":           strProp("要执行的 bash 命令"),
			"workdir":           strProp("工作目录，默认 " + workdirDoc),
			"timeout_ms":        intProp("超时毫秒数，默认 "+cfg.DefaultTimeout.String(), 100, int(cfg.MaxTimeout.Milliseconds())),
			"stdin":             strProp("写入命令标准输入的内容"),
			"env":               map[string]any{"type": "object", "description": "追加的环境变量；远端机器上会 export 后执行", "additionalProperties": map[string]any{"type": "string"}},
			"run_in_background": boolProp("丢到后台运行，立即返回进程 id"),
			"label":             strProp("后台任务的备注名；shell_output、shell_kill 找不到进程 id 时会列出现有任务，靠它辨认是哪个"),
			"confirm_token":     strProp("二次确认令牌：上一次调用因高风险被拦下、且用户已经同意时才填；没人可问时不要填"),
		}, "command"),
		Annotations: &mcp.ToolAnnotations{
			Title:           "执行 shell 命令",
			DestructiveHint: mcp.Ptr(true),
			OpenWorldHint:   mcp.Ptr(true),
		},
	}
}

// longJobDoc 是工具说明里关于长命令的一条：配了 long_job_hint 就指向它，run_in_background 只留给边跑边看。
func (t *shellTool) longJobDoc() string {
	const cut = "网页端一次调用约 5 分钟就会被客户端或链路断开，断开时仍在前台运行的命令会被终止。"
	hint := strings.TrimSpace(t.d.Cfg.Tools.Shell.LongJobHint)
	if hint == "" {
		return "预计超过 4 分钟的命令（编译、备份、压测等）请直接用 run_in_background=true，然后用 shell_output 拉输出、\n" +
			"  shell_kill 结束：" + cut
	}
	return "预计超过 4 分钟的命令（编译、备份、压测等）：" + hint + "\n" +
		"  只有要在这一轮里边跑边看输出时，才用 run_in_background=true + shell_output / shell_kill：" + cut
}

// longJobNote 附在后台启动、超时转后台的返回末尾，提醒长命令该交给谁；没配 long_job_hint 时为空。
func (t *shellTool) longJobNote() string {
	hint := strings.TrimSpace(t.d.Cfg.Tools.Shell.LongJobHint)
	if hint == "" {
		return ""
	}
	return "\n\n长命令提示：" + hint
}

// timeoutDoc 是工具说明里关于超时的一条。
func (t *shellTool) timeoutDoc() string {
	cfg := t.d.Cfg.Tools.Shell
	if !cfg.BackgroundOnTimeout {
		return fmt.Sprintf("默认超时 %s，最长 %s；超时会连同子进程一起杀掉。", cfg.DefaultTimeout, cfg.MaxTimeout)
	}
	return fmt.Sprintf("默认超时 %s，最长 %s。超时的命令不会被杀，而是自动转为后台进程继续运行"+
		"（返回进程 id，之后用 shell_output 取输出、shell_kill 结束）；后台进程已满时才连同子进程一起杀掉。",
		cfg.DefaultTimeout, cfg.MaxTimeout)
}

// outputLimitDoc 是工具说明里关于输出上限与超限落盘的一条。
func (t *shellTool) outputLimitDoc(p mcp.Principal) string {
	cfg := t.d.Cfg.Tools.Shell
	if cfg.MaxSpillBytes <= 0 || !t.d.localUsableFor(p) {
		return fmt.Sprintf("输出（stdout 与 stderr 合计）超过 %d 字节会保留头尾、省略中间。", cfg.MaxOutputBytes)
	}
	return fmt.Sprintf("输出（stdout 与 stderr 合计）超过 %d 字节时只返回头尾共 %d 字节，完整输出自动落盘到本机临时文件（单文件上限 %s）并返回路径；"+
		"要看其余部分直接用 read/search 查该文件，不用重跑命令。",
		cfg.MaxOutputBytes, t.d.previewBytes(p, false), formatHumanBytes(cfg.MaxSpillBytes))
}

func (t *shellTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var a shellArgs
	if err := decodeArgs(raw, &a); err != nil {
		return nil, mcp.Errorf(mcp.CodeInvalidParams, "%s", err.Error())
	}
	if strings.TrimSpace(a.Command) == "" {
		return mcp.ToolError("command 不能为空"), nil
	}
	target, err := t.d.resolveTargetFor(cc.Principal, a.Target)
	if err != nil {
		return mcp.ToolError("%s", err.Error()), nil
	}
	cfg := t.d.Cfg.Tools.Shell

	workdir, err := t.resolveWorkdir(target, a.Workdir)
	if err != nil {
		return mcp.ToolError("%s", err.Error()), nil
	}

	// ---- 安全策略 ----
	if res := t.gate(cc, target, a, workdir); res != nil {
		return res, nil
	}

	timeout := cfg.DefaultTimeout
	if a.TimeoutMS > 0 {
		timeout = time.Duration(a.TimeoutMS) * time.Millisecond
	}
	if timeout > cfg.MaxTimeout {
		timeout = cfg.MaxTimeout
	}

	if a.RunInBackground {
		return t.runBackground(cc, a, target, workdir)
	}
	return t.runForeground(cc, a, target, workdir, timeout, fgOpts{handoff: cfg.BackgroundOnTimeout, background: true})
}

// gate 执行策略判定与二次确认。返回非 nil 表示这次调用应当被拦下。
func (t *shellTool) gate(cc *mcp.CallContext, target targetInfo, a shellArgs, workdir string) *mcp.CallToolResult {
	env := ""
	if len(a.Env) > 0 {
		b, _ := json.Marshal(a.Env) // 键已排序，同样的 env 结果总是一样
		env = string(b)
	}
	return t.d.policyGate(cc, gateRequest{
		tool: "shell", target: target, command: a.Command, workdir: workdir, stdin: a.Stdin, env: env, envVars: a.Env,
		note: referencedEnv(a.Command+"\n"+a.Stdin, a.Env), token: a.ConfirmToken,
		retry: "请用【完全相同的 command、workdir、target、env 和 stdin】再调用一次 shell",
	})
}

// referencedEnv 列出脚本里引用到的 env 变量和取值，确认的人才知道 "$DIR" 到底是哪个目录。
func referencedEnv(script string, env map[string]string) string {
	var lines []string
	for _, k := range slices.Sorted(maps.Keys(env)) {
		if re, err := regexp.Compile(`\$\{?[!#]?` + regexp.QuoteMeta(k) + `\b`); err == nil && re.MatchString(script) {
			lines = append(lines, "  "+k+"="+truncate(env[k], 200))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n\n命令引用到的 env：\n" + strings.Join(lines, "\n")
}

// ConfirmRule 是拿到 confirm_token 之后该怎么做。服务说明、工具说明、被拦时的返回都用这一份：
// 各写各的话，说法对不上，模型会挑最省事的那条照做。
const ConfirmRule = "对话里有人时，先说明这条命令会做什么、有什么后果，用户同意后再带 confirm_token 重发；" +
	"没人可问时（例如在做别人派的子任务），不要带令牌重发，换成范围更小、更明确的命令，或者不做并在回复里说明。"

// gateRequest 是一次待判定的执行。
type gateRequest struct {
	tool    string // 发起执行的工具名，进审计与令牌指纹
	target  targetInfo
	command string
	workdir string
	stdin   string
	env     string // env 的规范形式或摘要，只进令牌指纹
	envVars map[string]string
	note    string // 附在确认提示里的补充说明
	token   string
	retry   string // 告诉 agent 拿到令牌后怎么重发
}

// policyGate 用 shell 的规则检查一条将要在 target 上执行的命令，并处理二次确认令牌。
// 返回非 nil 表示这次调用应当被拦下。
func (d *Deps) policyGate(cc *mcp.CallContext, r gateRequest) *mcp.CallToolResult {
	tool, target, command, workdir, token := r.tool, r.target, r.command, r.workdir, r.token
	verdict := d.Shell.InspectRequest(policy.ShellRequest{
		Target: target.name, Command: command, Workdir: workdir, Stdin: r.stdin, Env: r.envVars, Local: !target.remote,
	})
	fp := policy.Fingerprint(tool, target.name, command, workdir, r.stdin, r.env)

	if token != "" {
		// 带了令牌：无论本次判定如何，都先校验令牌与命令、目标机器是否对得上。
		if err := d.Confirm.Redeem(token, fp, cc.Principal.Subject); err != nil {
			d.Audit.PolicyTarget(cc.Principal, cc.SessionID, tool, auditTarget(target), "confirm_rejected",
				firstRuleID(verdict), command, workdir, err.Error())
			return mcp.ToolError("二次确认失败：%s", err.Error())
		}
		if verdict.Action == policy.ActionDeny {
			d.Audit.PolicyTarget(cc.Principal, cc.SessionID, tool, auditTarget(target), "denied",
				firstRuleID(verdict), command, workdir, "deny 级规则不接受确认")
			return mcp.ToolError("该命令属于禁止执行的类别，确认令牌也无法放行。%s", verdict.Explain())
		}
		d.Audit.PolicyTarget(cc.Principal, cc.SessionID, tool, auditTarget(target), "confirmed",
			firstRuleID(verdict), command, workdir, "已通过二次确认")
		return nil
	}

	switch verdict.Action {
	case policy.ActionDeny:
		d.Audit.PolicyTarget(cc.Principal, cc.SessionID, tool, auditTarget(target), "denied",
			firstRuleID(verdict), command, workdir, "")
		return mcp.ToolError("%s\n\n这类命令不接受二次确认。如果确实需要，请人工登录服务器执行，"+
			"或在服务端配置 policy.downgrade_to_confirm 后重启服务。", verdict.Explain())
	case policy.ActionConfirm:
		tok, ttl := d.Confirm.Issue(fp, cc.Principal.Subject, firstRuleID(verdict))
		d.Audit.PolicyTarget(cc.Principal, cc.SessionID, tool, auditTarget(target), "confirm_required",
			firstRuleID(verdict), command, workdir, "")
		return mcp.ToolError("%s%s\n\n命令尚未执行。%s\n\n"+
			"用户同意后，%s，并带上：\n  confirm_token = %s\n（有效期 %s，仅可使用一次）",
			verdict.Explain(), r.note, ConfirmRule, r.retry, tok, ttl)
	}
	return nil
}

func firstRuleID(v policy.Verdict) string {
	if len(v.Findings) == 0 {
		return ""
	}
	return v.Findings[0].RuleID
}

func (t *shellTool) resolveWorkdir(target targetInfo, dir string) (string, error) {
	if target.remote {
		base := t.d.remoteWorkdir(target)
		if strings.TrimSpace(dir) == "" {
			if base == "~" {
				return "", nil // 不 cd，交给远端登录 shell 的家目录
			}
			return base, nil
		}
		return remoteJoin(base, dir), nil
	}
	if strings.TrimSpace(dir) == "" {
		dir = t.d.Cfg.Tools.Shell.DefaultWorkdir
	}
	abs, err := t.d.Paths.Resolve(dir)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("工作目录 %s 不可用: %v", abs, err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("workdir %s 不是目录", abs)
	}
	return abs, nil
}

// fgOpts 是 runForeground 的调用方（shell、query）之间的差别。
type fgOpts struct {
	handoff    bool // 超时的命令转成后台进程而不是杀掉
	background bool // 调用方有 run_in_background，提示里才能建议改用它
}

// runForeground 执行命令并等结果。
func (t *shellTool) runForeground(cc *mcp.CallContext, a shellArgs, target targetInfo, workdir string, timeout time.Duration, opt fgOpts) (*mcp.CallToolResult, error) {
	cfg := t.d.Cfg.Tools.Shell
	ctx, cancel := context.WithTimeout(cc.Ctx, timeout)
	defer cancel()

	spec := fleet.Spec{
		Target:         target.name,
		Command:        a.Command,
		Workdir:        workdir,
		Env:            a.Env,
		Stdin:          a.Stdin,
		MaxOutputBytes: cfg.MaxOutputBytes,
		PreviewBytes:   t.d.previewBytes(cc.Principal, target.remote),
		Spill:          t.d.spillConfig(cc.Principal, "shell"),
	}
	started := time.Now()
	var (
		handed       *Proc
		shown        string
		triedHandoff bool
	)
	if opt.handoff {
		spec.Detach = func(proc fleet.Process) bool {
			triedHandoff = true
			handed, shown = t.adopt(cc, proc, a, target, workdir, started, spec.PreviewBytes)
			return handed != nil
		}
	}
	res, err := t.d.fleetOrLocal().Run(ctx, spec)
	if err != nil {
		if !target.labeled {
			return mcp.ToolError("启动命令失败: %v", err), nil
		}
		r := mcp.ToolError("%s", targetError(target.name, err))
		if res.TimedOut {
			r.Audit = &mcp.CallAudit{TimedOut: mcp.Ptr(true)}
		}
		return r, nil
	}
	if res.Detached {
		return t.handedOffResult(cc.Principal, handed, shown, res, target, workdir, timeout), nil
	}
	if res.Canceled {
		// 不是自己的超时，而是调用被叫停了（cc.Ctx 被取消）：命令没跑完，退出码没有意义。
		cause := mcp.StopCause(cc.Ctx)
		t.d.Log.Warn("前台命令被叫停", "cause", cause, "target", target.name, "user", cc.Principal.Subject,
			"remote", remoteStateNames[res.Remote.State], "remote_pid", res.Remote.PID,
			"dur", res.Duration.Round(time.Millisecond), "command", truncate(a.Command, 200))
		hint := ""
		if cause == mcp.ErrClientGone {
			if h := strings.TrimSpace(t.d.Cfg.Tools.Shell.LongJobHint); h != "" {
				hint = "预计超过 4 分钟的命令：" + h
			} else if opt.background {
				hint = "预计超过 4 分钟的命令请用 run_in_background=true。"
			}
		}
		end := "命令运行 " + res.Duration.Round(time.Millisecond).String() + " 后已被终止，没有跑完，重试前先查它做到了哪一步。"
		switch {
		case res.Remote.State == fleet.RemoteNotStarted:
			end = "命令还没有在远端开始，没有执行。"
		case res.Remote.MaybeRunning():
			end = stillRunning(target.name, res.Remote)
		}
		r := mcp.ToolError("%s%s，%s%s", label(target), cause, end, hint)
		r.Audit = &mcp.CallAudit{Truncated: mcp.Ptr(res.Truncated)}
		r.Audit.MarkStopped(cause)
		return r, nil
	}

	var sb strings.Builder
	if target.labeled {
		sb.WriteString(resultHeader(target.name, res.ExitCode, res.Duration.Round(time.Millisecond).String(), workdir))
		if res.ExitCode != 0 {
			fmt.Fprintf(&sb, "\n⚠️ 命令以非零状态结束（exit_code: %d）", res.ExitCode)
		}
	} else {
		fmt.Fprintf(&sb, "exit_code: %d\n工作目录: %s\n耗时: %s", res.ExitCode, workdir, res.Duration.Round(time.Millisecond))
	}
	stopped := "已被终止"
	if res.Remote.MaybeRunning() {
		stopped = "已断开连接，但" + stillRunning(target.name, res.Remote)
	}
	switch {
	case res.TimedOut && triedHandoff:
		fmt.Fprintf(&sb, "\n⚠️ 命令超时（%s），后台进程已满没能转后台，%s；"+
			"可先用 shell_kill 结束不再需要的后台进程", timeout, strings.TrimSuffix(stopped, "。"))
	case res.TimedOut && opt.background:
		fmt.Fprintf(&sb, "\n⚠️ 命令超时（%s）%s；下次可调大 timeout_ms 或改用 run_in_background=true", timeout, strings.TrimSuffix(stopped, "。"))
	case res.TimedOut:
		fmt.Fprintf(&sb, "\n⚠️ 命令超时（%s）%s；下次可调大 timeout_ms", timeout, strings.TrimSuffix(stopped, "。"))
	default:
		if s := lostNote(target.name, res.Remote); s != "" {
			sb.WriteString("\n⚠️ " + s)
		}
	}
	if res.Lingering {
		sb.WriteString("\n⚠️ 命令本身已经结束，它用 & 留下的后台子进程还在运行，之后的输出不再收集。" +
			"要看后续输出、或要能结束它们，请改用 run_in_background=true，或把输出重定向到文件。不需要重跑这条命令。")
	}
	if res.Truncated {
		var notices []string
		if n := t.d.spillNotice(cc.Principal, "stdout", res.StdoutSpill, target.remote, false); n != "" {
			notices = append(notices, n)
		}
		if n := t.d.spillNotice(cc.Principal, "stderr", res.StderrSpill, target.remote, false); n != "" {
			notices = append(notices, n)
		}
		if len(notices) == 0 {
			sb.WriteString("\n⚠️ 输出过长，已省略中间部分")
		} else {
			for _, n := range notices {
				sb.WriteByte('\n')
				sb.WriteString(n)
			}
		}
	}
	sb.WriteString("\n\n")
	sb.WriteString(section("stdout", res.Stdout))
	if strings.TrimSpace(res.Stderr) != "" {
		sb.WriteString("\n")
		sb.WriteString(section("stderr", res.Stderr))
	}
	if !res.TimedOut { // 超时是我们自己结束的，上面说过了
		sb.WriteString(exitHint(res.ExitCode))
	}

	meta := map[string]any{
		"exit_code":   res.ExitCode,
		"duration_ms": res.Duration.Milliseconds(),
		"timed_out":   res.TimedOut,
		"workdir":     workdir,
		"truncated":   res.Truncated,
	}
	if res.Lingering {
		meta["background_children"] = true
	}
	fateMeta(meta, res.Remote)
	if target.labeled {
		meta["target"] = target.name
	}
	if res.StdoutSpill.Path != "" {
		meta["stdout_spill_path"] = res.StdoutSpill.Path
		if res.StdoutSpill.Capped {
			meta["stdout_spill_capped"] = true
		}
	}
	if res.StderrSpill.Path != "" {
		meta["stderr_spill_path"] = res.StderrSpill.Path
		if res.StderrSpill.Capped {
			meta["stderr_spill_capped"] = true
		}
	}
	return (&mcp.CallToolResult{
		Content: []mcp.Content{mcp.TextContent(sb.String())},
		IsError: res.ExitCode != 0 || res.TimedOut,
		Audit: &mcp.CallAudit{
			ExitCode: mcp.Ptr(res.ExitCode), TimedOut: mcp.Ptr(res.TimedOut), Truncated: mcp.Ptr(res.Truncated),
		},
	}).WithStructured(meta), nil
}

// lostNote 说明 ssh 自己以 255 结束时远端命令的下落；没什么可说的返回空串。
func lostNote(target string, f fleet.Fate) string {
	switch {
	case f.State == fleet.RemoteNotStarted:
		return "255 是 ssh 自己的退出码：命令没有在远端开始，没有执行。"
	case !f.Lost:
	case f.State == fleet.RemoteStopped:
		return "255 可能是命令自己的退出码，也可能是连接中途断了（那样输出不全，真正的退出码不得而知）。命令现在已经不在运行。"
	default:
		return "连接中途断了，输出不全，255 不是命令的退出码。" + stillRunning(target, f)
	}
	return ""
}

// exitHint 是按退出码追加在命令输出末尾的提示，没有可说的返回空串。
// 127 是 shell 找不到命令：agent 常照搬别的机器上的工具，提醒它换用目标机器已有的。
func exitHint(code int) string {
	switch code {
	case 127:
		return "\n\n⚠️ 目标机器上没有这个命令（exit 127），请换用该机器已有的工具。"
	case 137:
		return "\n\n⚠️ 命令是被 SIGKILL 杀死的（exit 137）：没有人主动结束它的话，多半是内存不足。"
	}
	return ""
}

func (t *shellTool) runBackground(cc *mcp.CallContext, a shellArgs, target targetInfo, workdir string) (*mcp.CallToolResult, error) {
	// 后台任务的生命周期不能绑在单次 HTTP 请求上，所以用独立的 context。
	ctx, cancel := context.WithCancel(context.Background())
	proc, err := t.d.fleetOrLocal().Start(ctx, fleet.Spec{
		Target:         target.name,
		Command:        a.Command,
		Workdir:        workdir,
		Env:            a.Env,
		Stdin:          a.Stdin,
		MaxOutputBytes: t.d.Cfg.Tools.Shell.MaxOutputBytes,
		Spill:          t.d.spillConfig(cc.Principal, "shell"),
		MergeStderr:    true,
	})
	if err != nil {
		cancel()
		if !target.labeled {
			return mcp.ToolError("启动后台命令失败: %v", err), nil
		}
		return mcp.ToolError("%s", targetError(target.name, err)), nil
	}

	p := &Proc{
		Target: target.name, Origin: cc, Label: a.Label, Command: a.Command, Workdir: workdir,
		Started: time.Now(), proc: proc, out: proc.Out(), done: make(chan struct{}),
	}
	if err := t.d.Procs.Add(p); err != nil {
		cancel()
		_ = proc.Signal(syscall.SIGTERM)
		return mcp.ToolError("%s", err.Error()), nil
	}
	p.watch(t.d.Log, cancel)

	var text string
	if target.labeled {
		text = fmt.Sprintf("已在 [%s] 后台启动，进程 id: %s\nPID: %d\n工作目录: %s\n命令: %s\n\n"+
			"用 shell_output 查看输出（支持只看新增部分），用 shell_kill 结束它。",
			target.name, p.ID, proc.Pid(), workdir, truncate(a.Command, 400))
	} else {
		text = fmt.Sprintf("已在后台启动，进程 id: %s\nPID: %d\n工作目录: %s\n命令: %s\n\n"+
			"用 shell_output 查看输出（支持只看新增部分），用 shell_kill 结束它。",
			p.ID, proc.Pid(), workdir, truncate(a.Command, 400))
	}
	text += t.longJobNote()
	meta := map[string]any{"process_id": p.ID, "pid": proc.Pid(), "workdir": workdir}
	if target.labeled {
		meta["target"] = target.name
	}
	res := mcp.Text(text).WithStructured(meta)
	res.Audit = &mcp.CallAudit{ProcessID: p.ID}
	return res, nil
}

// adopt 把前台超时、仍在运行的进程登记成后台进程，返回登记结果与截至此刻的输出。
// 后台进程表满了返回 nil，调用方照旧杀掉。
func (t *shellTool) adopt(cc *mcp.CallContext, proc fleet.Process, a shellArgs, target targetInfo, workdir string, started time.Time, preview int) (*Proc, string) {
	p := &Proc{
		Target: target.name, Origin: cc, Label: a.Label, Command: a.Command, Workdir: workdir,
		Started: started, HandedOff: true, proc: proc, out: proc.Out(), done: make(chan struct{}),
	}
	// 截至此刻的输出随本次结果返回，only_new 从这之后算起，不重复交付。
	shown, _, next := p.out.Preview(0, preview)
	p.cursor = next
	if err := t.d.Procs.Add(p); err != nil {
		t.d.Log.Info("前台命令超时，后台进程已满，照旧终止", "target", target.name, "err", err)
		return nil, ""
	}
	// 和 run_in_background 一样没有总时长上限：max_timeout 管的是一次调用最多等多久，不是进程寿命。
	p.watch(t.d.Log, nil)
	t.d.Log.Info("前台命令超时，已转后台", "id", p.ID, "target", target.name, "after", time.Since(started).Round(time.Millisecond))
	return p, shown
}

// handedOffResult 是前台命令超时转后台后的返回。
func (t *shellTool) handedOffResult(principal mcp.Principal, p *Proc, shown string, res fleet.Result, target targetInfo, workdir string, timeout time.Duration) *mcp.CallToolResult {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s命令运行超过 %s 仍未结束，已转为后台进程继续运行，没有被终止。\n", label(target), timeout)
	fmt.Fprintf(&sb, "进程 id: %s\nPID: %d\n工作目录: %s\n\n", p.ID, p.proc.Pid(), workdir)
	sb.WriteString("已转后台，用 shell_output 取后续输出（only_new=true 只看新增），用 shell_kill 结束。\n")
	spill := p.out.SpillInfo()
	if n := t.d.spillNotice(principal, "", spill, target.remote, p.Running()); n != "" {
		sb.WriteString(n + "\n")
	}
	sb.WriteByte('\n')
	sb.WriteString(section("output（截至目前，stdout 与 stderr 按时间合并）", shown))
	sb.WriteString(t.longJobNote())

	meta := map[string]any{
		"process_id":   p.ID,
		"pid":          p.proc.Pid(),
		"backgrounded": true,
		"timed_out":    true,
		"duration_ms":  res.Duration.Milliseconds(),
		"workdir":      workdir,
		"truncated":    p.out.Truncated(),
	}
	if target.labeled {
		meta["target"] = target.name
	}
	if spill.Path != "" {
		meta["spill_path"] = spill.Path
		if spill.Capped {
			meta["spill_capped"] = true
		}
	}
	r := mcp.Text(sb.String()).WithStructured(meta)
	r.Audit = &mcp.CallAudit{
		TimedOut: mcp.Ptr(true), Truncated: mcp.Ptr(p.out.Truncated()), Backgrounded: true, ProcessID: p.ID,
	}
	return r
}
