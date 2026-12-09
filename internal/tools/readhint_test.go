package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/policy"
)

func touch(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestReadMissingFileSuggestsNearby 确认读不存在的文件时列出近似文件名和实际存在的入口文件。
func TestReadMissingFileSuggestsNearby(t *testing.T) {
	d, dir := newTestDeps(t)
	proj := filepath.Join(dir, "proj")
	touch(t, filepath.Join(proj, "agents.md"), filepath.Join(proj, "README.md"),
		filepath.Join(proj, "CLAUDE.md"), filepath.Join(proj, "main.go"))

	out, isErr := call(t, &readTool{d: d}, map[string]any{"path": filepath.Join(proj, "AGENTS.md")})
	if !isErr {
		t.Fatalf("文件不存在应报错: %s", out)
	}
	if !strings.Contains(out, "无法访问") {
		t.Errorf("应保留原来的报错: %s", out)
	}
	if !strings.Contains(out, "同目录下名字相近的：agents.md") {
		t.Errorf("应列出大小写不同的同名文件: %s", out)
	}
	if !strings.Contains(out, "同目录下实际存在的入口文件：README.md、CLAUDE.md") {
		t.Errorf("应列出实际存在的入口文件: %s", out)
	}
	if strings.Contains(out, "main.go") {
		t.Errorf("不相干的文件不该列出: %s", out)
	}
}

func TestReadMissingFileTypoAndMissingDir(t *testing.T) {
	d, dir := newTestDeps(t)
	touch(t, filepath.Join(dir, "src", "handler.go"))

	out, _ := call(t, &readTool{d: d}, map[string]any{"path": filepath.Join(dir, "src", "handlr.go")})
	if !strings.Contains(out, "名字相近的：handler.go") {
		t.Errorf("拼错一个字母的文件名应给出候选: %s", out)
	}

	out, _ = call(t, &readTool{d: d}, map[string]any{"path": filepath.Join(dir, "nope", "x.go")})
	if !strings.Contains(out, "所在目录 "+filepath.Join(dir, "nope")+" 也不存在") {
		t.Errorf("上级目录不存在时应说明: %s", out)
	}

	out, _ = call(t, &readTool{d: d}, map[string]any{"path": filepath.Join(dir, "src", "zzz.txt")})
	if strings.Contains(out, "相近") || strings.Contains(out, "入口文件") {
		t.Errorf("没有候选时不应附加提示: %s", out)
	}

	if err := os.Mkdir(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, _ = call(t, &readTool{d: d}, map[string]any{"path": filepath.Join(dir, "empty", "x.go")})
	if strings.Contains(out, "也不存在") || strings.Contains(out, "相近") {
		t.Errorf("空目录不应被说成不存在，也没有候选: %s", out)
	}
}

// TestReadMissingFileHidesDenied 确认候选里不出现被读黑名单拦住的文件名。
func TestReadMissingFileHidesDenied(t *testing.T) {
	d, dir := newTestDeps(t)
	touch(t, filepath.Join(dir, "secret.txt"), filepath.Join(dir, "README.md"))
	p := config.Default().Policy
	p.ReadDenyPaths = append(p.ReadDenyPaths, filepath.Join(dir, "secret*"))
	d.Paths = policy.NewPathGuard(p, dir)

	// secrt.txt 本身不命中黑名单，但与被拦的 secret.txt 只差一个字母。
	out, _ := call(t, &readTool{d: d}, map[string]any{"path": filepath.Join(dir, "secrt.txt")})
	if strings.Contains(out, "secret.txt") {
		t.Errorf("被读黑名单拦住的文件名不该作为候选泄露: %s", out)
	}
	if !strings.Contains(out, "README.md") {
		t.Errorf("其余入口文件仍应列出: %s", out)
	}
}

// TestReadMissingRemoteFileSuggestsNearby 确认远端目标同样给出候选。
func TestReadMissingRemoteFileSuggestsNearby(t *testing.T) {
	d, dir := newFleetDeps(t, config.Fleet{})
	proj := filepath.Join(dir, "proj")
	touch(t, filepath.Join(proj, "README.md"), filepath.Join(proj, "Agents.md"))

	out, isErr := call(t, &readTool{d: d}, map[string]any{"target": "web1", "path": filepath.Join(proj, "AGENTS.md")})
	if !isErr {
		t.Fatalf("文件不存在应报错: %s", out)
	}
	if !strings.Contains(out, "名字相近的：Agents.md") || !strings.Contains(out, "入口文件：README.md") {
		t.Errorf("远端也应给出候选: %s", out)
	}

	out, _ = call(t, &readTool{d: d}, map[string]any{"target": "web1", "path": filepath.Join(dir, "nope", "x.go")})
	if !strings.Contains(out, "也不存在") {
		t.Errorf("远端上级目录不存在时应说明: %s", out)
	}
}
