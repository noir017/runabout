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
	if _, ok := s.ConsumeRefreshToken("old-refresh"); ok {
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
		_, ref := s.IssueRefreshToken(id, "alice", "", "", time.Hour)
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
