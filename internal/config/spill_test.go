package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestShellOutputAndSpillDefaultsAndOverride(t *testing.T) {
	def := Default()
	if def.Tools.Shell.MaxOutputBytes != 16_000 || def.Tools.Shell.PreviewBytes != 8_000 {
		t.Fatalf("默认 MaxOutputBytes=%d PreviewBytes=%d，期望 16000 / 8000",
			def.Tools.Shell.MaxOutputBytes, def.Tools.Shell.PreviewBytes)
	}
	if def.Tools.FS.MaxOutputBytes != 40_000 {
		t.Fatalf("默认 fs.MaxOutputBytes=%d，期望 40000", def.Tools.FS.MaxOutputBytes)
	}
	if def.Tools.Shell.MaxSpillBytes != 10<<20 {
		t.Fatalf("默认 MaxSpillBytes=%d，期望 %d", def.Tools.Shell.MaxSpillBytes, 10<<20)
	}

	// 显式覆盖 max_output_bytes，并用 max_spill_bytes: 0 关闭落盘。
	path := filepath.Join(t.TempDir(), "config.yaml")
	yamlContent := `
server:
  base_url: "http://127.0.0.1:8484"
auth:
  enabled: false
tools:
  shell:
    max_output_bytes: 12345
    max_spill_bytes: 0
`
	if err := os.WriteFile(path, []byte(yamlContent), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load 失败: %v", err)
	}
	if cfg.Tools.Shell.MaxOutputBytes != 12345 {
		t.Fatalf("覆盖后 MaxOutputBytes=%d，期望 12345", cfg.Tools.Shell.MaxOutputBytes)
	}
	if cfg.Tools.Shell.PreviewBytes != 8_000 {
		t.Fatalf("没写 preview_bytes 时应保持默认 8000，得到 %d", cfg.Tools.Shell.PreviewBytes)
	}
	if cfg.Tools.Shell.MaxSpillBytes != 0 {
		t.Fatalf("显式设 0 后 MaxSpillBytes=%d，期望 0", cfg.Tools.Shell.MaxSpillBytes)
	}
	if cfg.Extensions.Skill.MaxOutputBytes != 40_000 || cfg.Extensions.FleetherdTask.MaxOutputBytes != 40_000 {
		t.Fatalf("扩展默认上限应为 40000: skill=%d fleetherd_task=%d",
			cfg.Extensions.Skill.MaxOutputBytes, cfg.Extensions.FleetherdTask.MaxOutputBytes)
	}
}

func TestShellPreviewBytesNormalized(t *testing.T) {
	for name, tc := range map[string]struct{ in, want int }{
		"显式 0 关闭预览": {0, 0},
		"负数当作关闭":    {-5, 0},
		"不超过输出上限":   {9000, 5000},
		"正常值原样保留":   {1200, 1200},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			yamlContent := fmt.Sprintf(`
server:
  base_url: "http://127.0.0.1:8484"
auth:
  enabled: false
tools:
  shell:
    max_output_bytes: 5000
    preview_bytes: %d
`, tc.in)
			if err := os.WriteFile(path, []byte(yamlContent), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Tools.Shell.PreviewBytes; got != tc.want {
				t.Fatalf("PreviewBytes=%d，期望 %d", got, tc.want)
			}
		})
	}
}

func TestExampleConfigLoadsStrictly(t *testing.T) {
	examplePath := filepath.Join("..", "..", "configs", "config.example.yaml")
	raw, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatalf("读取 config.example.yaml 失败: %v", err)
	}
	// config.example.yaml 默认 auth.enabled=true 且 users 为空，用临时副本关掉 auth 测试 KnownFields 解析。
	tmp := filepath.Join(t.TempDir(), "example.yaml")
	patched := string(raw) + "\n"
	if err := os.WriteFile(tmp, []byte(patched), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RB_AUTH_DISABLED", "1")
	cfg, err := Load(tmp)
	if err != nil {
		t.Fatalf("config.example.yaml 解析失败（可能含未知字段）: %v", err)
	}
	if cfg.Tools.Shell.MaxOutputBytes != 16_000 || cfg.Tools.Shell.PreviewBytes != 8_000 || cfg.Tools.FS.MaxOutputBytes != 40_000 {
		t.Fatalf("example 上限与默认值不一致: shell=%d preview=%d fs=%d",
			cfg.Tools.Shell.MaxOutputBytes, cfg.Tools.Shell.PreviewBytes, cfg.Tools.FS.MaxOutputBytes)
	}
	if cfg.Tools.Shell.MaxSpillBytes != 10<<20 {
		t.Fatalf("example MaxSpillBytes=%d，期望 %d", cfg.Tools.Shell.MaxSpillBytes, 10<<20)
	}
}
