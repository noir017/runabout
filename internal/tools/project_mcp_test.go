package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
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
				"result": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}},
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
	}, nil)
	defer pool.Close()

	tool := &projectMCPTool{d: &Deps{Cfg: &config.Config{}, ProjectMCP: pool}}
	cc := &mcp.CallContext{Ctx: context.Background()}

	// servers
	res, err := tool.Call(cc, json.RawMessage(`{"action":"servers","workdir":"`+proj+`"}`))
	if err != nil || res.IsError || !strings.Contains(res.Content[0].Text, "market (http") {
		t.Fatalf("servers failed: res=%+v err=%v", res, err)
	}

	// list with query
	res, err = tool.Call(cc, json.RawMessage(`{"action":"list","workdir":"`+proj+`","server":"market","query":"quote"}`))
	if err != nil || res.IsError || !strings.Contains(res.Content[0].Text, "get_quote") || strings.Contains(res.Content[0].Text, "list_orders") {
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
}
