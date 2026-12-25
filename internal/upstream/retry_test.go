package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
)

// flakyUpstream 在前 fail 次 tools/call 上按 mode 制造故障，之后交给 fakeUpstream 正常处理。
type flakyUpstream struct {
	*fakeUpstream
	mode string // eof | reset | sse-stall | http500
	fail atomic.Int32
	hits atomic.Int32
}

// drain 读出请求体，并给回一个能再读一遍的请求。
func drain(r *http.Request) ([]byte, *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, r
}

func (f *flakyUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, r := drain(r)
	if bytes.Contains(body, []byte(`"tools/call"`)) {
		f.hits.Add(1)
		if f.fail.Add(-1) >= 0 {
			f.misbehave(w, r)
			return
		}
	}
	f.fakeUpstream.ServeHTTP(w, r)
}

func (f *flakyUpstream) misbehave(w http.ResponseWriter, r *http.Request) {
	switch f.mode {
	case "eof", "reset":
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			panic(err)
		}
		if tc, ok := conn.(*net.TCPConn); ok && f.mode == "reset" {
			_ = tc.SetLinger(0) // 关闭时发 RST
		}
		_ = conn.Close()
	case "sse-stall":
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	case "http500":
		http.Error(w, "boom", http.StatusInternalServerError)
	}
}

func newFlaky(t *testing.T, mode string, fail int32, ann *config.UpstreamToolAnnotations) (*Manager, *flakyUpstream) {
	t.Helper()
	f := &flakyUpstream{fakeUpstream: newFake(), mode: mode}
	f.fail.Store(fail)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg := testConfig(srv.URL + "/mcp")
	cfg.Timeout = 500 * time.Millisecond
	if ann != nil {
		cfg.ToolAnnotations = map[string]config.UpstreamToolAnnotations{"echo": *ann}
	}
	m := New([]config.Upstream{cfg}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(m.Close)
	return m, f
}

func TestManagerRetriesIdempotentToolOnTransientError(t *testing.T) {
	tr := true
	for _, mode := range []string{"eof", "reset", "sse-stall"} {
		t.Run(mode, func(t *testing.T) {
			m, f := newFlaky(t, mode, 1, &config.UpstreamToolAnnotations{IdempotentHint: &tr})
			res, err := m.Call(context.Background(), "fake", "echo", json.RawMessage(`{"q":1}`))
			if err != nil {
				t.Fatalf("偶发连接故障后应重试成功: %v", err)
			}
			if len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, `echo:{"q":1}`) {
				t.Errorf("重试后的结果不对: %+v", res.Content)
			}
			if n := f.hits.Load(); n != 2 {
				t.Errorf("应恰好调用上游 2 次，实际 %d", n)
			}
		})
	}
}

func TestManagerRetryIsLimited(t *testing.T) {
	tr, fa := true, false
	cases := []struct {
		name     string
		mode     string
		fail     int32
		ann      *config.UpstreamToolAnnotations
		wantHits int32
		wantMsg  string
	}{
		{"只重试一次", "eof", 2, &config.UpstreamToolAnnotations{IdempotentHint: &tr}, 2, "已重试一次"},
		{"只标 read_only 不重试", "eof", 1, &config.UpstreamToolAnnotations{ReadOnlyHint: &tr}, 1, "EOF"},
		{"idempotent=false 不重试", "reset", 1, &config.UpstreamToolAnnotations{ReadOnlyHint: &tr, IdempotentHint: &fa}, 1, "reset"},
		{"未标注不重试", "eof", 1, nil, 1, "EOF"},
		{"HTTP 错误不重试", "http500", 1, &config.UpstreamToolAnnotations{IdempotentHint: &tr}, 1, "HTTP 500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, f := newFlaky(t, tc.mode, tc.fail, tc.ann)
			_, err := m.Call(context.Background(), "fake", "echo", json.RawMessage(`{}`))
			if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("应报错且包含 %q，实际 %v", tc.wantMsg, err)
			}
			if n := f.hits.Load(); n != tc.wantHits {
				t.Errorf("应调用上游 %d 次，实际 %d", tc.wantHits, n)
			}
		})
	}
}

// TestManagerNoRetryWhenCallerGaveUp 确认调用方自己超时或取消时不再重试。
func TestManagerNoRetryWhenCallerGaveUp(t *testing.T) {
	tr := true
	m, f := newFlaky(t, "sse-stall", 1, &config.UpstreamToolAnnotations{IdempotentHint: &tr})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := m.Call(ctx, "fake", "echo", json.RawMessage(`{}`)); err == nil {
		t.Fatal("调用方超时应返回错误")
	}
	if n := f.hits.Load(); n != 1 {
		t.Errorf("调用方已放弃时不应重试，实际调用 %d 次", n)
	}
}
