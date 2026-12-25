package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/mcp"
)

func callWithResult(t *testing.T, h mcp.Handler, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.Call(&mcp.CallContext{
		Ctx:       t.Context(),
		Principal: mcp.Principal{Subject: "tester"},
	}, raw)
	if err != nil {
		t.Fatalf("工具返回协议级错误: %v", err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		sb.WriteString(c.Text)
	}
	return res, sb.String()
}

func structuredMap(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("StructuredContent 不是 map[string]any: %T", res.StructuredContent)
	}
	return m
}

func TestShellDescriptionReflectsLimitsAndSpill(t *testing.T) {
	d, _ := newTestDeps(t)
	sh := &shellTool{d: d}

	desc := sh.Definition().Description
	if !strings.Contains(desc, "16000 字节") || !strings.Contains(desc, "共 8000 字节的预览") || !strings.Contains(desc, "落盘") || !strings.Contains(desc, "10 MiB") {
		t.Errorf("默认说明应反映 16000 字节上限、8000 字节预览与 10 MiB 落盘:\n%s", desc)
	}

	d.Cfg.Tools.Shell.MaxOutputBytes = 12345
	d.Cfg.Tools.Shell.MaxSpillBytes = 0
	desc = sh.Definition().Description
	if !strings.Contains(desc, "12345 字节") || strings.Contains(desc, "落盘") {
		t.Errorf("关闭落盘后说明应只写截断上限:\n%s", desc)
	}
}

func TestShellForegroundSpillAndCleanup(t *testing.T) {
	d, _ := newTestDeps(t)
	t.Cleanup(d.Procs.KillAll)
	spillDir := filepath.Join(t.TempDir(), "spill")
	d.SpillDir = spillDir
	d.Cfg.Tools.Shell.MaxOutputBytes = 200
	d.Cfg.Tools.Shell.MaxSpillBytes = 64 << 10
	sh := &shellTool{d: d}

	// 1) 未超限：不建目录、不落盘。
	res, out := callWithResult(t, sh, map[string]any{"command": "echo short-ok"})
	if res.IsError || strings.Contains(out, "已落盘") {
		t.Fatalf("短输出不应落盘:\n%s", out)
	}
	if _, err := os.Stat(spillDir); !os.IsNotExist(err) {
		t.Fatalf("短输出不应创建落盘目录: err=%v", err)
	}

	// 2) 超限：返回落盘路径、总字节/行数与查阅提示；且只留 1 个 stdout 落盘文件（备用的 combined 已被清理）。
	res, out = callWithResult(t, sh, map[string]any{
		"command": "for i in $(seq 1 40); do printf 'line-%02d-中文内容\\n' \"$i\"; done",
	})
	if res.IsError {
		t.Fatalf("前台命令不应失败:\n%s", out)
	}
	meta := structuredMap(t, res)
	spillPath, _ := meta["stdout_spill_path"].(string)
	if spillPath == "" {
		t.Fatalf("structuredContent 应包含 stdout_spill_path: %+v", meta)
	}
	if !strings.Contains(out, spillPath) || !strings.Contains(out, "read") || !strings.Contains(out, "search") || !strings.Contains(out, "40 行") {
		t.Fatalf("返回文案应包含落盘路径、行数与查阅提示:\n%s", out)
	}

	entries, err := os.ReadDir(spillDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("前台正常结束后应只保留 1 个 stdout 落盘文件（combined 应已清理），实际=%d", len(entries))
	}

	data, err := os.ReadFile(spillPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "line-01-中文内容\n") || !strings.HasSuffix(string(data), "line-40-中文内容\n") {
		t.Fatalf("落盘文件内容不完整: len=%d", len(data))
	}
}

func TestShellForegroundSpillCappedAndDisabledAndUnwritable(t *testing.T) {
	d, _ := newTestDeps(t)
	t.Cleanup(d.Procs.KillAll)
	sh := &shellTool{d: d}

	// 1) 命中落盘硬上限。
	d.SpillDir = filepath.Join(t.TempDir(), "spill-cap")
	d.Cfg.Tools.Shell.MaxOutputBytes = 100
	d.Cfg.Tools.Shell.MaxSpillBytes = 300
	res, out := callWithResult(t, sh, map[string]any{
		"command": "head -c 1000 /dev/zero | tr '\\0' 'A'",
	})
	if res.IsError {
		t.Fatalf("超限落盘不应导致命令失败:\n%s", out)
	}
	meta := structuredMap(t, res)
	spillPath, _ := meta["stdout_spill_path"].(string)
	if spillPath == "" || meta["stdout_spill_capped"] != true {
		t.Fatalf("应标记 stdout_spill_capped: %+v", meta)
	}
	if !strings.Contains(out, "仅保存前 300 字节") || !strings.Contains(out, "后续输出已丢弃") {
		t.Fatalf("应明确标注命中落盘硬上限:\n%s", out)
	}
	data, err := os.ReadFile(spillPath)
	if err != nil || len(data) != 300 {
		t.Fatalf("硬上限文件大小=%d err=%v，期望 300", len(data), err)
	}

	// 2) MaxSpillBytes = 0 关闭落盘。
	offDir := filepath.Join(t.TempDir(), "spill-off")
	d.SpillDir = offDir
	d.Cfg.Tools.Shell.MaxSpillBytes = 0
	res, out = callWithResult(t, sh, map[string]any{
		"command": "head -c 500 /dev/zero | tr '\\0' 'B'",
	})
	if res.IsError || strings.Contains(out, "落盘") || !strings.Contains(out, "已省略中间部分") {
		t.Fatalf("关闭落盘时应退回纯截断:\n%s", out)
	}
	if _, err := os.Stat(offDir); !os.IsNotExist(err) {
		t.Fatalf("关闭落盘不应创建目录")
	}

	// 3) 落盘目录不可写时优雅降级，命令照常成功。
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.SpillDir = blocker
	d.Cfg.Tools.Shell.MaxSpillBytes = 10 << 20
	res, out = callWithResult(t, sh, map[string]any{
		"command": "head -c 500 /dev/zero | tr '\\0' 'C'",
	})
	if res.IsError {
		t.Fatalf("落盘目录不可写时不应让原命令失败:\n%s", out)
	}
	if strings.Contains(out, "落盘") || !strings.Contains(out, "已省略中间部分") {
		t.Fatalf("落盘失败应降级为纯头尾截断:\n%s", out)
	}
}

