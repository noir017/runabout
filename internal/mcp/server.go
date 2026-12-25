package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/noir017/runabout/internal/idgen"
)

// Principal 描述一次调用背后的身份，由鉴权中间件注入请求上下文。
type Principal struct {
	Subject  string // 登录用户名，静态令牌时为 token 名
	ClientID string // OAuth 客户端 ID
	// ClientLabel 是授权时填的客户端备注，审计里用来认出是哪个账号。
	ClientLabel string
	TokenID     string
	Method      string // oauth | static | disabled
	// AllowedTargets 限制当前身份可访问的机群 target 白名单；为空表示不限制，
	// 一台都不许用 NoTargets。
	AllowedTargets []string
}

// NoTargets 是"一台都不许"的白名单：只含一个不可能是机器名的空串。
// 不用长度为 0 的切片表示，是因为复制、判 len 的地方都会把它和"不限制"混为一谈。
func NoTargets() []string { return []string{""} }

// AllowsTarget 报告当前身份是否允许访问指定的 target。
func (p Principal) AllowsTarget(target string) bool {
	if len(p.AllowedTargets) == 0 {
		return true
	}
	for _, t := range p.AllowedTargets {
		if t != "" && t == target {
			return true
		}
	}
	return false
}

type principalKey struct{}

// WithPrincipal 把身份写入上下文。
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// RequestWithPrincipal 返回携带身份的请求副本。
func RequestWithPrincipal(r *http.Request, p Principal) *http.Request {
	return r.WithContext(WithPrincipal(r.Context(), p))
}

// PrincipalFromContext 取回身份，不存在时返回零值。
func PrincipalFromContext(ctx context.Context) Principal {
	if p, ok := ctx.Value(principalKey{}).(Principal); ok {
		return p
	}
	return Principal{}
}

// CallContext 是工具执行时可见的调用环境。
type CallContext struct {
	Ctx       context.Context
	Principal Principal
	SessionID string
	// CallID 是这次调用在审计里的编号。
	CallID          string
	ProtocolVersion string
}

// Handler 是一个可被 MCP 客户端调用的工具。
type Handler interface {
	Definition() ToolDef
	Call(cc *CallContext, args json.RawMessage) (*CallToolResult, error)
}

// ContextualHandler 允许工具按调用方身份动态生成工具定义（如按 allowed_targets 裁剪 target enum）。
type ContextualHandler interface {
	Handler
	DefinitionFor(p Principal) ToolDef
}

// AuditScoper 由知道自己会在哪执行的工具实现，执行前调用。审计据此记机器和上游，不从参数里猜：
// 省略 target 时参数里没有机器名，上游工具也可能自己有个叫 target 的参数。
type AuditScoper interface {
	AuditScope(p Principal, args json.RawMessage) (target, upstream string)
}

// Auditor 接收工具调用审计事件。每次执行先 ToolStart、后 ToolCall，各一次，detail.CallID 相同；
// 没有执行就被挡下的（工具不存在、正在停机）只有 ToolCall。
type Auditor interface {
	// ToolStart 在工具开始执行前调用。服务中途没了，下次启动靠它补上这次调用的记录。
	ToolStart(p Principal, session, tool string, args json.RawMessage, detail *CallAudit)
	// ToolCall 在调用结束后调用，extra 是工具附带的执行细节。
	ToolCall(p Principal, session, tool string, args json.RawMessage, isError bool, errMsg string,
		dur time.Duration, extra *CallAudit)
}

type nopAuditor struct{}

func (nopAuditor) ToolStart(Principal, string, string, json.RawMessage, *CallAudit) {}

func (nopAuditor) ToolCall(Principal, string, string, json.RawMessage, bool, string, time.Duration, *CallAudit) {
}

// Server 持有工具注册表并负责 JSON-RPC 方法分发。
type Server struct {
	info Implementation
	// instructions 每次 initialize 时调用，便于把运行期才拿到说明的上游算进去。
	instructions func() string
	log          *slog.Logger
	auditor      Auditor
	// warmup 在回答 initialize 和 tools/list 之前调用，见 SetWarmup。
	warmup func(context.Context)

	mu    sync.RWMutex
	tools map[string]Handler

	calls callTable
}

