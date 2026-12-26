// Package audit 把所有工具调用与策略判定写成 JSONL 审计日志。
//
// 这个服务本质上是"把一台机器的 shell 交给远端模型"，所以留痕不是可选项：
// 出了问题要能回答"谁、什么时候、通过哪个客户端、执行了什么"。
package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
)

// Record 是一条审计记录。
type Record struct {
	Time  string `json:"ts"`
	Event string `json:"event"`
	// CallID 是一次工具调用的编号；每个编号的 tool_call 恰好一条。
	CallID   string `json:"call_id,omitempty"`
	User     string `json:"user,omitempty"`
	ClientID string `json:"client_id,omitempty"`
	// ClientLabel 是 OAuth 客户端的备注（授权时填），同名客户端靠它区分账号。
	ClientLabel string `json:"client_label,omitempty"`
	AuthMode    string `json:"auth,omitempty"`
	// IP 是鉴权事件的来源地址，取法见 server.trust_proxy。
	IP      string `json:"ip,omitempty"`
	Session string `json:"session,omitempty"`
	Tool    string `json:"tool,omitempty"`
	Target  string `json:"target,omitempty"`
	// Upstream 是上游工具所在的上游名。
	Upstream string          `json:"upstream,omitempty"`
	Args     json.RawMessage `json:"args,omitempty"`
	ArgsLen  int             `json:"args_len,omitempty"`
	// ArgsSHA256 只在 args 超长被截断时有，是完整参数的摘要。
	ArgsSHA256 string `json:"args_sha256,omitempty"`
	Decision   string `json:"decision,omitempty"`
	RuleID     string `json:"rule_id,omitempty"`
	Command    string `json:"command,omitempty"`
	// CommandSHA256 在 log_args 关闭时代替 Command。
	CommandSHA256 string `json:"command_sha256,omitempty"`
	Workdir       string `json:"workdir,omitempty"`
	ExitCode      *int   `json:"exit_code,omitempty"`
	// 以下几项只有执行类工具（shell、query）会填；上游的返回超限被截断时也标 truncated。
	TimedOut     *bool  `json:"timed_out,omitempty"`
	Truncated    *bool  `json:"truncated,omitempty"`
	Backgrounded bool   `json:"backgrounded,omitempty"`
	ProcessID    string `json:"process_id,omitempty"`
	// 以下几项说明调用为什么没跑完：客户端断开、客户端取消、服务停机、服务异常退出（下次启动时补的记录）。
	ClientGone  bool   `json:"client_gone,omitempty"`
	Canceled    bool   `json:"canceled,omitempty"`
	Shutdown    bool   `json:"shutdown,omitempty"`
	Interrupted bool   `json:"interrupted,omitempty"`
	StartedAt   string `json:"started_at,omitempty"` // 只有补的记录才有，ts 是补写的时间
	// Lost 只有 audit_gap 有：started_at 以来有几条没写进来。
	Lost    int    `json:"lost,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
	Message string `json:"message,omitempty"`
	DurMS   int64  `json:"dur_ms,omitempty"`
}

// Logger 是审计日志写入器，并发安全。
type Logger struct {
	cfg config.Audit
	log *slog.Logger

	mu   sync.Mutex
	file *logFile // 审计没开、或已经关掉时为 nil

	// running 登记进行中的调用；审计没开或目录用不了时为 nil。
	running *inflight
}

// New 打开审计日志文件。Enabled 为 false 时返回一个只走 slog 的实例。
func New(cfg config.Audit, log *slog.Logger) (*Logger, error) {
	l := &Logger{cfg: cfg, log: log}
	if !cfg.Enabled {
		return l, nil
	}
	f, err := openLogFile(cfg.File)
	if err != nil {
		return nil, err
	}
	l.file = f
	running, left, err := openInflight(cfg.File + ".inflight")
	if err != nil {
		log.Warn("进行中的调用没法登记，服务异常退出时它们不会有审计记录", "err", err)
		return l, nil
	}
	l.running = running
	l.recover(left)
	return l, nil
}

func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running != nil {
		l.running.close()
	}
	if l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	return f.close()
}

// State 是审计的状态：ok、failing（最近一次没写进去）或 off，供 /healthz 用。
func (l *Logger) State() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.file == nil:
		return "off"
	case l.file.lost > 0:
		return "failing"
	}
	return "ok"
}

func now() string { return time.Now().Format(time.RFC3339Nano) }

// Write 落一条记录。写失败只记 warn，绝不影响正常调用。
func (l *Logger) Write(r Record) { l.write(r) }

// write 报告记录有没有写进文件。
func (l *Logger) write(r Record) bool {
	if r.Time == "" {
		r.Time = now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return false
	}
	lost := l.file.lost
	if err := l.file.append(r); err != nil {
		l.log.Warn("审计日志写入失败", "err", err, "lost", l.file.lost)
		return false
	}
	if lost > 0 {
		l.log.Info("审计日志恢复写入", "lost", lost)
	}
	return true
}

// ToolStart 实现 mcp.Auditor：登记一次开始执行的调用，不往审计文件里写。
func (l *Logger) ToolStart(p mcp.Principal, session, tool string, args json.RawMessage, detail *mcp.CallAudit) {
	l.begin(l.toolRecord(p, session, tool, args, detail))
}

// ToolCall 实现 mcp.Auditor。
func (l *Logger) ToolCall(p mcp.Principal, session, tool string, args json.RawMessage,
	isError bool, errMsg string, dur time.Duration, extra *mcp.CallAudit) {
	r := l.toolRecord(p, session, tool, args, extra)
	r.IsError, r.Message, r.DurMS = isError, errMsg, dur.Milliseconds()
	if !l.cfg.LogArgs {
		// 报错的后面几行会带参数片段和命令输出，只留首行。
		r.Message, _, _ = strings.Cut(errMsg, "\n")
	}
	l.finish(r)
}

// toolRecord 填好 tool_call 里和结果无关的部分，以及 extra 带来的执行细节。
func (l *Logger) toolRecord(p mcp.Principal, session, tool string, args json.RawMessage, extra *mcp.CallAudit) Record {
	r := Record{
		Event: "tool_call", User: p.Subject, ClientID: p.ClientID, ClientLabel: p.ClientLabel,
		AuthMode: p.Method, Session: session, Tool: tool, ArgsLen: len(args),
	}
	if extra != nil {
		r.CallID, r.Target, r.Upstream = extra.CallID, extra.Target, extra.Upstream
		r.ExitCode, r.TimedOut, r.Truncated = extra.ExitCode, extra.TimedOut, extra.Truncated
		r.Backgrounded, r.ProcessID = extra.Backgrounded, extra.ProcessID
		r.ClientGone, r.Canceled, r.Shutdown = extra.ClientGone, extra.Canceled, extra.Shutdown
	}
	switch {
	case !l.cfg.LogArgs:
	case l.cfg.MaxArgs > 0 && len(args) > l.cfg.MaxArgs:
		r.Args, r.ArgsSHA256 = clipArgs(args, l.cfg.MaxArgs), digest(string(args))
	case len(args) > 0:
		r.Args = args
	}
	return r
}

// 参数超过 max_args 时留多少：开头和结尾最能说明做了什么。max_args 调小时按 4:1 缩。
const (
	keepHead = 2000
	keepTail = 500
)

// clipArgs 把超长的参数截成"开头 + 省略说明 + 结尾"，存成一个 JSON 字符串。
func clipArgs(args json.RawMessage, max int) json.RawMessage {
	s := string(args)
	head, start := min(keepHead, max*4/5), len(s)-min(keepTail, max/5)
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	b, err := json.Marshal(fmt.Sprintf("%s…（省略 %d 字节）…%s", s[:head], start-head, s[start:]))
	if err != nil {
		return nil
	}
	return b
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Policy 记录一次策略判定（拒绝、要求确认、确认通过）。
func (l *Logger) Policy(p mcp.Principal, session, tool, decision, ruleID, command, workdir, msg string) {
	l.PolicyTarget(p, session, tool, "", decision, ruleID, command, workdir, msg)
}

// PolicyTarget 是带目标机器的策略判定，机群模式下用。
func (l *Logger) PolicyTarget(p mcp.Principal, session, tool, target, decision, ruleID, command, workdir, msg string) {
	r := Record{
		Event: "policy", User: p.Subject, ClientID: p.ClientID, ClientLabel: p.ClientLabel,
		AuthMode: p.Method, Session: session, Tool: tool, Target: target, Decision: decision, RuleID: ruleID,
		Command: command, Workdir: workdir, Message: msg,
	}
	shown := mcp.Truncate(command, 200)
	if !l.cfg.LogArgs {
		// msg 里可能带命令片段（query 的拒绝原因），一并不写。
		r.Command, r.Message, r.CommandSHA256 = "", "", digest(command)
		shown = "sha256:" + r.CommandSHA256
	}
	l.Write(r)
	l.log.Warn("策略判定", "tool", tool, "target", target, "decision", decision, "rule", ruleID,
		"user", p.Subject, "command", shown)
}

// Process 是审计里的一个后台任务：谁、哪次调用起的，在哪台机器上。
type Process struct {
	ID        string
	Target    string
	Principal mcp.Principal
	Session   string
	CallID    string // 起它的那次工具调用
}

func (p Process) record() Record {
	return Record{
		Event: "process_end", CallID: p.CallID, User: p.Principal.Subject, ClientID: p.Principal.ClientID,
		ClientLabel: p.Principal.ClientLabel, AuthMode: p.Principal.Method, Session: p.Session,
		Target: p.Target, ProcessID: p.ID,
	}
}

// ProcessStart 登记一个后台任务，和 ToolStart 一样只在服务异常退出时有用。
func (l *Logger) ProcessStart(p Process) { l.begin(p.record()) }

// ProcessEnd 记录后台任务怎么结束的，每个任务一条；exitCode 为 nil 表示没等到它退出。
func (l *Logger) ProcessEnd(p Process, exitCode *int, dur time.Duration, shutdown bool, msg string) {
	r := p.record()
	r.ExitCode, r.DurMS, r.Shutdown, r.Message = exitCode, dur.Milliseconds(), shutdown, msg
	r.IsError = exitCode == nil || *exitCode != 0
	l.finish(r)
}

// Auth 记录鉴权相关事件（登录成功/失败、发令牌、动态注册）。ip 是请求的来源地址，不是由请求触发的留空。
func (l *Logger) Auth(event, user, clientID, ip, msg string) {
	l.Write(Record{Event: event, User: user, ClientID: clientID, IP: ip, Message: msg})
}

// LastToolCalls 扫一遍审计日志，返回每个 OAuth 客户端最近一次工具调用的时间。
// 文件不存在（审计没开或还没写过）返回空表，不算错。
func LastToolCalls(path string) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	marker := []byte(`"event":"tool_call"`)
	err := eachLine(path, func(line []byte) {
		// 先按字面量粗筛，绝大多数行不用解 JSON。
		if !bytes.Contains(line, marker) {
			return
		}
		var r struct {
			Time      string `json:"ts"`
			StartedAt string `json:"started_at"`
			ClientID  string `json:"client_id"`
		}
		if json.Unmarshal(line, &r) != nil || r.ClientID == "" {
			return
		}
		if r.StartedAt != "" {
			r.Time = r.StartedAt // 补的记录，ts 是服务重启的时间
		}
		if t, perr := time.Parse(time.RFC3339Nano, r.Time); perr == nil && t.After(out[r.ClientID]) {
			out[r.ClientID] = t
		}
	})
	return out, err
}
