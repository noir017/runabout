package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
)

func (s searchSetup) glob(t *testing.T, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	args["target"] = s.target
	res, out := callWithResult(t, &globTool{d: s.d}, args)
	m, _ := res.StructuredContent.(map[string]any)
	return m, out, res.IsError
}

func globPaths(m map[string]any) []string {
	var out []string
	items, _ := m["files"].([]map[string]any)
	for _, it := range items {
		out = append(out, it["path"].(string))
	}
	return out
}

// 带目录的 glob、从被忽略的目录里面起找、起点是软链、文件名带空格引号，都要找得到。
func TestGlobRelativeToRoot(t *testing.T) {
	real := t.TempDir()
	for _, f := range []string{"src/deep/it's a.ts", "other/b.ts", "node_modules/react/i.ts", ".hid/h.ts", "src/.h.ts"} {
		mustWrite(t, filepath.Join(real, f), "x\n")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for _, s := range searchSetups(t) {
		t.Run(s.name, func(t *testing.T) {
			for _, root := range []string{real, link} {
				m, out, isErr := s.glob(t, map[string]any{"pattern": "src/**/*.ts", "path": root})
				got := globPaths(m)
				if isErr || len(got) != 1 || !strings.HasSuffix(got[0], "/src/deep/it's a.ts") || m["files"].([]map[string]any)[0]["size"] != int64(2) {
					t.Errorf("起点 %s：应只有 src 下那个: %s", root, out)
				}
			}
			if m, out, _ := s.glob(t, map[string]any{"pattern": "**/*.ts", "path": filepath.Join(real, "node_modules", "react")}); len(globPaths(m)) != 1 {
				t.Errorf("从 node_modules 里面起找应有结果: %s", out)
			}
			if m, out, _ := s.glob(t, map[string]any{"pattern": "*.ts", "path": filepath.Join(real, ".hid")}); len(globPaths(m)) != 1 {
				t.Errorf("起点是隐藏目录也应有结果: %s", out)
			}
			if m, out, _ := s.glob(t, map[string]any{"pattern": "**/*.ts", "path": real}); len(globPaths(m)) != 2 {
				t.Errorf("默认应跳过隐藏和忽略的: %s", out)
			}
			if m, out, _ := s.glob(t, map[string]any{"pattern": "**/*.ts", "path": real, "hidden": true}); len(globPaths(m)) != 5 {
				t.Errorf("hidden=true 应全都有: %s", out)
			}
			m, out, _ := s.glob(t, map[string]any{"pattern": "**", "path": real, "include_dirs": true})
			dirs := 0
			for _, it := range m["files"].([]map[string]any) {
				if it["is_dir"] == true {
					dirs++
				}
			}
			if dirs != 3 { // src、src/deep、other
				t.Errorf("include_dirs 应有 3 个目录，得到 %d: %s", dirs, out)
			}
		})
	}
}

// 文件比上限多时，刚改过的那个一定在、而且排第一；依赖目录里的文件再多也不碍事。
func TestGlobKeepsNewestWhenTruncated(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-time.Hour)
	for i := range 120 {
		f := filepath.Join(dir, fmt.Sprintf("d%02d", i%10), fmt.Sprintf("f%03d.js", i))
		mustWrite(t, f, strings.Repeat("x", i%50))
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 600 { // 旧的远端上限是 500 个
		mustWrite(t, filepath.Join(dir, "node_modules", fmt.Sprintf("p%02d", i%50), fmt.Sprintf("m%04d.js", i)), "x")
	}
	newest, biggest := filepath.Join(dir, "zz", "app.js"), filepath.Join(dir, "zz", "big.js")
	mustWrite(t, biggest, strings.Repeat("x", 9999))
	if err := os.Chtimes(biggest, old, old); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, newest, "x")
	for _, s := range searchSetups(t) {
		t.Run(s.name, func(t *testing.T) {
			for _, c := range []struct{ pattern, sort, first string }{
				{"**/*.js", "", newest}, {"zz/*.js", "", newest}, {"**/*.js", "size", biggest},
				{"**/*.js", "path", filepath.Join(dir, "d00", "f000.js")},
			} {
				m, out, isErr := s.glob(t, map[string]any{"pattern": c.pattern, "path": dir, "sort_by": c.sort, "max_results": 50})
				got := globPaths(m)
				if isErr || len(got) == 0 || got[0] != c.first {
					t.Errorf("%+v: 第一个应是 %s: %.200s", c, c.first, out)
				}
				if all := c.pattern == "**/*.js"; all && (len(got) != 50 || m["truncated"] != true) || !all && (len(got) != 2 || m["truncated"] != false || strings.Contains(out, "不完整")) {
					t.Errorf("%+v: 条数或截断标记不对: %d %v", c, len(got), m["truncated"])
				}
			}
		})
	}
}

// 有目录读不了：找到的照样返回并注明。
func TestGlobToleratesUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不受目录权限限制")
	}
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.conf"), "x\n")
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	for _, s := range searchSetups(t) {
		t.Run(s.name, func(t *testing.T) {
			m, out, isErr := s.glob(t, map[string]any{"pattern": "**/*.conf", "path": dir})
			if isErr || len(globPaths(m)) != 1 {
				t.Errorf("找到的应照样返回: %s", out)
			}
			has(t, out, "有 1 处无法读取", "locked")
			_, out, isErr = s.glob(t, map[string]any{"pattern": "**/*.nope", "path": dir})
			if isErr {
				t.Errorf("没找到不该报错: %s", out)
			}
			has(t, out, "没有匹配", "有 1 处无法读取")
		})
	}
}

// 没能看全时要说：本机遍历超时；远端文件太多、只送回来一部分。
func TestGlobSaysWhenIncomplete(t *testing.T) {
	setups := searchSetups(t)
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.go"), "x\n")
	d := setups[0].d
	timeout := d.Cfg.Tools.Search.Timeout
	d.Cfg.Tools.Search.Timeout = time.Nanosecond
	m, out, _ := setups[0].glob(t, map[string]any{"pattern": "*.go", "path": dir})
	d.Cfg.Tools.Search.Timeout = timeout
	has(t, out, "结果不完整", "超时")
	if m["incomplete"] != true {
		t.Errorf("结构化结果也应标明: %v", m)
	}

	// 只按文件名筛得出 20050 个以上，真正要的那个又最旧，排不进送回来的那批。
	script := (&globTool{d: d}).remoteGlobScript(globArgs{Pattern: "want/*.txt"}, dir, 50)
	if !strings.Contains(script, "head -n 20050") || !strings.Contains(script, "head -n 250") {
		t.Fatalf("前提变了，跟着改这个用例: %s", script)
	}
	bin := t.TempDir()
	for _, name := range []string{"tr", "sort", "head", "sh"} {
		if err := os.Symlink("/usr/bin/"+name, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	writeScript(t, filepath.Join(bin, "find"), "exit 0\n")
	writeScript(t, filepath.Join(bin, "stat"), "exit 0\n")
	writeScript(t, filepath.Join(bin, "xargs"), "i=0; while [ $i -lt 20100 ]; do i=$((i+1)); echo \"1|5|81a4|./other/$i.txt\"; done\n")
	d2, _ := newFleetDepsEnv(t, config.Fleet{}, map[string]string{"PATH": bin})
	_, out, _ = searchSetup{"", "web1", d2}.glob(t, map[string]any{"pattern": "want/*.txt", "path": dir, "max_results": 50})
	has(t, out, "没有匹配", "结果不完整", "20050")
}
