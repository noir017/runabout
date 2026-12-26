package tools

import (
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
)

// `命令 &` 没重定向输出时，返回主进程的退出码和输出，并说明后台子进程还在跑。
func TestShellBackgroundedCommandIsNotStartFailure(t *testing.T) {
	d, _ := newFleetDeps(t, config.Fleet{})
	t.Cleanup(d.Procs.KillAll)
	res := callResult(t, &shellTool{d: d}, map[string]any{"command": "echo started; sleep 8 & echo done"})
	text := resultText(res)
	if res.IsError || !strings.Contains(text, "exit=0") || !strings.Contains(text, "started\ndone") {
		t.Errorf("应返回退出码 0 和两行输出: %s", text)
	}
	if !strings.Contains(text, "后台子进程还在运行") || !strings.Contains(text, "run_in_background") {
		t.Errorf("应说明还有后台子进程: %s", text)
	}

	res = callResult(t, &shellTool{d: d}, map[string]any{"command": "sleep 60 & echo done", "run_in_background": true})
	id, _ := res.StructuredContent.(map[string]any)["process_id"].(string)
	args := map[string]any{"process_id": id, "wait_ms": 500}
	if text := resultText(callResult(t, &shellOutputTool{d: d}, args)); !strings.Contains(text, "仍在运行") ||
		!strings.Contains(text, "命令本身已经结束（exit_code=0）") || !strings.Contains(text, "done") {
		t.Errorf("后台子进程还在，任务应算在运行: %s", text)
	}
	if text := resultText(callResult(t, &shellKillTool{d: d}, map[string]any{"process_id": id})); !strings.Contains(text, "进程已退出，exit_code=0") {
		t.Errorf("shell_kill 应能结束留下的子进程: %s", text)
	}
}
