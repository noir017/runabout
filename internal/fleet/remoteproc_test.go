package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleettest"
)

// 开始标记不能漏进输出，也不能改变命令看到的一切：输出、顺序、stdin、env、退出码。
func TestRemoteMarkIsInvisible(t *testing.T) {
	forEachShell(t, func(t *testing.T, f *Fleet, _ *fleettest.SSH) {
		t.Parallel()
		spec := Spec{Target: "web1", Stdin: "in put\n", Env: map[string]string{"A": "a'b"}, Workdir: "/",
			Command: `echo "err1" >&2; read -r x; echo "$x|$A|$PWD"; printf no-newline >&2; exit 9`}
		res, err := f.Run(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		if res.Stdout != "in put|a'b|/\n" || res.Stderr != "err1\nno-newline" || res.ExitCode != 9 || res.Remote != (Fate{}) {
			t.Errorf("结果不对: %+v", res)
		}
		spec.MergeStderr = true
		p, err := f.Start(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		if code, _ := p.Wait(); code != 9 || !strings.Contains(p.Out().String(), "in put|a'b|/\n") || strings.Contains(p.Out().String(), "runabout") {
			t.Errorf("合并输出不对: exit=%d %q", code, p.Out().String())
		}
	})
}

// 标记可能被切成任意几段到达，前后还可能粘着别的输出。
func TestRemoteMarkSplitAnywhere(t *testing.T) {
	whole := "motd \x1erunabout x\n\x1erunabout N 12 34 56\nafter\x1erun"
	for i := 0; i <= len(whole); i++ {
		for _, j := range []int{i, i + 1, len(whole)} {
			j = min(j, len(whole))
			var got bytes.Buffer
			r := &remoteProc{mark: []byte("\x1erunabout N "), begin: make(chan struct{})}
			m := &markFilter{r: r, next: &got}
			for _, part := range []string{whole[:i], whole[i:j], whole[j:]} {
				if n, err := m.Write([]byte(part)); n != len(part) || err != nil {
					t.Fatalf("Write 返回 %d %v", n, err)
				}
			}
			m.flush()
			if want := "motd \x1erunabout x\nafter\x1erun"; got.String() != want {
				t.Fatalf("切在 %d、%d：得到 %q", i, j, got.String())
			}
			if !r.started() || r.pid != "12" || r.pgrp != "34" || r.born != "56" {
				t.Fatalf("切在 %d、%d：没认出标记 %+v", i, j, r)
			}
		}
	}
}

// marker 是一条要跑 after 秒、跑完才留下 done 的命令。真正在等的是子进程，
// 用来验证停的是整组，不只是登录 shell。
type marker struct{ cmd, pid, child, done string }

func newMarker(t *testing.T, prelude string, after float64) marker {
	dir := t.TempDir()
	m := marker{pid: filepath.Join(dir, "pid"), child: filepath.Join(dir, "child"), done: filepath.Join(dir, "done")}
	m.cmd = fmt.Sprintf(`%s
echo out-before; echo $$ > %s
sh -c 'echo $$ > %s; sleep %g; echo x > %s'
echo more`, prelude, m.pid, m.child, after, m.done)
	return m
}

// mustBeStopped 检查命令和它的子进程都已经不在了：说停了就得是停了。
func (m marker) mustBeStopped(t *testing.T) {
	t.Helper()
	for _, file := range []string{m.pid, m.child} {
		if pid := readPid(t, file); alive(pid) {
			t.Errorf("说已经停了，进程 %d（%s）其实还在", pid, filepath.Base(file))
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	if _, err := os.Stat(m.done); err == nil {
		t.Error("说已经停了，命令其实跑完了")
	}
}

// 超时和调用方断开时，远端命令要真的停掉；结果里说停了就必须是停了。
func TestRemoteKillReallyStops(t *testing.T) {
	shorten(t, &killGrace, 400*time.Millisecond)
	forEachShell(t, func(t *testing.T, f *Fleet, ssh *fleettest.SSH) {
		t.Parallel()
		m := newMarker(t, "", 60)
		ctx, cancel := context.WithCancel(context.Background())
		go func() { readPid(t, m.child); cancel() }()
		res, err := f.Run(ctx, Spec{Target: "web1", Command: m.cmd})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Canceled || res.Remote.State != RemoteStopped || res.Remote.PID == 0 || !strings.Contains(res.Stdout, "out-before") {
			t.Errorf("断开：应已停止: %+v", res)
		}
		m.mustBeStopped(t)

		// 忽略 TERM 的要用 KILL；dropbear 那样不是组长的，也要连子进程一起停。
		ssh.SharedGroup(t)
		m = newMarker(t, "trap '' TERM", 60)
		res, err = f.Run(withTimeout(t, 1500*time.Millisecond), Spec{Target: "web1", Command: m.cmd})
		if err != nil {
			t.Fatal(err)
		}
		if !res.TimedOut || res.Remote.State != RemoteStopped {
			t.Errorf("超时：应已停止: %+v", res)
		}
		m.mustBeStopped(t)
	})
}

// 不是组长时只能动这条命令自己的进程，同一条连接上别的命令不能受牵连。
func TestRemoteKillSparesSharedGroup(t *testing.T) {
	ssh := fleettest.New(t)
	f := New(config.Fleet{SSHCommand: []string{ssh.Path}, Hosts: []config.FleetHost{{Name: "web1"}}}, config.ShellCfg{Path: "/bin/bash"})
	ssh.SharedGroup(t)
	m := newMarker(t, "", 60)
	p, err := f.Start(context.Background(), Spec{Target: "web1", MergeStderr: true, Command: m.cmd})
	if err != nil {
		t.Fatal(err)
	}
	pid := readPid(t, m.pid)
	readPid(t, m.child)
	leader, err := syscall.Getpgid(pid)
	if err != nil || leader == pid {
		t.Fatalf("前提不成立：命令应不是组长 pid=%d pgid=%d %v", pid, leader, err)
	}
	if err := p.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if p.Fate().State != RemoteStopped || alive(pid) {
		t.Errorf("命令应已停止: %+v", p.Fate())
	}
	// 组长是连接本身：发给整组的信号会把它一起杀掉，那样 ssh 会报 255。
	if code, _ := p.Wait(); code != 143 {
		t.Errorf("连接不该被一起杀掉，退出码应是命令死于 TERM 的 143，得到 %d", code)
	}
	m.mustBeStopped(t)
}

// 停不掉、查不到时不能说停了，要给出远端进程号。
func TestRemoteKillUnreachable(t *testing.T) {
	shorten(t, &remoteStopTimeout, 500*time.Millisecond)
	for _, how := range []string{"hang", "down"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			ssh := fleettest.New(t)
			f := New(config.Fleet{SSHCommand: []string{ssh.Path}, Hosts: []config.FleetHost{{Name: "web1"}}}, config.ShellCfg{Path: "/bin/bash"})
			m := newMarker(t, "", 1)
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				readPid(t, m.pid)
				ssh.Hang(t, how == "hang")
				ssh.Down(t, how == "down")
				cancel()
			}()
			res, err := f.Run(ctx, Spec{Target: "web1", Command: m.cmd})
			if err != nil {
				t.Fatal(err)
			}
			if res.Remote.State != RemoteUnknown || res.Remote.PID != readPid(t, m.pid) || res.Remote.Detail == "" {
				t.Errorf("应说明没能确认并给出进程号: %+v", res.Remote)
			}
			ssh.Hang(t, false)
			waitFor(t, "命令其实还在跑，会跑完", func() bool { _, err := os.Stat(m.done); return err == nil })
		})
	}
}

// 没连上就超时的命令：直接结束，不转后台，之后也不会突然执行。
func TestRemoteTimeoutBeforeConnect(t *testing.T) {
	ssh := fleettest.New(t)
	f := New(config.Fleet{SSHCommand: []string{ssh.Path}, Hosts: []config.FleetHost{{Name: "web1"}}}, config.ShellCfg{Path: "/bin/bash"})
	ssh.Delay(t, 700*time.Millisecond)
	ran := filepath.Join(t.TempDir(), "ran")
	detached := false
	res, err := f.Run(withTimeout(t, 200*time.Millisecond), Spec{Target: "web1", Command: "touch " + ran,
		Detach: func(Process) bool { detached = true; return true }})
	var ce *ConnectError
	if !errors.As(err, &ce) || !res.TimedOut || res.Remote.State != RemoteNotStarted || !strings.Contains(ce.Detail, "没有执行") {
		t.Errorf("应报没连上、没执行: %+v %v", res, err)
	}
	if detached {
		t.Error("还没开始的命令不该转后台")
	}
	p, err := f.Start(context.Background(), Spec{Target: "web1", Command: "touch " + ran, MergeStderr: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Signal(syscall.SIGTERM); err != nil || p.Fate().State != RemoteNotStarted {
		t.Errorf("还没连上的后台任务应直接取消: %+v %v", p.Fate(), err)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(ran); err == nil {
		t.Error("说没执行，之后却执行了")
	}
	if n := ssh.Connections(t); n > 2 { // 第二次可能还没连就取消了
		t.Errorf("没开始的命令不必再连回去查，得到 %d 次连接", n)
	}
}

// 标记还在路上时断开：这边没收到就没有回应，那边等不到回应就不能执行。
// 否则会说成"没有执行"，重试就跑两遍。
func TestRemoteNeverRunsWithoutReply(t *testing.T) {
	forEachShell(t, func(t *testing.T, f *Fleet, ssh *fleettest.SSH) {
		t.Parallel()
		ssh.DropStderr(t)
		ran := filepath.Join(t.TempDir(), "ran")
		spec := Spec{Target: "web1", Command: "touch " + ran, Stdin: "data\n"}
		if _, err := f.Run(withTimeout(t, 500*time.Millisecond), spec); err == nil {
			t.Error("应报没有执行")
		}
		time.Sleep(200 * time.Millisecond)
		if _, err := os.Stat(ran); err == nil {
			t.Error("没有回应过，命令却执行了")
		}
	})
}

// ssh_command 写了 -n 的，远端等不到回应，不能因此什么都跑不了。
func TestRemoteNullStdin(t *testing.T) {
	for arg, want := range map[string]bool{"-n": true, "-Tn": true, "-oStdinNull=yes": true, "-T": false, "-i/keys/n": false, "BatchMode=no": false} {
		if got := nullStdin([]string{"ssh", arg}); got != want {
			t.Errorf("nullStdin(%q) = %v", arg, got)
		}
	}
	ssh := fleettest.New(t)
	f := New(config.Fleet{SSHCommand: []string{ssh.Path, "-n"}, Hosts: []config.FleetHost{{Name: "web1"}}}, config.ShellCfg{Path: "/bin/bash"})
	if res, err := f.Run(withTimeout(t, 5*time.Second), Spec{Target: "web1", Command: "echo ok"}); err != nil || res.Stdout != "ok\n" {
		t.Errorf("应照常执行: %+v %v", res, err)
	}
}

// 连接中途断了：命令还在跑就说还在跑；255 是命令自己返回的，就照常当退出码。
func TestRemoteConnectionLost(t *testing.T) {
	ssh := fleettest.New(t)
	f := New(config.Fleet{SSHCommand: []string{ssh.Path}, Hosts: []config.FleetHost{{Name: "web1"}}}, config.ShellCfg{Path: "/bin/bash"})
	m := newMarker(t, "", 30)
	stop := func(m marker) { _ = syscall.Kill(-readPid(t, m.pid), syscall.SIGKILL) }
	defer func() { stop(m) }()
	go func() { readPid(t, m.pid); ssh.Cut(t) }()
	res, err := f.Run(context.Background(), Spec{Target: "web1", Command: m.cmd})
	if err != nil {
		t.Fatalf("命令已经开始，不能说连不上: %v", err)
	}
	if res.Remote.State != RemoteRunning || res.Remote.PID != readPid(t, m.pid) || !strings.Contains(res.Stdout, "out-before") {
		t.Errorf("应说明还在跑并保留已有输出: %+v", res)
	}

	stop(m)
	m = newMarker(t, "", 30)
	p, err := f.Start(context.Background(), Spec{Target: "web1", Command: m.cmd, MergeStderr: true})
	if err != nil {
		t.Fatal(err)
	}
	readPid(t, m.pid)
	ssh.Cut(t)
	if _, _ = p.Wait(); p.Fate().State != RemoteRunning {
		t.Errorf("后台任务同样要说明还在跑: %+v", p.Fate())
	}

	for cmd, want := range map[string]RemoteState{
		"exit 255": RemoteUntracked,
		"echo 'ssh: connect to host b port 22: Connection refused' >&2; exit 255": RemoteStopped,
	} {
		res, err := f.Run(context.Background(), Spec{Target: "web1", Command: cmd})
		if err != nil || res.ExitCode != 255 || res.Remote.State != want {
			t.Errorf("%q: 应照常返回 255，下落 %v: %+v %v", cmd, want, res, err)
		}
	}
}

// 要审批的机器没有现成授权时，不能为了查一眼再弹一次审批。
func TestRemoteKillDoesNotTriggerApproval(t *testing.T) {
	for check, want := range map[string]RemoteState{"false": RemoteUnknown, "true": RemoteStopped} {
		ssh := fleettest.New(t)
		f := New(config.Fleet{SSHCommand: []string{ssh.Path}, ApprovalCheck: check,
			Hosts: []config.FleetHost{{Name: "web1", Approval: true}}}, config.ShellCfg{Path: "/bin/bash"})
		m := newMarker(t, "", 30)
		defer func() { _ = syscall.Kill(-readPid(t, m.pid), syscall.SIGKILL) }()
		ctx, cancel := context.WithCancel(context.Background())
		go func() { readPid(t, m.pid); cancel() }()
		res, err := f.Run(ctx, Spec{Target: "web1", Command: m.cmd})
		if err != nil || res.Remote.State != want {
			t.Errorf("approval_check=%s: 下落应为 %v: %+v %v", check, want, res.Remote, err)
		}
		if n, wantN := ssh.Connections(t), map[string]int{"false": 1, "true": 2}[check]; n != wantN {
			t.Errorf("approval_check=%s: 连接次数应为 %d，得到 %d", check, wantN, n)
		}
	}
}

// 进程号已经被别的程序用了：认得出来，不误杀；普通信号照常送达。
func TestRemoteSignalIdentity(t *testing.T) {
	forEachShell(t, func(t *testing.T, f *Fleet, _ *fleettest.SSH) {
		t.Parallel()
		dir := t.TempDir()
		p, err := f.Start(context.Background(), Spec{Target: "web1", MergeStderr: true, Workdir: dir,
			Command: `trap 'echo got > usr1' USR1; echo $$ > pid; while :; do sleep 0.1; done`})
		if err != nil {
			t.Fatal(err)
		}
		pid := readPid(t, filepath.Join(dir, "pid"))
		if err := p.Signal(syscall.SIGUSR1); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "收到 USR1", func() bool { _, err := os.Stat(filepath.Join(dir, "usr1")); return err == nil })

		r := p.(*process).remote
		other := &remoteProc{ssh: r.ssh, host: r.host, begun: true, pid: r.pid, pgrp: r.pgrp, born: r.born + "1"}
		if f, _ := other.control("stop"); f.State != RemoteStopped || !alive(pid) {
			t.Errorf("启动时刻对不上的不是同一个进程，不能动它: %+v", f)
		}
		if err := p.Signal(syscall.SIGKILL); err != nil || p.Fate().State != RemoteStopped || alive(pid) {
			t.Errorf("KILL 之后应已停止: %+v %v", p.Fate(), err)
		}
	})
}

// 断线检测只加给没定制过的 ssh_command；不加 ConnectTimeout，它会掐断等审批的连接。
func TestDefaultSSHCommandKeepsAlive(t *testing.T) {
	for _, prefix := range [][]string{nil, {"ssh", "-o", "BatchMode=yes"}} {
		got := strings.Join(NewSSH(prefix, nil, nil).prefix, " ")
		if !strings.Contains(got, "ServerAliveInterval=30") || !strings.HasPrefix(got, "ssh -o BatchMode=yes") || strings.Contains(got, "ConnectTimeout") {
			t.Errorf("默认命令不对: %s", got)
		}
	}
	custom := []string{"ssh", "-F", "/etc/x", "-o", "BatchMode=yes"}
	if got := NewSSH(custom, nil, nil).prefix; strings.Join(got, " ") != strings.Join(custom, " ") {
		t.Errorf("定制过的应原样使用: %v", got)
	}
}
