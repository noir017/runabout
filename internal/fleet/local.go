package fleet

import (
	"context"
	"os/exec"
	"strings"
	"syscall"
)

// defaultEnv 屏蔽交互式提示，避免命令在无人值守下卡死。
var defaultEnv = map[string]string{
	"TERM":                          "dumb",
	"NO_COLOR":                      "1",
	"CLICOLOR":                      "0",
	"PAGER":                         "cat",
	"GIT_PAGER":                     "cat",
	"GIT_TERMINAL_PROMPT":           "0",
	"DEBIAN_FRONTEND":               "noninteractive",
	"PYTHONUNBUFFERED":              "1",
	"PIP_DISABLE_PIP_VERSION_CHECK": "1",
}

// Local 在本机用配置的 shell 执行命令，沿用独立进程组与超时处理。
type Local struct {
	shell    string
	baseEnv  map[string]string
	stripEnv []string
}

// NewLocal 构造本机执行器。stripEnv 是不从 runabout 自身环境继承的变量名前缀。
func NewLocal(shellPath string, shellEnv map[string]string, stripEnv []string) *Local {
	if shellPath == "" {
		shellPath = "/bin/bash"
	}
	base := make(map[string]string, len(defaultEnv)+len(shellEnv))
	for k, v := range defaultEnv {
		base[k] = v
	}
	for k, v := range shellEnv {
		base[k] = v
	}
	return &Local{shell: shellPath, baseEnv: base, stripEnv: stripEnv}
}

func (l *Local) command(ctx context.Context, spec Spec, merge bool) (*exec.Cmd, outputs) {
	cmd := exec.CommandContext(ctx, l.shell, "-c", spec.Command)
	if spec.Workdir != "" {
		cmd.Dir = spec.Workdir
	}
	cmd.Env = mergeEnv(l.stripEnv, l.baseEnv, spec.Env)
	// 独立进程组：超时或 kill 时能连同 fork 出来的子进程一起收拾干净。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if spec.Stdin != "" {
		cmd.Stdin = strings.NewReader(spec.Stdin)
	}
	return cmd, attachOutputs(cmd, spec, merge)
}

func (l *Local) Run(ctx context.Context, spec Spec) (Result, error) {
	// 进程的 context 独立于 ctx：超时后可能交给后台继续跑，由 runProcess 决定杀不杀。
	pctx, stop := context.WithCancel(context.Background())
	cmd, out := l.command(pctx, spec, false)
	return runProcess(ctx, spec, cmd, out, stop)
}

func (l *Local) Start(ctx context.Context, spec Spec) (Process, error) {
	pctx, stop := context.WithCancel(ctx)
	cmd, out := l.command(pctx, spec, spec.MergeStderr)
	p, err := startProcess(cmd, out, stop)
	if err != nil {
		return nil, err
	}
	return p, nil
}
