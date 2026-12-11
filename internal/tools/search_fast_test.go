package tools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
)

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// 假 rg 一直往外吐命中行：读够条数就得停下，不能等它自己结束。
func TestSearchRipgrepStopsAfterEnoughLines(t *testing.T) {
	d, dir := newTestDeps(t)
	fake := filepath.Join(t.TempDir(), "rg")
	writeScript(t, fake, "for last; do :; done\nwhile :; do printf '%s/a.txt:1:hit\\n' \"$last\"; done\n")
	d.Cfg.Tools.Search.RipgrepPath = fake
	d.Cfg.Tools.Search.Timeout = 20 * time.Second

	start := time.Now()
	out, isErr := call(t, &searchTool{d: d}, map[string]any{
		"pattern": "hit", "path": dir, "max_results": 5,
	})
	if isErr {
		t.Fatalf("搜索失败: %s", out)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("读够条数后应立刻结束 rg，实际用了 %s", el)
	}
	if !strings.Contains(out, "找到 5 条匹配") || !strings.Contains(out, "已截断") {
		t.Errorf("应返回 5 条并提示截断: %s", out)
	}
}

// 超时时已经读到的结果照样返回，并提示不完整。
func TestSearchRipgrepTimeoutKeepsPartial(t *testing.T) {
	d, dir := newTestDeps(t)
	fake := filepath.Join(t.TempDir(), "rg")
	writeScript(t, fake, "for last; do :; done\nprintf '%s/a.txt:1:early\\n' \"$last\"\nexec sleep 30\n")
	d.Cfg.Tools.Search.RipgrepPath = fake
	d.Cfg.Tools.Search.Timeout = 300 * time.Millisecond

	out, isErr := call(t, &searchTool{d: d}, map[string]any{"pattern": "early", "path": dir})
	if isErr {
		t.Fatalf("有部分结果时不应报错: %s", out)
	}
	if !strings.Contains(out, "a.txt:1:early") || !strings.Contains(out, "超时") {
		t.Errorf("应返回已读到的结果并提示超时: %s", out)
	}
}

func TestCollectLinesBudget(t *testing.T) {
	lines, full := collectLines(strings.NewReader("a\n\nb\nc\n"), 10, 1<<10, nil)
	if full || strings.Join(lines, ",") != "a,b,c" {
		t.Errorf("没到上限应读完并跳过空行: %v %v", lines, full)
	}
	lines, full = collectLines(strings.NewReader("a\nb\nc\n"), 2, 1<<10, nil)
	if !full || len(lines) != 2 {
		t.Errorf("够 limit 行应提前返回: %v %v", lines, full)
	}
	lines, full = collectLines(strings.NewReader("a\n"+strings.Repeat("x", 100)+"\nb\n"), 10, 64, nil)
	if !full || strings.Join(lines, ",") != "a" {
		t.Errorf("单行超过 budget 应算读满: %v %v", lines, full)
	}
}

// remoteBin 造一个没有 rg 的 PATH；grepScript 非空时用它代替真 grep。
func remoteBin(t *testing.T, grepScript string) string {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"sh", "head", "grep"} {
		real, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("缺少 %s", name)
		}
		if name == "grep" && grepScript != "" {
			writeScript(t, filepath.Join(bin, "grep"), fmt.Sprintf(grepScript, real))
			continue
		}
		if err := os.Symlink(real, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

// busyboxGrep 模拟不认 -I、--exclude-dir、--include 的老 grep。
const busyboxGrep = `for a; do case "$a" in -I|--exclude*|--include*) echo "grep: unrecognized option: $a" >&2; exit 2;; esac; done
exec %s "$@"
`

func TestSearchRemoteGrepFallback(t *testing.T) {
	for _, tc := range []struct{ name, grep, engine string }{
		{"gnu", "", "grep"},
		{"busybox", busyboxGrep, "grep-basic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, dir := newFleetDepsEnv(t, config.Fleet{}, map[string]string{"PATH": remoteBin(t, tc.grep)})
			mustWrite(t, filepath.Join(dir, "a.go"), "// TODO a\n")
			mustWrite(t, filepath.Join(dir, "sub", "b.go"), "// TODO b\n")
			mustWrite(t, filepath.Join(dir, "sub", "c.txt"), "// TODO c\n")
			mustWrite(t, filepath.Join(dir, "node_modules", "x.go"), "// TODO 不该搜到\n")
			mustWrite(t, filepath.Join(dir, ".hid", "y.go"), "// TODO 不该搜到\n")
			mustWrite(t, filepath.Join(dir, ".z.go"), "// TODO 不该搜到\n")
			mustWrite(t, filepath.Join(dir, "cfg", ".config", "e.go"), "// TODO e\n")

			script := (&searchTool{d: d}).remoteSearchScript(searchArgs{Pattern: "x"}, dir, 10)
			if !strings.Contains(script, "engine="+tc.engine) {
				t.Fatalf("脚本缺少 %s 分支: %s", tc.engine, script)
			}

			out, isErr := call(t, &searchTool{d: d}, map[string]any{
				"target": "web1", "pattern": "TODO", "path": dir, "glob": "*.go",
			})
			if isErr {
				t.Fatalf("远端 grep 回退失败: %s", out)
			}
			if !strings.Contains(out, "grep -rnE（远端回退）") {
				t.Errorf("应注明用了 grep 回退: %s", out)
			}
			if !strings.Contains(out, "a.go") || !strings.Contains(out, "b.go") {
				t.Errorf("应命中 a.go 与 b.go: %s", out)
			}
			for _, bad := range []string{"c.txt", "node_modules", ".hid", ".z.go", "e.go"} {
				if strings.Contains(out, bad) {
					t.Errorf("不该出现 %s: %s", bad, out)
				}
			}

			// 起点本身是隐藏目录时照样要搜。
			out, isErr = call(t, &searchTool{d: d}, map[string]any{
				"target": "web1", "pattern": "TODO", "path": filepath.Join(dir, "cfg", ".config"),
			})
			if isErr || !strings.Contains(out, "e.go") {
				t.Errorf("起点是隐藏目录时应能搜到: %s", out)
			}

			// 带 {a,b} 的 glob grep 表达不了，靠本地过滤。
			out, isErr = call(t, &searchTool{d: d}, map[string]any{
				"target": "web1", "pattern": "TODO", "path": dir, "glob": "**/*.{txt,md}",
			})
			if isErr || !strings.Contains(out, "c.txt") || strings.Contains(out, "a.go") {
				t.Errorf("复杂 glob 应在本地过滤: %s", out)
			}
		})
	}
}

