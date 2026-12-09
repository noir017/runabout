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
	got, _, err := applyHunks(original, hunks)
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
	_, _, err := applyHunks(numberedLines(5), []hunk{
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
	_, _, err := applyHunks(numberedLines(5), hunks)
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
