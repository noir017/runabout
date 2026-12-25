package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// journal 记下审计器收到的每一次开始和结束。
type journal struct {
	mu     sync.Mutex
	starts map[string]int
	ends   map[string]int
	last   CallAudit
	msg    string
	tool   string
}

func (j *journal) ToolStart(_ Principal, _, _ string, _ json.RawMessage, d *CallAudit) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.starts[d.CallID]++
}

func (j *journal) ToolCall(_ Principal, _, tool string, _ json.RawMessage, _ bool, msg string, _ time.Duration, d *CallAudit) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.ends[d.CallID]++
	j.last, j.msg, j.tool = *d, msg, tool
}

func (j *journal) counts() (starts, ends int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.starts), len(j.ends)
}

// funcTool 是行为由测试给的工具。
type funcTool struct {
	name     string
	readOnly bool
	call     func(cc *CallContext) (*CallToolResult, error)
}

func (f funcTool) Definition() ToolDef {
	return ToolDef{Name: f.name, Annotations: &ToolAnnotations{ReadOnlyHint: Ptr(f.readOnly)}}
}

func (f funcTool) Call(cc *CallContext, _ json.RawMessage) (*CallToolResult, error) {
	return f.call(cc)
}

func newJournaled(tools ...Handler) (*Server, *journal) {
	s := NewServer(Implementation{Name: "t"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	j := &journal{starts: map[string]int{}, ends: map[string]int{}}
	s.SetAuditor(j)
	s.Register(tools...)
	return s, j
}

func callMsg(id, tool string) *Message {
	return &Message{JSONRPC: "2.0", ID: json.RawMessage(id), Method: "tools/call",
		Params: json.RawMessage(`{"name":"` + tool + `","arguments":{}}`)}
}

func resultText(t *testing.T, r *Response) string {
	t.Helper()
	if r == nil {
		t.Fatal("没有响应")
	}
	res, ok := r.Result.(*CallToolResult)
	if !ok || len(res.Content) == 0 {
		t.Fatalf("不是工具结果: %+v", r)
	}
	return res.Content[0].Text
}

// untilStopped 是听 context 的工具，不说明自己做到了哪一步。
func untilStopped(cc *CallContext) (*CallToolResult, error) {
	<-cc.Ctx.Done()
	return nil, cc.Ctx.Err()
}

// 停机叫停调用：返回里不能让人以为可以放心重试（内置只读工具除外），停机后的新调用不执行。
func TestShutdownStopsCallsWithReason(t *testing.T) {
	s, j := newJournaled(funcTool{name: "change", call: untilStopped}, funcTool{name: "look", readOnly: true, call: untilStopped})
	got := map[string]chan string{"change": make(chan string, 1), "look": make(chan string, 1)}
	for name, ch := range got {
		go func() { ch <- resultText(t, s.Dispatch(context.Background(), "s", "", callMsg("1", name))) }()
	}
	for n := 0; n < 2; n, _ = j.counts() {
		time.Sleep(time.Millisecond)
	}
	s.Shutdown(context.Background())
	if text := <-got["change"]; !strings.Contains(text, "停机") || !strings.Contains(text, "可能还在执行") {
		t.Errorf("会改东西的工具应说可能还在执行: %s", text)
	}
	if text := <-got["look"]; !strings.Contains(text, "可以重试") {
		t.Errorf("只读工具应说可以重试: %s", text)
	}
	if !j.last.Shutdown || j.last.ClientGone {
		t.Errorf("审计应标停机: %+v", j.last)
	}
	if text := resultText(t, s.Dispatch(context.Background(), "s", "", callMsg("2", "change"))); !strings.Contains(text, "没有执行") {
		t.Errorf("停机后的调用应说没有执行: %s", text)
	}
	if starts, ends := j.counts(); starts != 2 || ends != 3 {
		t.Errorf("三次调用各一条结束记录，被挡下的不登记开始；得到开始 %d、结束 %d", starts, ends)
	}
}

// 叫不停的工具由停机兜底写审计，它之后真的结束了也不再写第二条。
func TestShutdownAuditsStuckCallOnce(t *testing.T) {
	release, returned := make(chan struct{}), make(chan struct{})
	s, j := newJournaled(funcTool{name: "stuck", call: func(*CallContext) (*CallToolResult, error) {
		<-release
		return Text("ok"), nil
	}})
	go func() { s.Dispatch(context.Background(), "s", "", callMsg("1", "stuck")); close(returned) }()
	for n := 0; n < 1; n, _ = j.counts() {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	s.Shutdown(ctx)
	if _, ends := j.counts(); ends != 1 || !j.last.Shutdown || !strings.Contains(j.msg, "可能还在执行") {
		t.Fatalf("停机兜底应写一条、写明可能还在执行: %d 条, %+v %q", ends, j.last, j.msg)
	}
	close(release)
	<-returned
	for id, n := range j.ends {
		if n != 1 {
			t.Errorf("%s 写了 %d 条", id, n)
		}
	}
}

// 客户端断开的判断在分发层统一做，不靠每个工具自己标；已经正常跑完的不改口。
func TestClientGoneIsMarkedForEveryTool(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s, j := newJournaled(
		funcTool{name: "wait", call: untilStopped},
		funcTool{name: "done", call: func(*CallContext) (*CallToolResult, error) { return Text("ok"), nil }},
		funcTool{name: "exit", call: func(*CallContext) (*CallToolResult, error) {
			res := ToolError("exit 3")
			res.Audit = &CallAudit{ExitCode: Ptr(3)}
			return res, nil
		}},
		funcTool{name: "boom", call: func(*CallContext) (*CallToolResult, error) { return nil, errors.New("坏了") }},
	)
	s.Dispatch(ctx, "s", "", callMsg("1", "boom"))
	if j.last.ClientGone {
		t.Error("没断开的普通报错不该标 client_gone")
	}
	cancel()
	for tool, want := range map[string]bool{"wait": true, "done": false, "exit": false} {
		s.Dispatch(ctx, "s", "", callMsg("1", tool))
		if j.tool != tool || j.last.ClientGone != want {
			t.Errorf("%s 的 client_gone 应为 %v: %+v", tool, want, j.last)
		}
	}
}

// 取消只认同一个凭据；请求 id 的字符串和数字不是一回事；会话之间互不影响。
func TestCancelRequestMatching(t *testing.T) {
	alice, bob := Principal{Subject: "alice", Method: "static"}, Principal{Subject: "bob", Method: "static"}
	cases := []struct {
		name        string
		session     string
		sessionless bool
		who         Principal
		id          string
		want        int
	}{
		{"同会话同 id", "s1", false, alice, `1`, 1},
		{"令牌换新后仍是同一客户端", "s1", false, Principal{Subject: "alice", Method: "static", TokenID: "new"}, `1`, 1},
		{"别的会话", "s2", false, alice, `1`, 0},
		{"别的凭据拿到了会话 id", "s1", false, bob, `1`, 0},
		{"字符串 id", "s1", false, alice, `"1"`, 0},
		{"没带会话头，只对应一个", "tmp", true, bob, `1`, 1},
		{"没带会话头，对应两个", "tmp", true, alice, `1`, 0},
		{"没有这个 id", "s1", false, alice, `9`, 0},
	}
	for _, tc := range cases {
		var table callTable
		add := func(session string, sessionless bool, who Principal) {
			table.begin(context.Background(), &activeCall{session: session, sessionless: sessionless, principal: who, requestID: requestKey(json.RawMessage(`1`))})
		}
		add("s1", false, alice)
		add("t1", true, alice)
		add("t2", true, alice)
		add("t3", true, bob)
		if got := table.cancelRequest(tc.session, tc.sessionless, tc.who, requestKey(json.RawMessage(tc.id))); got != tc.want {
			t.Errorf("%s：叫停 %d 个，应为 %d", tc.name, got, tc.want)
		}
	}
}
