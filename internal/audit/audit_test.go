package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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

// newFileLogger 返回写到临时文件的审计器、读回全部记录的函数，以及它的普通日志。
func newFileLogger(t *testing.T, cfg config.Audit) (*Logger, func() (string, []map[string]any), *bytes.Buffer) {
	t.Helper()
	cfg.Enabled, cfg.File = true, filepath.Join(t.TempDir(), "audit.jsonl")
	var logs bytes.Buffer
	l, err := New(cfg, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, func() (string, []map[string]any) {
		raw, err := os.ReadFile(cfg.File)
		if err != nil {
			t.Fatal(err)
		}
		var recs []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			var r map[string]any
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("记录不是合法 JSON: %v\n%s", err, line)
			}
			recs = append(recs, r)
		}
		return string(raw), recs
	}, &logs
}

// 参数超长时留下开头、结尾和整体摘要：用 heredoc 写文件这类命令最该能查到做了什么。
func TestLongArgsKeepHeadAndTail(t *testing.T) {
	args := json.RawMessage(`{"command":"cat > /srv/app/run.sh <<'EOF'\n` + strings.Repeat("中文内容", 2000) +
		`\nEOF\nchmod +x /srv/app/run.sh"}`)
	for _, max := range []int{4000, 300} {
		l, read, _ := newFileLogger(t, config.Audit{LogArgs: true, MaxArgs: max})
		l.ToolCall(mcp.Principal{Subject: "u"}, "s", "shell", args, false, "", time.Millisecond, nil)
		l.ToolCall(mcp.Principal{Subject: "u"}, "s", "shell", json.RawMessage(`{"command":"ls"}`), false, "", time.Millisecond, nil)
		_, recs := read()
		got, _ := recs[0]["args"].(string)
		for _, want := range []string{"cat > /srv/app/run.sh", "chmod +x /srv/app/run.sh", "省略"} {
			if !strings.Contains(got, want) {
				t.Errorf("max_args=%d 应保留 %q，得到:\n%s", max, want, got)
			}
		}
		if strings.ContainsRune(got, '\uFFFD') {
			t.Errorf("max_args=%d 截断不该切坏中文", max)
		}
		if len(got) > max+100 {
			t.Errorf("max_args=%d 时记录了 %d 字节", max, len(got))
		}
		sum := sha256.Sum256(args)
		if recs[0]["args_sha256"] != hex.EncodeToString(sum[:]) || recs[0]["args_len"] != float64(len(args)) {
			t.Errorf("应有整体摘要和原长度: %v %v", recs[0]["args_sha256"], recs[0]["args_len"])
		}
		if m, ok := recs[1]["args"].(map[string]any); !ok || m["command"] != "ls" || recs[1]["args_sha256"] != nil {
			t.Errorf("没超长的参数照旧原样记录: %v", recs[1])
		}
	}
}

// log_args: false 时，策略记录只留规则和命令摘要，报错只留首行，普通日志里也没有命令。
func TestLogArgsOffHidesCommand(t *testing.T) {
	const cmd = "rm -rf /srv/SECRET-DIR"
	l, read, logs := newFileLogger(t, config.Audit{LogArgs: false, MaxArgs: 4000})
	l.PolicyTarget(mcp.Principal{Subject: "u"}, "s", "shell", "web1", "denied", "rm-recursive", cmd, "/srv", "参数 "+cmd+" 不行")
	l.ToolCall(mcp.Principal{Subject: "u"}, "s", "shell", json.RawMessage(`{"command":"`+cmd+`"}`), true,
		"命令被安全策略拒绝执行。\n\n  命令："+cmd, time.Millisecond, nil)
	raw, recs := read()
	if strings.Contains(raw, "SECRET-DIR") || strings.Contains(logs.String(), "SECRET-DIR") {
		t.Errorf("关闭 log_args 后不该留下命令原文:\n%s\n%s", raw, logs.String())
	}
	sum := sha256.Sum256([]byte(cmd))
	if recs[0]["rule_id"] != "rm-recursive" || recs[0]["command_sha256"] != hex.EncodeToString(sum[:]) || recs[0]["target"] != "web1" {
		t.Errorf("策略记录应有规则 id 和命令摘要: %v", recs[0])
	}
	if recs[1]["message"] != "命令被安全策略拒绝执行。" {
		t.Errorf("报错应只留首行: %v", recs[1]["message"])
	}

	// 默认（log_args: true）照旧写完整命令。
	l, read, _ = newFileLogger(t, config.Audit{LogArgs: true, MaxArgs: 4000})
	l.PolicyTarget(mcp.Principal{Subject: "u"}, "s", "shell", "web1", "denied", "rm-recursive", cmd, "/srv", "说明")
	if _, recs = read(); recs[0]["command"] != cmd || recs[0]["message"] != "说明" || recs[0]["command_sha256"] != nil {
		t.Errorf("默认应写完整命令和说明: %v", recs[0])
	}
}
