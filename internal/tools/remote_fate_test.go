package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleettest"
	"github.com/noir017/runabout/internal/mcp"
)

// fateDeps 是一台经假 ssh 连接的远端机器，默认目录是空的临时目录。
func fateDeps(t *testing.T) (*Deps, *fleettest.SSH, string) {
	t.Helper()
	ssh := fleettest.New(t)
	d, _ := newFleetDepsWithSSH(t, config.Fleet{Hosts: []config.FleetHost{{Name: "web1"}}}, nil, ssh.Path)
	t.Cleanup(d.Procs.KillAll)
	return d, ssh, t.TempDir()
}

// remotePid 等远端命令写出进程号，测试结束时保证它不留下。
func remotePid(t *testing.T, dir string) int {
	t.Helper()
	pid := 0
	for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("远端命令没有启动")
		}
		data, _ := os.ReadFile(filepath.Join(dir, "pid"))
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
	}
	t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
	return pid
}

func running(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	_, after, _ := strings.Cut(string(stat), ") ")
	return err == nil && !strings.HasPrefix(after, "Z")
}

const longJob = "echo $$ > pid; echo begin; sleep 60; echo end"

func has(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("应包含 %q:\n%s", w, text)
		}
	}
}

func hasNot(t *testing.T, text string, bad ...string) {
	t.Helper()
	for _, w := range bad {
		if strings.Contains(text, w) {
			t.Errorf("不该出现 %q:\n%s", w, text)
		}
	}
}

// 超时终止：停掉了才说已被终止；连不回去时说可能还在跑，并给出远端进程号。
func TestShellRemoteTimeoutTellsTruth(t *testing.T) {
	d, ssh, dir := fateDeps(t)
	d.Cfg.Tools.Shell.BackgroundOnTimeout = false
	args := map[string]any{"target": "web1", "workdir": dir, "command": longJob, "timeout_ms": 1000}
	res := callResult(t, &shellTool{d: d}, args)
	has(t, resultText(res), "已被终止", "begin")
	hasNot(t, resultText(res), "可能还在")
	if pid := remotePid(t, dir); running(pid) {
		t.Errorf("说已被终止，进程 %d 其实还在", pid)
	}

	_ = os.Remove(filepath.Join(dir, "pid"))
	go func() { remotePid(t, dir); ssh.Down(t, true) }()
	res = callResult(t, &shellTool{d: d}, args)
	pid := remotePid(t, dir)
	has(t, resultText(res), "可能还在 [web1] 上运行", strconv.Itoa(pid), "别急着重跑")
	hasNot(t, resultText(res), "已被终止")
	if meta := res.StructuredContent.(map[string]any); meta["remote_state"] != "unknown" || meta["remote_pid"] != pid || !res.IsError {
		t.Errorf("结构化结果应带下落: %v", meta)
	}
}

// 调用方断开时同样如此。
func TestShellRemoteClientGoneTellsTruth(t *testing.T) {
	for _, down := range []bool{false, true} {
		d, ssh, dir := fateDeps(t)
		ctx, cancel := context.WithCancel(context.Background())
		go func() { remotePid(t, dir); ssh.Down(t, down); cancel() }()
		raw, _ := json.Marshal(map[string]any{"target": "web1", "workdir": dir, "command": longJob})
		res, err := (&shellTool{d: d}).Call(&mcp.CallContext{Ctx: ctx}, raw)
		if err != nil {
			t.Fatal(err)
		}
		text, pid := resultText(res), remotePid(t, dir)
		if down {
			has(t, text, "可能还在 [web1] 上运行", strconv.Itoa(pid))
			hasNot(t, text, "已被终止")
		} else {
			has(t, text, "已被终止")
			if running(pid) {
				t.Error("说已被终止，其实还在跑")
			}
		}
		if !res.Audit.ClientGone {
			t.Error("审计应记客户端断开")
		}
	}
}

