package fleet

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
)

func shorten(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	old := *v
	*v = d
	t.Cleanup(func() { *v = old })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("等了 10 秒仍未满足：%s", what)
}

// readPid 等 file 里写出一个进程号。
func readPid(t *testing.T, file string) int {
	t.Helper()
	pid := 0
	waitFor(t, "写出进程号", func() bool {
		data, _ := os.ReadFile(file)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return pid > 0
	})
	return pid
}

// alive 报告进程是否还在跑；已经死了、只是还没被收尸的不算。
func alive(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return syscall.Kill(pid, 0) == nil
	}
	_, after, _ := strings.Cut(string(stat), ") ")
	return !strings.HasPrefix(after, "Z")
}

// `命令 &` 没重定向输出：主进程一结束就返回它的退出码和已有输出，留在后台的程序
// 之后继续输出也不会因为管道关了而死掉。
func TestRunLeavesBackgroundChildAlive(t *testing.T) {
	shorten(t, &outputGrace, 200*time.Millisecond)
	f := New(config.Fleet{}, config.ShellCfg{Path: "/bin/bash"})
	dir := t.TempDir()
	res, err := f.Run(withTimeout(t, 20*time.Second), Spec{Target: "local", Workdir: dir, Stdin: strings.Repeat("x", 1<<20), Command: `echo started
(echo $BASHPID > pid; i=0; while [ $i -lt 400 ]; do i=$((i+1)); echo tick || exit; echo $i > beat; sleep 0.05; done) &
echo done; exit 3`})
	if err != nil {
		t.Fatalf("命令执行过了，不能报启动失败: %v", err)
	}
	if res.ExitCode != 3 || !res.Lingering || res.TimedOut || !strings.Contains(res.Stdout, "started") || !strings.Contains(res.Stdout, "done") {
		t.Errorf("结果不对: %+v", res)
	}
	if res.Duration > 10*time.Second {
		t.Errorf("主进程结束后不该一直等: %s", res.Duration)
	}
	pid := readPid(t, filepath.Join(dir, "pid"))
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	beat := func() int {
		data, _ := os.ReadFile(filepath.Join(dir, "beat"))
		n, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		return n
	}
	from := beat()
	waitFor(t, "返回之后后台程序继续输出", func() bool { return beat() > from+10 })
}

// 后台任务里再用 &：子进程还在输出就算还在运行，输出接着收，结束它时子进程一起结束。
func TestStartKeepsCollectingFromBackgroundChild(t *testing.T) {
	f := New(config.Fleet{}, config.ShellCfg{Path: "/bin/bash"})
	p, err := f.Start(context.Background(), Spec{Target: "local", MergeStderr: true, Workdir: t.TempDir(),
		Command: `(while :; do echo tick; sleep 0.05; done) & exit 4`})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "主进程结束", func() bool { code, ok := p.Lingering(); return ok && code == 4 })
	from := p.Out().Total()
	waitFor(t, "输出还在增加", func() bool { return p.Out().Total() > from+20 })
	if err := p.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code, _ := p.Wait(); code != 4 {
		t.Errorf("退出码应是主进程的 4，得到 %d", code)
	}
}

// 自己另开会话的守护进程占着输出：信号够不着它，结束任务时不能一直等。
func TestSignalGivesUpOnDetachedDaemon(t *testing.T) {
	f := New(config.Fleet{}, config.ShellCfg{Path: "/bin/bash"})
	dir := t.TempDir()
	p, err := f.Start(context.Background(), Spec{Target: "local", MergeStderr: true, Workdir: dir,
		Command: `setsid sh -c 'echo $$ > pid; exec sleep 30' &`})
	if err != nil {
		t.Fatal(err)
	}
	pid := readPid(t, filepath.Join(dir, "pid"))
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	waitFor(t, "主进程结束", func() bool { _, ok := p.Lingering(); return ok })
	if err := p.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code, err := p.Wait(); code != 0 || err != nil {
		t.Errorf("应正常结束，得到 %d %v", code, err)
	}
	if !alive(pid) {
		t.Error("守护进程不该被带走")
	}
}

// 超时终止要收拾干净整组：不理 TERM 的、主进程先退了剩下的，都不能留；
// 肯收尾的给它时间收尾。
func TestTimeoutKillsWholeGroup(t *testing.T) {
	shorten(t, &killGrace, 600*time.Millisecond)
	f := New(config.Fleet{}, config.ShellCfg{Path: "/bin/bash"})
	for name, cmd := range map[string]string{
		"整组不理 TERM": `trap '' TERM; sh -c 'echo $$ > pid; sleep 60; :'; :`,
		"主进程先退":     `sh -c 'trap "" TERM; echo $$ > pid; sleep 60; :' > /dev/null 2>&1 & wait`,
		"收尾要一点时间":   `sh -c 'trap "sleep 0.2; echo ok > cleaned; exit" TERM; echo $$ > pid; while :; do sleep 0.05; done' & wait`,
	} {
		dir := t.TempDir()
		res, err := f.Run(withTimeout(t, 500*time.Millisecond), Spec{Target: "local", Command: cmd, Workdir: dir})
		if err != nil || !res.TimedOut {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
		if pid := readPid(t, filepath.Join(dir, "pid")); alive(pid) {
			t.Errorf("%s: 说已终止，进程 %d 还在", name, pid)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if _, err := os.Stat(filepath.Join(dir, "cleaned")); name == "收尾要一点时间" && err != nil {
			t.Errorf("%s: 没等它收尾就杀了", name)
		}
	}
}
