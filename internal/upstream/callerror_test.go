package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
)

// hangingUpstream 在 hang 指定的方法上一直不回，并把收到的取消通知交出来。
type hangingUpstream struct {
	*fakeUpstream
	hang      string
	hung      chan int64 // 挂住的请求 id
	cancelled chan string
}

func newHanging(t *testing.T, hang string) (*Manager, *hangingUpstream) {
	t.Helper()
	h := &hangingUpstream{fakeUpstream: newFake(), hang: hang, hung: make(chan int64, 4), cancelled: make(chan string, 4)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, replay := drain(r)
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
			Params struct {
				RequestID int64 `json:"requestId"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		switch req.Method {
		case h.hang:
			h.hung <- req.ID
			<-r.Context().Done()
		case "notifications/cancelled":
			h.cancelled <- fmt.Sprintf("%d@%s", req.Params.RequestID, r.Header.Get("Mcp-Session-Id"))
			w.WriteHeader(http.StatusAccepted)
		default:
			h.fakeUpstream.ServeHTTP(w, replay)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := testConfig(srv.URL)
	cfg.Timeout = 300 * time.Millisecond
	m := New([]config.Upstream{cfg}, discardLogger())
	t.Cleanup(m.Close)
	return m, h
}

func mustSay(t *testing.T, err error, want []string, not ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("应报错")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("报错应包含 %q: %v", w, err)
		}
	}
	for _, n := range not {
		if strings.Contains(err.Error(), n) {
			t.Errorf("报错不该包含 %q: %v", n, err)
		}
	}
}

const (
	maybeRan = "可能已经执行，也可能还在执行"
	notSent  = "请求没有发出，可以重试"
)

// 请求发没发出去决定了能不能放心重试，报错必须说清楚；超时和离开时还要通知上游取消。
func TestCallErrorSaysWhetherItMayHaveRun(t *testing.T) {
	bg := context.Background()
	gotCancel := func(t *testing.T, h *hangingUpstream) {
		t.Helper()
		want := fmt.Sprintf("%d@sess-1", <-h.hung)
		select {
		case got := <-h.cancelled:
			if got != want {
				t.Errorf("取消通知应指向 %s，得到 %s", want, got)
			}
		case <-time.After(3 * time.Second):
			t.Error("上游没收到取消通知")
		}
	}

	t.Run("超时", func(t *testing.T) {
		m, h := newHanging(t, "tools/call")
		_, err := m.Call(bg, "fake", "echo", nil)
		mustSay(t, err, []string{maybeRan, "300ms"}, "连接上游", notSent)
		gotCancel(t, h)
	})
	t.Run("客户端离开", func(t *testing.T) {
		m, h := newHanging(t, "tools/call")
		ctx, cancel := context.WithCancel(bg)
		time.AfterFunc(100*time.Millisecond, cancel)
		_, err := m.Call(ctx, "fake", "echo", nil)
		mustSay(t, err, []string{maybeRan, "断开"}, "连接上游", notSent)
		gotCancel(t, h)
	})
	t.Run("握手时超时", func(t *testing.T) {
		m, h := newHanging(t, "initialize")
		_, err := m.Call(bg, "fake", "echo", nil)
		mustSay(t, err, []string{notSent, "300ms"}, maybeRan)
		m.Close()
		if len(h.cancelled) != 0 {
			t.Error("initialize 不能取消")
		}
	})
	t.Run("没连上", func(t *testing.T) {
		m := New([]config.Upstream{testConfig("http://127.0.0.1:1/mcp")}, discardLogger())
		defer m.Close()
		_, err := m.Call(bg, "fake", "echo", nil)
		mustSay(t, err, []string{notSent, "连接上游"}, maybeRan)
	})
	t.Run("发出后断线", func(t *testing.T) {
		m, _ := newFlaky(t, "eof", 1, nil)
		_, err := m.Call(bg, "fake", "echo", nil)
		mustSay(t, err, []string{maybeRan, "EOF"}, notSent)
	})
	t.Run("网关报错", func(t *testing.T) {
		m, _ := newFlaky(t, "http500", 1, nil)
		_, err := m.Call(bg, "fake", "echo", nil)
		mustSay(t, err, []string{maybeRan, "HTTP 500"}, notSent)
	})
	t.Run("上游明确拒绝", func(t *testing.T) {
		cfg := testConfig("")
		srv := httptest.NewServer(newFake())
		defer srv.Close()
		cfg.URL, cfg.Tools = srv.URL, []string{"nope"}
		m := New([]config.Upstream{cfg}, discardLogger())
		defer m.Close()
		_, err := m.Call(bg, "fake", "nope", nil)
		mustSay(t, err, []string{"unknown tool"}, maybeRan, notSent)
	})
}

func TestStdioCallErrorSaysWhetherItMayHaveRun(t *testing.T) {
	bg := context.Background()
	log := filepath.Join(t.TempDir(), "cancelled")
	cfg := stdioConfig(t, "echo", map[string]string{"RB_STDIO_SLOW_MS": "1000", "RB_STDIO_CANCELLED": log})
	cfg.Timeout, cfg.RefreshInterval = 400*time.Millisecond, time.Hour
	m := New([]config.Upstream{cfg}, discardLogger())
	defer m.Close()

	_, err := m.Call(bg, "helper", "slow", nil)
	mustSay(t, err, []string{maybeRan, "400ms"}, notSent)
	ctx, cancel := context.WithCancel(bg)
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err = m.Call(ctx, "helper", "slow", nil)
	mustSay(t, err, []string{maybeRan, "断开"}, notSent)
	if _, err := m.Call(bg, "helper", "echo", nil); err != nil {
		t.Errorf("取消之后别的调用应正常: %v", err)
	}
	// initialize 是 1，两次 slow 是 2 和 3。
	if raw, _ := os.ReadFile(log); string(raw) != "2\n3\n" {
		t.Errorf("上游应收到两次取消通知，得到 %q", raw)
	}

	missing := stdioConfig(t, "echo", nil)
	missing.Command = []string{"/nonexistent/upstream"}
	m2 := New([]config.Upstream{missing}, discardLogger())
	defer m2.Close()
	_, err = m2.Call(bg, "helper", "echo", nil)
	mustSay(t, err, []string{notSent}, maybeRan)

	crash := stdioConfig(t, "crash", map[string]string{"RB_STDIO_MARKER": filepath.Join(t.TempDir(), "crashed")})
	m3 := New([]config.Upstream{crash}, discardLogger())
	defer m3.Close()
	_, err = m3.Call(bg, "helper", "echo", nil)
	mustSay(t, err, []string{maybeRan}, notSent)
}
