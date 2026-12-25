package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
)

// onBothTargets 在本机和（假 ssh 的）远端各跑一遍同一个用例。
func onBothTargets(t *testing.T, fn func(t *testing.T, d *Deps, dir, target string)) {
	t.Helper()
	for _, target := range []string{"local", "web1"} {
		t.Run(target, func(t *testing.T) {
			d, dir := newFleetDeps(t, config.Fleet{})
			fn(t, d, dir, target)
		})
	}
}

func applyPatch(t *testing.T, d *Deps, target string, sections ...string) (string, bool) {
	t.Helper()
	return call(t, &applyPatchTool{d: d}, map[string]any{
		"target": target, "patch": "*** Begin Patch\n" + strings.Join(sections, "\n") + "\n*** End Patch"})
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// 一个补丁里同一文件写了几段，后一段接着前一段的结果算，每段都要生效。
func TestApplyPatchSameFileInSeveralSections(t *testing.T) {
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		f := filepath.Join(dir, "f.txt")
		link := filepath.Join(dir, "link.txt")
		const original = "a\nb\nc\nd\ne\nf\n"
		writeTestFile(t, f, original)
		if err := os.Symlink(f, link); err != nil {
			t.Fatal(err)
		}

		out, isErr := applyPatch(t, d, target,
			"*** Update File: "+f, "@@", "-a", "+A",
			"*** Update File: "+link, "@@", "-c", "+C",
			"*** Update File: "+f, "@@", " e", "-f", "+F")
		if isErr {
			t.Fatalf("应当成功: %s", out)
		}
		if got := readFile(t, f); got != "A\nb\nC\nd\ne\nF\n" {
			t.Errorf("有段落报了成功却没生效: %q", got)
		}
		if !strings.Contains(out, "1 个文件") || !strings.Contains(out, "+3/-3") {
			t.Errorf("同一个文件只该算一个: %s", out)
		}

		// 其中一段套不上，整份都不落盘。
		writeTestFile(t, f, original)
		out, isErr = applyPatch(t, d, target,
			"*** Update File: "+f, "@@", "-a", "+A",
			"*** Update File: "+f, "@@", "-没有这行", "+x")
		if !isErr || !strings.Contains(out, "没有任何文件被改动") {
			t.Errorf("应整份失败: %s", out)
		}
		if got := readFile(t, f); got != original {
			t.Errorf("失败时不该动文件: %q", got)
		}
	})
}

// 补丁里先后对同一路径做的事，和按顺序一段一段执行的结果一致。
func TestApplyPatchSectionsBuildOnEachOther(t *testing.T) {
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		p := func(name string) string { return filepath.Join(dir, name) }
		reset := func() {
			for _, n := range []string{"a", "b", "c", "n"} {
				os.RemoveAll(p(n))
			}
			writeTestFile(t, p("a"), "a1\na2\n")
			writeTestFile(t, p("b"), "b1\nb2\n")
		}
		cases := []struct {
			name  string
			patch []string
			want  map[string]string // 没列出的路径应当不存在
		}{
			{"先删再建", []string{"*** Delete File: " + p("a"), "*** Add File: " + p("a"), "+新的"},
				map[string]string{"a": "新的\n", "b": "b1\nb2\n"}},
			{"先建再改", []string{"*** Add File: " + p("n"), "+n1", "+n2", "*** Update File: " + p("n"), "@@", "-n2", "+N2"},
				map[string]string{"a": "a1\na2\n", "b": "b1\nb2\n", "n": "n1\nN2\n"}},
			{"先改再删", []string{"*** Update File: " + p("a"), "@@", "-a1", "+x", "*** Delete File: " + p("a")},
				map[string]string{"b": "b1\nb2\n"}},
			{"改名后接着改", []string{"*** Update File: " + p("a"), "*** Move to: " + p("c"), "@@", "-a1", "+A1",
				"*** Update File: " + p("c"), "@@", "-a2", "+A2"},
				map[string]string{"b": "b1\nb2\n", "c": "A1\nA2\n"}},
			{"改名后删掉", []string{"*** Update File: " + p("a"), "*** Move to: " + p("c"), "@@", "-a1", "+A1",
				"*** Delete File: " + p("c")},
				map[string]string{"b": "b1\nb2\n"}},
			{"改名后在原处新建", []string{"*** Update File: " + p("a"), "*** Move to: " + p("c"), "@@", "-a1", "+A1",
				"*** Add File: " + p("a"), "+新的"},
				map[string]string{"a": "新的\n", "b": "b1\nb2\n", "c": "A1\na2\n"}},
			{"删掉目标再改名过去", []string{"*** Delete File: " + p("b"),
				"*** Update File: " + p("a"), "*** Move to: " + p("b"), "@@", "-a1", "+A1"},
				map[string]string{"b": "A1\na2\n"}},
			{"删掉文件在原处建目录", []string{"*** Delete File: " + p("a"), "*** Add File: " + p("a/x"), "+x"},
				map[string]string{"a/x": "x\n", "b": "b1\nb2\n"}},
		}
		for _, c := range cases {
			reset()
			if out, isErr := applyPatch(t, d, target, c.patch...); isErr {
				t.Errorf("%s: 应当成功: %s", c.name, out)
				continue
			}
			for _, n := range []string{"a", "b", "c", "n", "a/x"} {
				want, ok := c.want[n]
				if n == "a" && c.want["a/x"] != "" {
					continue
				}
				if !ok {
					if exists(p(n)) {
						t.Errorf("%s: %s 不该存在", c.name, n)
					}
				} else if !exists(p(n)) {
					t.Errorf("%s: 缺少 %s", c.name, n)
				} else if got := readFile(t, p(n)); got != want {
					t.Errorf("%s: %s 得到 %q，期望 %q", c.name, n, got, want)
				}
			}
		}
	})
}

// 改名的目标已经有文件：报错，两个文件都不动。
func TestApplyPatchMoveRefusesExistingTarget(t *testing.T) {
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		src, dst := filepath.Join(dir, "src.txt"), filepath.Join(dir, "dst.txt")
		writeTestFile(t, src, "src\n")
		writeTestFile(t, dst, "重要内容\n")
		out, isErr := applyPatch(t, d, target, "*** Update File: "+src, "*** Move to: "+dst, "@@", "-src", "+new")
		if !isErr || !strings.Contains(out, "已存在") {
			t.Errorf("应说明目标已存在: %s", out)
		}
		if a, b := readFile(t, src), readFile(t, dst); a != "src\n" || b != "重要内容\n" {
			t.Errorf("两个文件都不该动: %q %q", a, b)
		}
	})
}
