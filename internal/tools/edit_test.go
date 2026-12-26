package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEditReplacesUniqueAndEchoesSnippet(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "main.go")
	writeTestFile(t, f, "package main\n\nfunc main() {\n\tprintln(\"old\")\n}\n")

	out, isErr := call(t, &editTool{d: d}, map[string]any{
		"path": f, "old_string": "\tprintln(\"old\")", "new_string": "\tprintln(\"new\")\n\tprintln(\"另一行\")",
	})
	if isErr {
		t.Fatalf("应当成功: %s", out)
	}
	want := "package main\n\nfunc main() {\n\tprintln(\"new\")\n\tprintln(\"另一行\")\n}\n"
	if got := readFile(t, f); got != want {
		t.Errorf("内容不对:\n得到 %q\n期望 %q", got, want)
	}
	if !strings.Contains(out, "替换 1 处") || !strings.Contains(out, "     5\t\tprintln(\"另一行\")") {
		t.Errorf("结果应说明替换处数并带行号回显新内容: %s", out)
	}
}

func TestEditAmbiguousListsLinesAndReplaceAll(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "a.txt")
	writeTestFile(t, f, "x = 1\ny = 2\nx = 1\n")

	out, isErr := call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": "x = 1", "new_string": "x = 9"})
	if !isErr || !strings.Contains(out, "出现了 2 次") || !strings.Contains(out, "第 1、3 行") {
		t.Errorf("多处匹配应报错并列出行号: %s", out)
	}
	if got := readFile(t, f); got != "x = 1\ny = 2\nx = 1\n" {
		t.Errorf("报错时不应改动文件: %q", got)
	}

	out, isErr = call(t, &editTool{d: d}, map[string]any{
		"path": f, "old_string": "x = 1", "new_string": "x = 9", "replace_all": true,
	})
	if isErr || !strings.Contains(out, "替换 2 处") {
		t.Fatalf("replace_all 应全部替换: %s", out)
	}
	if got := readFile(t, f); got != "x = 9\ny = 2\nx = 9\n" {
		t.Errorf("内容不对: %q", got)
	}
}

func TestEditNotFoundIsActionable(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "y.txt")
	writeTestFile(t, f, "alpha\nbeta\ngamma\n")

	out, isErr := call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": "beta2", "new_string": "x"})
	if !isErr || !strings.Contains(out, "找不到") || !strings.Contains(out, "文件最接近位置的实际内容") ||
		!strings.Contains(out, "没有被改动") {
		t.Errorf("找不到时应回显最接近的实际内容并说明没改动: %s", out)
	}

	// 把 read 输出的行号一起抄进来是常见错误，要点名提示。
	out, _ = call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": "     2\tbeta", "new_string": "x"})
	if !strings.Contains(out, "行号") {
		t.Errorf("带了行号前缀时应提示去掉: %s", out)
	}
	if got := readFile(t, f); got != "alpha\nbeta\ngamma\n" {
		t.Errorf("失败时不应改动文件: %q", got)
	}
}

func TestEditWhitespaceTolerance(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "ws.txt")
	writeTestFile(t, f, "foo   \nbar\nbaz\n")

	out, isErr := call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": "foo\nbar", "new_string": "foo\nBAR"})
	if isErr {
		t.Fatalf("行尾空白不同应放宽匹配: %s", out)
	}
	if got := readFile(t, f); got != "foo\nBAR\nbaz\n" {
		t.Errorf("内容不对: %q", got)
	}
	if !strings.Contains(out, "忽略行尾空白") {
		t.Errorf("放宽匹配应在结果里提示: %s", out)
	}
}

// old_string 从缩进之后开始抄、又因为别处空白不一致走了放宽匹配时，首行缩进不能丢。
func TestEditRelaxedKeepsFirstLineIndent(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "m.go")
	writeTestFile(t, f, "func a() {\n\tx := 1  \n\ty := 2\n}\n")

	out, isErr := call(t, &editTool{d: d}, map[string]any{
		"path": f, "old_string": "x := 1\n\ty := 2", "new_string": "x := 3\n\ty := 4",
	})
	if isErr {
		t.Fatalf("应当放宽匹配成功: %s", out)
	}
	if got := readFile(t, f); got != "func a() {\n\tx := 3\n\ty := 4\n}\n" {
		t.Errorf("首行缩进丢了: %q", got)
	}
}