func NewServer(info Implementation, instructions func() string, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		info:         info,
		instructions: instructions,
		log:          log,
		auditor:      nopAuditor{},
		tools:        map[string]Handler{},
	}
}

func (s *Server) SetAuditor(a Auditor) {
	if a != nil {
		s.auditor = a
	}
}

// SetWarmup 设置回答 initialize 和 tools/list 之前要等的事，例如上游定义还没取到。
// 等多久由 wait 自己控制。客户端可能会缓存这两个结果，一开始给了占位就会一直是占位。
func (s *Server) SetWarmup(wait func(context.Context)) { s.warmup = wait }

// Register 注册工具，重名会 panic（属于启动期编程错误）。
func (s *Server) Register(hs ...Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range hs {
		name := h.Definition().Name
		if _, dup := s.tools[name]; dup {
			panic("mcp: 工具重复注册: " + name)
		}
		s.tools[name] = h
	}
}

// ToolNames 返回已注册工具名（已排序）。
func (s *Server) ToolNames() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.tools))
	for n := range s.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Dispatch 处理单条消息；返回 nil 表示这是一条通知，无需回复。
func (s *Server) Dispatch(ctx context.Context, sessionID, protoVer string, msg *Message) *Response {
	if msg.JSONRPC != "" && msg.JSONRPC != jsonRPCVersion {
		return newErrorResponse(msg.ID, Errorf(CodeInvalidRequest, "jsonrpc 必须为 %q", jsonRPCVersion))
	}
	if msg.Method == "" {
		// 这是客户端对服务端请求的回复；本服务不发起请求，直接忽略。
		return nil
	}

	notify := msg.IsNotification()
	result, rpcErr := s.call(ctx, sessionID, protoVer, msg)
	if notify {
		if rpcErr != nil {
			s.log.Warn("通知处理失败", "method", msg.Method, "err", rpcErr.Message)
		}
		return nil
	}
	if rpcErr == errNoReply {
		return nil
	}
	if rpcErr != nil {
		return newErrorResponse(msg.ID, rpcErr)
	}
	return newResponse(msg.ID, result)
}

// errNoReply 表示请求已被客户端取消，按规范不再回结果。
var errNoReply = &RPCError{Message: "请求已取消"}

func (s *Server) call(ctx context.Context, sessionID, protoVer string, msg *Message) (any, *RPCError) {
	if s.warmup != nil && (msg.Method == "initialize" || msg.Method == "tools/list") {
		s.warmup(ctx)
	}
	switch msg.Method {
	case "initialize":
		return s.handleInitialize(msg.Params)

	case "notifications/cancelled":
		s.handleCancelled(ctx, sessionID, msg.Params)
		return map[string]any{}, nil

	case "notifications/initialized", "notifications/progress", "notifications/roots/list_changed":
		return map[string]any{}, nil

	case "ping":
		return map[string]any{}, nil

	case "logging/setLevel":
		return map[string]any{}, nil

	case "tools/list":
		return s.handleListTools(ctx), nil

	case "tools/call":
		return s.handleCallTool(ctx, sessionID, protoVer, msg)

	// 未声明能力但部分客户端仍会探测，返回空列表比报错更省事。
	case "prompts/list":
		return map[string]any{"prompts": []any{}}, nil
	case "resources/list":
		return map[string]any{"resources": []any{}}, nil
	case "resources/templates/list":
		return map[string]any{"resourceTemplates": []any{}}, nil

	default:
		return nil, Errorf(CodeMethodNotFound, "未知方法 %q", msg.Method)
	}
}

