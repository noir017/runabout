package fleet

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

// defaultKeyRaceBackoffs 定义 OpenSSH 握手期遭遇公私钥瞬时不匹配时的退避序列，
// 长度即最大自动重试次数。
var defaultKeyRaceBackoffs = []time.Duration{
	1500 * time.Millisecond,
	2 * time.Second,
}

// SSH 通过本地 ssh 进程执行远端命令。审批不在 runabout 里实现：
// 对这里来说，需要审批的机器只是"一条会阻塞一会儿的 ssh"。
type SSH struct {
	prefix          []string
	baseEnv         map[string]string
	stripEnv        []string
	keyRaceBackoffs []time.Duration
}

// plainSSH 是没有自己定制时的 ssh_command。
var plainSSH = []string{"ssh", "-o", "BatchMode=yes"}

// keepAlive 让断了网的连接在两分钟内结束，不然后台任务会一直显示在运行，还占着名额。
// 只加给没有定制过的 ssh_command。不加 ConnectTimeout：它对 ProxyCommand 也计时，审批卡在
// ProxyCommand 里的机器会还没批就断开；连不上由 runabout 自己的超时来管。
var keepAlive = []string{"-o", "ServerAliveInterval=30", "-o", "ServerAliveCountMax=4"}

// NewSSH 构造 ssh 执行器。stripEnv 是不从 runabout 自身环境继承给本地 ssh 进程的变量名前缀。
func NewSSH(prefix []string, shellEnv map[string]string, stripEnv []string) *SSH {
	if len(prefix) == 0 || slices.Equal(prefix, plainSSH) {
		prefix = append(slices.Clone(plainSSH), keepAlive...)
	}
	base := make(map[string]string, len(defaultEnv)+len(shellEnv))
	for k, v := range defaultEnv {
		base[k] = v
	}
	// tools.shell.env 要传给本地 ssh 进程，审批脚本从环境变量读等待时长。
	for k, v := range shellEnv {
		base[k] = v
	}
	return &SSH{
		prefix:          prefix,
		baseEnv:         base,
		stripEnv:        stripEnv,
		keyRaceBackoffs: defaultKeyRaceBackoffs,
	}
}

// command 拼出在 host 上执行 remote 这条命令的本地 ssh。
func (s *SSH) command(host, remote string) *exec.Cmd {
	args := append(slices.Clone(s.prefix[1:]), "--", host, remote)
	cmd := exec.Command(s.prefix[0], args...)
	// 远端 export 走命令字符串；本地只带 tools.shell.env，不把调用方的 env 泄漏给 ssh 本身。
	cmd.Env = mergeEnv(s.stripEnv, s.baseEnv, nil)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

// tracked 是 command 加上开始标记，返回的 remoteProc 跟踪它在远端的下落。
func (s *SSH) tracked(spec Spec) (*exec.Cmd, *remoteProc, error) {
	remote, err := BuildRemoteCommand(spec)
	if err != nil {
		return nil, nil, err
	}
	r, mark := newRemoteProc(s, spec)
	return s.command(spec.SSH, mark+remote), r, nil
}

func (s *SSH) Run(ctx context.Context, spec Spec) (Result, error) {
	totalStart := time.Now()
	for attempt := 0; ; attempt++ {
		res, err := s.runOnce(ctx, spec)
		res.Duration = time.Since(totalStart)
		if !shouldRetryKeyRace(ctx, res, err) || attempt >= len(s.keyRaceBackoffs) {
			return res, err
		}
		if !sleepContext(ctx, s.keyRaceBackoffs[attempt]) {
			res.Duration = time.Since(totalStart)
			res.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
			if res.Canceled = !res.TimedOut; res.Canceled {
				return res, nil // 是调用方不等了，不是连不上
			}
			return res, err
		}
	}
}

func (s *SSH) runOnce(ctx context.Context, spec Spec) (Result, error) {
	cmd, r, err := s.tracked(spec)
	if err != nil {
		return Result{}, err
	}
	res, runErr := runProcess(ctx, spec, cmd, newOutputs(spec, false), r)
	if runErr != nil || res.Detached || res.Remote.State != RemoteNotStarted {
		return res, runErr
	}
	switch {
	case res.TimedOut:
		return res, &ConnectError{Host: spec.SSH, Detail: notStartedDetail(res, r.ask)}
	case res.ExitCode == 255 && !res.Canceled && looksLikeConnectError(res.Stderr):
		return res, &ConnectError{Host: spec.SSH, Detail: strings.TrimSpace(res.Stderr)}
	}
	return res, nil
}

func (s *SSH) Start(ctx context.Context, spec Spec) (Process, error) {
	cmd, r, err := s.tracked(spec)
	if err != nil {
		return nil, err
	}
	p, err := startProcess(cmd, newOutputs(spec, spec.MergeStderr), r)
	if err != nil {
		return nil, err
	}
	p.stopWith(ctx)
	return p, nil
}

// notStartedDetail 说明超时前命令还没在远端开始。
// sure 表示命令要等回应才执行，没开始就一定没执行。
func notStartedDetail(res Result, sure bool) string {
	msg := fmt.Sprintf("超时：等了 %s 还没连上（机器不在线、网络不通，或还在等审批），已断开", res.Duration.Round(time.Millisecond))
	if sure {
		msg += "；命令没有执行"
	}
	if s := strings.TrimSpace(res.Stderr); s != "" {
		msg += "\n" + s
	}
	return msg
}

func looksLikeConnectError(stderr string) bool {
	for _, k := range []string{
		"ssh:", "Connection ", "Connection refused", "Permission denied",
		"Host key verification failed", "Could not resolve hostname",
		"Timeout, server ", "client_loop: ", "Broken pipe",
	} {
		if strings.Contains(stderr, k) {
			return true
		}
	}
	return false
}

// shouldRetryKeyRace 仅在确定尚未执行远端命令的握手阶段瞬时密钥竞态时允许重试：
// 必须同时满足未超时/取消、识别为 ConnectError、退出码 255、无任何 stdout，
// 且 stderr 明确包含 OpenSSH identity_sign 公私钥内容不匹配错误。
func shouldRetryKeyRace(ctx context.Context, res Result, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var ce *ConnectError
	if !errors.As(err, &ce) {
		return false
	}
	return res.ExitCode == 255 && res.Stdout == "" && looksLikeTransientKeyRace(res.Stderr)
}

func looksLikeTransientKeyRace(stderr string) bool {
	return strings.Contains(stderr, "identity_sign:") &&
		strings.Contains(stderr, "contents do not match public")
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