func TestEditKeepsCRLF(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "win.txt")
	writeTestFile(t, f, "a\r\nb\r\nc\r\n")

	out, isErr := call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": "a\nb", "new_string": "x\ny"})
	if isErr {
		t.Fatalf("CRLF 文件应能用 \\n 的原文匹配: %s", out)
	}
	if got := readFile(t, f); got != "x\r\ny\r\nc\r\n" {
		t.Errorf("应保持 CRLF: %q", got)
	}
}

func TestEditCreatesFileOnlyWhenMissing(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "sub", "new.md")

	out, isErr := call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": "", "new_string": "# 标题\n正文\n"})
	if isErr || !strings.Contains(out, "已新建") {
		t.Fatalf("old_string 留空应新建文件: %s", out)
	}
	if got := readFile(t, f); got != "# 标题\n正文\n" {
		t.Errorf("新建内容不对: %q", got)
	}

	out, isErr = call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": "", "new_string": "覆盖"})
	if !isErr || !strings.Contains(out, "已存在") {
		t.Errorf("文件已存在时 old_string 留空应拒绝: %s", out)
	}
	if got := readFile(t, f); got != "# 标题\n正文\n" {
		t.Errorf("拒绝后不应改动文件: %q", got)
	}
}

func TestEditRejectsNoopAndDeniedPath(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "n.txt")
	writeTestFile(t, f, "same\n")
	out, isErr := call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": "same", "new_string": "same"})
	if !isErr || !strings.Contains(out, "相同") {
		t.Errorf("新旧相同应报错: %s", out)
	}

	key := filepath.Join(dir, ".ssh", "id_rsa")
	if err := os.MkdirAll(filepath.Dir(key), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, key, "secret\n")
	if _, isErr := call(t, &editTool{d: d}, map[string]any{"path": key, "old_string": "secret", "new_string": "x"}); !isErr {
		t.Error("黑名单路径应拒绝写入")
	}
	if got := readFile(t, key); got != "secret\n" {
		t.Errorf("被拒绝的路径不应改动: %q", got)
	}
}

// 远端写回是"临时文件加改名"：inode 会换，但内容、权限和提示都要对，不留临时文件。
func TestEditRemoteReplacesWhole(t *testing.T) {
	d, dir := newFleetDeps(t, config.Fleet{})
	f := filepath.Join(dir, "app.conf")
	if err := os.WriteFile(f, []byte("port=80\nhost=x\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	out, isErr := call(t, &editTool{d: d}, map[string]any{
		"target": "web1", "path": f, "old_string": "port=80", "new_string": "port=8080",
	})
	if isErr {
		t.Fatalf("远端替换失败: %s", out)
	}
	if !strings.Contains(out, "[web1]") {
		t.Errorf("结果应带机器名: %s", out)
	}
	if got := readFile(t, f); got != "port=8080\nhost=x\n" {
		t.Errorf("内容不对: %q", got)
	}
	if st, _ := os.Stat(f); st.Mode().Perm() != 0o640 {
		t.Errorf("权限变成了 %o", st.Mode().Perm())
	}
	onlyFiles(t, dir, "app.conf")
}

func TestEditSnippetElidesLongChanges(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 40; i++ {
		sb.WriteString("line\n")
	}
	out := editSnippet(sb.String(), 5, 35, 0)
	if !strings.Contains(out, "省略") || strings.Count(out, "\n") > 14 {
		t.Errorf("长改动应只留头尾: %s", out)
	}
	if !strings.Contains(out, "     3\tline") || !strings.Contains(out, "    37\tline") {
		t.Errorf("应保留前后各 2 行上下文: %s", out)
	}
}
