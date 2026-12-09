package fleet

import (
	"context"
	"errors"
	"os/exec"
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

// NewSSH 构造 ssh 执行器。stripEnv 是不从 runabout 自身环境继承给本地 ssh 进程的变量名前缀。
func NewSSH(prefix []string, shellEnv map[string]string, stripEnv []string) *SSH {
	if len(prefix) == 0 {
		prefix = []string{"ssh", "-o", "BatchMode=yes"}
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

func (s *SSH) command(ctx context.Context, spec Spec, merge bool) (*exec.Cmd, outputs, error) {
	remote, err := BuildRemoteCommand(spec)
	if err != nil {
		return nil, outputs{}, err
	}
	args := make([]string, 0, len(s.prefix)+3)
	args = append(args, s.prefix[1:]...)
	args = append(args, "--", spec.SSH, remote)
	cmd := exec.CommandContext(ctx, s.prefix[0], args...)
	// 远端 export 走命令字符串；本地只带 tools.shell.env，不把调用方的 env 泄漏给 ssh 本身。
	cmd.Env = mergeEnv(s.stripEnv, s.baseEnv, nil)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if spec.Stdin != "" {
		cmd.Stdin = strings.NewReader(spec.Stdin)
	}
	return cmd, attachOutputs(cmd, spec, merge), nil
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
			return res, err
		}
	}
}

func (s *SSH) runOnce(ctx context.Context, spec Spec) (Result, error) {
	// 进程的 context 独立于 ctx：超时后可能交给后台继续跑，由 runProcess 决定杀不杀。
	pctx, stop := context.WithCancel(context.Background())
	cmd, out, err := s.command(pctx, spec, false)
	if err != nil {
		stop()
		return Result{}, err
	}
	res, runErr := runProcess(ctx, spec, cmd, out, stop)
	if runErr != nil || res.Detached {
		return res, runErr
	}
	// ssh 自己失败时退出码是 255，和远端命令的退出码区分开。
	if res.ExitCode == 255 && looksLikeConnectError(res.Stderr) {
		return res, &ConnectError{Host: spec.SSH, Detail: strings.TrimSpace(res.Stderr)}
	}
	return res, nil
}

func (s *SSH) Start(ctx context.Context, spec Spec) (Process, error) {
	pctx, stop := context.WithCancel(ctx)
	cmd, out, err := s.command(pctx, spec, spec.MergeStderr)
	if err != nil {
		stop()
		return nil, err
	}
	p, err := startProcess(cmd, out, stop)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func looksLikeConnectError(stderr string) bool {
	for _, k := range []string{
		"ssh:", "Connection ", "Connection refused", "Permission denied",
		"Host key verification failed", "Could not resolve hostname",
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
