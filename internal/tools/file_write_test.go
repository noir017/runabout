package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
)

// 本文件守住改文件的底线：要么整份写成，要么原文件一个字节不变；说成功就真的成功。

// hookSSH 是一个假 ssh：每次执行前先睡 delay 秒，第 n 次执行前先跑一遍 hook。
// 用来模拟网络慢，以及"读完之后、写回之前"文件被别人改掉。
func hookSSH(t *testing.T, delay string, n int, hook string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "hook-ssh")
	script := fmt.Sprintf(`#!/bin/sh
sleep %s
echo x >> '%s/count'
if [ "$(wc -l < '%s/count')" -eq %d ]; then
%s
fi
for last; do :; done
exec sh -c "$last"
`, delay, dir, dir, n, hook+"\n:")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// callAll 同时发起全部调用，返回失败的那些输出。
func callAll(t *testing.T, calls []func() (string, bool)) []string {
	t.Helper()
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed []string
		start  = make(chan struct{})
	)
	for _, c := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if out, isErr := c(); isErr {
				mu.Lock()
				failed = append(failed, out)
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	return failed
}

// 同时改一个文件的不同地方，每一处都要留下；路径写法不同（软链）也算同一个文件。
func TestConcurrentChangesToOneFileAllKept(t *testing.T) {
	const n = 6
	for _, target := range []string{"local", "web1"} {
		t.Run(target, func(t *testing.T) {
			d, dir := newFleetDepsWithSSH(t, config.Fleet{}, nil, hookSSH(t, "0.05", 0, ""))
			for round := range 3 {
				f := filepath.Join(dir, fmt.Sprintf("r%d.txt", round))
				link := filepath.Join(dir, fmt.Sprintf("link%d.txt", round))
				var original, want strings.Builder
				for i := range n {
					fmt.Fprintf(&original, "line-%d\n", i)
					fmt.Fprintf(&want, "done-%d\n", i)
				}
				writeTestFile(t, f, original.String())
				if err := os.Symlink(f, link); err != nil {
					t.Fatal(err)
				}
				var calls []func() (string, bool)
				for i := range n {
					p := f
					if i%3 == 1 {
						p = link
					}
					calls = append(calls, func() (string, bool) {
						if i%2 == 0 {
							return call(t, &editTool{d: d}, map[string]any{
								"target": target, "path": p,
								"old_string": fmt.Sprintf("line-%d", i), "new_string": fmt.Sprintf("done-%d", i),
							})
						}
						return call(t, &applyPatchTool{d: d}, map[string]any{
							"target": target,
							"patch": fmt.Sprintf("*** Begin Patch\n*** Update File: %s\n@@\n-line-%d\n+done-%d\n*** End Patch",
								p, i, i),
						})
					})
				}
				if failed := callAll(t, calls); len(failed) > 0 {
					t.Fatalf("第 %d 轮有改动失败: %s", round, strings.Join(failed, "\n----\n"))
				}
				if got := readFile(t, f); got != want.String() {
					t.Fatalf("第 %d 轮全部报成功，却有改动丢了:\n%s", round, got)
				}
			}
		})
	}
}

// 两个补丁以相反的顺序涉及同样两个文件，排队不能互相等死。
func TestConcurrentPatchesDoNotDeadlock(t *testing.T) {
	d, dir := newTestDeps(t)
	a, b := filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.txt")
	writeTestFile(t, a, "a1\na2\n")
	writeTestFile(t, b, "b1\nb2\n")
	patch := func(first, second, old1, old2 string) func() (string, bool) {
		return func() (string, bool) {
			return call(t, &applyPatchTool{d: d}, map[string]any{"patch": fmt.Sprintf(
				"*** Begin Patch\n*** Update File: %s\n@@\n-%s\n+%s!\n*** Update File: %s\n@@\n-%s\n+%s!\n*** End Patch",
				first, old1, old1, second, old2, old2)})
		}
	}
	if failed := callAll(t, []func() (string, bool){patch(a, b, "a1", "b1"), patch(b, a, "b2", "a2")}); len(failed) > 0 {
		t.Fatalf("两个补丁都应成功: %v", failed)
	}
	if got := readFile(t, a) + readFile(t, b); got != "a1!\na2!\nb1!\nb2!\n" {
		t.Errorf("有改动丢了: %q", got)
	}
}