// 没连上就到点的命令：不转后台，说清楚没有执行，之后也不会执行。
func TestShellRemoteNotConnectedIsNotBackgrounded(t *testing.T) {
	d, ssh, dir := fateDeps(t)
	ssh.Delay(t, 800*time.Millisecond)
	res := callResult(t, &shellTool{d: d}, map[string]any{"target": "web1", "workdir": dir, "command": longJob, "timeout_ms": 200})
	has(t, resultText(res), "连不上", "没有执行")
	hasNot(t, resultText(res), "后台", "继续运行")
	if len(d.Procs.List()) != 0 || !res.IsError {
		t.Error("不该登记成后台进程，且应报错")
	}

	res = callResult(t, &shellTool{d: d}, map[string]any{"target": "web1", "workdir": dir, "command": longJob, "run_in_background": true})
	id := map[string]any{"process_id": res.StructuredContent.(map[string]any)["process_id"]}
	has(t, resultText(callResult(t, &shellOutputTool{d: d}, id)), "还没有在远端开始执行")
	has(t, resultText(callResult(t, &shellListTool{d: d}, nil)), "connecting")
	has(t, resultText(callResult(t, &shellKillTool{d: d}, id)), "已取消，命令没有执行")
	has(t, resultText(callResult(t, &shellOutputTool{d: d}, id)), "没有在远端开始执行")
	time.Sleep(900 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "pid")); err == nil {
		t.Error("说没有执行，之后却执行了")
	}
}

// shell_kill 真的停掉远端进程；连接断了的任务要说可能还在跑，连得回去就去查、去停。
func TestShellKillRemote(t *testing.T) {
	d, ssh, dir := fateDeps(t)
	start := func() (map[string]any, int) {
		_ = os.Remove(filepath.Join(dir, "pid"))
		res := callResult(t, &shellTool{d: d}, map[string]any{"target": "web1", "workdir": dir, "command": longJob, "run_in_background": true})
		return map[string]any{"process_id": res.StructuredContent.(map[string]any)["process_id"]}, remotePid(t, dir)
	}
	id, pid := start()
	has(t, resultText(callResult(t, &shellKillTool{d: d}, id)), "进程已退出")
	if running(pid) {
		t.Error("说已退出，远端其实还在跑")
	}

	id, pid = start()
	ssh.Cut(t)
	id["wait_ms"] = 5000
	text := resultText(callResult(t, &shellOutputTool{d: d}, id))
	has(t, text, "命令还在 [web1] 上运行", strconv.Itoa(pid), "begin")
	hasNot(t, text, "已结束")
	delete(id, "wait_ms")
	has(t, resultText(callResult(t, &shellListTool{d: d}, nil)), "disconnected")
	has(t, resultText(callResult(t, &shellKillTool{d: d}, id)), "远端进程已经停止")
	if running(pid) {
		t.Error("说已停止，远端其实还在跑")
	}

	id, pid = start()
	ssh.Down(t, true)
	text = resultText(callResult(t, &shellKillTool{d: d}, id))
	has(t, text, "没能确认", "可能还在 [web1] 上运行", strconv.Itoa(pid))
	if !running(pid) {
		t.Error("前提不成立：进程应还在")
	}
	text = resultText(callResult(t, &shellKillTool{d: d}, id))
	has(t, text, "信号没有送到远端", "可能还在")
	ssh.Down(t, false)
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	has(t, resultText(callResult(t, &shellOutputTool{d: d}, id)), "已经不在远端运行")
}

// 前台命令跑到一半断线：说清楚还在跑、保留已有输出，不能说成连不上。
func TestShellRemoteConnectionLost(t *testing.T) {
	d, ssh, dir := fateDeps(t)
	go func() { remotePid(t, dir); time.Sleep(100 * time.Millisecond); ssh.Cut(t) }()
	res := callResult(t, &shellTool{d: d}, map[string]any{"target": "web1", "workdir": dir, "command": longJob})
	text := resultText(res)
	has(t, text, "连接中途断了", "命令还在 [web1] 上运行", strconv.Itoa(remotePid(t, dir)), "begin")
	hasNot(t, text, "连不上")

	// 在远端再 ssh 别处失败，不是这台机器连不上。
	res = callResult(t, &shellTool{d: d}, map[string]any{"target": "web1", "command": "echo 'ssh: connect to host b port 22: Connection refused' >&2; exit 255"})
	has(t, resultText(res), "exit=255", "不在运行")
	hasNot(t, resultText(res), "[web1] 连不上")
}
