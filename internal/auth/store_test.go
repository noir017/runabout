package auth

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/audit"
	"github.com/noir017/runabout/internal/config"
)

// TestProtectSlidingRenewal 验证 Protect 按开关决定是否给剩余不足一半的令牌顺延。
func TestProtectSlidingRenewal(t *testing.T) {
	for _, sliding := range []bool{true, false} {
		cfg := config.Default()
		cfg.Auth.AccessTokenTTL = time.Hour
		cfg.Auth.AccessTokenSliding = sliding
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
		raw, tok := store.IssueAccessToken("c", "u", "", "", 10*time.Minute, "")

		h := srv.Protect(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("sliding=%v：有效令牌应放行，实际 %d", sliding, rec.Code)
		}

		got, _ := store.LookupAccessToken(raw)
		renewed := got.ExpiresAt.After(tok.ExpiresAt.Add(30 * time.Minute))
		if renewed != sliding {
			t.Errorf("sliding=%v：到期时间 %s → %s，续期结果不符", sliding, tok.ExpiresAt, got.ExpiresAt)
		}
	}
}

// TestRenewAccessToken 钉住滑动续期的边界：不足一半才续、只延不缩、过期不救、续期落盘。
func TestRenewAccessToken(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	const ttl = time.Hour

	_, fresh := s.IssueAccessToken("c", "u", "", "", ttl, "")
	if s.RenewAccessToken(fresh.Hash, ttl) {
		t.Error("剩余有效期过半的令牌不该续期")
	}

	_, short := s.IssueAccessToken("c", "u", "", "", 10*time.Minute, "")
	before := short.ExpiresAt
	if !s.RenewAccessToken(short.Hash, ttl) {
		t.Fatal("剩余不足一半的令牌应当续期")
	}
	if short.ExpiresAt != before {
		t.Error("续期不该原地改旧记录，并发读者还拿着它")
	}
	got := s.data.Tokens[short.Hash].ExpiresAt
	if d := time.Until(got); d < ttl-time.Minute || d > ttl {
		t.Errorf("续期后应顺延到约 now+ttl，实际还剩 %s", d)
	}

	_, long := s.IssueAccessToken("c", "u", "", "", 48*time.Hour, "")
	if s.RenewAccessToken(long.Hash, ttl) {
		t.Error("比 ttl 还长的令牌不该被缩短")
	}

	_, dead := s.IssueAccessToken("c", "u", "", "", -time.Minute, "")
	if s.RenewAccessToken(dead.Hash, ttl) {
		t.Error("已过期的令牌不该被续回来")
	}
	if s.RenewAccessToken("no-such-hash", ttl) || s.RenewAccessToken(short.Hash, 0) {
		t.Error("不存在的令牌或 ttl<=0 应当直接返回 false")
	}

	reopened, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reopened.data.Tokens[short.Hash].ExpiresAt.Equal(got) {
		t.Error("续期结果应当落盘，重启后仍然有效")
	}
}
