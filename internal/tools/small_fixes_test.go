package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
)

// 段落之间、块之间留空行很自然，不能被当成文件里的上下文；文件里真有那个空行时照样算上下文。
func TestApplyPatchBlankLinesBetweenSections(t *testing.T) {
	d, dir := newTestDeps(t)
	a, b := filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.txt")
	for _, c := range []struct{ name, before, patch, after string }{
		{"段落之间", "x\ny\n", "*** Update File: " + a + "\n@@\n-x\n+X\n\n*** Update File: " + b + "\n@@\n-p\n+P\n\n", "X\ny\n"},
		{"块之间", "x\ny\nz\n", "*** Update File: " + a + "\n@@\n-x\n+X\n\n\n@@\n-z\n+Z", "X\ny\nZ\n"},
		{"文件里真有空行", "x\n\ny\nx\ny\n", "*** Update File: " + a + "\n@@\n-x\n+X\n\n*** Update File: " + b + "\n@@\n-p\n+P", "X\n\ny\nx\ny\n"},
		{"只有新增", "x\n\ny\n", "*** Update File: " + a + "\n@@\n+END\n\n*** Update File: " + b + "\n@@\n-p\n+P", "x\n\ny\nEND\n"},
	} {
		writeTestFile(t, a, c.before)
		writeTestFile(t, b, "p\nq\n")
		out, isErr := call(t, &applyPatchTool{d: d}, map[string]any{"patch": "*** Begin Patch\n" + c.patch + "\n*** End Patch"})
		if got := readFile(t, a); isErr || got != c.after {
			t.Errorf("%s: 得到 %q，应为 %q\n%s", c.name, got, c.after, out)
		}
	}
}

// 只改名不改内容：内容一个字节不变，二进制文件也行；提示里不再让人去用不存在的工具。
func TestApplyPatchMoveOnly(t *testing.T) {
	d, dir := newFleetDeps(t, config.Fleet{Hosts: []config.FleetHost{{Name: "web1"}}})
	for _, target := range []string{"local", "web1"} {
		for name, content := range map[string]string{"crlf.txt": "a\r\nb\nno-newline", "bin.dat": "\x00\x01\xff\xfe"} {
			src, dst := filepath.Join(dir, name), filepath.Join(dir, "moved-"+name)
			writeTestFile(t, src, content)
			if err := os.Chmod(src, 0o750); err != nil {
				t.Fatal(err)
			}
			out, isErr := applyPatch(t, d, target, "*** Update File: "+src, "*** Move to: "+dst)
			if isErr {
				t.Fatalf("%s %s: 应能只改名: %s", target, name, out)
			}
			if got := readFile(t, dst); got != content {
				t.Errorf("%s %s: 内容变了: %q", target, name, got)
			}
			st, err := os.Stat(dst)
			if err != nil || st.Mode().Perm() != 0o750 {
				t.Errorf("%s %s: 权限变了: %v %v", target, name, st, err)
			}
			if _, err := os.Stat(src); err == nil {
				t.Errorf("%s %s: 旧文件还在", target, name)
			}
			_ = os.Remove(dst)
		}
	}
	f := filepath.Join(dir, "x.txt")
	writeTestFile(t, f, "x\n")
	out, isErr := applyPatch(t, d, "local", "*** Update File: "+f)
	if !isErr || strings.Contains(out, "write") {
		t.Errorf("什么都没写应报错，且不提没有开放的 write 工具: %s", out)
	}
	if out, isErr = applyPatch(t, d, "local", "*** Add File: "+f, "+y"); !isErr || strings.Contains(out, "write") {
		t.Errorf("已存在应报错，且不提没有开放的 write 工具: %s", out)
	}
}

// 带 BOM 的文件改得了第一行，BOM 还在；补丁里把 BOM 一起抄来了也对得上。
func TestApplyPatchKeepsBOM(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "bom.txt")
	for _, first := range []string{"first", utf8BOM + "first"} {
		writeTestFile(t, f, utf8BOM+"first\r\nsecond\r\n")
		out, isErr := call(t, &applyPatchTool{d: d}, map[string]any{
			"patch": "*** Begin Patch\n*** Update File: " + f + "\n@@\n-" + first + "\n+FIRST\n second\n*** End Patch"})
		if got := readFile(t, f); isErr || got != utf8BOM+"FIRST\r\nsecond\r\n" {
			t.Errorf("得到 %q\n%s", got, out)
		}
	}
}

