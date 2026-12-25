package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

// 一次调用被中途叫停的原因，作为 context 的 cause 传给工具，用 StopCause 取。
var (
	ErrClientGone = errors.New("调用方断开了连接")
	ErrCanceled   = errors.New("调用方取消了这次调用")
	ErrShutdown   = errors.New("服务正在停机或重启")
)

// StopCause 返回这次调用被叫停的原因，ctx 用 CallContext.Ctx；没被叫停（包括只是超时）返回 nil。
func StopCause(ctx context.Context) error {
	if !errors.Is(ctx.Err(), context.Canceled) {
		return nil
	}
	if cause := context.Cause(ctx); cause == ErrCanceled || cause == ErrShutdown {
		return cause
	}
	return ErrClientGone
}

// activeCall 是一次正在执行的工具调用。
type activeCall struct {
	principal Principal
	session   string // 写进审计的会话 id
	// sessionless 表示客户端没带会话头，session 是服务端临时补的，客户端并不知道。
	sessionless bool
	requestID   string // requestKey 规整过的 JSON-RPC 请求 id，没有为空
	tool        string
	args        json.RawMessage
	detail      CallAudit // 执行前就定下来的审计细节
	start       time.Time

	cancel context.CancelCauseFunc
	// audited 保证一次调用只写一条审计：正常结束和停机时的兜底谁先到算谁的。
	audited sync.Once
}

// callTable 登记正在执行的工具调用，停机时据此逐个叫停并等它们写完审计。
type callTable struct {
	mu      sync.Mutex
	active  map[*activeCall]struct{}
	closing bool
	// idle 在停机后最后一次调用离开时关闭。
	idle chan struct{}
}

// begin 登记一次调用，返回它专用的 context；正在停机时返回 false，调用不该再执行。
func (t *callTable) begin(ctx context.Context, c *activeCall) (context.Context, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return ctx, false
	}
	ctx, c.cancel = context.WithCancelCause(ctx)
	if t.active == nil {
		t.active = map[*activeCall]struct{}{}
	}
	t.active[c] = struct{}{}
	return ctx, true
}

// end 注销一次调用，要在它的审计写完之后。
func (t *callTable) end(c *activeCall) {
	c.cancel(nil)
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.active, c)
	t.closeIfIdleLocked()
}

func (t *callTable) closeIfIdleLocked() {
	if t.closing && len(t.active) == 0 {
		select {
		case <-t.idle:
		default:
			close(t.idle)
		}
	}
}

// cancelRequest 按取消通知叫停调用，返回叫停了几个。带会话头的只认同一会话里的请求 id；
// 没带的只认同一凭据、同样没带会话头的调用，对应多个时分不清是谁的，都不动。
func (t *callTable) cancelRequest(session string, sessionless bool, p Principal, requestID string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	var hit []*activeCall
	for c := range t.active {
		if c.requestID == requestID && c.sessionless == sessionless && (sessionless || c.session == session) &&
			c.principal.sameClient(p) {
			hit = append(hit, c)
		}
	}
	if sessionless && len(hit) != 1 {
		return 0
	}
	for _, c := range hit {
		c.cancel(ErrCanceled)
	}
	return len(hit)
}

// sameClient 报告两次请求是不是同一个凭据发的。不比 TokenID：令牌在调用期间可能换新。
func (p Principal) sameClient(o Principal) bool {
	return p.Subject == o.Subject && p.ClientID == o.ClientID && p.Method == o.Method
}

// requestKey 把请求 id 规整成可比较的形式：字符串解开转义，与同样写法的数字仍然区分。
func requestKey(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	var s string
	if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &s) == nil {
		return "s:" + s
	}
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	return "n:" + string(raw)
}

type sessionlessKey struct{}

// withoutSession 标记这个请求没带会话头。
func withoutSession(ctx context.Context) context.Context {
	return context.WithValue(ctx, sessionlessKey{}, true)
}

func isSessionless(ctx context.Context) bool {
	v, _ := ctx.Value(sessionlessKey{}).(bool)
	return v
}

// shutdown 不再接新调用，并叫停全部在跑的；返回的 channel 在它们都离开后关闭。可以重复调用。
func (t *callTable) shutdown() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.closing {
		t.closing = true
		t.idle = make(chan struct{})
	}
	for c := range t.active {
		c.cancel(ErrShutdown)
	}
	t.closeIfIdleLocked()
	return t.idle
}

// remaining 返回还没离开的调用。
func (t *callTable) remaining() []*activeCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]*activeCall, 0, len(t.active))
	for c := range t.active {
		out = append(out, c)
	}
	return out
}
