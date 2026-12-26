package fleet

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
)

// stubSSH 是一个假 ssh：把最后一个参数当作远端命令，用本地 sh 执行。
func stubSSH(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "stub-ssh")
	script := `#!/bin/sh
if [ -n "$STUB_LOG" ]; then printf '%s\n' "$*" >> "$STUB_LOG"; fi
for last; do :; done
exec sh -c "$last"
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func newTestFleet(t *testing.T, hosts ...config.FleetHost) (*Fleet, string) {
	t.Helper()
	stub := stubSSH(t)
	cfg := config.Fleet{
		SSHCommand:   []string{stub},
		ProbeTimeout: 2 * time.Second,
		Hosts:        hosts,
	}
	return New(cfg, config.ShellCfg{Path: "/bin/bash"}), stub
}

func TestBuildRemoteCommand(t *testing.T) {
	got, err := BuildRemoteCommand(Spec{
		Command: "echo hi",
		Workdir: "/srv/app data",
		Env:     map[string]string{"FOO": "a'b", "BAR": "2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `export BAR='2' FOO='a'\''b'; cd -- '/srv/app data' || exit 1` + "\necho hi"
	if got != want {
		t.Errorf("远端命令拼装不对:\n得到 %s\n期望 %s", got, want)
	}
}

func TestBuildRemoteCommandExpandsHome(t *testing.T) {
	got, err := BuildRemoteCommand(Spec{Command: "pwd", Workdir: "~/work"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, `cd -- "$HOME"/'work' || exit 1`) {
		t.Errorf("~ 应交给远端 shell 展开: %s", got)
	}
	if _, err := BuildRemoteCommand(Spec{Command: "x", Env: map[string]string{"1BAD": "x"}}); err == nil {
		t.Error("非法环境变量名应报错")
	}
}

func TestLocalRun(t *testing.T) {
	f := New(config.Fleet{}, config.ShellCfg{Path: "/bin/bash"})
	dir := t.TempDir()
	res, err := f.Run(context.Background(), Spec{
		Target: "local", Command: "pwd; echo err >&2; exit 3", Workdir: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 {
		t.Errorf("退出码应为 3，得到 %d", res.ExitCode)
	}
	if !strings.Contains(res.Stdout, dir) || !strings.Contains(res.Stderr, "err") {
		t.Errorf("stdout/stderr 不对: %q / %q", res.Stdout, res.Stderr)
	}

	ctx := withTimeout(t, 200*time.Millisecond)
	res, err = f.Run(ctx, Spec{Target: "local", Command: "sleep 5", Workdir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut {
		t.Errorf("超时标记缺失: %+v", res)
	}
}

func withTimeout(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestSSHStubRun(t *testing.T) {
	f, _ := newTestFleet(t, config.FleetHost{Name: "web1", SSH: "web1"})
	res, err := f.Run(context.Background(), Spec{
		Target: "web1", Command: "echo remote; echo $FOO", Env: map[string]string{"FOO": "bar"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "remote") || !strings.Contains(res.Stdout, "bar") {
		t.Errorf("远端执行结果不对: %+v", res)
	}
}

func TestSSHConnectError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad-ssh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho 'ssh: connect to host web1 port 22: Connection refused' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := New(config.Fleet{
		SSHCommand: []string{path},
		Hosts:      []config.FleetHost{{Name: "web1"}},
	}, config.ShellCfg{Path: "/bin/bash"})
	_, err := f.Run(context.Background(), Spec{Target: "web1", Command: "true"})
	var ce *ConnectError
	if !errors.As(err, &ce) {
		t.Fatalf("应识别为连接失败，得到 %v", err)
	}
	if !strings.Contains(ce.Detail, "Connection refused") {
		t.Errorf("连接错误详情不对: %q", ce.Detail)
	}
}

func TestRemoteFS(t *testing.T) {
	f, _ := newTestFleet(t, config.FleetHost{Name: "web1"})
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("old\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	fsys := &RemoteFS{Runner: f, Target: "web1", MaxBytes: 1 << 20}
	st, err := fsys.Stat(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size != 4 || st.IsDir {
		t.Errorf("Stat 结果不对: %+v", st)
	}
	if err := fsys.Replace(context.Background(), path, []byte("old\n"), []byte("new content\n")); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := fsys.ReadFile(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new content\n" {
		t.Errorf("读回内容不对: %q", data)
	}
	if got := after.Mode().Perm(); got != 0o640 {
		t.Errorf("应保留原权限，得到 %o", got)
	}

	newPath := filepath.Join(dir, "sub", "new.txt")
	if err := fsys.MkdirAll(context.Background(), filepath.Dir(newPath)); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Create(context.Background(), newPath, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Remove(context.Background(), newPath, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(newPath); !os.IsNotExist(err) {
		t.Error("Remove 没删掉文件")
	}
}

func TestRemoteFSReadLimit(t *testing.T) {
	f, _ := newTestFleet(t, config.FleetHost{Name: "web1"})
	dir := t.TempDir()
	path := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(path, []byte(strings.Repeat("a", 4096)), 0o644); err != nil {
		t.Fatal(err)
	}
	fsys := &RemoteFS{Runner: f, Target: "web1", MaxBytes: 1024}
	if _, err := fsys.ReadFile(context.Background(), path); err == nil {
		t.Error("超过 MaxBytes 应报错")
	}
}

// probeRunner 记录每次执行的 Spec，不真正跑命令。
type probeRunner struct{ specs []Spec }

func (p *probeRunner) Run(_ context.Context, spec Spec) (Result, error) {
	p.specs = append(p.specs, spec)
	return Result{}, nil
}

func (p *probeRunner) Start(context.Context, Spec) (Process, error) {
	return nil, errors.New("unused")
}

// 读文件内容必须走二进制模式，不能依赖文本模式的 UTF-8 对齐。
func TestRemoteFSReadsInBinaryMode(t *testing.T) {
	p := &probeRunner{}
	fsys := &RemoteFS{Runner: p, Target: "web1", MaxBytes: 1 << 20}
	if _, err := fsys.ReadFile(context.Background(), "/tmp/data.bin"); err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.ReadHead(context.Background(), "/tmp/data.bin", 512); err != nil {
		t.Fatal(err)
	}
	if len(p.specs) != 2 {
		t.Fatalf("应发起两次读取，得到 %d", len(p.specs))
	}
	for i, spec := range p.specs {
		if !spec.Binary {
			t.Errorf("第 %d 次读取没有使用二进制模式: %+v", i+1, spec)
		}
	}
}

func TestSSHPassesShellEnvToLocalProcess(t *testing.T) {
	stub := stubSSH(t)
	logFile := filepath.Join(t.TempDir(), "log")
	f := New(config.Fleet{
		SSHCommand: []string{stub},
		Hosts:      []config.FleetHost{{Name: "web1"}},
	}, config.ShellCfg{Path: "/bin/bash", Env: map[string]string{"STUB_LOG": logFile}})
	if _, err := f.Run(context.Background(), Spec{Target: "web1", Command: "true"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("tools.shell.env 没传给本地 ssh 进程: %v", err)
	}
	if !strings.Contains(string(data), "-- web1") {
		t.Errorf("ssh 参数应在主机名前加 --: %q", data)
	}
	if !strings.Contains(string(data), "true") {
		t.Errorf("桩脚本没收到远端命令: %q", data)
	}
}

// 从 runabout 自身环境继承来的会话令牌不能传给子进程；显式配置和调用方传入的照常生效。
func TestChildEnvStripsInheritedPrefixes(t *testing.T) {
	t.Setenv("RBTEST_SESS_TOKEN", "leaked")
	t.Setenv("RBTEST_KEEP", "kept")
	stub := stubSSH(t)
	f := New(config.Fleet{
		SSHCommand:    []string{stub},
		Hosts:         []config.FleetHost{{Name: "web1"}},
		ApprovalCheck: `test -z "$RBTEST_SESS_TOKEN"`,
	}, config.ShellCfg{
		Path:             "/bin/bash",
		Env:              map[string]string{"RBTEST_SESS_CONFIGURED": "cfg"},
		EnvStripPrefixes: []string{"RBTEST_SESS_"},
	})
	// 本机命令与 ssh 本地进程（桩脚本在本机执行远端命令，继承的就是 ssh 进程的环境）。
	for _, target := range []string{"local", "web1"} {
		res, err := f.Run(context.Background(), Spec{
			Target: target, Command: "env", Env: map[string]string{"RBTEST_SESS_CALLER": "caller"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(res.Stdout, "RBTEST_SESS_TOKEN") {
			t.Errorf("[%s] 继承来的会话令牌不应传给子进程:\n%s", target, res.Stdout)
		}
		for _, want := range []string{"RBTEST_KEEP=kept", "RBTEST_SESS_CONFIGURED=cfg"} {
			if !strings.Contains(res.Stdout, want) {
				t.Errorf("[%s] 应保留 %s:\n%s", target, want, res.Stdout)
			}
		}
		if target == "local" && !strings.Contains(res.Stdout, "RBTEST_SESS_CALLER=caller") {
			t.Errorf("调用方显式传入的 env 应保留:\n%s", res.Stdout)
		}
	}
	if !f.ApprovalAllowed(context.Background(), "web1") {
		t.Error("approval_check 也不应继承被剔除的变量")
	}
}

func TestApprovalCheck(t *testing.T) {
	dir := t.TempDir()
	flag := filepath.Join(dir, "ok")
	f := New(config.Fleet{
		ApprovalCheck: "test -f " + flag,
		Hosts:         []config.FleetHost{{Name: "nas", Approval: true}},
	}, config.ShellCfg{Path: "/bin/bash"})
	if f.ApprovalAllowed(context.Background(), "nas") {
		t.Error("标记文件不存在时不应视为已授权")
	}
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !f.ApprovalAllowed(context.Background(), "nas") {
		t.Error("标记文件存在时应视为已授权")
	}
}

func TestFleetExposeLocalFalse(t *testing.T) {
	noLocal := false

	t.Run("单远端机且无 default_target", func(t *testing.T) {
		f := New(config.Fleet{
			ExposeLocal: &noLocal,
			Hosts:       []config.FleetHost{{Name: "web1"}},
		}, config.ShellCfg{Path: "/bin/bash"})
		if !f.Enabled() {
			t.Fatal("只有一台远端机且关闭 local 时，Enabled 仍应为 true")
		}
		if f.ExposeLocal() {
			t.Fatal("ExposeLocal 应为 false")
		}
		if f.DefaultTarget() != "" {
			t.Fatalf("DefaultTarget 应为空，实际 %q", f.DefaultTarget())
		}
		if len(f.Hosts()) != 1 || f.Hosts()[0].Name != "web1" {
			t.Fatalf("Hosts 不应包含 local: %+v", f.Hosts())
		}
		if _, ok := f.Lookup("local"); ok {
			t.Error("关闭 local 后不应查到 local")
		}
		if _, ok := f.Lookup(""); ok {
			t.Error("无 default_target 时空 target 不应命中")
		}
	})

	t.Run("带 default_target 缺省命中远端", func(t *testing.T) {
		f := New(config.Fleet{
			ExposeLocal:   &noLocal,
			DefaultTarget: "web1",
			Hosts:         []config.FleetHost{{Name: "web1"}, {Name: "web2"}},
		}, config.ShellCfg{Path: "/bin/bash"})
		h, ok := f.Lookup("")
		if !ok || h.Name != "web1" {
			t.Fatalf("空 target 应命中默认远端 web1，得到 ok=%v host=%+v", ok, h)
		}
	})
}

// writeCountingSSH 写一个记录调用次数的假 ssh 脚本，供重试边界单测使用。
func writeCountingSSH(t *testing.T, body string) (scriptPath, countFile string) {
	t.Helper()
	dir := t.TempDir()
	countFile = filepath.Join(dir, "attempts")
	scriptPath = filepath.Join(dir, "fake-ssh")
	script := "#!/bin/sh\n" +
		"n=0\n" +
		"if [ -f " + Quote(countFile) + " ]; then n=$(cat " + Quote(countFile) + "); fi\n" +
		"n=$((n + 1))\n" +
		"printf '%d' \"$n\" > " + Quote(countFile) + "\n" +
		body + "\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return scriptPath, countFile
}

func readAttemptCount(t *testing.T, countFile string) int {
	t.Helper()
	data, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("读取调用次数失败: %v", err)
	}
	var n int
	for _, b := range strings.TrimSpace(string(data)) {
		n = n*10 + int(b-'0')
	}
	return n
}

func TestSSHRetryTransientKeyRaceSucceeds(t *testing.T) {
	script, countFile := writeCountingSSH(t, `
if [ "$n" -eq 1 ]; then
  echo 'identity_sign: private key /tmp/test-key contents do not match public' >&2
  echo 'user@web1: Permission denied (publickey).' >&2
  exit 255
fi
for last; do :; done
exec sh -c "$last"
`)
	s := NewSSH([]string{script}, nil, nil)
	s.keyRaceBackoffs = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}

	res, err := s.Run(context.Background(), Spec{
		SSH:     "web1",
		Command: "cat",
		Stdin:   "payload-preserved",
	})
	if err != nil {
		t.Fatalf("第 2 次应重试成功，得到错误: %v", err)
	}
	if res.ExitCode != 0 || res.Stdout != "payload-preserved" {
		t.Errorf("重试后结果异常: %+v", res)
	}
	if got := readAttemptCount(t, countFile); got != 2 {
		t.Errorf("应调用 2 次，实际 %d 次", got)
	}
}

func TestSSHRetryTransientKeyRaceExhausted(t *testing.T) {
	script, countFile := writeCountingSSH(t, `
echo 'identity_sign: private key /tmp/test-key contents do not match public' >&2
echo 'user@web1: Permission denied (publickey).' >&2
exit 255
`)
	s := NewSSH([]string{script}, nil, nil)
	s.keyRaceBackoffs = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}

	_, err := s.Run(context.Background(), Spec{SSH: "web1", Command: "true"})
	var ce *ConnectError
	if !errors.As(err, &ce) {
		t.Fatalf("重试耗尽后应返回 ConnectError，得到: %v", err)
	}
	if got := readAttemptCount(t, countFile); got != 3 {
		t.Errorf("首次 + 2 次重试共应调用 3 次，实际 %d 次", got)
	}
}

func TestSSHRetryBoundaries(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		wantConnect bool
	}{
		{
			name:        "普通 Permission denied 不重试",
			body:        `echo 'user@web1: Permission denied (publickey).' >&2; exit 255`,
			wantConnect: true,
		},
		{
			name:        "连接被拒不重试",
			body:        `echo 'ssh: connect to host web1 port 22: Connection refused' >&2; exit 255`,
			wantConnect: true,
		},
		{
			name:        "已有 stdout 输出后中断严禁重试",
			body:        `echo 'already-started'; echo 'identity_sign: private key /tmp/test-key contents do not match public' >&2; echo 'user@web1: Permission denied (publickey).' >&2; exit 255`,
			wantConnect: true,
		},
		{
			name:        "未报认证失败的远端 255 退出码严禁重试",
			body:        `echo 'identity_sign: private key /tmp/test-key contents do not match public' >&2; exit 255`,
			wantConnect: false,
		},
		{
			name:        "远端非 255 退出码严禁重试",
			body:        `echo 'identity_sign: private key /tmp/test-key contents do not match public' >&2; echo 'user@web1: Permission denied (publickey).' >&2; exit 1`,
			wantConnect: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script, countFile := writeCountingSSH(t, tc.body)
			s := NewSSH([]string{script}, nil, nil)
			s.keyRaceBackoffs = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}

			_, err := s.Run(context.Background(), Spec{SSH: "web1", Command: "non-idempotent-cmd"})
			var ce *ConnectError
			gotConnect := errors.As(err, &ce)
			if gotConnect != tc.wantConnect {
				t.Errorf("ConnectError 判定不符: got=%v want=%v (err=%v)", gotConnect, tc.wantConnect, err)
			}
			if got := readAttemptCount(t, countFile); got != 1 {
				t.Errorf("该场景严禁重试，期望调用 1 次，实际 %d 次", got)
			}
		})
	}
}

func TestSSHRetryStopsOnContextCancel(t *testing.T) {
	script, countFile := writeCountingSSH(t, `
echo 'identity_sign: private key /tmp/test-key contents do not match public' >&2
echo 'user@web1: Permission denied (publickey).' >&2
exit 255
`)
	s := NewSSH([]string{script}, nil, nil)
	s.keyRaceBackoffs = []time.Duration{5 * time.Second, 5 * time.Second}

	ctx := withTimeout(t, 80*time.Millisecond)
	start := time.Now()
	res, err := s.Run(ctx, Spec{SSH: "web1", Command: "true"})
	elapsed := time.Since(start)

	var ce *ConnectError
	if !errors.As(err, &ce) {
		t.Fatalf("退避期超时应返回 ConnectError，得到: %v", err)
	}
	if !res.TimedOut {
		t.Errorf("退避期超时应设置 TimedOut=true: %+v", res)
	}
	if elapsed >= time.Second {
		t.Errorf("退避期应随 ctx 立即中止，实际耗时 %v", elapsed)
	}
	if got := readAttemptCount(t, countFile); got != 1 {
		t.Errorf("退避期被取消不应发起第 2 次调用，实际 %d 次", got)
	}
}

// 写之前核对：内容已经不是读到时的样子，就报冲突，不动文件。
func TestReplaceDetectsConflict(t *testing.T) {
	f, _ := newTestFleet(t, config.FleetHost{Name: "web1"})
	for name, fsys := range map[string]FS{"local": LocalFS{}, "remote": &RemoteFS{Runner: f, Target: "web1"}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "it's 一份.txt")
			if err := os.WriteFile(path, []byte("别人改过的"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := fsys.Replace(context.Background(), path, []byte("读到的"), []byte("要写的")); !errors.Is(err, ErrConflict) {
				t.Errorf("应报冲突，得到 %v", err)
			}
			if data, _ := os.ReadFile(path); string(data) != "别人改过的" {
				t.Errorf("冲突时不该动文件: %q", data)
			}
			if err := fsys.Replace(context.Background(), path, []byte("别人改过的"), []byte("要写的")); err != nil {
				t.Fatal(err)
			}
			if data, _ := os.ReadFile(path); string(data) != "要写的" {
				t.Errorf("内容不对: %q", data)
			}
			if es, _ := os.ReadDir(dir); len(es) != 1 {
				t.Errorf("留下了临时文件: %v", es)
			}
		})
	}
}

// 改名：目标的权限跟着原文件走，已有同名文件时不盖掉，出错时原处不变。
func TestMoveKeepsModeAndNeverOverwrites(t *testing.T) {
	f, _ := newTestFleet(t, config.FleetHost{Name: "web1"})
	ctx := context.Background()
	for name, fsys := range map[string]FS{"local": LocalFS{}, "remote": &RemoteFS{Runner: f, Target: "web1"}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
			for _, mode := range []os.FileMode{0o700, 0o600, 0o644} {
				if err := os.WriteFile(src, []byte("old"), mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(src, mode); err != nil {
					t.Fatal(err)
				}
				if err := fsys.Move(ctx, src, dst, []byte("old"), []byte("new")); err != nil {
					t.Fatal(err)
				}
				st, err := os.Stat(dst)
				if err != nil {
					t.Fatal(err)
				}
				if st.Mode().Perm() != mode {
					t.Errorf("权限从 %o 变成了 %o", mode, st.Mode().Perm())
				}
				if data, _ := os.ReadFile(dst); string(data) != "new" {
					t.Errorf("内容不对: %q", data)
				}
				if es, _ := os.ReadDir(dir); len(es) != 1 {
					t.Errorf("应只剩新文件: %v", es)
				}
				if err := os.Remove(dst); err != nil {
					t.Fatal(err)
				}
			}

			if err := os.WriteFile(src, []byte("old"), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, occupy := range []func() error{
				func() error { return os.WriteFile(dst, []byte("别人的"), 0o644) },
				func() error { return os.Symlink("/nonexistent-target", dst) }, // 悬空软链也算占着名字
			} {
				if err := occupy(); err != nil {
					t.Fatal(err)
				}
				if err := fsys.Move(ctx, src, dst, []byte("old"), []byte("new")); !errors.Is(err, ErrExist) {
					t.Errorf("目标已存在应返回 ErrExist，得到 %v", err)
				}
				if err := fsys.Create(ctx, dst, []byte("new")); !errors.Is(err, ErrExist) {
					t.Errorf("新建到已有路径应返回 ErrExist，得到 %v", err)
				}
				if err := os.Remove(dst); err != nil {
					t.Fatal(err)
				}
			}
			if err := fsys.Move(ctx, src, dst, []byte("别的内容"), []byte("new")); !errors.Is(err, ErrConflict) {
				t.Errorf("原文件变了应返回 ErrConflict，得到 %v", err)
			}
			if data, _ := os.ReadFile(src); string(data) != "old" {
				t.Errorf("失败时原文件不该动: %q", data)
			}
			if es, _ := os.ReadDir(dir); len(es) != 1 {
				t.Errorf("失败时不该留下别的文件: %v", es)
			}
		})
	}
}

// fakeProc 造一份 /proc：自己看到的挂载表，和另一个进程（容器）看到的。
func fakeProc(t *testing.T, self, other string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"self": self, "123": other} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "mountinfo"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := procDir
	procDir = dir
	t.Cleanup(func() { procDir = old })
}

// 单独挂进容器的文件认的是 inode，改名替换后容器里还是旧内容：拒绝，并说出挂在哪。
func TestReplaceRefusesFileMountedAlone(t *testing.T) {
	f, _ := newTestFleet(t, config.FleetHost{Name: "web1"})
	for name, fsys := range map[string]FS{"local": LocalFS{}, "remote": &RemoteFS{Runner: f, Target: "web1"}} {
		t.Run(name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "my app.conf")
			esc := strings.ReplaceAll(path, " ", `\040`)
			sub := strings.TrimPrefix(esc, dir)
			// 分别是：整个根分区、单独的分区、btrfs 子卷。
			for _, m := range []struct{ self, root string }{
				{"1 0 8:1 / / rw - ext4 /dev/sda1 rw", esc},
				{"1 0 8:1 / / rw - ext4 /dev/sda1 rw\n2 1 8:2 / " + dir + " rw - ext4 /dev/sdb1 rw", sub},
				{"1 0 0:9 /@ / rw - btrfs /dev/sda1 rw\n2 1 0:9 /@data " + dir + " rw - btrfs /dev/sda1 rw", "/@data" + sub},
			} {
				lines := strings.Split(m.self, "\n")
				dev := strings.Fields(lines[len(lines)-1])[2]
				if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
					t.Fatal(err)
				}
				fakeProc(t, m.self+"\n", "7 6 0:50 / / rw - overlay overlay rw\n8 7 "+dev+" "+m.root+" /etc/app.conf rw - ext4 /dev/x rw\n")
				err := fsys.Replace(context.Background(), path, []byte("old"), []byte("new"))
				if err == nil || !strings.Contains(err.Error(), "/etc/app.conf") {
					t.Errorf("应拒绝并说出挂载点，得到 %v", err)
				}
				if data, _ := os.ReadFile(path); string(data) != "old" {
					t.Errorf("拒绝时不该动文件: %q", data)
				}

				// 挂进去的是整个目录、或别的分区上同名的文件：照常替换。
				fakeProc(t, m.self+"\n", "8 7 "+dev+" "+strings.TrimSuffix(m.root, "/my\\040app.conf")+"/ /etc/app rw - ext4 /dev/x rw\n9 7 8:77 "+m.root+" /etc/x rw - ext4 /dev/x rw\n")
				if err := fsys.Replace(context.Background(), path, []byte("old"), []byte("new")); err != nil {
					t.Errorf("目录挂载不受影响，得到 %v", err)
				}
			}
		})
	}
}

// 本机改文件之后属主、属组和权限都不变；保不住就拒绝，不悄悄换成自己的。
func TestLocalReplaceKeepsOwner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x")
	groups, _ := os.Getgroups()
	gid := -1
	for _, g := range groups {
		if g != os.Getegid() {
			gid = g
		}
	}
	if gid < 0 {
		t.Skip("当前用户没有第二个组")
	}
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Chown(path, -1, gid), os.Chmod(path, 0o750|os.ModeSetgid)); err != nil {
		t.Skipf("改不了属组: %v", err)
	}
	if err := (LocalFS{}).Replace(context.Background(), path, []byte("old"), []byte("new")); err != nil {
		t.Fatal(err)
	}
	if err := (LocalFS{}).Move(context.Background(), path, path+"2", []byte("new"), []byte("newer")); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path + "2")
	if err != nil {
		t.Fatal(err)
	}
	if got := int(st.Sys().(*syscall.Stat_t).Gid); got != gid {
		t.Errorf("属组从 %d 变成了 %d", gid, got)
	}
	if st.Mode() != 0o750|os.ModeSetgid {
		t.Errorf("权限变成了 %v", st.Mode())
	}

	if os.Geteuid() == 0 {
		return
	}
	root, err := os.Stat("/etc/passwd")
	if err != nil {
		t.Skip(err)
	}
	var refused *RefusedError
	if _, err := stageLike(dir, []byte("x"), "/etc/passwd", root); !errors.As(err, &refused) {
		t.Errorf("保不住属主时应拒绝，得到 %v", err)
	}
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Errorf("拒绝时留下了临时文件: %v", es)
	}
}

// 本机写到一半写不下去（用限制文件大小代替磁盘满）：原文件不变，不留临时文件。
// 限制会波及整个进程，所以在子进程里跑。
func TestLocalWriteWhenDiskFull(t *testing.T) {
	if os.Getenv("TEST_DISK_FULL") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLocalWriteWhenDiskFull$", "-test.v")
		cmd.Env = append(os.Environ(), "TEST_DISK_FULL=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	ctx, dir := context.Background(), t.TempDir()
	path := filepath.Join(dir, "x")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 4096, Max: 4096}); err != nil {
		t.Skip(err)
	}
	big := bytes.Repeat([]byte("x"), 15000)
	for name, err := range map[string]error{
		"Replace": LocalFS{}.Replace(ctx, path, []byte("old"), big),
		"Create":  LocalFS{}.Create(ctx, path+"2", big),
		"Move":    LocalFS{}.Move(ctx, path, path+"3", []byte("old"), big),
	} {
		if err == nil {
			t.Errorf("%s 应报错", name)
		}
	}
	if data, _ := os.ReadFile(path); string(data) != "old" {
		t.Errorf("原文件变了，剩 %d 字节", len(data))
	}
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Errorf("留下了别的文件: %v", es)
	}
}