// 能用 head 截断的情况，命中再多也只回 max 条并提示截断。
func TestSearchRemoteGrepCapped(t *testing.T) {
	d, dir := newFleetDepsEnv(t, config.Fleet{}, map[string]string{"PATH": remoteBin(t, "")})
	var sb strings.Builder
	for i := 0; i < 50; i++ {
		sb.WriteString("hit\n")
	}
	mustWrite(t, filepath.Join(dir, "a.txt"), sb.String())

	out, isErr := call(t, &searchTool{d: d}, map[string]any{
		"target": "web1", "pattern": "hit", "path": dir, "max_results": 3,
	})
	if isErr {
		t.Fatalf("远端搜索失败: %s", out)
	}
	if !strings.Contains(out, "找到 3 条匹配") || !strings.Contains(out, "已截断") {
		t.Errorf("应截到 3 条并提示: %s", out)
	}
	script := (&searchTool{d: d}).remoteSearchScript(searchArgs{Pattern: "hit"}, dir, 3)
	if !strings.Contains(script, "head -n 4") {
		t.Errorf("脚本应用 head 截到 max+1 行: %s", script)
	}

	out, isErr = call(t, &searchTool{d: d}, map[string]any{
		"target": "web1", "pattern": "nohit", "path": dir,
	})
	if isErr || !strings.Contains(out, "没有匹配") {
		t.Errorf("无命中应返回空结果而不是报错: %s", out)
	}
}

func TestGrepSearchArgsRootNotExcluded(t *testing.T) {
	dirs := []string{".git", "node_modules"}
	argv, capped := grepSearchArgs(searchArgs{Pattern: "x"}, "/p/node_modules", dirs, true)
	s := strings.Join(argv, " ")
	if strings.Contains(s, "--exclude-dir=node_modules") || !strings.Contains(s, "--exclude-dir=.*") || !capped {
		t.Errorf("起点名对应的排除规则应去掉: %s", s)
	}
	argv, _ = grepSearchArgs(searchArgs{Pattern: "x"}, "~/.config/", dirs, true)
	s = strings.Join(argv, " ")
	if strings.Contains(s, "--exclude-dir=.*") || strings.Contains(s, "--exclude=.*") || !strings.Contains(s, "--exclude-dir=.git") {
		t.Errorf("起点是隐藏目录时不能排除 .*: %s", s)
	}
	argv, capped = grepSearchArgs(searchArgs{Pattern: "x", Glob: "!*.md"}, "/p", dirs, true)
	if !strings.Contains(strings.Join(argv, " "), "--exclude=*.md") || !capped {
		t.Errorf("! 开头的文件名 glob 应换成 --exclude: %v", argv)
	}
	if _, capped = grepSearchArgs(searchArgs{Pattern: "x", Glob: "src/**"}, "/p", dirs, true); capped {
		t.Error("带目录的 glob 不能交给 head 截断")
	}
	if _, capped = grepSearchArgs(searchArgs{Pattern: "x"}, "/p", dirs, false); capped {
		t.Error("老 grep 要在本地过滤隐藏目录，不能截断")
	}
	if _, capped = grepSearchArgs(searchArgs{Pattern: "x", Hidden: true}, "/p", dirs, false); !capped {
		t.Error("老 grep 在 hidden=true 且无 glob 时无须过滤，可以截断")
	}
}
