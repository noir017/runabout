package fleet

import (
	"context"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
)

// 超时时把进程交给 Detach：Run 立即返回，进程继续跑完，合并输出从头到尾都在。
// 本机与 ssh 两种执行器都要支持。
func TestRunDetachOnTimeout(t *testing.T) {
	f, _ := newTestFleet(t, config.FleetHost{Name: "web1", SSH: "web1"})
	for _, target := range []string{"local", "web1"} {
		t.Run(target, func(t *testing.T) {
			var got Process
			spec := Spec{
				Target:  target,
				Command: "echo before; echo oops >&2; sleep 0.6; echo after",
				Detach: func(p Process) bool {
					got = p
					return true
				},
			}
			start := time.Now()
			res, err := f.Run(withTimeout(t, 300*time.Millisecond), spec)
			if err != nil {
				t.Fatal(err)
			}
			if !res.Detached || !res.TimedOut || got == nil {
				t.Fatalf("超时后应交给 Detach: %+v", res)
			}
			if el := time.Since(start); el > 550*time.Millisecond {
				t.Errorf("交出去以后 Run 应立即返回，实际用了 %s", el)
			}
			if !strings.Contains(res.Stdout, "before") || !strings.Contains(res.Stderr, "oops") {
				t.Errorf("Detached 结果应带上截至此刻的输出: %+v", res)
			}
			code, err := got.Wait()
			if code != 0 || err != nil {
				t.Fatalf("交出去的进程不该被杀，应正常跑完: code=%d err=%v", code, err)
			}
			if c2, _ := got.Wait(); c2 != 0 {
				t.Error("Wait 应能重复调用")
			}
			out := got.Out().String()
			if !strings.Contains(out, "before") || !strings.Contains(out, "oops") || !strings.Contains(out, "after") ||
				strings.Index(out, "before") > strings.Index(out, "after") {
				t.Errorf("合并输出应按时间顺序包含 stdout 与 stderr: %q", out)
			}
		})
	}
}

// Detach 拒绝接手时照旧杀进程组。
func TestRunDetachRefusedKills(t *testing.T) {
	f := New(config.Fleet{}, config.ShellCfg{Path: "/bin/bash"})
	called := false
	start := time.Now()
	res, err := f.Run(withTimeout(t, 200*time.Millisecond), Spec{
		Command: "sleep 5",
		Detach:  func(Process) bool { called = true; return false },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called || res.Detached || !res.TimedOut || res.Canceled {
		t.Fatalf("拒绝接手后应按超时杀掉: called=%v %+v", called, res)
	}
	if time.Since(start) > 3*time.Second {
		t.Error("进程应被及时杀掉")
	}
}

// 调用方取消（客户端断开）不是超时：不交给 Detach，杀掉并标记 Canceled。
func TestRunCanceledIsNotTimeout(t *testing.T) {
	f := New(config.Fleet{}, config.ShellCfg{Path: "/bin/bash"})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	called := false
	res, err := f.Run(ctx, Spec{
		Command: "sleep 5",
		Detach:  func(Process) bool { called = true; return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	if called || res.Detached {
		t.Fatal("取消不应触发转后台")
	}
	if !res.Canceled || res.TimedOut {
		t.Errorf("应标记为取消而不是超时: %+v", res)
	}
}

// 交出去的进程之后还能按进程组结束。
func TestDetachedProcessSignal(t *testing.T) {
	f := New(config.Fleet{}, config.ShellCfg{Path: "/bin/bash"})
	var got Process
	res, err := f.Run(withTimeout(t, 200*time.Millisecond), Spec{
		Command: "sleep 30 & sleep 30; wait",
		Detach:  func(p Process) bool { got = p; return true },
	})
	if err != nil || !res.Detached {
		t.Fatalf("应转交: %v %+v", err, res)
	}
	if err := got.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { got.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("发 TERM 后进程组应退出")
	}
}
