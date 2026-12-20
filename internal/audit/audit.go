// Package audit 把所有工具调用与策略判定写成 JSONL 审计日志。
//
// 这个服务本质上是"把一台机器的 shell 交给远端模型"，所以留痕不是可选项：
// 出了问题要能回答"谁、什么时候、通过哪个客户端、执行了什么"。
package audit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
)

// Record 是一条审计记录。
type Record struct {
	Time     string `json:"ts"`
	Event    string `json:"event"`
	User     string `json:"user,omitempty"`
	ClientID string `json:"client_id,omitempty"`
	// ClientLabel 是 OAuth 客户端的备注（授权时填），同名客户端靠它区分账号。
	ClientLabel string          `json:"client_label,omitempty"`
	AuthMode    string          `json:"auth,omitempty"`
	Session     string          `json:"session,omitempty"`
	Tool        string          `json:"tool,omitempty"`
	Target      string          `json:"target,omitempty"`
	Args        json.RawMessage `json:"args,omitempty"`
	ArgsLen     int             `json:"args_len,omitempty"`
	Decision    string          `json:"decision,omitempty"`
	RuleID      string          `json:"rule_id,omitempty"`
	Command     string          `json:"command,omitempty"`
	Workdir     string          `json:"workdir,omitempty"`
	ExitCode    *int            `json:"exit_code,omitempty"`
	// 以下几项只有执行类工具（shell、query）会填。
	TimedOut     *bool  `json:"timed_out,omitempty"`
	Truncated    *bool  `json:"truncated,omitempty"`
	Backgrounded bool   `json:"backgrounded,omitempty"`
	ProcessID    string `json:"process_id,omitempty"`
	ClientGone   bool   `json:"client_gone,omitempty"`
	IsError      bool   `json:"is_error,omitempty"`
	Message      string `json:"message,omitempty"`
	DurMS        int64  `json:"dur_ms,omitempty"`
}

// Logger 是审计日志写入器，并发安全。
type Logger struct {
	cfg config.Audit
	log *slog.Logger

	mu sync.Mutex
	w  io.WriteCloser
}

// New 打开审计日志文件。Enabled 为 false 时返回一个只走 slog 的实例。
func New(cfg config.Audit, log *slog.Logger) (*Logger, error) {
	l := &Logger{cfg: cfg, log: log}
	if !cfg.Enabled {
		return l, nil
	}
	if err := os.MkdirAll(filepath.Dir(cfg.File), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(cfg.File, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	l.w = f
	return l, nil
}

func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w != nil {
		return l.w.Close()
	}
	return nil
}

// Write 落一条记录。写失败只记 warn，绝不影响正常调用。
func (l *Logger) Write(r Record) {
	if r.Time == "" {
		r.Time = time.Now().Format(time.RFC3339Nano)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w == nil {
		return
	}
	b, err := json.Marshal(r)
	if err != nil {
		l.log.Warn("审计记录序列化失败", "err", err)
		return
	}
	if _, err := l.w.Write(append(b, '\n')); err != nil {
		l.log.Warn("审计日志写入失败", "err", err)
	}
}

// ToolCall 实现 mcp.Auditor。
func (l *Logger) ToolCall(p mcp.Principal, session, tool string, args json.RawMessage,
	isError bool, errMsg string, dur time.Duration, extra *mcp.CallAudit) {
	r := Record{
		Event: "tool_call", User: p.Subject, ClientID: p.ClientID, ClientLabel: p.ClientLabel,
		AuthMode: p.Method, Session: session, Tool: tool, Target: targetFromArgs(args), ArgsLen: len(args),
		IsError: isError, Message: errMsg, DurMS: dur.Milliseconds(),
	}
	if extra != nil {
		r.ExitCode, r.TimedOut, r.Truncated = extra.ExitCode, extra.TimedOut, extra.Truncated
		r.Backgrounded, r.ProcessID, r.ClientGone = extra.Backgrounded, extra.ProcessID, extra.ClientGone
	}
	if l.cfg.LogArgs && len(args) > 0 {
		if l.cfg.MaxArgs > 0 && len(args) > l.cfg.MaxArgs {
			r.Args = json.RawMessage(`"<参数过长，已省略>"`)
		} else {
			r.Args = args
		}
	}
	l.Write(r)
}

// Policy 记录一次策略判定（拒绝、要求确认、确认通过）。
func (l *Logger) Policy(p mcp.Principal, session, tool, decision, ruleID, command, workdir, msg string) {
	l.PolicyTarget(p, session, tool, "", decision, ruleID, command, workdir, msg)
}

// PolicyTarget 是带目标机器的策略判定，机群模式下用。
func (l *Logger) PolicyTarget(p mcp.Principal, session, tool, target, decision, ruleID, command, workdir, msg string) {
	l.Write(Record{
		Event: "policy", User: p.Subject, ClientID: p.ClientID, ClientLabel: p.ClientLabel,
		AuthMode: p.Method, Session: session, Tool: tool, Target: target, Decision: decision, RuleID: ruleID,
		Command: command, Workdir: workdir, Message: msg,
	})
	l.log.Warn("策略判定", "tool", tool, "target", target, "decision", decision, "rule", ruleID,
		"user", p.Subject, "command", truncate(command, 200))
}

// targetFromArgs 从工具参数里取 target，单机模式没有这个字段时返回空。
func targetFromArgs(args json.RawMessage) string {
	var meta struct {
		Target string `json:"target"`
	}
	if len(args) == 0 {
		return ""
	}
	_ = json.Unmarshal(args, &meta)
	return meta.Target
}

// Auth 记录鉴权相关事件（登录成功/失败、发令牌、动态注册）。
func (l *Logger) Auth(event, user, clientID, msg string) {
	l.Write(Record{Event: event, User: user, ClientID: clientID, Message: msg})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// LastToolCalls 扫一遍审计日志，返回每个 OAuth 客户端最近一次工具调用的时间。
// 文件不存在（审计没开或还没写过）返回空表，不算错。
func LastToolCalls(path string) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	marker := []byte(`"event":"tool_call"`)
	rd := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := rd.ReadBytes('\n')
		// 先按字面量粗筛，绝大多数行不用解 JSON。
		if bytes.Contains(line, marker) {
			var r struct {
				Time     string `json:"ts"`
				ClientID string `json:"client_id"`
			}
			if json.Unmarshal(line, &r) == nil && r.ClientID != "" {
				if t, perr := time.Parse(time.RFC3339Nano, r.Time); perr == nil && t.After(out[r.ClientID]) {
					out[r.ClientID] = t
				}
			}
		}
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, err
		}
	}
}
