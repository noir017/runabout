package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (s searchSetup) search(t *testing.T, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	args["target"] = s.target
	res, out := callWithResult(t, &searchTool{d: s.d}, args)
	m, _ := res.StructuredContent.(map[string]any)
	return m, out, res.IsError
}

// 带目录的 glob 相对搜索起点匹配；从被忽略的目录里面起搜照样有结果，从项目根起搜仍跳过它。
func TestSearchGlobRelativeToRoot(t *testing.T) {
	real := t.TempDir()
	mustWrite(t, filepath.Join(real, "src", "deep", "a.ts"), "needle\n")
	mustWrite(t, filepath.Join(real, "other", "b.ts"), "needle\n")
	mustWrite(t, filepath.Join(real, "node_modules", "react", "i.ts"), "needle\n")
	link := filepath.Join(t.TempDir(), "it's a link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for _, s := range searchSetups(t) {
		t.Run(s.name, func(t *testing.T) {
			for _, root := range []string{real, link} {
				_, out, isErr := s.search(t, map[string]any{"pattern": "needle", "path": root, "glob": "src/**/*.ts"})
				if isErr || !strings.Contains(out, "a.ts:1:needle") || strings.Contains(out, "b.ts") {
					t.Errorf("起点 %s：src/**/*.ts 应只命中 a.ts: %s", root, out)
				}
			}
			_, out, _ := s.search(t, map[string]any{"pattern": "needle", "path": filepath.Join(real, "node_modules", "react")})
			has(t, out, "i.ts:1:needle")
			_, out, _ = s.search(t, map[string]any{"pattern": "needle", "path": real})
			has(t, out, "a.ts:1:needle", "b.ts:1:needle")
			hasNot(t, out, "node_modules")
			// 起点是单个文件
			_, out, _ = s.search(t, map[string]any{"pattern": "needle", "path": filepath.Join(link, "src", "deep", "a.ts")})
			has(t, out, "a.ts:1:needle")
		})
	}
}

// 有个子目录没权限：搜到的照样返回并注明；什么都没搜到也要说有地方读不了；真出错仍报错。
func TestSearchToleratesUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不受目录权限限制")
	}
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.conf"), "needle\n")
	mustWrite(t, filepath.Join(dir, "locked", "s.conf"), "needle\n")
	locked := filepath.Join(dir, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	for _, s := range searchSetups(t) {
		t.Run(s.name, func(t *testing.T) {
			_, out, isErr := s.search(t, map[string]any{"pattern": "needle", "path": dir})
			if isErr {
				t.Errorf("有命中就不该报错: %s", out)
			}
			has(t, out, "a.conf:1:needle", "有 1 处无法读取", locked)
			if s.name == "本机 rg" {
				has(t, out, "（ripgrep）") // 不退回不认 .gitignore 的内置引擎
			}
			_, out, isErr = s.search(t, map[string]any{"pattern": "nothing-here", "path": dir})
			if isErr {
				t.Errorf("没有命中也不该报错: %s", out)
			}
			has(t, out, "没有匹配", "有 1 处无法读取")
			if _, out, isErr = s.search(t, map[string]any{"pattern": "nee(dle", "path": dir}); !isErr {
				t.Errorf("正则写错应报错: %s", out)
			}
			if _, out, isErr = s.search(t, map[string]any{"pattern": "x", "path": locked}); !isErr && !strings.Contains(out, "无法读取") {
				t.Errorf("起点本身读不了应说明: %s", out)
			}
		})
	}
}

// 命中比上限多就要说截断了；刚好等于上限不算。
func TestSearchReportsTruncation(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.txt"), strings.Repeat("hit\n", 20))
	for i := range 6 {
		mustWrite(t, filepath.Join(dir, "sub", fmt.Sprintf("%d.txt", i)), "one\n")
	}
	for _, s := range searchSetups(t) {
		t.Run(s.name, func(t *testing.T) {
			for _, c := range []struct {
				pattern   string
				filesOnly bool
				max       int
				want      bool
			}{{"hit", false, 5, true}, {"hit", false, 20, false}, {"one", false, 5, true}, {"one", true, 5, true}, {"one", true, 6, false}} {
				meta, out, _ := s.search(t, map[string]any{"pattern": c.pattern, "path": dir, "max_results": c.max, "files_only": c.filesOnly})
				if meta["truncated"] != c.want || strings.Contains(out, "已截断") != c.want || meta["count"] != c.max {
					t.Errorf("%+v: truncated=%v count=%v %.120s", c, meta["truncated"], meta["count"], out)
				}
			}
		})
	}
}