// 换行符混着的文件：改动处跟着那一行原来的写法，别的行一个字节不动。
func TestEditMixedLineEndings(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "mix.txt")
	const mix = "one\ntwo\r\nthree\nfour\n  five  \r\nsix"
	for _, c := range []struct{ name, old, new, want string }{
		{"LF 处多行", "three\nfour", "3\n3.5\n4", "one\ntwo\r\n3\n3.5\n4\n  five  \r\nsix"},
		{"CRLF 处单行换多行", "two", "2\n2.5", "one\n2\r\n2.5\r\nthree\nfour\n  five  \r\nsix"},
		{"跨两种换行", "one\ntwo\nthree", "1\n2\n3", "one\ntwo\r\nthree\nfour\n  five  \r\nsix"},
		{"放宽空白", "four\nfive", "4\n5", ""},
		{"末行没有换行", "six", "6\n7", "one\ntwo\r\nthree\nfour\n  five  \r\n6\r\n7"},
	} {
		writeTestFile(t, f, mix)
		out, isErr := call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": c.old, "new_string": c.new})
		got := readFile(t, f)
		if isErr {
			t.Errorf("%s: %s", c.name, out)
			continue
		}
		switch c.name {
		case "跨两种换行": // 三行都换掉，后面的不动
			if strings.ReplaceAll(got, "\r\n", "\n") != "1\n2\n3\nfour\n  five  \nsix" || !strings.HasSuffix(got, "\nfour\n  five  \r\nsix") {
				t.Errorf("%s: 得到 %q", c.name, got)
			}
		case "放宽空白":
			if !strings.HasPrefix(got, "one\ntwo\r\nthree\n4\n") || !strings.HasSuffix(got, "\nsix") {
				t.Errorf("%s: 得到 %q", c.name, got)
			}
		default:
			if got != c.want {
				t.Errorf("%s: 得到 %q，应为 %q", c.name, got, c.want)
			}
		}
	}
	// 两种写法各出现一次，算两处
	writeTestFile(t, f, "a\nb\nx\na\r\nb\r\n")
	if out, isErr := call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": "a\nb", "new_string": "c\nd"}); !isErr || !strings.Contains(out, "2 次") {
		t.Errorf("应报出现 2 次: %s", out)
	}
	if _, isErr := call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": "a\nb", "new_string": "c\nd", "replace_all": true}); isErr || readFile(t, f) != "c\nd\nx\nc\r\nd\r\n" {
		t.Errorf("replace_all: 得到 %q", readFile(t, f))
	}
}

// GBK 文本要说是编码问题并给出转码办法，真二进制照旧。
func TestReadHintsGBK(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "it's gbk.txt")
	writeTestFile(t, f, strings.Repeat("\xc4\xe3\xba\xc3 hello\r\n", 2000))
	out, isErr := call(t, &readTool{d: d}, map[string]any{"path": f})
	if !isErr || !strings.Contains(out, "GBK") || !strings.Contains(out, "iconv -f GB18030 -t UTF-8 -- '") {
		t.Errorf("应提示 iconv: %s", out)
	}
	for _, bin := range []string{"\x7fELF\x02\x01\x01\x00\xc4\xe3", "\xff\xfe\xc4\x00", strings.Repeat("\x80\x90", 50)} {
		writeTestFile(t, f, bin)
		if out, _ := call(t, &readTool{d: d}, map[string]any{"path": f}); strings.Contains(out, "iconv") {
			t.Errorf("%q 不是 GBK 文本: %s", bin, out)
		}
	}
}

// 被信号杀死的命令按惯例记成 128+信号；137 提醒可能是内存不足，自己超时结束的不提。
func TestShellSignalExitCode(t *testing.T) {
	d, _ := newTestDeps(t)
	for cmd, want := range map[string]string{"kill -9 $$": "exit_code: 137", "kill -TERM $$": "exit_code: 143", "kill -SEGV $$": "exit_code: 139"} {
		out, isErr := call(t, &shellTool{d: d}, map[string]any{"command": cmd})
		if !isErr || !strings.Contains(out, want) || strings.Contains(out, "内存不足") != (cmd == "kill -9 $$") {
			t.Errorf("%s: 应为 %s: %s", cmd, want, out)
		}
	}
}
