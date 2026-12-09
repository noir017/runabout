package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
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

// 调用方断开（cc.Ctx 被取消）不是超时：不转后台，命令终止，审计标为客户端断开而不是非零退出。
func TestShellClientGoneIsNotExitCode(t *testing.T) {
	d, _ := newTestDeps(t)
	t.Cleanup(d.Procs.KillAll)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	raw, _ := json.Marshal(map[string]any{"command": "sleep 5", "timeout_ms": 60000})
	start := time.Now()
	res, err := (&shellTool{d: d}).Call(&mcp.CallContext{Ctx: ctx, Principal: mcp.Principal{Subject: "tester"}}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 4*time.Second {
		t.Error("断开后命令应及时终止")
	}
	if !res.IsError || !strings.Contains(res.Content[0].Text, "断开") {
		t.Errorf("应说明是调用方断开: %+v", res.Content)
	}
	if res.Audit == nil || !res.Audit.ClientGone || res.Audit.ExitCode != nil || res.Audit.Backgrounded {
		t.Errorf("审计应标客户端断开、不记退出码: %+v", res.Audit)
	}
	if n := len(d.Procs.List()); n != 0 {
		t.Errorf("断开不应转后台，得到 %d 个后台进程", n)
	}
}

// 工具说明要提醒长命令直接走后台，超时说明与实际行为（转后台、总时长上限）一致。
func TestShellDescriptionMentionsBackgroundForLongCommands(t *testing.T) {
	d, _ := newTestDeps(t)
	desc := (&shellTool{d: d}).Definition().Description
	if !strings.Contains(desc, "预计超过 4 分钟的命令") || !strings.Contains(desc, "run_in_background") {
		t.Errorf("说明里应提示长命令用 run_in_background:\n%s", desc)
	}
	if !strings.Contains(desc, "自动转为后台进程") || !strings.Contains(desc, "总时长仍以") {
		t.Errorf("说明里应写明超时转后台及总时长上限:\n%s", desc)
	}

	d.Cfg.Tools.Shell.BackgroundOnTimeout = false
	desc = (&shellTool{d: d}).Definition().Description
	if strings.Contains(desc, "自动转为后台进程") || !strings.Contains(desc, "超时会连同子进程一起杀掉") {
		t.Errorf("关掉转后台后说明应回到超时即杀:\n%s", desc)
	}
	if !strings.Contains(desc, "预计超过 4 分钟的命令") {
		t.Errorf("关掉转后台后仍应提示长命令用 run_in_background:\n%s", desc)
	}
}
