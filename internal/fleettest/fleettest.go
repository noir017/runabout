// Package fleettest 提供测试用的假 ssh：不连网，用本机的 sh 执行"远端命令"。
//
// 和 sshd 一样，远端命令有自己的会话，输出经由假 ssh 转发：杀掉假 ssh 只是断开连接，
// 命令照样跑完。只给测试导入：导入它的测试程序会被假 ssh 当成自己的可执行文件再次启动。
package fleettest

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const envDir = "RUNABOUT_FAKE_SSH_DIR"

func init() {
	if dir := os.Getenv(envDir); dir != "" {
		os.Exit(fakeSSH(dir, os.Args[1:]))
	}
}

// SSH 是一个假 ssh。
type SSH struct {
	Path string // 放进 fleet.ssh_command 的可执行文件
	dir  string
}

// Shell 是远端登录 shell 的一种。
type Shell struct {
	Name string
	Argv []string // 登录 shell，后面接 -c 命令
	Path string   // 远端的 PATH，空表示沿用本机的
}

// Shells 返回本机上能用来当远端登录 shell 的几种：sh、bash，以及 busybox ash
// （PATH 里只有 busybox 自带的命令，没装 busybox 就没有这一种）。
func Shells(t testing.TB) []Shell {
	t.Helper()
	var out []Shell
	seen := map[string]bool{}
	for _, name := range []string{"dash", "bash", "sh"} {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		// sh 多半就是前两个之一，同一个程序不必测两遍。
		if real, err := filepath.EvalSymlinks(p); err == nil && !seen[real] {
			seen[real] = true
			out = append(out, Shell{Name: name, Argv: []string{p}})
		}
	}
	if bb, err := exec.LookPath("busybox"); err == nil {
		dir := t.TempDir()
		if msg, err := exec.Command(bb, "--install", "-s", dir).CombinedOutput(); err != nil {
			t.Fatalf("busybox --install: %v %s", err, msg)
		}
		out = append(out, Shell{Name: "busybox", Argv: []string{filepath.Join(dir, "ash")}, Path: dir})
	}
	return out
}

// New 建一个假 ssh，远端登录 shell 是 sh。
func New(t testing.TB) *SSH { return NewShell(t, Shell{Argv: []string{"/bin/sh"}}) }

// NewShell 建一个假 ssh，远端登录 shell 是 sh 指定的那种。
func NewShell(t testing.TB, sh Shell) *SSH {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	s := &SSH{Path: filepath.Join(dir, "ssh"), dir: dir}
	script := fmt.Sprintf("#!/bin/sh\n%s='%s' exec '%s' \"$@\"\n", envDir, dir, self)
	if err := os.WriteFile(s.Path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s.set(t, "shell", strings.Join(sh.Argv, "\n"))
	s.set(t, "path", sh.Path)
	return s
}

func (s *SSH) set(t testing.TB, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte(value), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Delay 让之后的连接过 d 才连上。
func (s *SSH) Delay(t testing.TB, d time.Duration) { s.set(t, "delay", d.String()) }

// Hang 让之后的连接一直卡着（on 为 false 时恢复）。
func (s *SSH) Hang(t testing.TB, on bool) { s.toggle(t, "hang", on) }

// Down 让之后的连接立刻失败。
func (s *SSH) Down(t testing.TB, on bool) { s.toggle(t, "down", on) }

// Cut 断开正在进行的连接：假 ssh 报连接中断并以 255 退出，远端命令照跑。之后新建的连接不受影响。
func (s *SSH) Cut(t testing.TB) { s.set(t, "cut", strconv.FormatInt(time.Now().UnixNano(), 10)) }

// DropStderr 让远端的标准错误到不了这边，像是还在路上。
func (s *SSH) DropStderr(t testing.TB) { s.set(t, "drop", "1") }

// SharedGroup 让远端命令像在 dropbear 上那样，不是自己进程组的组长，和整条连接同组。
func (s *SSH) SharedGroup(t testing.TB) { s.set(t, "shared", "1") }

func (s *SSH) toggle(t testing.TB, name string, on bool) {
	t.Helper()
	if on {
		s.set(t, name, "1")
	} else if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// Connections 返回到目前为止发起过几次连接。
func (s *SSH) Connections(t testing.TB) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.dir, "log"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func fakeSSH(dir string, args []string) int {
	began := time.Now().UnixNano()
	has := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }

	if f, err := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		fmt.Fprintln(f, "connect")
		f.Close()
	}
	if has("down") {
		fmt.Fprintln(os.Stderr, "ssh: connect to host remote port 22: Connection timed out")
		return 255
	}
	for has("hang") {
		time.Sleep(20 * time.Millisecond)
	}
	if d, err := time.ParseDuration(read("delay")); err == nil {
		time.Sleep(d)
	}

	argv := append(strings.Split(read("shell"), "\n"), "-c", args[len(args)-1])
	if has("shared") {
		argv = append([]string{"/bin/sh", "-c", `"$@"; exit $?`, "session"}, argv...)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, envDir+"=") && !(strings.HasPrefix(kv, "PATH=") && read("path") != "") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if p := read("path"); p != "" {
		cmd.Env = append(cmd.Env, "PATH="+p)
	}
	stdin, err1 := cmd.StdinPipe()
	stdout, err2 := cmd.StdoutPipe()
	stderr, err3 := cmd.StderrPipe()
	if err := errors.Join(err1, err2, err3, cmd.Start()); err != nil {
		fmt.Fprintln(os.Stderr, "fake ssh:", err)
		return 255
	}
	go func() {
		_, _ = io.Copy(stdin, os.Stdin)
		_ = stdin.Close()
	}()
	done := make(chan int, 1)
	go func() {
		// 和真 ssh 一样，输出管道都关了才算结束。
		errDone := make(chan struct{})
		go func() {
			to := io.Writer(os.Stderr)
			if has("drop") {
				to = io.Discard
			}
			_, _ = io.Copy(to, stderr)
			close(errDone)
		}()
		_, _ = io.Copy(os.Stdout, stdout)
		<-errDone
		_ = cmd.Wait()
		if code := cmd.ProcessState.ExitCode(); code >= 0 {
			done <- code
		} else {
			done <- 255 // 远端命令死于信号时，ssh 返回 255
		}
	}()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case code := <-done:
			return code
		case <-tick.C:
			if at, err := strconv.ParseInt(read("cut"), 10, 64); err == nil && at > began {
				fmt.Fprintln(os.Stderr, "Connection to remote closed by remote host.")
				return 255
			}
		}
	}
}
