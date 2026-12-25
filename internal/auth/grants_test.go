package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/idgen"
)

// writeLegacyStore 写一份升级前格式的 oauth.json：记录里没有 cred 等后来加的字段。
func writeLegacyStore(t *testing.T, dir string) {
	t.Helper()
	future := time.Now().Add(24 * time.Hour).Format(time.RFC3339Nano)
	grant := func(raw string) map[string]any {
		return map[string]any{"hash": idgen.Hash(raw), "client_id": "client_old", "subject": "alice",
			"issued_at": time.Now().Format(time.RFC3339Nano), "expires_at": future}
	}
	access := grant("old-access")
	access["refresh_hash"] = idgen.Hash("old-refresh")
	raw, err := json.Marshal(map[string]any{
		"clients": map[string]any{"client_old": map[string]any{"client_id": "client_old", "client_name": "Google",
			"redirect_uris": []string{"https://client.example/cb"}, "grant_types": []string{"authorization_code"},
			"token_endpoint_auth_method": "none", "created_at": "2026-01-01T00:00:00Z", "dynamic": true}},
		"tokens":         map[string]any{idgen.Hash("old-access"): access},
		"refresh_tokens": map[string]any{idgen.Hash("old-refresh"): grant("old-refresh")},
		"sessions":       map[string]any{idgen.Hash("old-session"): grant("old-session")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "oauth.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// openBound 打开 store 并绑定用户，相当于服务启动一次。
func openBound(t *testing.T, dir string, users ...config.User) *Store {
	t.Helper()
	s, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.BindUsers(users)
	return s
}

// TestLegacyGrantsAfterUpgrade 验证升级前发出的授权接着能用，升级后再改密码照样能收回，
// 升级时用户已被删掉的则不会因为以后重新加回同名用户而复活。
func TestLegacyGrantsAfterUpgrade(t *testing.T) {
	before := config.User{Username: "alice", PasswordHash: "$2a$04$before"}
	after := config.User{Username: "alice", PasswordHash: "$2a$04$after"}
	valid := func(s *Store) (access, session bool) {
		_, access = s.LookupAccessToken("old-access")
		_, session = s.LookupSession("old-session")
		return
	}

	dir := t.TempDir()
	writeLegacyStore(t, dir)
	if a, sess := valid(openBound(t, dir, before)); !a || !sess {
		t.Fatalf("升级后旧授权应接着能用: 访问令牌=%v 登录态=%v", a, sess)
	}
	// 期间一次都没用过，改密码后也不能被当成新口令下的授权。
	s := openBound(t, dir, after)
	if a, sess := valid(s); a || sess {
		t.Errorf("改密码后旧授权应失效: 访问令牌=%v 登录态=%v", a, sess)
	}
	if _, err := s.ConsumeRefreshToken("old-refresh", "client_old"); err == nil {
		t.Error("改密码后旧刷新令牌应失效")
	}
	if a, _ := valid(openBound(t, dir, before)); !a {
		t.Error("失效的记录不该被删：配置改回来应能接着用")
	}

	dir = t.TempDir()
	writeLegacyStore(t, dir)
	openBound(t, dir, config.User{Username: "bob", PasswordHash: "$2a$04$bob"})
	if a, sess := valid(openBound(t, dir, before)); a || sess {
		t.Errorf("升级时用户已不在的旧授权不该复活: 访问令牌=%v 登录态=%v", a, sess)
	}
}

// TestRevokeRequest 验证吊销请求的查找规则，以及服务没在运行时记下、下次启动生效。
func TestRevokeRequest(t *testing.T) {
	dir := t.TempDir()
	users := []config.User{{Username: "alice", PasswordHash: "$2a$04$x"}}
	s := openBound(t, dir, users...)
	raw := map[string]string{}
	for _, id := range []string{"client_aa1", "client_aa2", "client_b"} {
		s.SaveClient(&Client{ID: id})
		_, ref := s.IssueRefreshToken(id, "alice", "", "", "", time.Hour)
		raw[id], _ = s.IssueAccessToken(id, "alice", "", "", time.Hour, ref.Hash)
	}

	for prefix, want := range map[string]string{"": "没有", "nope": "没有", "client_aa": "有 2 个"} {
		if _, err := RequestRevoke(dir, prefix, users); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("前缀 %q 应报错并含 %q，实际 %v", prefix, want, err)
		}
	}
	c, err := RequestRevoke(dir, "client_aa1", users)
	if err != nil || c.ID != "client_aa1" {
		t.Fatalf("吊销请求失败: %v %+v", err, c)
	}
	if WaitRevoked(dir, c.ID, 0) {
		t.Error("没有服务处理时不该报告已生效")
	}

	s = openBound(t, dir, users...)
	ids, err := s.ApplyRevocations()
	if err != nil || len(ids) != 1 || ids[0] != "client_aa1" {
		t.Fatalf("启动时应处理掉一个吊销请求，实际 %v %v", ids, err)
	}
	if !WaitRevoked(dir, c.ID, 0) {
		t.Error("处理完应删掉请求")
	}
	s = openBound(t, dir, users...) // 再重启一次，确认已落盘
	if _, ok := s.LookupAccessToken(raw["client_aa1"]); ok {
		t.Error("被吊销客户端的令牌还能用")
	}
	if _, ok := s.Client("client_aa1"); ok {
		t.Error("被吊销的客户端登记还在")
	}
	if n := s.Stats(); n["access_tokens"] != 2 || n["refresh_tokens"] != 2 || n["clients"] != 2 {
		t.Errorf("只该动被吊销的那个客户端，剩余 %v", n)
	}
}

// TestKnownSource 验证来源算不算授权过：旧版本留下的登记凭备注或令牌推断，没有证据的不算。
func TestKnownSource(t *testing.T) {
	dir := t.TempDir()
	writeLegacyStore(t, dir)
	s, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	probe := func(uri string) *Client { return &Client{RedirectURIs: []string{uri}} }
	if !s.KnownSource(probe("https://client.example/cb")) {
		t.Error("旧登记名下有令牌，它的来源应算授权过")
	}
	s.SaveClient(&Client{ID: "legacy", RedirectURIs: []string{"https://b.example/cb"}})
	if s.KnownSource(probe("https://b.example/cb")) {
		t.Error("既没备注也没令牌的旧登记不该算授权过")
	}
	s.MarkAuthorized("legacy")
	if s, err = OpenStore(dir); err != nil || !s.KnownSource(probe("https://b.example/cb")) {
		t.Errorf("授权过的来源重启后应仍然认识（%v）", err)
	}
}

func TestCallbackHost(t *testing.T) {
	for in, want := range map[string]string{
		"https://chat.example/cb":              "chat.example",
		"https://chat.example@evil.example/cb": "evil.example",
		"http://127.0.0.1:4312/cb":             "127.0.0.1:4312",
		"cursor://some.extension/oauth":        "cursor://some.extension",
		"https://ch\u0430t.example/cb":         `ch\u0430t.example`, // 西里尔字母 а
	} {
		if got := callbackHost(in); got != want {
			t.Errorf("callbackHost(%q) = %q，应为 %q", in, got, want)
		}
	}
}

// TestRefreshRotation 验证刷新令牌的轮换：宽限期内可以重试，过了宽限期再出现就整串吊销，
// 主动吊销后宽限期内的旧令牌也不能再换出新的。旧格式的刷新令牌走同一套规则。
func TestRefreshRotation(t *testing.T) {
	alice := config.User{Username: "alice", PasswordHash: "$2a$04$x"}
	const client = "client_old"
	// rotate 用 raw 刷新一次并签发下一对，返回新的访问令牌与刷新令牌。
	rotate := func(t *testing.T, s *Store, raw string) (string, string) {
		t.Helper()
		r, err := s.ConsumeRefreshToken(raw, client)
		if err != nil {
			t.Fatalf("刷新应成功: %v", err)
		}
		next, ref := s.IssueRefreshToken(client, r.Subject, "", "", r.Family, time.Hour)
		access, _ := s.IssueAccessToken(client, r.Subject, "", "", time.Hour, ref.Hash)
		return access, next
	}
	setup := func(t *testing.T) (*Store, string) {
		dir := t.TempDir()
		writeLegacyStore(t, dir)
		return openBound(t, dir, alice), dir
	}
	alive := func(s *Store, access string) bool {
		_, ok := s.LookupAccessToken(access)
		return ok
	}

	t.Run("过了宽限期重放", func(t *testing.T) {
		s, dir := setup(t)
		other, _ := s.IssueAccessToken(client, "alice", "", "", time.Hour, "")
		a1, r1 := rotate(t, s, "old-refresh")
		a2, r2 := rotate(t, s, r1)
		if alive(s, "old-access") || alive(s, a1) || !alive(s, a2) {
			t.Fatal("刷新后应只有最新的访问令牌有效")
		}
		if _, err := s.ConsumeRefreshToken("old-refresh", "别的客户端"); err != errRefreshClient {
			t.Errorf("客户端对不上时不该触发吊销，实际 %v", err)
		}
		s.data.Used[idgen.Hash("old-refresh")].UsedAt = time.Now().Add(-2 * refreshGrace)
		s.save()

		s = openBound(t, dir, alice) // 重启后仍记得它用过
		if _, err := s.ConsumeRefreshToken("old-refresh", client); err != errRefreshReplayed {
			t.Fatalf("过了宽限期重放应报泄露，实际 %v", err)
		}
		if alive(s, a2) {
			t.Error("重放后整串的访问令牌应失效")
		}
		for _, raw := range []string{r1, r2, "old-refresh"} {
			if _, err := s.ConsumeRefreshToken(raw, client); err != errRefreshUnknown {
				t.Errorf("重放后整串的刷新令牌应失效，实际 %v", err)
			}
		}
		if !alive(s, other) {
			t.Error("另一次授权的令牌不该受影响")
		}
	})

	t.Run("宽限期内重试", func(t *testing.T) {
		s, _ := setup(t)
		a1, _ := rotate(t, s, "old-refresh")
		a2, _ := rotate(t, s, "old-refresh")
		if !alive(s, a1) || !alive(s, a2) {
			t.Error("宽限期内每次刷新拿到的令牌都该有效")
		}
	})

	t.Run("主动吊销", func(t *testing.T) {
		for _, pick := range []string{"access", "refresh", "used"} {
			s, _ := setup(t)
			access, refresh := rotate(t, s, "old-refresh")
			if !s.RevokeByRaw(map[string]string{"access": access, "refresh": refresh, "used": "old-refresh"}[pick]) {
				t.Errorf("%s 应能吊销", pick)
			}
			if alive(s, access) {
				t.Errorf("吊销 %s 后访问令牌还能用", pick)
			}
			for _, raw := range []string{refresh, "old-refresh"} {
				if _, err := s.ConsumeRefreshToken(raw, client); err != errRefreshUnknown {
					t.Errorf("吊销 %s 后刷新令牌还能用: %v", pick, err)
				}
			}
		}
	})
}

// TestPendingClientsExpire 验证没完成授权的登记一天后清掉，授权过的和旧版本留下的不清。
func TestPendingClientsExpire(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-pendingClientTTL - time.Minute)
	for id, c := range map[string]*Client{
		"new":        {Dynamic: true, Authorized: new(bool), CreatedAt: time.Now()},
		"stale":      {Dynamic: true, Authorized: new(bool), CreatedAt: time.Now()},
		"authorized": {Dynamic: true, Authorized: new(bool), CreatedAt: time.Now()},
		"legacy":     {Dynamic: true, CreatedAt: old},
	} {
		c.ID = id
		s.SaveClient(c)
	}
	s.MarkAuthorized("authorized")
	s.data.Clients["stale"].CreatedAt = old
	s.data.Clients["authorized"].CreatedAt = old
	s.Sweep()
	if s, err = OpenStore(dir); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"new": true, "stale": false, "authorized": true, "legacy": true} {
		if _, got := s.Client(id); got != want {
			t.Errorf("%s 是否保留应为 %v，实际 %v", id, want, got)
		}
	}
}
