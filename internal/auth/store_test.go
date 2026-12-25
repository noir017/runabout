package auth

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
		cfg.Auth.Users = []config.User{{Username: "u", PasswordHash: "$2a$04$x"}}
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
		store.SaveClient(&Client{ID: "c"})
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

func TestCleanLabel(t *testing.T) {
	cases := map[string]string{
		"  工作号 ":                "工作号",
		"a\x00b\nc\td":          "abcd",
		"":                      "",
		strings.Repeat("长", 80): strings.Repeat("长", labelMaxRunes),
	}
	for in, want := range cases {
		if got := CleanLabel(in); got != want {
			t.Errorf("CleanLabel(%q) = %q，应为 %q", in, got, want)
		}
	}
}

// TestClientLabels 覆盖备注的写入、同来源沿用、有歧义时不猜，以及只读汇总。
func TestClientLabels(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(id string, uris ...string) *Client {
		c := &Client{ID: id, Name: "Google", RedirectURIs: uris, CreatedAt: time.Now()}
		s.SaveClient(c)
		return c
	}
	a1 := mk("a1", "https://cb/a", "https://cb/a2")
	a2 := mk("a2", "https://cb/a2", "https://cb/a") // 顺序不同，来源应相同
	b1 := mk("b1", "https://cb/b")
	if a1.Source() != a2.Source() || a1.Source() == b1.Source() {
		t.Fatalf("来源指纹不对: a1=%s a2=%s b1=%s", a1.Source(), a2.Source(), b1.Source())
	}

	if got := s.SuggestLabel(a2); got != "" {
		t.Errorf("同来源还没有备注时不该有建议，得到 %q", got)
	}
	if !s.SetClientLabel("a1", "工作号") || s.SetClientLabel("a1", "工作号") || s.SetClientLabel("nope", "x") {
		t.Error("SetClientLabel 只该在客户端存在且备注有变化时返回 true")
	}
	if a1.Label != "" {
		t.Error("SetClientLabel 不该原地改旧记录")
	}
	if got := s.SuggestLabel(a2); got != "工作号" {
		t.Errorf("同来源应沿用已有备注，得到 %q", got)
	}
	if got := s.SuggestLabel(b1); got != "" {
		t.Errorf("不同来源不该沿用，得到 %q", got)
	}
	s.SetClientLabel("a2", "家里号")
	a3 := mk("a3", "https://cb/a", "https://cb/a2")
	if got := s.SuggestLabel(a3); got != "" {
		t.Errorf("同来源有两种备注时不该猜，得到 %q", got)
	}

	s.IssueAccessToken("a1", "u", "", "", time.Hour, "")
	s.IssueAccessToken("a1", "u", "", "", 2*time.Hour, "")
	list, err := ReadClients(dir, []config.User{{Username: "u"}})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ClientSummary{}
	for _, c := range list {
		byID[c.ID] = c
	}
	if len(byID) != 4 || byID["a1"].Label != "工作号" || byID["a1"].Source != a1.Source() {
		t.Errorf("ReadClients 汇总不对: %+v", list)
	}
	if d := time.Until(byID["a1"].TokenExpires); d < time.Hour+50*time.Minute {
		t.Errorf("TokenExpires 应取最晚到期的令牌，实际还剩 %s", d)
	}
	if !byID["b1"].TokenExpires.IsZero() {
		t.Error("没有令牌的客户端 TokenExpires 应为零值")
	}
}
