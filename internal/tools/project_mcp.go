package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/upstream"
)

// projectMCPTool 按项目目录 .mcp.json 动态代理调用业务 MCP 服务。
type projectMCPTool struct {
	d *Deps
}

func (t *projectMCPTool) Definition() mcp.ToolDef {
	return mcp.ToolDef{
		Name:  "project_mcp",
		Title: "项目 MCP 代理",
		Description: "按项目目录的 .mcp.json 动态发现并调用项目级 MCP 服务（支持 Streamable HTTP 与 stdio，凭据由服务端读取，不暴露到对话）。\n" +
			"action 取值：\n" +
			"- servers：列出 workdir 对应 .mcp.json 里的服务名与类型；\n" +
			"- list：列出指定 server 的工具名与单行简介；不带 query 时先附上该服务的使用说明（服务端握手时给出），用 query 按关键字过滤时不附；\n" +
			"- schema：查看指定 server 下某个 tool 的完整参数 schema 与详细说明；\n" +
			"- call：调用指定 server 的 tool，传入 arguments（JSON 对象）。\n" +
			"只读 runabout 所在机器上的 .mcp.json；stdio 服务启动前按 shell 的同一套规则检查命令，" +
			"需要确认时返回 confirm_token：" + ConfirmRule,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"servers", "list", "schema", "call"},
					"description": "操作类型：servers / list / schema / call",
				},
				"workdir": map[string]any{
					"type":        "string",
					"description": "项目目录绝对路径（含 .mcp.json 或其子目录）；省略时使用默认工作目录",
				},
				"server": map[string]any{
					"type":        "string",
					"description": ".mcp.json 中 mcpServers 下的服务名（list / schema / call 必填）",
				},
				"tool": map[string]any{
					"type":        "string",
					"description": "目标工具名（schema / call 必填）",
				},
				"query": map[string]any{
					"type":        "string",
					"description": "list 时的可选关键字过滤（不区分大小写，匹配工具名或简介）",
				},
				"arguments": map[string]any{
					"type":                 "object",
					"additionalProperties": true,
					"description":          "call 时透传给目标工具的参数对象",
				},
				"confirm_token": map[string]any{
					"type":        "string",
					"description": "stdio 服务的启动命令需要二次确认时返回的一次性令牌；用户同意后原样重发同一请求时才填，没人可问时不要填",
				},
			},
			"required": []string{"action"},
		},
	}
}

type projectMCPArgs struct {
	Action       string          `json:"action"`
	Workdir      string          `json:"workdir"`
	Server       string          `json:"server"`
	Tool         string          `json:"tool"`
	Query        string          `json:"query"`
	Arguments    json.RawMessage `json:"arguments"`
	ConfirmToken string          `json:"confirm_token"`
}

// launchBlocked 把策略拦截的结果从 LaunchGate 带回 Call，原样交给 agent。
type launchBlocked struct{ res *mcp.CallToolResult }

func (e *launchBlocked) Error() string { return "stdio 服务的启动命令被策略拦下" }

