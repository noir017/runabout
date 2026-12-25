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

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func open(t *testing.T, path string) *Logger {
	t.Helper()
	l, err := New(config.Audit{Enabled: true, File: path, LogArgs: true, MaxArgs: 4000}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func calls(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("解析不了 %q: %v", line, err)
		}
		if r["event"] == "tool_call" {
			out = append(out, r)
		}
	}
	return out
}

var who = mcp.Principal{Subject: "u", ClientID: "c"}

func start(l *Logger, id string) {
	l.ToolStart(who, "s", "shell", json.RawMessage(`{"command":"x"}`), &mcp.CallAudit{CallID: id})
}

func end(l *Logger, id string) {
	l.ToolCall(who, "s", "shell", json.RawMessage(`{"command":"x"}`), false, "", time.Second, &mcp.CallAudit{CallID: id})
}

// 各种断在半路的状态，重新打开后每次调用都恰好一条记录，登记清空。
func TestReopenLeavesOneRecordPerCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l := open(t, path)
	start(l, "call_done")
	end(l, "call_done")
	start(l, "call_running")
	// 记录写完、登记没来得及删就断了。
	start(l, "call_between")
	end(l, "call_between")
	start(l, "call_between")
	// 登记文件只写了一半。
	if err := os.WriteFile(filepath.Join(path+".inflight", "tool_call-call_half.json"), []byte(`{"ts":"20`), 0o600); err != nil {
		t.Fatal(err)
	}
	l.Close()

	for round := 1; round <= 2; round++ {
		open(t, path).Close()
		seen := map[string]int{}
		for _, r := range calls(t, path) {
			id := r["call_id"].(string)
			seen[id]++
			if want := id == "call_running" || id == "call_half"; (r["interrupted"] == true) != want {
				t.Errorf("%s 的 interrupted 应为 %v: %v", id, want, r)
			}
		}
		for _, id := range []string{"call_done", "call_running", "call_between", "call_half"} {
			if seen[id] != 1 {
				t.Errorf("第 %d 次打开后 %s 有 %d 条", round, id, seen[id])
			}
		}
		if left, _ := os.ReadDir(path + ".inflight"); len(left) != 0 {
			t.Errorf("登记没清空: %v", left)
		}
	}
	// 补的记录按开始时间算"最近调用"。
	last, err := LastToolCalls(path)
	if err != nil || last["c"].IsZero() || time.Since(last["c"]) > time.Minute {
		t.Errorf("最近调用不对: %v, %v", last, err)
	}
}

// 另一个实例误开了同一份审计：正在进行的调用不能被它当成没结束的补掉。
func TestSecondInstanceDoesNotBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	first := open(t, path)
	defer first.Close()
	start(first, "call_a")
	open(t, path).Close()
	if got := calls(t, path); len(got) != 0 {
		t.Fatalf("第二个实例不该补记录: %v", got)
	}
	end(first, "call_a")
	if got := calls(t, path); len(got) != 1 || got[0]["interrupted"] != nil {
		t.Fatalf("第一个实例的记录不对: %v", got)
	}
}
