package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
)

func startMockMCPHTTP(t *testing.T, expectedAuth *atomic.Value) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want, _ := expectedAuth.Load().(string); want != "" {
			if got := r.Header.Get("Authorization"); got != want {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "sess-test")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "mock", "version": "0.1"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "ping",
							"description": "Return pong\nsecond line",
							"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"msg": map[string]any{"type": "string"}}},
						},
					},
				},
			})
		case "tools/call":
			args, _ := req.Params["arguments"].(map[string]any)
			msg, _ := args["msg"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "pong:" + msg}},
				},
			})
		default:
			http.Error(w, "unknown method", http.StatusBadRequest)
		}
	}))
}

func TestProjectPoolHTTPAndHotReload(t *testing.T) {
	var wantAuth atomic.Value
	wantAuth.Store("Bearer secret-v1")
	srv := startMockMCPHTTP(t, &wantAuth)
	defer srv.Close()

	root := t.TempDir()
	proj := filepath.Join(root, "demo-app")
	sub := filepath.Join(proj, "nested", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	mcpPath := filepath.Join(proj, ".mcp.json")
	writeCfg := func(token string) {
		body := `{"mcpServers":{"demo":{"type":"http","url":"` + srv.URL + `","headers":{"Authorization":"Bearer ` + token + `"}}}}`
		if err := os.WriteFile(mcpPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg("secret-v1")

	pool := NewProjectPool(config.ProjectMCP{
		Enabled:      true,
		AllowedRoots: []string{root},
		AllowStdio:   false,
		IdleTTL:      time.Minute,
		Timeout:      10 * time.Second,
	}, nil)
	defer pool.Close()

	// 从子目录查找 .mcp.json，且 Servers 不泄露 token。
	gotPath, srvs, err := pool.Servers(sub)
	if err != nil {
		t.Fatalf("Servers failed: %v", err)
	}
	if !strings.HasSuffix(gotPath, ".mcp.json") || len(srvs) != 1 || srvs[0].Name != "demo" || srvs[0].Transport != "http" || !srvs[0].Allowed {
		t.Fatalf("unexpected Servers: path=%q srvs=%+v", gotPath, srvs)
	}
	if strings.Contains(srvs[0].Target, "secret") {
		t.Fatalf("token leaked in Target: %q", srvs[0].Target)
	}

	ctx := context.Background()
	list, err := pool.ListTools(ctx, sub, "demo")
	if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "ping" {
		t.Fatalf("ListTools failed: list=%+v err=%v", list, err)
	}

	res, err := pool.CallTool(ctx, sub, "demo", "ping", json.RawMessage(`{"msg":"hi"}`))
	if err != nil || len(res.Content) != 1 || res.Content[0].Text != "pong:hi" {
		t.Fatalf("CallTool failed: res=%+v err=%v", res, err)
	}

	// 热重载：轮换令牌后无需重启直接生效。
	wantAuth.Store("Bearer secret-v2")
	writeCfg("secret-v2")
	res2, err := pool.CallTool(ctx, sub, "demo", "ping", json.RawMessage(`{"msg":"v2"}`))
	if err != nil || len(res2.Content) != 1 || res2.Content[0].Text != "pong:v2" {
		t.Fatalf("CallTool after hot reload failed: res=%+v err=%v", res2, err)
	}
}

func TestProjectPoolSecurityBoundaries(t *testing.T) {
	allowed := t.TempDir()
	outside := t.TempDir()
	outsideMCP := filepath.Join(outside, ".mcp.json")
	if err := os.WriteFile(outsideMCP, []byte(`{"mcpServers":{"x":{"type":"http","url":"http://127.0.0.1:9"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	pool := NewProjectPool(config.ProjectMCP{
		Enabled:      true,
		AllowedRoots: []string{allowed},
		AllowStdio:   false,
	}, nil)
	defer pool.Close()

	// 白名单外目录直接拒绝。
	if _, _, err := pool.Servers(outside); err == nil {
		t.Fatal("expected error for workdir outside allowed_roots")
	}

	// symlink 指向白名单外 .mcp.json 直接拒绝。
	proj := filepath.Join(allowed, "linkproj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideMCP, filepath.Join(proj, ".mcp.json")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pool.Servers(proj); err == nil {
		t.Fatal("expected error for symlink .mcp.json pointing outside allowed_roots")
	}

	// allow_stdio=false 时 stdio 服务不可调用。
	stdioProj := filepath.Join(allowed, "stdioproj")
	if err := os.MkdirAll(stdioProj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stdioProj, ".mcp.json"),
		[]byte(`{"mcpServers":{"local":{"type":"stdio","command":"/bin/true"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, srvs, err := pool.Servers(stdioProj)
	if err != nil || len(srvs) != 1 || srvs[0].Allowed {
		t.Fatalf("expected stdio disallowed, got srvs=%+v err=%v", srvs, err)
	}
	if _, err := pool.ListTools(context.Background(), stdioProj, "local"); err == nil {
		t.Fatal("expected error calling stdio server when allow_stdio=false")
	}
}
