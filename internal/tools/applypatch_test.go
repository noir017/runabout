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

// 上下文对得上好几处又没有 @@ 提示：报错并列出各处行号，不猜着改第一处。
func TestApplyPatchAmbiguousContext(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "m.go")
	const original = "func a() error {\n\treturn nil\n}\n\nfunc b() error {\n\treturn nil\n}\n\nfunc c() error {\n\treturn nil\n}\n"
	writeTestFile(t, f, original)

	out, isErr := applyPatch(t, d, "", "*** Update File: "+f, "@@", "-\treturn nil", "+\treturn err")
	if !isErr || !strings.Contains(out, "3 处") || !strings.Contains(out, "第 2、6、10 行") {
		t.Errorf("应报错并列出行号: %s", out)
	}
	// 提示没找到就等于没有提示。
	out, isErr = applyPatch(t, d, "", "*** Update File: "+f, "@@ func nope(", "-\treturn nil", "+\treturn err")
	if !isErr || !strings.Contains(out, "第 2、6、10 行") {
		t.Errorf("@@ 提示没找到时也应报错: %s", out)
	}
	if got := readFile(t, f); got != original {
		t.Fatalf("报错时不该动文件: %q", got)
	}

	// 有 @@ 提示、或上下文够用，就改对应的那处，并说明改在第几行。
	out, isErr = applyPatch(t, d, "", "*** Update File: "+f, "@@ func b() error {", "-\treturn nil", "+\treturn errB")
	if isErr || !strings.Contains(out, "第 6 行") {
		t.Errorf("应成功并回显行号: %s", out)
	}
	out, isErr = applyPatch(t, d, "", "*** Update File: "+f, "@@", " func c() error {", "+\tlog()", "-\treturn nil", "+\treturn errC")
	if isErr || !strings.Contains(out, "第 10-11 行") {
		t.Errorf("应成功并回显行号: %s", out)
	}
	want := strings.Replace(original, "func b() error {\n\treturn nil", "func b() error {\n\treturn errB", 1)
	want = strings.Replace(want, "func c() error {\n\treturn nil", "func c() error {\n\tlog()\n\treturn errC", 1)
	if got := readFile(t, f); got != want {
		t.Errorf("改错了地方:\n%s", got)
	}

	// 前面的块已经定了位置，后面的块按顺序往下找，只剩一处就不算含糊。
	writeTestFile(t, f, original)
	out, isErr = applyPatch(t, d, "", "*** Update File: "+f, "@@", " func b() error {", "-\treturn nil", "+\treturn errB", "@@", "-\treturn nil", "+\treturn errC")
	if isErr || !strings.Contains(out, "第 6 行") || !strings.Contains(out, "第 10 行") {
		t.Errorf("应按顺序定位: %s", out)
	}
	if got := readFile(t, f); strings.Count(got, "return nil") != 1 || !strings.Contains(got, "func a() error {\n\treturn nil") {
		t.Errorf("改错了地方:\n%s", got)
	}

	// 只有新增行、提示又没找到：不知道插在哪，不能追加到文件末尾了事。
	writeTestFile(t, f, original)
	out, isErr = applyPatch(t, d, "", "*** Update File: "+f, "@@ func nope(", "+\tlog()")
	if !isErr || readFile(t, f) != original {
		t.Errorf("找不到插入位置应报错: %s", out)
	}
}

// 放宽空白匹配时，没打算改的行一个字节都不能变，新增的行跟着文件的缩进走。
func TestApplyPatchRelaxedMatchKeepsContext(t *testing.T) {
	cases := []struct {
		name, original string
		patch          []string
		want           string
	}{
		{"补丁少了一层缩进", "def f():\n    if x:\n        y()\n    z()\n",
			[]string{" if x:", "-    y()", "+    y2()", "+    if w:", "+        v()", " z()"},
			"def f():\n    if x:\n        y2()\n        if w:\n            v()\n    z()\n"},
		{"补丁把缩进全丢了", "def f():\n    if x:\n        y()\n    z()\n",
			[]string{" if x:", "-y()", "+y2()", " z()"},
			"def f():\n    if x:\n        y2()\n    z()\n"},
		{"补丁多了一层缩进", "if x:\n    y()\nz()\n",
			[]string{"     if x:", "-        y()", "+        y2()", "+", "     z()", "+    w()"},
			"if x:\n    y2()\n\nz()\nw()\n"},
		{"文件用 tab 补丁用空格", "func f() {\n\tif x {\n\t\ty()\n\t}\n}\n",
			[]string{"     if x {", "-        y()", "+        y2()", "     }"},
			"func f() {\n\tif x {\n\t\ty2()\n\t}\n}\n"},
		{"行尾空白", "a  \nb\t\nc\n", []string{" a", " b", "-c", "+C"}, "a  \nb\t\nC\n"},
		{"CRLF", "a\r\nb\r\nc\r\n", []string{" a", "-b", "+B", "+B2", " c"}, "a\r\nB\r\nB2\r\nc\r\n"},
		{"CRLF 又没有结尾换行", "a\r\nb", []string{" b", "+c"}, "a\r\nb\r\nc"},
		{"混着两种换行只动该动的", "a\r\nb\nc\r\n", []string{" a", "-b", "+B", " c"}, "a\r\nB\nc\r\n"},
		{"没有结尾换行时在末尾加行", "a\nb", []string{" b", "+c"}, "a\nb\nc"},
		{"末尾的空行一个不少", "a\nb\n\n\n", []string{"-a", "+A"}, "A\nb\n\n\n"},
		{"空文件里加行", "", []string{"+x", "+y"}, "x\ny"},
		{"删掉最后一行", "a\nb\n", []string{"-b"}, "a\n"},
	}
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		f := filepath.Join(dir, "x")
		for _, c := range cases {
			writeTestFile(t, f, c.original)
			if out, isErr := applyPatch(t, d, target, append([]string{"*** Update File: " + f, "@@"}, c.patch...)...); isErr {
				t.Errorf("%s: 应能套上: %s", c.name, out)
			} else if got := readFile(t, f); got != c.want {
				t.Errorf("%s:\n得到 %q\n期望 %q", c.name, got, c.want)
			}
		}
	})
}

// 一个补丁里几块不按从上到下的顺序写时，回显的仍是改完之后的行号。
func TestApplyPatchReportsFinalLineNumbers(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "x")
	writeTestFile(t, f, numberedLines(20))
	out, isErr := applyPatch(t, d, "", "*** Update File: "+f,
		"@@", "-line 15", "+LINE 15", "@@", " line 03", "+新1", "+新2", "@@", "-line 18")
	if isErr || !strings.Contains(out, "改在第 17 行、第 4-5 行、第 20 行处（只删除）") {
		t.Errorf("行号不对: %s", out)
	}
	if got := strings.Split(readFile(t, f), "\n"); got[16] != "LINE 15" || got[3] != "新1" || got[4] != "新2" || got[19] != "line 19" {
		t.Errorf("内容和回显的行号对不上: %q", got)
	}
}
