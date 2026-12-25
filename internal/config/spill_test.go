package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestShellOutputAndSpillDefaultsAndOverride(t *testing.T) {
	def := Default()
	if def.Tools.Shell.MaxOutputBytes != 40_000 {
		t.Fatalf("默认 MaxOutputBytes=%d，期望 40000", def.Tools.Shell.MaxOutputBytes)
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
	if cfg.Tools.Shell.MaxSpillBytes != 0 {
		t.Fatalf("显式设 0 后 MaxSpillBytes=%d，期望 0", cfg.Tools.Shell.MaxSpillBytes)
	}
	if cfg.Extensions.Skill.MaxOutputBytes != 40_000 || cfg.Extensions.FleetherdTask.MaxOutputBytes != 40_000 {
		t.Fatalf("扩展默认上限应为 40000: skill=%d fleetherd_task=%d",
			cfg.Extensions.Skill.MaxOutputBytes, cfg.Extensions.FleetherdTask.MaxOutputBytes)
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
	if cfg.Tools.Shell.MaxOutputBytes != 40_000 {
		t.Fatalf("example MaxOutputBytes=%d，期望 40000", cfg.Tools.Shell.MaxOutputBytes)
	}
	if cfg.Tools.Shell.MaxSpillBytes != 10<<20 {
		t.Fatalf("example MaxSpillBytes=%d，期望 %d", cfg.Tools.Shell.MaxSpillBytes, 10<<20)
	}
}
