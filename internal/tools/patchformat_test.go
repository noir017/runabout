package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func numberedLines(n int) string {
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "line %02d\n", i)
	}
	return sb.String()
}

// TestApplyHunksReportsAllFailures 确认多个块对不上时一次报全，而不是停在第一个。
func TestApplyHunksReportsAllFailures(t *testing.T) {
	original := numberedLines(30)
	hunks := []hunk{
		{lines: []hunkLine{{' ', "line 01"}, {'+', "added a"}, {'+', "added b"}, {'+', "added c"}}},
		{lines: []hunkLine{{' ', "line 10"}, {'-', "line 11 typo"}, {'+', "x"}}},
		{lines: []hunkLine{{' ', "line 15"}, {'-', "line 16"}, {'+', "line 16 改"}}},
		{lines: []hunkLine{{' ', "line 20"}, {'-', "wrong 21"}, {' ', "line 22"}}},
	}
	got, _, _, err := applyHunks(original, hunks)
	if err == nil {
		t.Fatal("有块对不上时应当报错")
	}
	if got != "" {
		t.Errorf("失败时不应返回新内容，实际 %q", got)
	}
	msg := err.Error()
	for _, want := range []string{"共 4 个 @@ 块", "第 2、4 块", "【第 2 块】", "【第 4 块】", "  | wrong 21"} {
		if !strings.Contains(msg, want) {
			t.Errorf("报错里缺少 %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "【第 3 块】") {
		t.Errorf("能定位的块不该出现在报错里:\n%s", msg)
	}
	// 第 1 块在文件头加了 3 行，报出的行号仍应是原文件的行号，拿去 read 才对得上。
	if !strings.Contains(msg, "  20\tline 20") {
		t.Errorf("实际片段应按原文件行号显示 line 20:\n%s", msg)
	}
	if strings.Contains(msg, "  23\tline 20") {
		t.Errorf("实际片段不应按套用后的行号显示:\n%s", msg)
	}
}

// TestApplyHunksSingleFailureKeepsFormat 确认只有一个块失败时沿用原来的报错格式。
func TestApplyHunksSingleFailureKeepsFormat(t *testing.T) {
	_, _, _, err := applyHunks(numberedLines(5), []hunk{
		{lines: []hunkLine{{' ', "line 02"}, {'-', "nope"}}},
	})
	if err == nil || !strings.HasPrefix(err.Error(), "第 1 个 @@ 块的上下文在文件里找不到。") {
		t.Fatalf("单块失败的报错格式变了: %v", err)
	}
}

// TestApplyHunksCapsDetails 确认失败块很多时只展开前几个，其余列序号。
func TestApplyHunksCapsDetails(t *testing.T) {
	var hunks []hunk
	for i := 0; i < maxHunkFailureDetails+3; i++ {
		hunks = append(hunks, hunk{lines: []hunkLine{{'-', fmt.Sprintf("missing %d", i)}}})
	}
	_, _, _, err := applyHunks(numberedLines(5), hunks)
	if err == nil {
		t.Fatal("应当报错")
	}
	msg := err.Error()
	if n := strings.Count(msg, "【第 "); n != maxHunkFailureDetails {
		t.Errorf("应只展开 %d 个失败块，实际 %d:\n%s", maxHunkFailureDetails, n, msg)
	}
	if !strings.Contains(msg, "其余 3 个失败块") {
		t.Errorf("应说明还有 3 个块未展开:\n%s", msg)
	}
}

// TestApplyPatchReportsFailuresAcrossFiles 确认多个文件、多个块的失败一次报全且不落盘。
func TestApplyPatchReportsFailuresAcrossFiles(t *testing.T) {
	d, dir := newTestDeps(t)
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "b.txt")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte(numberedLines(10)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	patch := "*** Begin Patch\n" +
		"*** Update File: " + a + "\n@@\n line 01\n-line 02\n+line 02 改\n@@\n-line 05 typo\n+x\n@@\n-line 08 typo\n+y\n" +
		"*** Update File: " + b + "\n@@\n-line 03 typo\n+z\n" +
		"*** End Patch"
	out, isErr := call(t, &applyPatchTool{d: d}, map[string]any{"patch": patch})
	if !isErr {
		t.Fatalf("应当失败: %s", out)
	}
	for _, want := range []string{"处理 " + a + " 时失败", "第 2、3 块", "处理 " + b + " 时失败", "  | line 03 typo", "没有任何文件被改动"} {
		if !strings.Contains(out, want) {
			t.Errorf("报错里缺少 %q:\n%s", want, out)
		}
	}
	for _, p := range []string{a, b} {
		if got := readFile(t, p); got != numberedLines(10) {
			t.Errorf("%s 不应被改动，实际 %q", p, got)
		}
	}
}

// 文件内容里的 ``` 行是内容，不能当成补丁外面的包装删掉。
func TestApplyPatchKeepsCodeFences(t *testing.T) {
	const doc = "# 用法\n\n```bash\nmake\n```\n\n完\n"
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		f := filepath.Join(dir, "doc.md")
		if out, isErr := applyPatch(t, d, target, "*** Create File: "+f, strings.TrimSuffix(doc, "\n")); isErr {
			t.Fatalf("新建失败: %s", out)
		}
		if got := readFile(t, f); got != doc {
			t.Fatalf("新建的内容少了围栏: %q", got)
		}
		// 上下文跨过围栏行，也要能套上；围栏本身也能增删。
		if out, isErr := applyPatch(t, d, target, "*** Update File: "+f,
			"@@", " ```bash", "-make", "+make all", " ```", " ", "-完", "+```", "+x", "+```"); isErr {
			t.Fatalf("跨过围栏的改动应能套上: %s", out)
		}
		if got := readFile(t, f); got != "# 用法\n\n```bash\nmake all\n```\n\n```\nx\n```\n" {
			t.Errorf("内容不对: %q", got)
		}
	})
}

// 整份补丁包在一对 ``` 里：外面这对去掉，里面的留着。
func TestParsePatchStripsOnlyOuterFence(t *testing.T) {
	const section = "*** Create File: a.md\n```\ncode\n```"
	for name, src := range map[string]string{
		"完整信封":         "```\n*** Begin Patch\n" + section + "\n*** End Patch\n```",
		"带语言名和闲话":      "改动如下：\n```diff\n*** Begin Patch\n" + section + "\n*** End Patch\n```\n以上。",
		"没写 End Patch": "```\n*** Begin Patch\n" + section + "\n```\n",
		"没写信封":         "````patch\n" + section + "\n````",
		"没有外层围栏":       section,
		"没有外层围栏但有信封":   "*** Begin Patch\n" + section + "\n*** End Patch\n",
	} {
		ops, err := parsePatch(src)
		if err != nil || len(ops) != 1 {
			t.Errorf("%s: 应解析出一段，得到 %d 段，%v", name, len(ops), err)
			continue
		}
		if want := "```\ncode\n```\n"; ops[0].content != want {
			t.Errorf("%s: 得到 %q，期望 %q", name, ops[0].content, want)
		}
	}
}
