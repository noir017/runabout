package tools

import (
	"encoding/json"
	"strings"

	"github.com/noir017/runabout/internal/mcp"
)

// 各工具告诉审计：这次调用实际落在哪台机器、哪个上游（见 mcp.AuditScoper）。

// argTarget 按工具执行时的同一套规则解析参数里的 target，省略时得到默认机器。
// 解析不了的（机器名写错、无权访问）记下它写的名字。
func (d *Deps) argTarget(p mcp.Principal, args json.RawMessage) string {
	var a struct {
		Target string `json:"target"`
	}
	_ = json.Unmarshal(args, &a)
	return d.scopeTarget(p, a.Target)
}

func (d *Deps) scopeTarget(p mcp.Principal, name string) string {
	t, err := d.resolveTargetFor(p, name)
	if err != nil {
		return truncate(strings.TrimSpace(name), 128)
	}
	return auditTarget(t)
}

// procTarget 是后台任务所在的机器；参数里只有进程 id。
func (d *Deps) procTarget(p mcp.Principal, args json.RawMessage) string {
	var a struct {
		ProcessID string `json:"process_id"`
	}
	_ = json.Unmarshal(args, &a)
	proc, err := d.Procs.Find(p, a.ProcessID)
	if err != nil || !d.fleetEnabled() {
		return ""
	}
	return proc.Target
}

func (t *shellTool) AuditScope(p mcp.Principal, args json.RawMessage) (string, string) {
	return t.d.argTarget(p, args), ""
}

func (t *queryTool) AuditScope(p mcp.Principal, args json.RawMessage) (string, string) {
	return t.d.argTarget(p, args), ""
}

func (t *readTool) AuditScope(p mcp.Principal, args json.RawMessage) (string, string) {
	return t.d.argTarget(p, args), ""
}

func (t *editTool) AuditScope(p mcp.Principal, args json.RawMessage) (string, string) {
	return t.d.argTarget(p, args), ""
}

func (t *applyPatchTool) AuditScope(p mcp.Principal, args json.RawMessage) (string, string) {
	return t.d.argTarget(p, args), ""
}

func (t *searchTool) AuditScope(p mcp.Principal, args json.RawMessage) (string, string) {
	return t.d.argTarget(p, args), ""
}

func (t *globTool) AuditScope(p mcp.Principal, args json.RawMessage) (string, string) {
	return t.d.argTarget(p, args), ""
}

// servers 省略 target 是看全部机器，不是默认那台。
func (t *serversTool) AuditScope(p mcp.Principal, args json.RawMessage) (string, string) {
	var a serversArgs
	if _ = json.Unmarshal(args, &a); strings.TrimSpace(a.Target) == "" {
		return "", ""
	}
	return t.d.scopeTarget(p, a.Target), ""
}

func (t *shellOutputTool) AuditScope(p mcp.Principal, args json.RawMessage) (string, string) {
	return t.d.procTarget(p, args), ""
}

func (t *shellKillTool) AuditScope(p mcp.Principal, args json.RawMessage) (string, string) {
	return t.d.procTarget(p, args), ""
}

// project_mcp 读的 .mcp.json 和 stdio 子进程都在本机。
func (t *projectMCPTool) AuditScope(p mcp.Principal, _ json.RawMessage) (string, string) {
	return t.d.scopeTarget(p, t.d.fleetOrLocal().LocalName()), ""
}

func (t *skillTool) AuditScope(p mcp.Principal, _ json.RawMessage) (string, string) {
	return t.d.scopeTarget(p, t.d.Cfg.Extensions.Skill.Target), ""
}

func (t *fleetherdTaskTool) AuditScope(p mcp.Principal, _ json.RawMessage) (string, string) {
	return t.d.scopeTarget(p, t.d.Cfg.Extensions.FleetherdTask.Target), ""
}

// 上游工具可能自己有个叫 target 的参数，那不是机器名。
func (t *upstreamTool) AuditScope(mcp.Principal, json.RawMessage) (string, string) {
	return "", t.upstream
}