// 读完之后、写回之前文件被别的程序改了：报冲突，不盖掉别人的内容。
func TestRemoteWriteDetectsForeignChange(t *testing.T) {
	const theirs = "one\ntwo\n别人加的\n"
	for _, tool := range []string{"edit", "apply_patch"} {
		t.Run(tool, func(t *testing.T) {
			f := filepath.Join(t.TempDir(), "x.txt")
			writeTestFile(t, f, "one\ntwo\n")
			// 第 1 次 ssh 看状态，第 2 次读内容，第 3 次写回。
			d, _ := newFleetDepsWithSSH(t, config.Fleet{}, nil, hookSSH(t, "0", 3, "echo 别人加的 >> '"+f+"'"))
			var out string
			var isErr bool
			if tool == "edit" {
				out, isErr = call(t, &editTool{d: d}, map[string]any{
					"target": "web1", "path": f, "old_string": "one", "new_string": "1"})
			} else {
				out, isErr = call(t, &applyPatchTool{d: d}, map[string]any{
					"target": "web1", "patch": "*** Begin Patch\n*** Update File: " + f + "\n@@\n-one\n+1\n*** End Patch"})
			}
			if got := readFile(t, f); got != theirs {
				t.Errorf("别人的改动被盖掉了: %q", got)
			}
			if !isErr || !strings.Contains(out, "被别的程序改过") || !strings.Contains(out, "read") {
				t.Errorf("应报冲突并让调用方重读: %s", out)
			}
		})
	}
}

// brokenSSH 是写回那一次（第 3 次）会出事的假 ssh，fault 是代替正常执行的 sh 片段，
// 里面用 "$last" 指远端命令。
func brokenSSH(t *testing.T, fault string) string {
	t.Helper()
	return hookSSH(t, "0", 3, "for last; do :; done\n"+fault+"\nexit $?")
}

// changeFile 用 edit 或 apply_patch 把 f 里的 old 换成 new（都是整行）。
func changeFile(t *testing.T, d *Deps, tool, target, f, old, new string) (string, bool) {
	t.Helper()
	if tool == "edit" {
		return call(t, &editTool{d: d}, map[string]any{"target": target, "path": f, "old_string": old, "new_string": new})
	}
	return applyPatch(t, d, target, "*** Update File: "+f, "@@", "-"+old, "+"+new)
}

// onlyFiles 检查目录里只有这些名字，没有留下临时文件。
func onlyFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range es {
		got = append(got, e.Name())
	}
	if strings.Join(got, " ") != strings.Join(names, " ") {
		t.Errorf("目录里应只有 %v，实际 %v", names, got)
	}
}

// 写回途中出事：原文件一个字节不变，不留临时文件，返回的话和事实相符。
func TestRemoteWriteInterrupted(t *testing.T) {
	closed := `echo 'Connection to web1 closed by remote host.' >&2; exit 255`
	cases := []struct {
		name, fault string
		wrote       bool // 新内容其实已经写成
		say         []string
	}{
		{"传到一半断线", `head -c 100 | sh -c "$last" 2>/dev/null; ` + closed, false,
			[]string{"closed by remote host", "要么还是原样，要么已经整份", "read"}},
		{"写成之后才断线", `sh -c "$last"; ` + closed, true,
			[]string{"closed by remote host", "要么还是原样，要么已经整份", "read"}},
		{"只传了一半但连接正常结束", `head -c 100 | sh -c "$last"`, false, []string{"100", "没有改动"}},
		{"磁盘写满", `ulimit -f 8; sh -c "$last"`, false, []string{"没有改动"}},
	}
	original := "first\n" + strings.Repeat("0123456789abcdef\n", 900)
	for _, c := range cases {
		for _, tool := range []string{"edit", "apply_patch"} {
			t.Run(c.name+"/"+tool, func(t *testing.T) {
				dir := t.TempDir()
				f := filepath.Join(dir, "x.txt")
				writeTestFile(t, f, original)
				d, _ := newFleetDepsWithSSH(t, config.Fleet{}, nil, brokenSSH(t, c.fault))
				out, isErr := changeFile(t, d, tool, "web1", f, "first", "changed")
				want := original
				if c.wrote {
					want = strings.Replace(original, "first", "changed", 1)
				}
				if got := readFile(t, f); got != want {
					t.Errorf("文件坏了：剩 %d 字节，应为 %d", len(got), len(want))
				}
				if !isErr {
					t.Errorf("应报错: %s", out)
				}
				for _, s := range c.say {
					if !strings.Contains(out, s) {
						t.Errorf("报错里缺少 %q: %s", s, out)
					}
				}
				onlyFiles(t, dir, "x.txt")
			})
		}
	}
}

