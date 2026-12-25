package app_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
)

// TestConfigFileUnreachable 验证服务自己的配置文件、它的备份和同目录的 .env 不会被文件工具
// 读出或改掉：里面有静态令牌明文与密码哈希，读到就等于拿到别的凭据的权限。
func TestConfigFileUnreachable(t *testing.T) {
	const secret = "tok-secret-in-config"
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	link := filepath.Join(dir, "etc")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	h := newHarnessWith(t, func(cfg *config.Config) {
		body := fmt.Sprintf(`
server: {base_url: %q, data_dir: %q}
auth:
  static_tokens: [{name: t, token: %q}]
tools: {shell: {default_workdir: %q}}
`, cfg.Server.BaseURL, cfg.Server.DataDir, secret, dir)
		for name, text := range map[string]string{
			"config.yaml": body, "config.yaml.bak": body, "config.yaml~": body,
			".env": "K=" + secret, "notes.txt": secret + " in notes",
		} {
			if err := os.WriteFile(filepath.Join(real, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// 经软链目录加载：从真实路径去读也得挡住。
		loaded, err := config.Load(filepath.Join(link, "config.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		*cfg = *loaded
	})
	h.token = secret
	h.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18",
		"clientInfo": map[string]any{"name": "t", "version": "1"}})

	for _, d := range []string{real, link} {
		for _, name := range []string{"config.yaml", "config.yaml.bak", "config.yaml~", ".env"} {
			p := filepath.Join(d, name)
			if out, isErr := h.callTool("read", map[string]any{"path": p}); !isErr || strings.Contains(out, secret) {
				t.Errorf("read %s 应被拒绝:\n%s", p, out)
			}
			if out, isErr := h.callTool("edit", map[string]any{"path": p, "old_string": secret, "new_string": "x"}); !isErr {
				t.Errorf("edit %s 应被拒绝:\n%s", p, out)
			}
		}
	}
	out, _ := h.callTool("search", map[string]any{"path": dir, "pattern": secret})
	if strings.Contains(out, "config.yaml") || strings.Contains(out, ".env") {
		t.Errorf("search 不该搜到配置文件里的内容:\n%s", out)
	}
	if out, isErr := h.callTool("read", map[string]any{"path": filepath.Join(real, "notes.txt")}); isErr || !strings.Contains(out, "in notes") {
		t.Errorf("同目录的其它文件应照常可读:\n%s", out)
	}
}
