package audit

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
)

// 调用方断开的命令记 client_gone，不记退出码，免得和普通非零退出混在一起。
func TestToolCallRecordsClientGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, err := New(config.Audit{Enabled: true, File: path}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	l.ToolCall(mcp.Principal{Subject: "tester"}, "sess", "shell", json.RawMessage(`{"command":"sleep 600"}`),
		true, "调用方断开", 299*time.Second, &mcp.CallAudit{ClientGone: true, Truncated: mcp.Ptr(false)})
	l.ToolCall(mcp.Principal{Subject: "tester"}, "sess", "shell", json.RawMessage(`{"command":"exit 3"}`),
		true, "exit 3", time.Millisecond, &mcp.CallAudit{ExitCode: mcp.Ptr(3), TimedOut: mcp.Ptr(false)})
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("应有 2 条记录，得到 %d:\n%s", len(lines), raw)
	}
	var gone, failed map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &gone); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &failed); err != nil {
		t.Fatal(err)
	}
	if gone["client_gone"] != true || gone["exit_code"] != nil || gone["timed_out"] != nil {
		t.Errorf("断开应只标 client_gone，不记退出码与超时: %v", gone)
	}
	if failed["client_gone"] != nil || failed["exit_code"] != float64(3) {
		t.Errorf("普通非零退出不应标 client_gone: %v", failed)
	}
}

// TestLastToolCalls 取每个客户端最近一次工具调用；非 tool_call 事件、坏行、超长行都不影响。
func TestLastToolCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	lines := []string{
		`{"ts":"2026-12-01T10:00:00+08:00","event":"tool_call","client_id":"a"}`,
		`{"ts":"2026-12-03T10:00:00+08:00","event":"login_ok","client_id":"a"}`,
		`不是 JSON "event":"tool_call"`,
		`{"ts":"2026-12-02T10:00:00+08:00","event":"tool_call","client_id":"a","args":"` + strings.Repeat("x", 2<<20) + `"}`,
		`{"ts":"2026-12-01T09:00:00+08:00","event":"tool_call","client_id":"a"}`,
		`{"ts":"2026-12-04T10:00:00+08:00","event":"tool_call","auth":"static"}`,
		`{"ts":"2026-12-05T10:00:00+08:00","event":"tool_call","client_id":"b"}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LastToolCalls(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a": "2026-12-02T10:00:00+08:00", "b": "2026-12-05T10:00:00+08:00"}
	if len(got) != len(want) {
		t.Fatalf("应只有 %d 个客户端，得到 %v", len(want), got)
	}
	for id, ts := range want {
		w, _ := time.Parse(time.RFC3339, ts)
		if !got[id].Equal(w) {
			t.Errorf("%s 最近调用应为 %s，得到 %s", id, w, got[id])
		}
	}

	missing, err := LastToolCalls(filepath.Join(t.TempDir(), "none.jsonl"))
	if err != nil || len(missing) != 0 {
		t.Errorf("文件不存在应返回空表不报错，得到 %v, %v", missing, err)
	}
}