func (s *Server) handleInitialize(raw json.RawMessage) (any, *RPCError) {
	var p InitializeParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, Errorf(CodeInvalidParams, "initialize 参数无法解析: %v", err)
		}
	}
	version := negotiate(p.ProtocolVersion)
	s.log.Info("MCP 初始化", "client", p.ClientInfo.Name, "client_version", p.ClientInfo.Version,
		"requested", p.ProtocolVersion, "negotiated", version)
	instructions := ""
	if s.instructions != nil {
		instructions = s.instructions()
	}
	return InitializeResult{
		ProtocolVersion: version,
		Capabilities: ServerCapabilities{
			Tools:   &ToolsCapability{},
			Logging: &struct{}{},
		},
		ServerInfo:   s.info,
		Instructions: instructions,
	}, nil
}

// negotiate 选出双方都支持的协议版本；客户端请求未知版本时回落到最新支持版本。
func negotiate(requested string) string {
	for _, v := range SupportedProtocols {
		if v == requested {
			return v
		}
	}
	return ProtocolLatest
}

func (s *Server) handleListTools(ctx context.Context) ListToolsResult {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := PrincipalFromContext(ctx)
	defs := make([]ToolDef, 0, len(s.tools))
	for _, h := range s.tools {
		if ch, ok := h.(ContextualHandler); ok {
			defs = append(defs, ch.DefinitionFor(p))
		} else {
			defs = append(defs, h.Definition())
		}
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].Name < defs[j].Name })
	return ListToolsResult{Tools: defs}
}

// handleCancelled 叫停客户端要取消的那次工具调用。只有工具调用会登记，别的请求（包括 initialize）不受影响；
// 找不到就忽略：多半是刚好已经结束。
func (s *Server) handleCancelled(ctx context.Context, sessionID string, raw json.RawMessage) {
	var p CancelledParams
	if json.Unmarshal(raw, &p) != nil {
		return
	}
	id := requestKey(p.RequestID)
	if id == "" {
		return
	}
	n := s.calls.cancelRequest(sessionID, isSessionless(ctx), PrincipalFromContext(ctx), id)
	s.log.Info("收到取消通知", "request_id", Truncate(string(p.RequestID), 64), "stopped", n,
		"reason", Truncate(p.Reason, 200))
}

func (s *Server) handleCallTool(ctx context.Context, sessionID, protoVer string, msg *Message) (any, *RPCError) {
	var p CallToolParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		return nil, Errorf(CodeInvalidParams, "tools/call 参数无法解析: %v", err)
	}
	s.mu.RLock()
	h, ok := s.tools[p.Name]
	s.mu.RUnlock()
	args := p.Arguments
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	call := &activeCall{
		principal: PrincipalFromContext(ctx), session: sessionID, sessionless: isSessionless(ctx),
		requestID: requestKey(msg.ID), tool: p.Name, args: args,
		detail: CallAudit{CallID: idgen.New("call")}, start: time.Now(),
	}
	if !ok {
		call.tool = Truncate(p.Name, 128)
		s.audit(call, true, "未知工具", &call.detail)
		return nil, Errorf(CodeMethodNotFound, "未知工具 %q，可用工具: %s",
			p.Name, strings.Join(s.ToolNames(), ", "))
	}
	if sc, ok := h.(AuditScoper); ok {
		call.detail.Target, call.detail.Upstream = sc.AuditScope(call.principal, args)
	}
	ctx, ok = s.calls.begin(ctx, call)
	if !ok {
		call.detail.MarkStopped(ErrShutdown)
		res := ToolError("%s，%s 没有执行，稍后重试。", ErrShutdown, p.Name)
		s.audit(call, true, res.Content[0].Text, &call.detail)
		return res, nil
	}
	defer s.calls.end(call)
	s.auditor.ToolStart(call.principal, sessionID, p.Name, args, &call.detail)

	cc := &CallContext{
		Ctx:             ctx,
		Principal:       call.principal,
		SessionID:       sessionID,
		CallID:          call.detail.CallID,
		ProtocolVersion: protoVer,
	}
	res, err := s.safeCall(h, cc, args)
	dur := time.Since(call.start)

	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	} else if res != nil && res.IsError && len(res.Content) > 0 {
		errMsg = Truncate(res.Content[0].Text, 300)
	}
	isErr := err != nil || (res != nil && res.IsError)
	extra := call.detail
	if res != nil && res.Audit != nil {
		extra = *res.Audit
		extra.CallID, extra.Target, extra.Upstream = call.detail.CallID, call.detail.Target, call.detail.Upstream
	}
	var rpcErr *RPCError
	isRPCErr := asRPCError(err, &rpcErr)
	// 被叫停时没跑完才算数：恰好同时正常结束、或有退出码的，按它自己的结果记。
	if cause := StopCause(ctx); cause != nil && !isRPCErr && (isErr || res == nil) && extra.ExitCode == nil {
		explained := extra.stopped()
		extra.MarkStopped(cause)
		if !explained {
			res, err = stoppedResult(h, cause, errMsg), nil
		}
	}
	s.audit(call, isErr, errMsg, &extra)

	if extra.Canceled {
		return nil, errNoReply
	}
	if isRPCErr {
		// 协议层错误（参数非法等）用 JSON-RPC error；其余按 isError 回给模型。
		return nil, rpcErr
	}
	if err != nil {
		s.log.Warn("工具执行出错", "tool", p.Name, "err", err, "dur", dur)
		return ToolError("%s 执行失败: %v", p.Name, err), nil
	}
	if res == nil {
		return ToolError("%s 未返回任何结果", p.Name), nil
	}
	s.log.Info("工具调用", "tool", p.Name, "user", cc.Principal.Subject,
		"dur_ms", dur.Milliseconds(), "is_error", res.IsError)
	return res, nil
}

