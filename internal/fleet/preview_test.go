package fleet

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// kept 去掉省略标记，返回实际给出的原文。
func kept(t *testing.T, s string) string {
	t.Helper()
	i := strings.Index(s, "…（中间省略")
	if i < 0 {
		return s
	}
	j := strings.Index(s[i:], "）…\n")
	if j < 0 {
		t.Fatalf("省略标记不完整: %q", s)
	}
	return strings.TrimSuffix(s[:i], "\n") + s[i+j+len("）…\n"):]
}

func TestCapWriterPreviewOnlyShrinksWhenSpilled(t *testing.T) {
	spilled := NewCapWriterWithSpill(100, SpillConfig{Dir: t.TempDir(), MaxBytes: 1 << 20})
	plain := NewCapWriter(100)
	for _, w := range []*CapWriter{spilled, plain} {
		_, _ = w.Write([]byte(strings.Repeat("h", 60)))
		_, _ = w.Write([]byte(strings.Repeat("t", 40)))
		if out, skipped, next := w.Preview(0, 20); len(out) != 100 || skipped != 0 || next != 100 {
			t.Fatalf("未超限应原样返回: len=%d skipped=%d next=%d", len(out), skipped, next)
		}
		_, _ = w.Write([]byte(strings.Repeat("t", 400)))
	}

	out, skipped, next := spilled.Preview(0, 20)
	if got := kept(t, out); got != strings.Repeat("h", 10)+strings.Repeat("t", 10) || skipped != 480 || next != 500 {
		t.Fatalf("超限且已落盘应只给头尾共 20 字节: %q skipped=%d next=%d", out, skipped, next)
	}
	if out, _, _ := spilled.Preview(0, 0); len(kept(t, out)) != 100 {
		t.Fatalf("n=0 应等同 Since: %q", out)
	}
	if out, _, _ := plain.Preview(0, 20); len(kept(t, out)) != 100 {
		t.Fatalf("没落盘时不应缩小: %q", out)
	}
}

func TestCapWriterPreviewFromCursor(t *testing.T) {
	w := NewCapWriterWithSpill(100, SpillConfig{Dir: t.TempDir(), MaxBytes: 1 << 20})
	_, _ = w.Write([]byte(strings.Repeat("a", 300)))
	_, _, cur := w.Preview(0, 20)

	// 新增部分没超限：即使整个流早已超限，也按新增部分判断，原样给。
	_, _ = w.Write([]byte(strings.Repeat("b", 40)))
	out, skipped, next := w.Preview(cur, 20)
	if out != strings.Repeat("b", 40) || skipped != 0 || next != 340 {
		t.Fatalf("少量新增应原样返回: %q skipped=%d next=%d", out, skipped, next)
	}
	// 新增部分超限：只给预览，游标仍推进到末尾，丢掉的字节数对得上。
	_, _ = w.Write([]byte(strings.Repeat("c", 500)))
	out, skipped, next = w.Preview(next, 20)
	if got := kept(t, out); got != strings.Repeat("c", 20) || skipped != 480 || next != 840 {
		t.Fatalf("大量新增应只给预览: %q skipped=%d next=%d", out, skipped, next)
	}
}

func TestCapWriterClipKeepsRunesAndAccountsBytes(t *testing.T) {
	for _, total := range []int{7, 30, 200} { // 不裁、缓冲内裁、已有缺口再裁
		w := NewCapWriter(120)
		_, _ = w.Write([]byte(strings.Repeat("汉", total)))
		for n := 1; n <= 60; n++ {
			text, skipped, next := w.clipLocked(0, n)
			body := kept(t, text)
			if !utf8.ValidString(text) {
				t.Fatalf("total=%d n=%d 切坏了字符: %q", total, n, text)
			}
			if len(body)+skipped != total*3 || next != total*3 {
				t.Fatalf("total=%d n=%d 字节数对不上: kept=%d skipped=%d next=%d", total, n, len(body), skipped, next)
			}
			if len(body) > n {
				t.Fatalf("total=%d n=%d 超出预算: %d", total, n, len(body))
			}
		}
	}
}