func TestShellBackgroundSpillAndKillLifecycle(t *testing.T) {
	d, _ := newTestDeps(t)
	t.Cleanup(d.Procs.KillAll)
	spillDir := filepath.Join(t.TempDir(), "spill-bg")
	d.SpillDir = spillDir
	d.Cfg.Tools.Shell.MaxOutputBytes = 150
	d.Cfg.Tools.Shell.MaxSpillBytes = 64 << 10

	sh := &shellTool{d: d}
	shOut := &shellOutputTool{d: d}
	shKill := &shellKillTool{d: d}

	// 启动后台任务：先输出超过 150 字节，再休眠，便于验证运行中与结束后的落盘行为。
	startOut, isErr := call(t, sh, map[string]any{
		"command":           "for i in $(seq 1 30); do printf 'bg-line-%02d\\n' \"$i\"; done; sleep 30",
		"run_in_background": true,
	})
	if isErr {
		t.Fatalf("后台启动失败: %s", startOut)
	}
	id := procIDOf(startOut)
	if id == "" {
		t.Fatalf("未拿到 process_id: %s", startOut)
	}

	// 等输出落盘后在运行中读取 shell_output。
	deadline := time.Now().Add(3 * time.Second)
	var spillPath string
	for time.Now().Before(deadline) {
		res, out := callWithResult(t, shOut, map[string]any{"process_id": id})
		meta := structuredMap(t, res)
		if p, _ := meta["spill_path"].(string); p != "" {
			spillPath = p
			if !strings.Contains(out, "正在持续落盘") {
				t.Fatalf("运行中读到落盘应提示正在持续落盘:\n%s", out)
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if spillPath == "" {
		t.Fatal("后台进程超限后未在运行期拿到 spill_path")
	}

	// 用 shell_kill 终止后台进程，验证退出后 shell_output 改为已落盘提示且文件完整可读。
	killOut, isErr := call(t, shKill, map[string]any{"process_id": id, "signal": "KILL"})
	if isErr {
		t.Fatalf("shell_kill 失败: %s", killOut)
	}
	res, out := callWithResult(t, shOut, map[string]any{"process_id": id, "wait_ms": 2000})
	if !strings.Contains(out, "已结束") || !strings.Contains(out, "完整输出已落盘至 "+spillPath) {
		t.Fatalf("结束后应展示完整落盘提示:\n%s", out)
	}
	meta := structuredMap(t, res)
	if meta["spill_path"] != spillPath {
		t.Fatalf("结束后 spill_path 应一致: %+v", meta)
	}
	data, err := os.ReadFile(spillPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "bg-line-01\n") || !strings.Contains(string(data), "bg-line-30\n") {
		t.Fatalf("后台落盘文件内容不完整: len=%d", len(data))
	}
}

func TestShellHandoffDiscardsUnusedStdoutSpillAndKeepsCombined(t *testing.T) {
	d, _ := newTestDeps(t)
	t.Cleanup(d.Procs.KillAll)
	spillDir := filepath.Join(t.TempDir(), "spill-handoff")
	d.SpillDir = spillDir
	d.Cfg.Tools.Shell.MaxOutputBytes = 120
	d.Cfg.Tools.Shell.MaxSpillBytes = 64 << 10

	sh := &shellTool{d: d}
	shOut := &shellOutputTool{d: d}

	res, out := callWithResult(t, sh, map[string]any{
		"command":    "for i in $(seq 1 20); do printf 'pre-%02d-payload\\n' \"$i\"; done; sleep 1; echo post-handoff-end",
		"timeout_ms": 300,
	})
	if res.IsError {
		t.Fatalf("超时转后台不应报错:\n%s", out)
	}
	id := procIDOf(out)
	meta := structuredMap(t, res)
	spillPath, _ := meta["spill_path"].(string)
	if id == "" || spillPath == "" {
		t.Fatalf("超时转后台前已超限，应返回 process_id 与 spill_path: id=%q meta=%+v\n%s", id, meta, out)
	}

	// 等待后台跑完。
	_, finalOut := callWithResult(t, shOut, map[string]any{"process_id": id, "wait_ms": 5000})
	if !strings.Contains(finalOut, "exit_code=0") || !strings.Contains(finalOut, spillPath) {
		t.Fatalf("转后台结束后应包含落盘路径:\n%s", finalOut)
	}

	// stdout 分支的落盘文件应已被丢弃，目录里只有 1 个 combined 落盘文件。
	entries, err := os.ReadDir(spillDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("转后台后应只保留 1 个 combined 落盘文件，实际=%d", len(entries))
	}
	data, err := os.ReadFile(spillPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "pre-01-payload\n") || !strings.Contains(string(data), "post-handoff-end\n") {
		t.Fatalf("转后台落盘文件应同时包含超时前与超时后的完整输出: len=%d", len(data))
	}
}
