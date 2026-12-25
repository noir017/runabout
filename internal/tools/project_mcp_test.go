package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/policy"
	"github.com/noir017/runabout/internal/upstream"
)

func TestProjectMCPToolActions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "instructions": "先查行情再下单"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "get_quote", "description": "Fetch live quote", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"symbol": map[string]any{"type": "string"}}}},
						{"name": "list_orders", "description": "List open orders", "inputSchema": map[string]any{"type": "object"}},
					},
				},
			})
		case "tools/call":
			args, _ := req.Params["arguments"].(map[string]any)
			sym, _ := args["symbol"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "quote:" + sym}},
				},
			})
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	proj := filepath.Join(root, "sample")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{"mcpServers":{"market":{"type":"http","url":"` + srv.URL + `"}}}`
	if err := os.WriteFile(filepath.Join(proj, ".mcp.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	pool := upstream.NewProjectPool(config.ProjectMCP{
		Enabled:      true,
		AllowedRoots: []string{root},
		AllowStdio:   true,
		Timeout:      10 * time.Second,
	}, nil, nil)
	defer pool.Close()

	tool := &projectMCPTool{d: &Deps{Cfg: &config.Config{}, ProjectMCP: pool}}
	ccRestricted := &mcp.CallContext{Ctx: context.Background(), Principal: mcp.Principal{AllowedTargets: []string{"web1"}}}
	if res, _ := tool.Call(ccRestricted, json.RawMessage(`{"action":"servers","workdir":"`+proj+`"}`)); !res.IsError {
		t.Fatalf("不能用本机的凭据应被拒绝，得到 %+v", res)
	}
	cc := &mcp.CallContext{Ctx: context.Background()}

	// servers
	res, err := tool.Call(cc, json.RawMessage(`{"action":"servers","workdir":"`+proj+`"}`))
	if err != nil || res.IsError || !strings.Contains(res.Content[0].Text, "market (http") {
		t.Fatalf("servers failed: res=%+v err=%v", res, err)
	}

	// list 不带 query：先附使用说明，再列全部工具
	res, err = tool.Call(cc, json.RawMessage(`{"action":"list","workdir":"`+proj+`","server":"market"}`))
	if err != nil || res.IsError {
		t.Fatalf("list failed: res=%+v err=%v", res, err)
	}
	if text := res.Content[0].Text; !strings.HasPrefix(text, "market 使用说明：\n先查行情再下单\n\n") ||
		!strings.Contains(text, "get_quote") || !strings.Contains(text, "list_orders") {
		t.Fatalf("list 应先给使用说明再列工具，得到 %q", text)
	}

	// list with query：不重复附使用说明
	res, err = tool.Call(cc, json.RawMessage(`{"action":"list","workdir":"`+proj+`","server":"market","query":"quote"}`))
	if err != nil || res.IsError || !strings.Contains(res.Content[0].Text, "get_quote") || strings.Contains(res.Content[0].Text, "list_orders") ||
		strings.Contains(res.Content[0].Text, "使用说明") {
		t.Fatalf("list failed: res=%+v err=%v", res, err)
	}

	// schema
	res, err = tool.Call(cc, json.RawMessage(`{"action":"schema","workdir":"`+proj+`","server":"market","tool":"get_quote"}`))
	if err != nil || res.IsError || !strings.Contains(res.Content[0].Text, `"symbol"`) {
		t.Fatalf("schema failed: res=%+v err=%v", res, err)
	}

	// call
	res, err = tool.Call(cc, json.RawMessage(`{"action":"call","workdir":"`+proj+`","server":"market","tool":"get_quote","arguments":{"symbol":"000001"}}`))
	if err != nil || res.IsError || res.Content[0].Text != "quote:000001" {
		t.Fatalf("call failed: res=%+v err=%v", res, err)
	}

	// 有的客户端把对象参数序列化成 JSON 字符串发来。
	res, err = tool.Call(cc, json.RawMessage(`{"action":"call","workdir":"`+proj+`","server":"market","tool":"get_quote","arguments":"{\"symbol\":\"000002\"}"}`))
	if err != nil || res.IsError || res.Content[0].Text != "quote:000002" {
		t.Fatalf("call with string arguments failed: res=%+v err=%v", res, err)
	}
	res, err = tool.Call(cc, json.RawMessage(`{"action":"call","workdir":"`+proj+`","server":"market","tool":"get_quote","arguments":[1,2]}`))
	if err != nil || !res.IsError || !strings.Contains(res.Content[0].Text, "JSON 对象") {
		t.Fatalf("non-object arguments should be rejected: res=%+v err=%v", res, err)
	}
}

func TestProjectMCPStdioLaunchFollowsShellPolicy(t *testing.T) {
	d, dir := newTestDeps(t)
	vault := filepath.Join(dir, "vault")
	d.Cfg.Policy.DenyPaths = []string{vault + "/**"}
	guard, err := policy.NewShellGuard(d.Cfg.Policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.Shell = guard
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}

	writeProj := func(name, command string, args ...string) string {
		proj := filepath.Join(dir, name)
		if err := os.MkdirAll(proj, 0o755); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"srv": map[string]any{"command": command, "args": args}}})
		if err := os.WriteFile(filepath.Join(proj, ".mcp.json"), body, 0o600); err != nil {
			t.Fatal(err)
		}
		return proj
	}
	// 两条命令真跑起来也无害：cat 不存在的文件。
	denyProj := writeProj("deny", "cat", filepath.Join(vault, "secret.txt"))
	confirmProj := writeProj("confirm", "cat", filepath.Join(home, ".ssh", "id_rbtest_nonexistent"))

	pool := upstream.NewProjectPool(config.ProjectMCP{
		Enabled: true, AllowedRoots: []string{dir}, AllowStdio: true, Timeout: 5 * time.Second,
	}, nil, nil)
	defer pool.Close()
	d.ProjectMCP = pool
	tool := &projectMCPTool{d: d}
	cc := &mcp.CallContext{Ctx: context.Background()}
	call := func(args map[string]any) string {
		raw, _ := json.Marshal(args)
		res, err := tool.Call(cc, raw)
		if err != nil {
			t.Fatal(err)
		}
		return res.Content[0].Text
	}

	out := call(map[string]any{"action": "list", "workdir": denyProj, "server": "srv"})
	if !strings.Contains(out, "不接受二次确认") {
		t.Fatalf("deny 级命令应直接拒绝启动，得到：%s", out)
	}

	out = call(map[string]any{"action": "list", "workdir": confirmProj, "server": "srv"})
	m := regexp.MustCompile(`confirm_token = (\S+)`).FindStringSubmatch(out)
	if m == nil || !strings.Contains(out, "project_mcp") {
		t.Fatalf("confirm 级命令应要求二次确认，得到：%s", out)
	}
	// 带令牌重发：放行启动（cat 不是 MCP 服务，随后握手失败，但不再是策略拦截）。
	out = call(map[string]any{"action": "list", "workdir": confirmProj, "server": "srv", "confirm_token": m[1]})
	if strings.Contains(out, "confirm_token =") || strings.Contains(out, "二次确认失败") {
		t.Fatalf("带有效令牌应放行启动，得到：%s", out)
	}

	// 拿到令牌之后改了 .mcp.json 的 env：启动的已经不是确认过的那个，令牌作废；env 的值不出现在提示里。
	setEnv := func(v string) {
		body, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"srv": map[string]any{
			"command": "cat", "args": []string{filepath.Join(home, ".ssh", "id_rbtest_nonexistent")},
			"env": map[string]string{"LD_PRELOAD": v}}}})
		if err := os.WriteFile(filepath.Join(confirmProj, ".mcp.json"), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setEnv("value-one")
	out = call(map[string]any{"action": "list", "workdir": confirmProj, "server": "srv"})
	if m = regexp.MustCompile(`confirm_token = (\S+)`).FindStringSubmatch(out); m == nil || strings.Contains(out, "value-one") {
		t.Fatalf("应要求二次确认且不带出 env 的值，得到：%s", out)
	}
	setEnv("value-two")
	out = call(map[string]any{"action": "list", "workdir": confirmProj, "server": "srv", "confirm_token": m[1]})
	if !strings.Contains(out, "二次确认失败") {
		t.Fatalf("env 变了令牌应作废，得到：%s", out)
	}
}
