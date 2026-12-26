package fleet

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleettest"
)

// forEachShell 对每一种远端登录 shell 跑一遍 fn，机器名是 web1。
func forEachShell(t *testing.T, fn func(t *testing.T, f *Fleet, ssh *fleettest.SSH)) {
	t.Helper()
	for _, sh := range fleettest.Shells(t) {
		t.Run(sh.Name, func(t *testing.T) {
			ssh := fleettest.NewShell(t, sh)
			fn(t, New(config.Fleet{
				SSHCommand: []string{ssh.Path},
				Hosts:      []config.FleetHost{{Name: "web1"}},
			}, config.ShellCfg{Path: "/bin/bash"}), ssh)
		})
	}
}

// 进不了工作目录时，后面的命令一句都不能执行：不能只拦住第一个 ; 之前的那段，
// 否则 rm -r build 之类会落在家目录里。
func TestRemoteWorkdirMissingRunsNothing(t *testing.T) {
	forEachShell(t, func(t *testing.T, f *Fleet, _ *fleettest.SSH) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		file := filepath.Join(home, "afile")
		locked := filepath.Join(home, "locked")
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(locked, 0o600); err != nil {
			t.Fatal(err)
		}
		dirs := []string{"/no/such/dir", "~/no-such", file}
		if os.Geteuid() != 0 { // root 不受目录权限限制
			dirs = append(dirs, locked)
		}
		for _, dir := range dirs {
			// 前面那段覆盖 &&、||、换行、子 shell、此处文档各自能漏过去的写法；
			// 最后一行让整条命令以 0 结束，退出码也得靠进不去目录来决定。
			spec := Spec{Target: "web1", Workdir: dir, Env: map[string]string{"A": "1"}, Command: "echo step1; touch $HOME/ran\n" +
				"false || touch $HOME/ran\n(touch $HOME/ran)\ncat > $HOME/ran <<EOF\nx\nEOF\ntouch $HOME/ran & wait"}
			res, err := f.Run(context.Background(), spec)
			if err != nil {
				t.Fatal(err)
			}
			if res.ExitCode == 0 || res.Stdout != "" {
				t.Errorf("%s 进不去，不该执行任何命令，退出码也不能是 0: %+v", dir, res)
			}
			if dir == dirs[0] {
				p, err := f.Start(context.Background(), spec)
				if err != nil {
					t.Fatal(err)
				}
				if code, _ := p.Wait(); code == 0 || p.Out().String() != "" {
					t.Errorf("%s 进不去，后台任务也不该执行: exit=%d %q", dir, code, p.Out().String())
				}
			}
			if _, err := os.Stat(filepath.Join(home, "ran")); err == nil {
				t.Fatalf("%s 进不去，命令还是执行了", dir)
			}
		}
	})
}

// 目录正常时，~、带空格引号的目录、env、多行命令和退出码都照旧。
func TestRemoteWorkdirNormal(t *testing.T) {
	forEachShell(t, func(t *testing.T, f *Fleet, _ *fleettest.SSH) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, "it's a dir")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, workdir := range []string{dir, "~/it's a dir"} {
			res, err := f.Run(context.Background(), Spec{
				Target: "web1", Workdir: workdir, Env: map[string]string{"FOO": "a'b"},
				Command: "# 注释\npwd\necho \"$FOO\"; exit 7",
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.ExitCode != 7 || strings.TrimSpace(res.Stdout) != dir+"\na'b" {
				t.Errorf("workdir=%s: exit=%d stdout=%q stderr=%q", workdir, res.ExitCode, res.Stdout, res.Stderr)
			}
		}
	})
}

// 本机进不去工作目录时进程根本起不来。
func TestLocalWorkdirMissingRunsNothing(t *testing.T) {
	f := New(config.Fleet{}, config.ShellCfg{Path: "/bin/bash"})
	ran := filepath.Join(t.TempDir(), "ran")
	spec := Spec{Target: "local", Command: "false; touch " + ran, Workdir: "/no/such/dir"}
	if res, err := f.Run(context.Background(), spec); err == nil {
		t.Errorf("应报错: %+v", res)
	}
	if _, err := f.Start(context.Background(), spec); err == nil {
		t.Error("后台启动应报错")
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("命令还是执行了")
	}
}