// 新建时传到一半断线，不留下半个新文件。
func TestRemoteCreateInterrupted(t *testing.T) {
	for _, tool := range []string{"edit", "apply_patch"} {
		t.Run(tool, func(t *testing.T) {
			dir := t.TempDir()
			f := filepath.Join(dir, "new.txt")
			// 第 1 次看状态，第 2 次建目录，第 3 次写。
			d, _ := newFleetDepsWithSSH(t, config.Fleet{}, nil, brokenSSH(t, `head -c 100 | sh -c "$last"`))
			body := strings.Repeat("0123456789\n", 100)
			var out string
			var isErr bool
			if tool == "edit" {
				out, isErr = call(t, &editTool{d: d}, map[string]any{"target": "web1", "path": f, "old_string": "", "new_string": body})
			} else {
				out, isErr = applyPatch(t, d, "web1", "*** Create File: "+f, strings.TrimSuffix(body, "\n"))
			}
			if !isErr {
				t.Errorf("应报错: %s", out)
			}
			onlyFiles(t, dir)
		})
	}
}

func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root 不受权限位约束")
	}
}

// 没法用"临时文件加改名"整份替换的情况：说清楚为什么，文件不动。
func TestWriteRefusesWhenItCannotReplaceWhole(t *testing.T) {
	skipIfRoot(t)
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		for _, tool := range []string{"edit", "apply_patch"} {
			sub := filepath.Join(dir, tool)
			f := filepath.Join(sub, "x.txt")
			if err := os.Mkdir(sub, 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, f, "one\n")
			if err := os.Chmod(sub, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(sub, 0o755) })
			out, isErr := changeFile(t, d, tool, target, f, "one", "two")
			if !isErr || !strings.Contains(out, "没有改动") || !strings.Contains(out, "目录") {
				t.Errorf("%s: 目录不可写应明确报错: %s", tool, out)
			}
			if got := readFile(t, f); got != "one\n" {
				t.Errorf("%s: 文件不该动: %q", tool, got)
			}
		}
	})
}

// 远端文件自己没有写权限：和原地写时一样被拒，不能因为改用改名就绕过去。
func TestRemoteWriteRespectsFilePermission(t *testing.T) {
	skipIfRoot(t)
	d, dir := newFleetDeps(t, config.Fleet{})
	f := filepath.Join(dir, "ro.txt")
	writeTestFile(t, f, "one\n")
	if err := os.Chmod(f, 0o444); err != nil {
		t.Fatal(err)
	}
	out, isErr := changeFile(t, d, "edit", "web1", f, "one", "two")
	if !isErr || !strings.Contains(out, "权限") || readFile(t, f) != "one\n" {
		t.Errorf("只读文件应拒绝写入: %s", out)
	}
}

// 各种形状的文件：只改该改的地方，换行写法、末尾有没有换行、权限都不变。
func TestWriteKeepsShapeAndMode(t *testing.T) {
	cases := []struct{ name, original, old, new, want string }{
		{"只有一行", "only\n", "only", "new", "new\n"},
		{"只有一行且没有结尾换行", "only", "only", "new", "new"},
		{"没有结尾换行", "a\nb\nc", "b", "B", "a\nB\nc"},
		{"改最后一行且没有结尾换行", "a\nb", "b", "B", "a\nB"},
		{"CRLF", "a\r\nb\r\nc\r\n", "b", "B", "a\r\nB\r\nc\r\n"},
		{"CRLF 没有结尾换行", "a\r\nb", "b", "B", "a\r\nB"},
		{"改完变空", "x\n", "x\n", "", ""},
	}
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		for i, c := range cases {
			f := filepath.Join(dir, fmt.Sprintf("f %d's.txt", i))
			link := filepath.Join(dir, fmt.Sprintf("link%d", i))
			if err := os.Symlink(filepath.Base(f), link); err != nil {
				t.Fatal(err)
			}
			for _, tool := range []string{"edit", "apply_patch"} {
				if tool == "apply_patch" && (strings.Contains(c.old, "\n") || strings.Contains(c.original, "\r")) {
					continue
				}
				writeTestFile(t, f, c.original)
				if err := os.Chmod(f, 0o750); err != nil {
					t.Fatal(err)
				}
				if out, isErr := changeFile(t, d, tool, target, link, c.old, c.new); isErr {
					t.Errorf("%s/%s: %s", c.name, tool, out)
					continue
				}
				if got := readFile(t, f); got != c.want {
					t.Errorf("%s/%s: 得到 %q，期望 %q", c.name, tool, got, c.want)
				}
				if st, _ := os.Stat(f); st.Mode().Perm() != 0o750 {
					t.Errorf("%s/%s: 权限变成了 %o", c.name, tool, st.Mode().Perm())
				}
				if st, _ := os.Lstat(link); st.Mode()&os.ModeSymlink == 0 {
					t.Errorf("%s/%s: 软链被换成了普通文件", c.name, tool)
				}
			}
		}
	})
}