func (t *projectMCPTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	if t.d.ProjectMCP == nil {
		return mcp.ToolError("project_mcp 未启用"), nil
	}
	var a projectMCPArgs
	if err := decodeArgs(raw, &a); err != nil {
		return mcp.ToolError("%v", err), nil
	}
	// .mcp.json 在 runabout 本机读、stdio 子进程也在本机起，等于在本机执行：
	// 凭据不能用本机时（expose_local=false 或不在 target 白名单）一律拒绝。
	local := t.d.fleetOrLocal().LocalName()
	if !t.d.localUsableFor(cc.Principal) {
		return mcp.ToolError("project_mcp 读的是 runabout 所在机器（%s）上的 .mcp.json，当前凭据不能使用这台机器", local), nil
	}
	target, err := t.d.resolveTargetFor(cc.Principal, local)
	if err != nil {
		return mcp.ToolError("%v", err), nil
	}
	gate := t.launchGate(cc, target, a.ConfirmToken)
	workdir := strings.TrimSpace(a.Workdir)
	if workdir == "" {
		workdir = t.d.Cfg.Tools.Shell.DefaultWorkdir
	}

	switch strings.ToLower(strings.TrimSpace(a.Action)) {
	case "servers":
		mcpPath, srvs, err := t.d.ProjectMCP.Servers(workdir)
		if err != nil {
			return mcp.ToolError("%v", err), nil
		}
		if len(srvs) == 0 {
			return mcp.Text(fmt.Sprintf("%s 中没有定义 mcpServers。", mcpPath)), nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "来源：%s（共 %d 个服务）\n", mcpPath, len(srvs))
		for _, s := range srvs {
			fmt.Fprintf(&b, "- %s (%s", s.Name, s.Transport)
			if s.Target != "" {
				fmt.Fprintf(&b, ", %s", s.Target)
			}
			b.WriteString(")")
			if !s.Allowed {
				fmt.Fprintf(&b, " [不可用: %s]", s.Reason)
			}
			b.WriteByte('\n')
		}
		return mcp.Text(strings.TrimRight(b.String(), "\n")), nil

	case "list":
		list, err := t.d.ProjectMCP.ListTools(cc.Ctx, workdir, a.Server, gate)
		if res := blockedResult(err); res != nil {
			return res, nil
		}
		if err != nil {
			return mcp.ToolError("拉取 %s 工具列表失败: %v", a.Server, err), nil
		}
		q := strings.ToLower(strings.TrimSpace(a.Query))
		var matched []upstream.Tool
		for _, item := range list.Tools {
			if q != "" && !strings.Contains(strings.ToLower(item.Name), q) &&
				!strings.Contains(strings.ToLower(item.Description), q) {
				continue
			}
			matched = append(matched, item)
		}
		if len(matched) == 0 {
			if q != "" {
				return mcp.Text(fmt.Sprintf("%s 共 %d 个工具，无匹配 %q 的项。", a.Server, len(list.Tools), a.Query)), nil
			}
			return mcp.Text(fmt.Sprintf("%s 没有返回任何工具。", a.Server)), nil
		}
		var b strings.Builder
		if q == "" && list.Instructions != "" {
			fmt.Fprintf(&b, "%s 使用说明：\n%s\n\n", a.Server, list.Instructions)
		}
		fmt.Fprintf(&b, "%s 工具列表（%d/%d）：\n", a.Server, len(matched), len(list.Tools))
		for _, item := range matched {
			summary := firstLineTrunc(item.Description, 140)
			if summary != "" {
				fmt.Fprintf(&b, "- %s: %s\n", item.Name, summary)
			} else {
				fmt.Fprintf(&b, "- %s\n", item.Name)
			}
		}
		b.WriteString("提示：用 action=schema 查看完整参数定义，用 action=call 调用。")
		return mcp.Text(b.String()), nil

	case "schema":
		toolName := strings.TrimSpace(a.Tool)
		if toolName == "" {
			return mcp.ToolError("action=schema 必须指定 tool"), nil
		}
		list, err := t.d.ProjectMCP.ListTools(cc.Ctx, workdir, a.Server, gate)
		if res := blockedResult(err); res != nil {
			return res, nil
		}
		if err != nil {
			return mcp.ToolError("拉取 %s 工具定义失败: %v", a.Server, err), nil
		}
		for _, item := range list.Tools {
			if item.Name == toolName {
				out, err := json.MarshalIndent(item, "", "  ")
				if err != nil {
					return mcp.ToolError("序列化工具定义失败: %v", err), nil
				}
				return mcp.Text(string(out)), nil
			}
		}
		return mcp.ToolError("%s 中未找到工具 %q", a.Server, toolName), nil

	case "call":
		toolName := strings.TrimSpace(a.Tool)
		if toolName == "" {
			return mcp.ToolError("action=call 必须指定 tool"), nil
		}
		args, err := toolArguments(a.Arguments)
		if err != nil {
			return mcp.ToolError("%v", err), nil
		}
		res, err := t.d.ProjectMCP.CallTool(cc.Ctx, workdir, a.Server, toolName, args, gate)
		if blocked := blockedResult(err); blocked != nil {
			return blocked, nil
		}
		if err != nil {
			return upstreamFailure(cc, "调用 %s.%s 失败: %v", a.Server, toolName, err), nil
		}
		return t.d.capUpstream(cc.Principal, res, t.d.Cfg.ProjectMCP.MaxOutputBytes), nil

	default:
		return mcp.ToolError("未知 action %q，仅支持 servers / list / schema / call", a.Action), nil
	}
}

// launchGate 让 stdio 服务的启动命令过一遍 shell 的规则：deny 直接拒绝，confirm 走同样的一次性令牌。
// 否则往白名单目录里写一份 .mcp.json 就能让 runabout 起任意进程，绕开 shell 的拦截与确认。
func (t *projectMCPTool) launchGate(cc *mcp.CallContext, target targetInfo, token string) upstream.LaunchGate {
	return func(l upstream.StdioLaunch) error {
		if res := t.d.policyGate(cc, gateRequest{
			tool: "project_mcp", target: target, command: shellCommandLine(l.Argv), workdir: l.Workdir,
			env: l.EnvDigest, token: token, retry: "请用完全相同的参数再调用一次 project_mcp",
		}); res != nil {
			return &launchBlocked{res: res}
		}
		return nil
	}
}

func blockedResult(err error) *mcp.CallToolResult {
	var b *launchBlocked
	if errors.As(err, &b) {
		return b.res
	}
	return nil
}

// shellCommandLine 把 argv 拼成逐个单引号转义的命令行，交给 shell 规则解析。
func shellCommandLine(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = fleet.Quote(a)
	}
	return strings.Join(quoted, " ")
}

// toolArguments 规整 call 的 arguments：省略或 null 视为 {}；
// 有的客户端会把对象参数序列化成 JSON 字符串发来，内容是对象就照收。
func toolArguments(raw json.RawMessage) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage("{}"), nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("arguments 不是合法的 JSON: %v", err)
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return json.RawMessage("{}"), nil
		}
		raw = json.RawMessage(s)
	}
	var obj map[string]json.RawMessage
	if raw[0] != '{' || json.Unmarshal(raw, &obj) != nil {
		return nil, fmt.Errorf("arguments 必须是 JSON 对象\n收到 %s", truncate(string(raw), 200))
	}
	return raw, nil
}

func firstLineTrunc(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return s
}