func TestEnsureSpill(t *testing.T) {
	dir := t.TempDir()
	w := NewCapWriterWithSpill(100, SpillConfig{Dir: dir, MaxBytes: 1 << 20})
	_, _ = w.Write([]byte(strings.Repeat("x", 80)))
	_ = w.Close()
	if !w.EnsureSpill() || !w.EnsureSpill() {
		t.Fatal("未超限的流应能补落盘，且可重复调用")
	}
	data, err := os.ReadFile(w.SpillInfo().Path)
	if err != nil || string(data) != strings.Repeat("x", 80) {
		t.Fatalf("补落的文件不完整: len=%d err=%v", len(data), err)
	}
	if w.spillFile != nil {
		t.Fatal("流已关闭，补落后不应留着文件句柄")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("应只有 1 个文件，实际 %d", len(entries))
	}

	off := NewCapWriter(100)
	_, _ = off.Write([]byte("x"))
	if off.EnsureSpill() {
		t.Fatal("关闭落盘时不应声称已落盘")
	}
	gone := NewCapWriterWithSpill(100, SpillConfig{Dir: t.TempDir(), MaxBytes: 1 << 20})
	_, _ = gone.Write([]byte("x"))
	gone.DiscardSpill()
	if gone.EnsureSpill() {
		t.Fatal("已丢弃落盘的流不应再补落")
	}
}

func TestSplitBudget(t *testing.T) {
	for _, tc := range []struct{ a, b, n, wantA, wantB int }{
		{100, 100, 80, 40, 40},
		{100, 10, 80, 70, 10},
		{10, 100, 80, 10, 70},
		{100, 0, 80, 80, 0},
		{100, 100, 81, 41, 40},
	} {
		if a, b := splitBudget(tc.a, tc.b, tc.n); a != tc.wantA || b != tc.wantB {
			t.Errorf("splitBudget(%d,%d,%d)=%d,%d 期望 %d,%d", tc.a, tc.b, tc.n, a, b, tc.wantA, tc.wantB)
		}
	}
}

// 两个流都没超过自身上限、合计超限时也要缩，并且缩掉的内容必须能从文件里找回来。
func TestRunSharesOutputLimitAcrossStreams(t *testing.T) {
	run := func(t *testing.T, spill SpillConfig, preview int) Result {
		t.Helper()
		res, err := NewLocal("/bin/bash", nil, nil).Run(context.Background(), Spec{
			Command:        `printf 'o%.0s' $(seq 1 80); printf 'e%.0s' $(seq 1 70) >&2`,
			MaxOutputBytes: 100, PreviewBytes: preview, Spill: spill,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	size := func(t *testing.T, r Result) int { return len(kept(t, r.Stdout)) + len(kept(t, r.Stderr)) }

	res := run(t, SpillConfig{Dir: t.TempDir(), MaxBytes: 1 << 20}, 40)
	if !res.Truncated || size(t, res) != 40 {
		t.Fatalf("合计超限应缩到 40 字节: %+v", res)
	}
	for path, want := range map[string]string{
		res.StdoutSpill.Path: strings.Repeat("o", 80), res.StderrSpill.Path: strings.Repeat("e", 70),
	} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Fatalf("落盘内容不完整 %q: len=%d err=%v", path, len(data), err)
		}
	}

	if res := run(t, SpillConfig{}, 40); !res.Truncated || size(t, res) != 100 {
		t.Fatalf("关闭落盘时应给足上限 100 字节: %+v", res)
	}
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if res := run(t, SpillConfig{Dir: blocker, MaxBytes: 1 << 20}, 40); size(t, res) != 100 || res.StdoutSpill.Path != "" {
		t.Fatalf("落盘失败时应给足上限 100 字节: %+v", res)
	}
	if res := run(t, SpillConfig{}, 0); res.Truncated || size(t, res) != 150 {
		t.Fatalf("PreviewBytes=0 时两个流应各按上限截断: %+v", res)
	}
}

// 后台任务从中途的游标读新增部分：开头一半早交付过，末尾要留足整个上限，也不能超过它。
func TestKeepFullTailGivesWholeLimitFromCursor(t *testing.T) {
	w := NewCapWriter(100)
	w.keepFullTail()
	_, _ = w.Write([]byte(strings.Repeat("a", 90)))
	if out, _, _ := w.Since(0); w.Truncated() || len(out) != 90 {
		t.Fatalf("没超限应原样返回: %q", out)
	}
	_, _ = w.Write([]byte(strings.Repeat("b", 100)))
	if out, skipped, next := w.Since(90); out != strings.Repeat("b", 100) || skipped != 0 || next != 190 {
		t.Fatalf("新增正好等于上限应原样返回: %q skipped=%d next=%d", out, skipped, next)
	}
	out, skipped, _ := w.Since(0)
	if got := kept(t, out); got != strings.Repeat("a", 50)+strings.Repeat("b", 50) || skipped != 90 || !w.Truncated() {
		t.Fatalf("从头读应是头尾各一半: %q skipped=%d", out, skipped)
	}
	_, _ = w.Write([]byte(strings.Repeat("c", 300)))
	if out, skipped, next := w.Since(190); kept(t, out) != strings.Repeat("c", 100) || skipped != 200 || next != 490 {
		t.Fatalf("新增超限应给足上限: %q skipped=%d next=%d", out, skipped, next)
	}
}
