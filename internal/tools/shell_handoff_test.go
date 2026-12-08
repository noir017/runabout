package tools

import (
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
)

// 前台命令超时后不杀，转成后台进程：返回进程 id 和已有输出，之后能用 shell_output 拿到后续输出。
func TestShellForegroundTimeoutHandsOff(t *testing.T) {
	d, _ := newTestDeps(t)
	t.Cleanup(d.Procs.KillAll)
	sh := &shellTool{d: d}

	out, isErr := call(t, sh, map[string]any{
		"command": "echo 第一段; echo 报错 >&2; sleep 1; echo 第二段", "timeout_ms": 300,
	})
	if isErr {
		t.Fatalf("转后台不算失败:\n%s", out)
	}
	id := procIDOf(out)
	if id == "" || !strings.Contains(out, "已转后台") || !strings.Contains(out, "shell_kill") {
		t.Fatalf("应说明已转后台并给出进程 id:\n%s", out)
	}
	if !strings.Contains(out, "第一段") || !strings.Contains(out, "报错") {
		t.Errorf("应带上截至此刻的输出（stdout 与 stderr）:\n%s", out)
	}
	p, ok := d.Procs.Get(id)
	if !ok || !p.HandedOff {
		t.Fatalf("应登记成后台进程")
	}

	out, _ = call(t, &shellOutputTool{d: d}, map[string]any{"process_id": id, "only_new": true, "wait_ms": 5000})
	if !strings.Contains(out, "第二段") || !strings.Contains(out, "exit_code=0") {
		t.Errorf("后台应跑完并拿到后续输出:\n%s", out)
	}
	if strings.Contains(out, "第一段") {
		t.Errorf("已经随转后台结果返回过的输出，only_new 不应重复交付:\n%s", out)
	}
}

// 远端命令同样支持中途转后台。
func TestShellRemoteForegroundTimeoutHandsOff(t *testing.T) {
	d, _ := newFleetDeps(t, config.Fleet{})
	t.Cleanup(d.Procs.KillAll)
	out, isErr := call(t, &shellTool{d: d}, map[string]any{
		"target": "web1", "command": "echo 远端开始; sleep 1; echo 远端结束", "timeout_ms": 300,
	})
	id := procIDOf(out)
	if isErr || id == "" || !strings.Contains(out, "[web1]") {
		t.Fatalf("远端超时也应转后台并标明机器:\n%s", out)
	}
	out, _ = call(t, &shellOutputTool{d: d}, map[string]any{"process_id": id, "wait_ms": 5000})
	if !strings.Contains(out, "远端结束") || !strings.Contains(out, "exit_code=0") {
		t.Errorf("远端后台应跑完:\n%s", out)
	}
}

// 后台进程已满时照旧杀掉，并说明原因。
func TestShellForegroundTimeoutKillsWhenFull(t *testing.T) {
	d, _ := newTestDeps(t) // 上限 4
	t.Cleanup(d.Procs.KillAll)
	sh := &shellTool{d: d}
	for i := 0; i < 4; i++ {
		if out, isErr := call(t, sh, map[string]any{"command": "sleep 30", "run_in_background": true}); isErr {
			t.Fatalf("后台启动失败: %s", out)
		}
	}
	start := time.Now()
	out, isErr := call(t, sh, map[string]any{"command": "sleep 30", "timeout_ms": 300})
	if !isErr || !strings.Contains(out, "后台进程已满") || !strings.Contains(out, "已被终止") {
		t.Fatalf("表满时应照旧终止并说明:\n%s", out)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("应被及时杀掉")
	}
	if n := len(d.Procs.List()); n != 4 {
		t.Errorf("不应多登记进程，得到 %d 个", n)
	}
}

// 转到后台的进程总运行时长仍以 max_timeout 为限；timeout 已经到上限时直接杀，不转后台。
func TestShellHandedOffRespectsMaxTimeout(t *testing.T) {
	d, _ := newTestDeps(t)
	t.Cleanup(d.Procs.KillAll)
	d.Cfg.Tools.Shell.MaxTimeout = time.Second
	sh := &shellTool{d: d}

	out, _ := call(t, sh, map[string]any{"command": "sleep 30", "timeout_ms": 300})
	id := procIDOf(out)
	if id == "" {
		t.Fatalf("应转后台:\n%s", out)
	}
	out, _ = call(t, &shellOutputTool{d: d}, map[string]any{"process_id": id, "wait_ms": 5000})
	if !strings.Contains(out, "已结束") || !strings.Contains(out, "上限") {
		t.Errorf("超过 max_timeout 应被结束并说明原因:\n%s", out)
	}

	out, isErr := call(t, sh, map[string]any{"command": "sleep 30", "timeout_ms": 1000})
	if !isErr || procIDOf(out) != "" || !strings.Contains(out, "已被终止") {
		t.Errorf("timeout 已是上限时应直接杀掉:\n%s", out)
	}
}
