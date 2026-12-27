package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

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
	}, nil, nil)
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
	list, err := pool.ListTools(ctx, sub, "demo", nil)
	if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "ping" {
		t.Fatalf("ListTools failed: list=%+v err=%v", list, err)
	}

	res, err := pool.CallTool(ctx, sub, "demo", "ping", json.RawMessage(`{"msg":"hi"}`), nil)
	if err != nil || len(res.Content) != 1 || res.Content[0].Text != "pong:hi" {
		t.Fatalf("CallTool failed: res=%+v err=%v", res, err)
	}

	// 热重载：轮换令牌后无需重启直接生效。
	wantAuth.Store("Bearer secret-v2")
	writeCfg("secret-v2")
	res2, err := pool.CallTool(ctx, sub, "demo", "ping", json.RawMessage(`{"msg":"v2"}`), nil)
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
	}, nil, nil)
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
	if _, err := pool.ListTools(context.Background(), stdioProj, "local", nil); err == nil {
		t.Fatal("expected error calling stdio server when allow_stdio=false")
	}
}

func TestProjectPoolExpandSkipsStrippedEnv(t *testing.T) {
	t.Setenv("RBTEST_SESSION_TOKEN", "hidden")
	t.Setenv("RBTEST_PLAIN", "visible")
	pool := NewProjectPool(config.ProjectMCP{Enabled: true, AllowedRoots: []string{t.TempDir()}}, []string{"RBTEST_SESSION_"}, nil)
	defer pool.Close()

	cases := map[string]string{
		"${RBTEST_PLAIN}":                 "visible",
		"Bearer ${RBTEST_SESSION_TOKEN}":  "Bearer ${RBTEST_SESSION_TOKEN}",
		"${RBTEST_SESSION_TOKEN:-fallbk}": "fallbk",
		"${RBTEST_UNSET_VAR:-dflt}":       "dflt",
		"no refs":                         "no refs",
	}
	for in, want := range cases {
		if got := pool.expand(in); got != want {
			t.Errorf("expand(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProjectPoolServersExpandsURL(t *testing.T) {
	t.Setenv("RBTEST_MCP_URL", "https://mcp.example.invalid/mcp")
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".mcp.json"),
		[]byte(`{"mcpServers":{"remote":{"type":"http","url":"${RBTEST_MCP_URL}"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pool := NewProjectPool(config.ProjectMCP{Enabled: true, AllowedRoots: []string{root}}, nil, nil)
	defer pool.Close()

	_, srvs, err := pool.Servers(root)
	if err != nil || len(srvs) != 1 {
		t.Fatalf("Servers: srvs=%+v err=%v", srvs, err)
	}
	if !srvs[0].Allowed || srvs[0].Target != "https://mcp.example.invalid/mcp" {
		t.Fatalf("url 写成 ${VAR} 的服务应按展开后的地址判定可用，得到 %+v", srvs[0])
	}
}

func TestProjectPoolStdioLaunchGate(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RBTEST_ARG", "expanded")
	if err := os.WriteFile(filepath.Join(proj, ".mcp.json"),
		[]byte(`{"mcpServers":{"tool":{"command":"/bin/true","args":["--flag","${RBTEST_ARG}"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pool := NewProjectPool(config.ProjectMCP{Enabled: true, AllowedRoots: []string{root}, AllowStdio: true, Timeout: 5 * time.Second}, nil, nil)
	defer pool.Close()

	blocked := errors.New("blocked by test gate")
	var got []StdioLaunch
	gate := func(l StdioLaunch) error {
		got = append(got, l)
		return blocked
	}
	if _, err := pool.ListTools(context.Background(), proj, "tool", gate); !errors.Is(err, blocked) {
		t.Fatalf("gate 拒绝时应原样返回它的错误，得到 %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("gate 应被调用一次，实际 %d 次", len(got))
	}
	wantDir, _ := filepath.EvalSymlinks(proj)
	l := got[0]
	if strings.Join(l.Argv, " ") != "/bin/true --flag expanded" || l.Workdir != wantDir || l.Server != "tool" {
		t.Fatalf("unexpected launch: %+v", l)
	}
	// 被拒绝后不应缓存任何连接，下次还要再过 gate。
	if _, err := pool.ListTools(context.Background(), proj, "tool", gate); !errors.Is(err, blocked) || len(got) != 2 {
		t.Fatalf("拒绝后不应留下缓存连接：err=%v calls=%d", err, len(got))
	}
}

// stdioProject 建一个项目目录，里面的服务都由测试二进制扮演；write 按"服务名 → 附加环境变量"重写 .mcp.json。
func stdioProject(t *testing.T, ttl time.Duration) (pool *ProjectPool, dir string, write func(map[string]map[string]string)) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	write = func(servers map[string]map[string]string) {
		t.Helper()
		out := map[string]any{}
		for name, env := range servers {
			full := map[string]string{"RB_STDIO_HELPER": "1", "RB_STDIO_MODE": "echo", "RB_STDIO_ABRUPT": "1",
				"RB_STDIO_SLOW_MS": "600", "RB_STDIO_STARTS": filepath.Join(dir, name+".starts")}
			for k, v := range env {
				full[k] = v
			}
			out[name] = map[string]any{"command": exe, "env": full}
		}
		raw, _ := json.Marshal(map[string]any{"mcpServers": out})
		if err := os.WriteFile(filepath.Join(dir, ".mcp.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pool = NewProjectPool(config.ProjectMCP{Enabled: true, AllowedRoots: []string{dir}, AllowStdio: true,
		IdleTTL: ttl, Timeout: 5 * time.Second}, nil, nil)
	t.Cleanup(pool.Close)
	return pool, dir, write
}

// 正在跑的调用不受别处影响：改同一文件里别的服务、改它自己的配置、空闲回收，都等它跑完。
func TestProjectPoolKeepsRunningCalls(t *testing.T) {
	bg := context.Background()
	starts := func(dir string) int {
		raw, _ := os.ReadFile(filepath.Join(dir, "a.starts"))
		return strings.Count(string(raw), "start")
	}
	begin := func(t *testing.T, pool *ProjectPool, dir string) <-chan error {
		t.Helper()
		if _, err := pool.CallTool(bg, dir, "a", "echo", nil, nil); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := pool.CallTool(bg, dir, "a", "slow", nil, nil); done <- err }()
		time.Sleep(150 * time.Millisecond)
		return done
	}

	t.Run("改别的服务", func(t *testing.T) {
		pool, dir, write := stdioProject(t, time.Minute)
		write(map[string]map[string]string{"a": nil, "b": nil})
		running := begin(t, pool, dir)
		write(map[string]map[string]string{"a": nil, "b": {"X": "1"}})
		if _, err := pool.CallTool(bg, dir, "a", "echo", nil, nil); err != nil {
			t.Errorf("a 应照常可用: %v", err)
		}
		if err := <-running; err != nil {
			t.Errorf("a 正在跑的调用不该被打断: %v", err)
		}
		if n := starts(dir); n != 1 {
			t.Errorf("a 的配置没变，不该重启，启动了 %d 次", n)
		}
	})
	t.Run("改自己", func(t *testing.T) {
		pool, dir, write := stdioProject(t, time.Minute)
		write(map[string]map[string]string{"a": nil})
		running := begin(t, pool, dir)
		write(map[string]map[string]string{"a": {"X": "1"}})
		if _, err := pool.CallTool(bg, dir, "a", "echo", nil, nil); err != nil {
			t.Errorf("新调用应能用: %v", err)
		}
		if n := starts(dir); n != 2 {
			t.Errorf("新调用应用新配置起的进程，启动了 %d 次", n)
		}
		if err := <-running; err != nil {
			t.Errorf("正在跑的调用不该被打断: %v", err)
		}
	})
	t.Run("空闲回收", func(t *testing.T) {
		pool, dir, write := stdioProject(t, 50*time.Millisecond)
		write(map[string]map[string]string{"a": nil})
		running := begin(t, pool, dir)
		pool.evictIdle(time.Now())
		if err := <-running; err != nil {
			t.Errorf("正在用的连接不算空闲: %v", err)
		}
		pool.evictIdle(time.Now().Add(time.Second))
		if len(pool.entries) != 0 {
			t.Error("用完之后应能回收")
		}
	})
}

func TestProjectPoolInstructionsLimit(t *testing.T) {
	const limit = 40 << 10
	// 中文末尾恰好落在边界上。再加一个字节，截断时仍要保留完整字符。
	exact := "a" + strings.Repeat("章", (limit-1)/3)
	for _, tc := range []struct {
		name, text string
	}{
		{"aboveOldLimit", strings.Repeat("章", 3400)},
		{"exact", exact},
		{"over", exact + "!"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFake()
			fake.instructions = tc.text
			srv := httptest.NewServer(fake)
			defer srv.Close()
			root := t.TempDir()
			cfg := `{"mcpServers":{"demo":{"type":"http","url":"` + srv.URL + `"}}}`
			if err := os.WriteFile(filepath.Join(root, ".mcp.json"), []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			pool := NewProjectPool(config.ProjectMCP{Enabled: true, AllowedRoots: []string{root}, Timeout: 10 * time.Second}, nil, nil)
			defer pool.Close()
			list, err := pool.ListTools(context.Background(), root, "demo", nil)
			if err != nil {
				t.Fatal(err)
			}
			got := list.Instructions
			if len(tc.text) <= limit {
				if got != tc.text {
					t.Fatalf("上限内的说明应原样返回，输入 %d 字节，得到 %d 字节", len(tc.text), len(got))
				}
				return
			}
			prefix, marked := strings.CutSuffix(got, instructionsTruncated)
			if !marked || !utf8.ValidString(got) || !strings.HasPrefix(tc.text, prefix) || len(got) > limit || len(got) < limit-2 {
				t.Fatalf("超限时应按 UTF-8 边界截断并附提示，得到 %d 字节", len(got))
			}
		})
	}
}