// audit 给一次调用写下唯一的结束记录。
func (s *Server) audit(c *activeCall, isErr bool, errMsg string, extra *CallAudit) {
	c.audited.Do(func() {
		s.auditor.ToolCall(c.principal, c.session, c.tool, c.args, isErr, errMsg, time.Since(c.start), extra)
	})
}

// stoppedResult 是工具被叫停、自己又没说明做到哪一步时的返回。做没做完说不准，
// 除了内置的只读工具，都不能让模型以为可以放心重试。
func stoppedResult(h Handler, cause error, errMsg string) *CallToolResult {
	def := h.Definition()
	next := "它可能已经生效，也可能还在执行，重试前先查实际状态"
	if a := def.Annotations; a != nil && a.ReadOnlyHint != nil && *a.ReadOnlyHint {
		next = "这是只读操作，可以重试"
	}
	if errMsg != "" {
		errMsg = "\n\n" + errMsg
	}
	return ToolError("%s 没有执行完：%s。%s。%s", def.Name, cause, next, errMsg)
}

// Shutdown 停止接受新的工具调用，叫停正在执行的，并等它们写完审计。
// ctx 到期还没结束的，按"可能还在执行"补上审计，之后它们真的结束了也不会再写。可以重复调用。
func (s *Server) Shutdown(ctx context.Context) {
	select {
	case <-s.StopCalls():
		return
	case <-ctx.Done():
	}
	for _, c := range s.calls.remaining() {
		extra := c.detail
		extra.MarkStopped(ErrShutdown)
		s.audit(c, true, "停机时还没结束，没有等到结果；可能还在执行", &extra)
		s.log.Warn("停机时仍有调用没结束", "tool", c.tool, "dur", time.Since(c.start))
	}
}

// StopCalls 是 Shutdown 的前半步：不再接新调用、叫停在跑的，不等它们结束。
// 返回的 channel 在全部结束后关闭。
func (s *Server) StopCalls() <-chan struct{} { return s.calls.shutdown() }

// safeCall 拦截工具里的 panic，避免一个坏工具带崩整个服务。
func (s *Server) safeCall(h Handler, cc *CallContext, args json.RawMessage) (res *CallToolResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("工具 panic", "tool", h.Definition().Name, "panic", r,
				"stack", string(debug.Stack()))
			res, err = nil, fmt.Errorf("内部错误: %v", r)
		}
	}()
	return h.Call(cc, args)
}

func asRPCError(err error, out **RPCError) bool {
	if e, ok := err.(*RPCError); ok {
		*out = e
		return true
	}
	return false
}
