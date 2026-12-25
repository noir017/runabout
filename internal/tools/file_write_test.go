package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/noir017/runabout/internal/config"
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