// slimSSH 是远端只有这几个命令的假 ssh，模拟精简系统。
func slimSSH(t *testing.T, tools ...string) string {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	for _, name := range append([]string{"sh"}, tools...) {
		real, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("本机没有 %s", name)
		}
		if err := os.Symlink(real, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "slim-ssh")
	script := "#!/bin/sh\nfor last; do :; done\nPATH='" + bin + "'\nexport PATH\nexec sh -c \"$last\"\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// 精简系统：缺了绕不过去的命令就明确报错、文件不动；能替代的照常写成。
func TestRemoteWriteOnSlimSystem(t *testing.T) {
	base := []string{"stat", "readlink", "ls", "cat", "wc", "rm", "mkdir"}
	cases := []struct {
		name  string
		tools []string
		say   string // 为空表示应当写成
	}{
		{"齐全", append([]string{"cp", "mv", "ln", "sha256sum", "awk"}, base...), ""},
		{"没有 sha256sum、awk", append([]string{"cp", "mv", "ln", "md5sum"}, base...), ""},
		{"没有 ln", append([]string{"cp", "mv", "sha256sum"}, base...), ""},
		{"没有 mv", append([]string{"cp", "ln", "sha256sum"}, base...), "mv"},
		{"没有 cp", append([]string{"mv", "ln", "sha256sum"}, base...), "cp"},
		{"没有算摘要的命令", append([]string{"cp", "mv", "ln"}, base...), "sha256sum"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, _ := newFleetDepsWithSSH(t, config.Fleet{}, nil, slimSSH(t, c.tools...))
			dir := t.TempDir()
			f := filepath.Join(dir, "x.txt")
			writeTestFile(t, f, "one\n")
			out, isErr := changeFile(t, d, "edit", "web1", f, "one", "two")
			if c.say == "" {
				if isErr || readFile(t, f) != "two\n" {
					t.Errorf("应当写成: %s", out)
				}
			} else if !isErr || !strings.Contains(out, c.say) || readFile(t, f) != "one\n" {
				t.Errorf("应说明缺 %s 且不动文件: %s", c.say, out)
			}
			onlyFiles(t, dir, "x.txt")
			if c.say == "" {
				out, isErr = applyPatch(t, d, "web1", "*** Add File: "+filepath.Join(dir, "sub", "y"), "+新")
				if isErr || readFile(t, filepath.Join(dir, "sub", "y")) != "新\n" {
					t.Errorf("新建应当成功: %s", out)
				}
				onlyFiles(t, filepath.Join(dir, "sub"), "y")
			}
		})
	}
}

// 有硬链接的文件换不了：换掉之后别的名字下还是旧内容。
func TestWriteRefusesHardLink(t *testing.T) {
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		f, other := filepath.Join(dir, "f"), filepath.Join(dir, "other")
		writeTestFile(t, f, "one\n")
		if err := os.Link(f, other); err != nil {
			t.Skipf("建不了硬链接: %v", err)
		}
		for _, tool := range []string{"edit", "apply_patch"} {
			out, isErr := changeFile(t, d, tool, target, f, "one", "two")
			if !isErr || !strings.Contains(out, "硬链接") || !strings.Contains(out, "没有改动") {
				t.Errorf("%s: 应说明有硬链接: %s", tool, out)
			}
			if readFile(t, f) != "one\n" || readFile(t, other) != "one\n" {
				t.Errorf("%s: 文件不该动", tool)
			}
		}
		// 改名会让两个名字从此各是各的，同样拒绝；删掉其中一个名字没有问题。
		out, isErr := applyPatch(t, d, target, "*** Update File: "+f, "*** Move to: "+f+"2", "@@", "-one", "+two")
		if !isErr || !strings.Contains(out, "硬链接") || exists(f+"2") {
			t.Errorf("改名也应拒绝: %s", out)
		}
		if out, isErr := applyPatch(t, d, target, "*** Delete File: "+f); isErr || readFile(t, other) != "one\n" {
			t.Errorf("删一个名字应成功: %s", out)
		}
	})
}

