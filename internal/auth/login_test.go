package auth

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/noir017/runabout/internal/audit"
	"github.com/noir017/runabout/internal/config"
)

func newTestServer(t *testing.T, edit func(*config.Config)) *Server {
	t.Helper()
	cfg := config.Default()
	edit(cfg)
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	aud, _ := audit.New(config.Audit{}, log)
	srv, err := New(cfg, store, aud, log)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

// TestUnknownUserCostsTheSame 验证用户名不存在时比对的假哈希和真用户强度一致，
// 否则光看响应时间就能试出用户名。
func TestUnknownUserCostsTheSame(t *testing.T) {
	srv := newTestServer(t, func(c *config.Config) {
		c.Auth.Users = []config.User{{Username: "a", PasswordHash: "$2a$04$x"},
			{Username: "b", PasswordHash: "$2a$13$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"}}
	})
	if cost, err := bcrypt.Cost([]byte(srv.fakeHash)); err != nil || cost != 13 {
		t.Errorf("假哈希强度应取已配置用户里最高的 13，实际 %d（%v）", cost, err)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(fakeHashFor(nil)), []byte("x")); err != bcrypt.ErrMismatchedHashAndPassword {
		t.Errorf("假哈希应能走完整个比对，实际 %v", err)
	}
}

func TestLoginLimiter(t *testing.T) {
	var l loginLimiter
	now := time.Now()
	for i := range loginFreeTries {
		if w := l.begin("k", now); w != 0 {
			t.Fatalf("第 %d 次不该等，实际 %s", i+1, w)
		}
	}
	// 每多错一次等待翻倍，直到上限；等待期内再来不算次数，也不放行。
	for want := time.Second; want < loginMaxWait; want *= 2 {
		if w := l.begin("k", now); w != want {
			t.Fatalf("应等 %s，实际 %s", want, w)
		}
		if w := l.begin("k", now.Add(want/2)); w != want/2 {
			t.Fatalf("等待期内应还剩 %s，实际 %s", want/2, w)
		}
		now = now.Add(want)
		if w := l.begin("k", now); w != 0 {
			t.Fatalf("等够 %s 后应放行一次，实际还要等 %s", want, w)
		}
	}
	if w := l.begin("k", now); w != loginMaxWait {
		t.Errorf("等待应封顶在 %s，实际 %s", loginMaxWait, w)
	}
	if w := l.begin("other", now); w != 0 {
		t.Errorf("别的来源不该受影响，实际要等 %s", w)
	}
	if w := l.begin("k", now.Add(loginMaxWait+loginForget)); w != 0 {
		t.Errorf("隔久了应重新计数，实际要等 %s", w)
	}
	for i := range 3 * loginMaxKeys {
		l.begin(string(rune(i+1000)), now)
	}
	if len(l.fails) > loginMaxKeys {
		t.Errorf("记录数应有上限，实际 %d", len(l.fails))
	}
}

func TestClientIP(t *testing.T) {
	req := func(remote string, headers map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.RemoteAddr = remote
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}
	for _, tc := range []struct {
		name    string
		trust   bool
		headers map[string]string
		want    string
	}{
		{"没有代理头", true, nil, "192.0.2.1"},
		{"CF 头", true, map[string]string{"CF-Connecting-IP": "203.0.113.7", "X-Forwarded-For": "198.51.100.1"}, "203.0.113.7"},
		{"XFF 取反代追加的那个", true, map[string]string{"X-Forwarded-For": "1.1.1.1, 203.0.113.9"}, "203.0.113.9"},
		{"头里不是 IP", true, map[string]string{"X-Forwarded-For": "bogus\nline"}, "192.0.2.1"},
		{"不信任代理", false, map[string]string{"CF-Connecting-IP": "203.0.113.7", "X-Forwarded-For": "203.0.113.9"}, "192.0.2.1"},
	} {
		srv := newTestServer(t, func(c *config.Config) { c.Server.TrustProxy = tc.trust })
		if got := srv.clientIP(req("192.0.2.1:5555", tc.headers)); got != tc.want {
			t.Errorf("%s：应为 %s，实际 %s", tc.name, tc.want, got)
		}
	}
}
