package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/policy"
)

type queryTool struct{ d *Deps }

type queryArgs struct {
	Target    string `json:"target"`
	Command   string `json:"command"`
	Workdir   string `json:"workdir"`
	TimeoutMS int    `json:"timeout_ms"`
}

func (t *queryTool) Definition() mcp.ToolDef {
	return t.DefinitionFor(mcp.Principal{})
}

func (t *queryTool) DefinitionFor(p mcp.Principal) mcp.ToolDef {
	cfg := t.d.Cfg.Tools.Shell
	targetDoc := ""
	if t.d.fleetEnabled() {
		var head string
		switch def := t.d.defaultTargetFor(p); def {
		case t.d.fleetOrLocal().LocalName():
			head = fmt.Sprintf("\ntarget 决定在哪台机器上查询，默认 %s（runabout 所在的机器，本机直接执行）。", def)
		case "":
			head = "\ntarget 必填，决定在哪台机器上查询。"
		default:
			head = fmt.Sprintf("\ntarget 决定在哪台机器上查询，默认 %s。", def)
		}
		targetDoc = head + "\n远端由目标机器的登录 shell 执行，命令要保持 POSIX sh 兼容。"
	}
	return mcp.ToolDef{
		Name:  "query",
		Title: "只读查询",
		Description: fmt.Sprintf(`执行只读命令查看机器状态，不会触发确认。

- 排查问题、查看服务、日志、磁盘、网络、容器状态时优先用它。%s
- 只接受明确只读的命令：ls、cat、head、tail、grep、rg、find、df、du、free、ps、uptime、ss、ip、journalctl、systemctl status、docker ps 等；支持管道。
	- 写重定向、命令替换、修改状态的命令一律拒绝；需要时改用 shell。
	- 默认工作目录：%s；默认超时 %s。
	- %s`, targetDoc, t.d.workdirDocFor(p), cfg.DefaultTimeout, (&shellTool{d: t.d}).outputLimitDoc(p)),
		InputSchema: t.d.schemaWithTargetFor(p, map[string]any{
			"command":    strProp("要执行的只读命令，支持管道"),
			"workdir":    strProp("工作目录，默认 " + t.d.workdirDocFor(p)),
			"timeout_ms": intProp("超时毫秒数，默认 "+cfg.DefaultTimeout.String(), 100, int(cfg.MaxTimeout.Milliseconds())),
		}, "command"),
		Annotations: &mcp.ToolAnnotations{
			Title:           "只读查询",
			ReadOnlyHint:    mcp.Ptr(true),
			IdempotentHint:  mcp.Ptr(true),
			DestructiveHint: mcp.Ptr(false),
		},
	}
}

func (t *queryTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var a queryArgs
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
	sh := &shellTool{d: t.d}
	workdir, err := sh.resolveWorkdir(target, a.Workdir)
	if err != nil {
		return mcp.ToolError("%s", err.Error()), nil
	}
	req := policy.ShellRequest{Target: target.name, Command: a.Command, Workdir: workdir, Local: !target.remote}
	if err := t.d.Shell.CheckReadOnlyRequest(req); err != nil {
		t.d.Audit.PolicyTarget(cc.Principal, cc.SessionID, "query", auditTarget(target),
			"denied", "readonly", a.Command, workdir, err.Error())
		// 原因里会带命令片段，不放首行：audit.log_args 关闭时审计只留报错的首行。
		return mcp.ToolError("query 拒绝执行：这条命令无法证明是只读的。需要执行请改用 shell。\n\n原因：%s", err.Error()), nil
	}

	cfg := t.d.Cfg.Tools.Shell
	timeout := cfg.DefaultTimeout
	if a.TimeoutMS > 0 {
		timeout = time.Duration(a.TimeoutMS) * time.Millisecond
	}
	if timeout > cfg.MaxTimeout {
		timeout = cfg.MaxTimeout
	}
	// query 是一次性只读查询（常见 tail -f 取一段），超时照旧结束，不转后台。
	return sh.runForeground(cc, shellArgs{Command: a.Command}, target, workdir, timeout, fgOpts{})
}