// 远端改名之后权限跟着原文件走：脚本仍能执行，0600 的文件不会变成所有人可读。
func TestApplyPatchMoveKeepsMode(t *testing.T) {
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		for _, mode := range []os.FileMode{0o700, 0o600} {
			src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "sub", fmt.Sprintf("dst%o", mode))
			writeTestFile(t, src, "one\n")
			if err := os.Chmod(src, mode); err != nil {
				t.Fatal(err)
			}
			out, isErr := applyPatch(t, d, target, "*** Update File: "+src, "*** Move to: "+dst, "@@", "-one", "+two")
			if isErr {
				t.Fatalf("改名应成功: %s", out)
			}
			st, err := os.Stat(dst)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != mode || exists(src) || readFile(t, dst) != "two\n" {
				t.Errorf("权限应保持 %o，实际 %o", mode, st.Mode().Perm())
			}
		}
	})
}

// 远端没有 stat、readlink 时：read 可用，已有文件不会被当成不存在而盖掉。
func TestRemoteWithoutStat(t *testing.T) {
	tools := []string{"ls", "cat", "head", "wc", "rm", "mkdir", "cp", "mv", "ln", "sha256sum"}
	for _, withReadlink := range []bool{true, false} {
		if withReadlink {
			tools = append(tools, "readlink")
		} else {
			tools = tools[:len(tools)-1]
		}
		t.Run(fmt.Sprintf("readlink=%v", withReadlink), func(t *testing.T) {
			d, _ := newFleetDepsWithSSH(t, config.Fleet{}, nil, slimSSH(t, tools...))
			dir := t.TempDir()
			f := filepath.Join(dir, "x.txt")
			writeTestFile(t, f, "重要内容\n")

			out, isErr := call(t, &readTool{d: d}, map[string]any{"target": "web1", "path": f})
			if isErr || !strings.Contains(out, "重要内容") {
				t.Errorf("read 应可用: %s", out)
			}
			out, isErr = applyPatch(t, d, "web1", "*** Add File: "+f, "+新的")
			if !isErr || !strings.Contains(out, "已存在") {
				t.Errorf("Add File 应报已存在: %s", out)
			}
			out, isErr = call(t, &editTool{d: d}, map[string]any{"target": "web1", "path": f, "old_string": "", "new_string": "新的\n"})
			if !isErr || !strings.Contains(out, "已存在") {
				t.Errorf("edit 新建应报已存在: %s", out)
			}
			if got := readFile(t, f); got != "重要内容\n" {
				t.Fatalf("已有文件被盖掉了: %q", got)
			}
			if out, isErr = changeFile(t, d, "edit", "web1", f, "重要内容", "改过"); isErr || readFile(t, f) != "改过\n" {
				t.Errorf("edit 应可用: %s", out)
			}
			// 没有 readlink 就解不开软链：明确报错，不把软链换成普通文件。
			link := filepath.Join(dir, "link")
			if err := os.Symlink(f, link); err != nil {
				t.Fatal(err)
			}
			out, isErr = changeFile(t, d, "edit", "web1", link, "改过", "再改")
			if st, _ := os.Lstat(link); st.Mode()&os.ModeSymlink == 0 {
				t.Error("软链被换成了普通文件")
			}
			if withReadlink && (isErr || readFile(t, f) != "再改\n") || !withReadlink && (!isErr || !strings.Contains(out, "readlink")) {
				t.Errorf("经软链修改的结果不对: %s", out)
			}
		})
	}
}

// 看不到（上级目录没权限）不等于不存在：照实说没权限。
func TestNoPermissionIsNotMissing(t *testing.T) {
	skipIfRoot(t)
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		sub := filepath.Join(dir, "locked")
		f := filepath.Join(sub, "deep", "x.txt")
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, f, "x\n")
		if err := os.Chmod(sub, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(sub, 0o755) })
		for name, res := range map[string]func() (string, bool){
			"dry_run 新建": func() (string, bool) {
				return call(t, &applyPatchTool{d: d}, map[string]any{"target": target, "dry_run": true,
					"patch": "*** Begin Patch\n*** Add File: " + f + "\n+新\n*** End Patch"})
			},
			"edit 新建": func() (string, bool) {
				return call(t, &editTool{d: d}, map[string]any{"target": target, "path": f, "old_string": "", "new_string": "新"})
			},
		} {
			out, isErr := res()
			if !isErr || !(strings.Contains(out, "权限") || strings.Contains(out, "permission denied")) {
				t.Errorf("%s: 应说明没有权限: %s", name, out)
			}
		}
	})
}

// 删除和改名动的是软链这个名字本身，它指向的文件不动。
func TestApplyPatchDeleteAndMoveActOnSymlinkItself(t *testing.T) {
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		p := func(n string) string { return filepath.Join(dir, n) }
		writeTestFile(t, p("real"), "one\ntwo\n")
		if err := os.Mkdir(p("realdir"), 0o755); err != nil {
			t.Fatal(err)
		}
		for link, to := range map[string]string{"l1": "real", "l2": "real", "l3": "real", "ldir": "realdir", "dangling": "nowhere"} {
			if err := os.Symlink(to, p(link)); err != nil {
				t.Fatal(err)
			}
		}

		for _, link := range []string{"l1", "ldir", "dangling"} {
			out, isErr := applyPatch(t, d, target, "*** Delete File: "+p(link))
			if isErr || !strings.Contains(out, "软链") {
				t.Errorf("删软链 %s 应成功并说明只删了链接: %s", link, out)
			}
			if exists(p(link)) {
				t.Errorf("软链 %s 还在", link)
			}
		}
		if !exists(p("real")) || !exists(p("realdir")) {
			t.Fatal("软链指向的真文件被删掉了")
		}

		out, isErr := applyPatch(t, d, target, "*** Update File: "+p("l2"), "*** Move to: "+p("moved"), "@@", "-one", "+ONE")
		if isErr || !strings.Contains(out, "软链") {
			t.Errorf("改名应成功并说明原路径是软链: %s", out)
		}
		if got := readFile(t, p("moved")); got != "ONE\ntwo\n" || exists(p("l2")) {
			t.Errorf("改名结果不对: %q", got)
		}
		if got := readFile(t, p("real")); got != "one\ntwo\n" {
			t.Errorf("软链指向的真文件不该动: %q", got)
		}

		// 删掉软链再在原处新建：得到普通文件，真文件仍不动。
		if out, isErr := applyPatch(t, d, target, "*** Delete File: "+p("l3"), "*** Add File: "+p("l3"), "+新的"); isErr {
			t.Errorf("应当成功: %s", out)
		}
		if st, err := os.Lstat(p("l3")); err != nil || !st.Mode().IsRegular() || readFile(t, p("l3")) != "新的\n" {
			t.Error("原处应是新建的普通文件")
		}
		if got := readFile(t, p("real")); got != "one\ntwo\n" {
			t.Errorf("软链指向的真文件不该动: %q", got)
		}
	})
}

// 悬空的软链也占着名字：新建不能把它换掉，也不能顺着它写到别处。
func TestCreateRefusesDanglingSymlink(t *testing.T) {
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		link := filepath.Join(dir, "link")
		if err := os.Symlink(filepath.Join(dir, "nowhere"), link); err != nil {
			t.Fatal(err)
		}
		out1, err1 := applyPatch(t, d, target, "*** Add File: "+link, "+x")
		out2, err2 := call(t, &editTool{d: d}, map[string]any{"target": target, "path": link, "old_string": "", "new_string": "x"})
		if !err1 || !strings.Contains(out1, "已存在") || !err2 || !strings.Contains(out2, "已存在") {
			t.Errorf("应报已存在: %s\n%s", out1, out2)
		}
		if to, _ := os.Readlink(link); to != filepath.Join(dir, "nowhere") || exists(filepath.Join(dir, "nowhere")) {
			t.Error("软链或它指向的位置被动过")
		}
	})
}

// 软链的名字和它指向的位置，任何一个在黑名单里都不能删。
func TestDeleteSymlinkStillChecksDenyList(t *testing.T) {
	d, dir := newTestDeps(t)
	ssh := filepath.Join(dir, ".ssh")
	if err := os.Mkdir(ssh, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(ssh, "id_rsa"), "secret\n")
	writeTestFile(t, filepath.Join(dir, "plain"), "x\n")
	toDenied, inDenied := filepath.Join(dir, "innocent"), filepath.Join(ssh, "id_link")
	if err := errors.Join(os.Symlink(filepath.Join(ssh, "id_rsa"), toDenied), os.Symlink(filepath.Join(dir, "plain"), inDenied)); err != nil {
		t.Fatal(err)
	}
	// 从别的目录名绕进去：原样的写法里看不出 .ssh。
	if err := os.Symlink(ssh, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{toDenied, inDenied, filepath.Join(dir, "alias", "id_link")} {
		out, isErr := call(t, &applyPatchTool{d: d}, map[string]any{"patch": "*** Begin Patch\n*** Delete File: " + p + "\n*** End Patch"})
		if !isErr || !strings.Contains(out, "策略拒绝") || !exists(p) {
			t.Errorf("%s 应被黑名单拦下: %s", p, out)
		}
	}
}

// 删除之前也要核对：读完之后别人改过的文件不删。
func TestRemoteDeleteDetectsForeignChange(t *testing.T) {
	f := filepath.Join(t.TempDir(), "x.txt")
	writeTestFile(t, f, "one\n")
	d, _ := newFleetDepsWithSSH(t, config.Fleet{}, nil, hookSSH(t, "0", 3, "echo 别人加的 >> '"+f+"'"))
	out, isErr := applyPatch(t, d, "web1", "*** Delete File: "+f)
	if !isErr || !strings.Contains(out, "被别的程序改过") {
		t.Errorf("应报冲突: %s", out)
	}
	if !exists(f) || readFile(t, f) != "one\n别人加的\n" {
		t.Error("别人改过的文件被删掉了")
	}
}

// 管道、设备、socket 没有内容可读：立即说明类型，不能卡住，也不能一直吃内存。
func TestSpecialFilesAreRefusedQuickly(t *testing.T) {
	onBothTargets(t, func(t *testing.T, d *Deps, dir, target string) {
		fifo := filepath.Join(dir, "pipe")
		if err := syscall.Mkfifo(fifo, 0o644); err != nil {
			t.Skipf("建不了管道: %v", err)
		}
		link := filepath.Join(dir, "link")
		if err := os.Symlink(fifo, link); err != nil {
			t.Fatal(err)
		}
		type step struct {
			name, say string
			run       func() (string, bool)
		}
		read := func(p string) func() (string, bool) {
			return func() (string, bool) {
				return call(t, &readTool{d: d}, map[string]any{"target": target, "path": p, "limit": 5})
			}
		}
		for _, s := range []step{
			{"read 管道", "命名管道", read(fifo)},
			{"read 指向管道的软链", "命名管道", read(link)},
			{"read /dev/zero", "设备文件", read("/dev/zero")},
			{"edit 管道", "命名管道", func() (string, bool) { return changeFile(t, d, "edit", target, fifo, "a", "b") }},
			{"apply_patch 管道", "命名管道", func() (string, bool) { return changeFile(t, d, "apply_patch", target, fifo, "a", "b") }},
			{"apply_patch 删管道", "命名管道", func() (string, bool) { return applyPatch(t, d, target, "*** Delete File: "+fifo) }},
		} {
			done := make(chan struct{})
			go func() {
				defer close(done)
				if out, isErr := s.run(); !isErr || !strings.Contains(out, s.say) {
					t.Errorf("%s: 应说明是%s: %s", s.name, s.say, out)
				}
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s: 卡住了", s.name)
			}
		}
		if !exists(fifo) {
			t.Error("管道不该被删")
		}
	})
}

// 大小显示为 0、读起来却没完的文件，读取时另有字节上限。
func TestReadStopsAtByteLimit(t *testing.T) {
	d, dir := newTestDeps(t)
	d.Cfg.Tools.FS.MaxReadBytes, d.Cfg.Tools.FS.MaxImageBytes, d.Cfg.Tools.FS.MaxImageSourceBytes = 1000, 1000, 1000
	f := filepath.Join(dir, "big")
	writeTestFile(t, f, strings.Repeat("0123456789\n", 200))
	fsys, _ := d.fsFor(targetInfo{name: "local"})
	if data, err := fsys.ReadFile(context.Background(), f); err == nil || len(data) > 0 {
		t.Errorf("超过上限应报错，却读到 %d 字节", len(data))
	}
	if err := os.Truncate(f, 1000); err != nil {
		t.Fatal(err)
	}
	if data, err := fsys.ReadFile(context.Background(), f); err != nil || len(data) != 1000 {
		t.Errorf("刚好到上限应能读: %d 字节，%v", len(data), err)
	}
}

// 看状态之后、打开之前文件被换成管道，也不能卡住。
func TestLocalReadNeverBlocksOnPipe(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("建不了管道: %v", err)
	}
	done := make(chan error, 2)
	go func() {
		_, err := fleet.LocalFS{}.ReadFile(context.Background(), fifo)
		done <- err
		_, err = fleet.LocalFS{}.ReadHead(context.Background(), fifo, 10)
		done <- err
	}()
	for range 2 {
		select {
		case err := <-done:
			if err == nil {
				t.Error("应报错")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("卡住了")
		}
	}
}

// 改名盖掉已有文件时，新内容写成了、旧文件却删不掉：要照实说，不能说"文件没有改动"。
func TestApplyPatchMoveOverSaysWhatHappened(t *testing.T) {
	skipIfRoot(t)
	d, dir := newFleetDeps(t, config.Fleet{})
	for _, target := range []string{"local", "web1"} {
		locked := filepath.Join(dir, target+"-locked")
		src, dst := filepath.Join(locked, "a.txt"), filepath.Join(dir, target+"-b.txt")
		mustWrite(t, src, "A\n")
		mustWrite(t, dst, "B\n")
		if err := os.Chmod(locked, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		out, isErr := call(t, &applyPatchTool{d: d}, map[string]any{"target": target, "patch": "*** Begin Patch\n" +
			"*** Delete File: " + dst + "\n*** Update File: " + src + "\n*** Move to: " + dst + "\n*** End Patch"})
		if !isErr || readFile(t, dst) != "A\n" || readFile(t, src) != "A\n" {
			t.Fatalf("[%s] 前提不成立：%s", target, out)
		}
		if strings.Contains(out, "没有改动") || !strings.Contains(out, "已写成") || !strings.Contains(out, src) {
			t.Errorf("[%s] 应说明新内容已写成、旧文件还在，实际：%s", target, out)
		}
	}
}

// 不是 UTF-8 的文件：改 ASCII 部分可以，写进中文会和原来的编码混在一起，谁都解不开，要拒绝。
func TestNonUTF8FileRefusesNonASCIIText(t *testing.T) {
	d, dir := newFleetDeps(t, config.Fleet{})
	gbk := strings.Repeat("name = x\npath = /srv\n", 40) + "# \xd6\xd0\xce\xc4\n" + "last = 1\n" // "中文"
	for _, target := range []string{"local", "web1"} {
		f := filepath.Join(dir, target+".conf")
		mustWrite(t, f, gbk)
		for tool, args := range map[string]map[string]any{
			"edit":        {"path": f, "old_string": "last = 1", "new_string": "last = 数据"},
			"apply_patch": {"patch": "*** Begin Patch\n*** Update File: " + f + "\n@@\n-last = 1\n+last = 数据\n*** End Patch"},
		} {
			args["target"] = target
			h := mcp.Handler(&editTool{d: d})
			if tool == "apply_patch" {
				h = &applyPatchTool{d: d}
			}
			out, isErr := call(t, h, args)
			if !isErr || !strings.Contains(out, "UTF-8") || !strings.Contains(out, "iconv") {
				t.Errorf("[%s] %s 应拒绝并说明编码，实际：%s", target, tool, out)
			}
			if readFile(t, f) != gbk {
				t.Fatalf("[%s] %s 动了文件", target, tool)
			}
		}
		if out, isErr := call(t, &editTool{d: d}, map[string]any{
			"target": target, "path": f, "old_string": "last = 1", "new_string": "last = 2"}); isErr {
			t.Errorf("[%s] 只改 ASCII 应照常：%s", target, out)
		}
		if got := readFile(t, f); got != strings.Replace(gbk, "last = 1", "last = 2", 1) {
			t.Errorf("[%s] 别的字节也变了", target)
		}
	}
	// 本来就是 UTF-8 的不受影响。
	f := filepath.Join(dir, "utf8.txt")
	mustWrite(t, f, "名字 = 一\n")
	if out, isErr := call(t, &editTool{d: d}, map[string]any{"path": f, "old_string": "一", "new_string": "二"}); isErr {
		t.Errorf("UTF-8 文件应照常：%s", out)
	}
}
