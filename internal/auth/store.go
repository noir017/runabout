// Package auth 实现一个自包含的 OAuth 2.1 授权服务器 + 资源服务器保护，
// 覆盖 MCP 规范要求的那套发现流程：
//
//	RFC 9728 受保护资源元数据 → RFC 8414 授权服务器元数据
//	→ RFC 7591 动态客户端注册 → 授权码 + PKCE(S256) → Bearer 访问令牌
//
// ChatGPT 添加自定义连接器时正是按这条链路自助完成注册与授权的。
package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/idgen"
)

// Client 是一个已注册的 OAuth 客户端。
type Client struct {
	ID              string    `json:"client_id"`
	SecretHash      string    `json:"secret_hash,omitempty"`
	Name            string    `json:"client_name,omitempty"`
	RedirectURIs    []string  `json:"redirect_uris"`
	GrantTypes      []string  `json:"grant_types"`
	TokenAuthMethod string    `json:"token_endpoint_auth_method"`
	Scope           string    `json:"scope,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	// Dynamic 标记该客户端来自动态注册。
	Dynamic bool `json:"dynamic"`
	// AllowedTargets 限制该客户端可访问的 target 白名单；为空表示不限制。
	AllowedTargets []string `json:"allowed_targets,omitempty"`
	// Label 是用户授权时填的备注（如"工作号"）。客户端名常常都一样（同一家平台的
	// 多个账号都叫 "Google"），只有靠它才分得清哪个授权属于哪个账号。
	Label string `json:"label,omitempty"`
	// Authorized 记录用户有没有给它授权过。旧版本留下的登记没有这一项（nil），
	// 打开 store 时有备注或令牌的补成 true，其余保持 nil：不知道，但不能当垃圾清掉。
	Authorized *bool `json:"authorized,omitempty"`
}

// Source 是回调地址集合的短指纹。同一个账号反复添加连接器会注册出多个客户端，
// 但回调地址不变，指纹相同；不同账号的回调地址里带着各自的编号，指纹不同。
func (c *Client) Source() string {
	uris := append([]string(nil), c.RedirectURIs...)
	sort.Strings(uris)
	return idgen.Hash(strings.Join(uris, "\n"))[:8]
}

// labelMaxRunes 是备注的长度上限。
const labelMaxRunes = 64

// CleanLabel 规整用户填的备注：去掉首尾空白与控制字符，超长截断。
func CleanLabel(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
	if r := []rune(s); len(r) > labelMaxRunes {
		s = strings.TrimSpace(string(r[:labelMaxRunes]))
	}
	return s
}

// AllowsRedirect 判断回调地址是否已登记。
func (c *Client) AllowsRedirect(uri string) bool {
	for _, r := range c.RedirectURIs {
		if r == uri {
			return true
		}
	}
	return false
}

// Token 是一个访问令牌记录。落盘只存哈希，原文只在签发那一刻出现过。
type Token struct {
	Hash      string    `json:"hash"`
	ClientID  string    `json:"client_id"`
	Subject   string    `json:"subject"`
	Scope     string    `json:"scope,omitempty"`
	Resource  string    `json:"resource,omitempty"`
	IssuedAt  time.Time `json:"issued_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// RefreshHash 是同时签发的刷新令牌，它被用掉时这个访问令牌一并失效。
	RefreshHash string `json:"refresh_hash,omitempty"`
	// Family 见 Refresh.Family。
	Family string `json:"family,omitempty"`
	// Cred 是签发时该用户的口令摘要，见 Store.BindUsers。
	Cred string `json:"cred,omitempty"`
}

func (t *Token) Expired() bool { return time.Now().After(t.ExpiresAt) }

// Refresh 是一个刷新令牌记录。
type Refresh struct {
	Hash      string    `json:"hash"`
	ClientID  string    `json:"client_id"`
	Subject   string    `json:"subject"`
	Scope     string    `json:"scope,omitempty"`
	Resource  string    `json:"resource,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	Cred      string    `json:"cred,omitempty"`
	// Family 标识同一次授权：由它轮换出来的访问令牌、刷新令牌都沿用，吊销时一起处理。
	Family string `json:"family,omitempty"`
}

// usedRefresh 是已经用掉的刷新令牌，留到原定的过期时间。refreshGrace 之内再次出现当作
// 重试（响应在路上丢了、客户端并发刷新），之后再出现就是有别人拿着它，整串吊销。
type usedRefresh struct {
	Refresh
	UsedAt time.Time `json:"used_at"`
}

const refreshGrace = time.Minute

func (r *Refresh) Expired() bool { return time.Now().After(r.ExpiresAt) }

// Session 是浏览器登录态，让同一个人再次授权时不必重复输密码。
type Session struct {
	Hash      string    `json:"hash"`
	Subject   string    `json:"subject"`
	ExpiresAt time.Time `json:"expires_at"`
	Cred      string    `json:"cred,omitempty"`
}

type storeFile struct {
	Clients  map[string]*Client  `json:"clients"`
	Tokens   map[string]*Token   `json:"tokens"`
	Refresh  map[string]*Refresh `json:"refresh_tokens"`
	Sessions map[string]*Session `json:"sessions"`
	// Used 单独放一张表，不在 Refresh 里加标记：退回旧版本时它会被忽略，而不是当成还能用的。
	Used map[string]*usedRefresh `json:"used_refresh_tokens,omitempty"`
}

// Store 是 OAuth 状态的持久化存储：一个 JSON 文件 + 进程内缓存。
//
// 用文件而不是数据库是刻意的——这个服务是单实例个人用途，令牌量极小，
// 少一个依赖就少一处运维负担；写入走"临时文件 + rename"保证不会写坏。
type Store struct {
	path string
	// creds 是当前每个用户的口令摘要，BindUsers 在开始服务前设好，之后只读。
	creds map[string]string

	mu   sync.RWMutex
	data storeFile
}

func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(revokeDir(dir), 0o700); err != nil {
		return nil, fmt.Errorf("创建数据目录 %s 失败: %w", dir, err)
	}
	s := &Store{
		path: filepath.Join(dir, "oauth.json"),
		data: storeFile{
			Clients: map[string]*Client{}, Tokens: map[string]*Token{},
			Refresh: map[string]*Refresh{}, Sessions: map[string]*Session{},
			Used: map[string]*usedRefresh{},
		},
	}
	raw, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return s, s.flush()
	}
	if err != nil {
		return nil, fmt.Errorf("读取 %s 失败: %w", s.path, err)
	}
	if err := json.Unmarshal(raw, &s.data); err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w（如需重置，删掉该文件并重新授权）", s.path, err)
	}
	s.ensureMaps()
	s.adoptLegacy()
	s.gc()
	return s, nil
}

func (s *Store) ensureMaps() {
	if s.data.Clients == nil {
		s.data.Clients = map[string]*Client{}
	}
	if s.data.Tokens == nil {
		s.data.Tokens = map[string]*Token{}
	}
	if s.data.Refresh == nil {
		s.data.Refresh = map[string]*Refresh{}
	}
	if s.data.Sessions == nil {
		s.data.Sessions = map[string]*Session{}
	}
	if s.data.Used == nil {
		s.data.Used = map[string]*usedRefresh{}
	}
}

// flush 把当前状态原子写盘。调用方需自行持有锁（或在初始化阶段独占）。
func (s *Store) flush() error {
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) save() {
	if err := s.flush(); err != nil {
		fmt.Fprintf(os.Stderr, "警告：OAuth 状态写盘失败: %v\n", err)
	}
}

// 注册接口对外开放，没完成过授权的登记只是占地方：放一天、最多留这么多个，超出先清最早的。
const (
	pendingClientTTL  = 24 * time.Hour
	maxPendingClients = 100
)

// Sweep 清掉过期条目，有变化才落盘。
func (s *Store) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gc() {
		s.save()
	}
}

// gc 清掉过期条目，顺手控制文件大小；返回有没有清掉东西。
func (s *Store) gc() bool {
	size := func() int {
		d := &s.data
		return len(d.Clients) + len(d.Tokens) + len(d.Refresh) + len(d.Used) + len(d.Sessions)
	}
	before := size()
	now := time.Now()
	// 旧版本留下的登记 Authorized 是 nil，分不清有没有授权过，不清。
	var pending []*Client
	for k, c := range s.data.Clients {
		if !c.Dynamic || c.Authorized == nil || *c.Authorized {
			continue
		}
		if now.Sub(c.CreatedAt) > pendingClientTTL {
			delete(s.data.Clients, k)
		} else {
			pending = append(pending, c)
		}
	}
	if extra := len(pending) - maxPendingClients; extra > 0 {
		sort.Slice(pending, func(i, j int) bool { return pending[i].CreatedAt.Before(pending[j].CreatedAt) })
		for _, c := range pending[:extra] {
			delete(s.data.Clients, c.ID)
		}
	}
	for k, v := range s.data.Tokens {
		if now.After(v.ExpiresAt.Add(24 * time.Hour)) {
			delete(s.data.Tokens, k)
		}
	}
	for k, v := range s.data.Refresh {
		if now.After(v.ExpiresAt) {
			delete(s.data.Refresh, k)
		}
	}
	for k, v := range s.data.Used {
		if now.After(v.ExpiresAt) {
			delete(s.data.Used, k)
		}
	}
	for k, v := range s.data.Sessions {
		if now.After(v.ExpiresAt) {
			delete(s.data.Sessions, k)
		}
	}
	return size() != before
}

// adoptLegacy 给旧版本留下的记录补上后来加的字段。要在 gc 之前调：过期的令牌也能证明
// 客户端授权过。
func (s *Store) adoptLegacy() {
	granted := map[string]bool{}
	for _, t := range s.data.Tokens {
		granted[t.ClientID] = true
		if t.Family == "" {
			t.Family = t.RefreshHash
		}
	}
	for h, r := range s.data.Refresh {
		granted[r.ClientID] = true
		if r.Family == "" {
			r.Family = h
		}
	}
	// 有备注或令牌的客户端就是授权过。
	yes := true
	for id, c := range s.data.Clients {
		if c.Authorized == nil && (c.Label != "" || granted[id]) {
			c.Authorized = &yes
		}
	}
}

// ---------- 授权与用户口令的绑定 ----------

// credGone 标在升级时用户就已不在配置里的旧记录上，永远对不上任何摘要。
const credGone = "-"

// userCreds 算出每个用户当前口令的摘要。摘要取自 password_hash 而不是口令本身，
// 所以重新生成一次哈希（哪怕口令没变）也等同改密码。
func userCreds(users []config.User) map[string]string {
	creds := make(map[string]string, len(users))
	for _, u := range users {
		creds[u.Username] = idgen.Hash(u.Username + "\x00" + u.PasswordHash)[:16]
	}
	return creds
}

// BindUsers 把授权和用户当前的口令绑在一起：此后签发的令牌、刷新令牌、登录态都带上当时的
// 口令摘要，使用时用户得还在、摘要得一致，改密码或删用户就等于收回之前的全部授权。
//
// 升级前的旧记录没有摘要，在这里补上当前的，不会因为升级掉线。必须在启动时一次补齐，
// 不能等首次使用：否则改密码之前没用过的旧令牌，会在改完之后被补成有效的。
// 对不上的记录只是不认，不删：配置改回来还能接着用，否则留到自然过期。
func (s *Store) BindUsers(users []config.User) (stale int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.creds = userCreds(users)
	changed := false
	bind := func(subject string, cred *string) {
		if *cred == "" {
			if *cred = s.creds[subject]; *cred == "" {
				*cred = credGone
			}
			changed = true
		}
		if *cred != s.creds[subject] {
			stale++
		}
	}
	for _, t := range s.data.Tokens {
		bind(t.Subject, &t.Cred)
	}
	for _, r := range s.data.Refresh {
		bind(r.Subject, &r.Cred)
	}
	for _, sess := range s.data.Sessions {
		bind(sess.Subject, &sess.Cred)
	}
	if changed {
		s.save()
	}
	return stale
}

// credOK 报告一条授权记录的用户是否还在、口令是否没变过。没绑定用户时不检查。
func (s *Store) credOK(subject, cred string) bool {
	return s.creds == nil || (cred != "" && cred == s.creds[subject])
}

// ---------- 客户端 ----------

func (s *Store) SaveClient(c *Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Clients[c.ID] = c
	s.gc()
	s.save()
}

func (s *Store) Client(id string) (*Client, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.data.Clients[id]
	return c, ok
}

// SetClientLabel 给客户端设备注。整条替换而不原地改，理由同 RenewAccessToken。
func (s *Store) SetClientLabel(id, label string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.data.Clients[id]
	if !ok || c.Label == label {
		return false
	}
	labeled := *c
	labeled.Label = label
	s.data.Clients[id] = &labeled
	s.save()
	return true
}

// MarkAuthorized 记下用户给这个客户端授权过。整条替换而不原地改，理由同 RenewAccessToken。
func (s *Store) MarkAuthorized(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.data.Clients[id]
	if !ok || (c.Authorized != nil && *c.Authorized) {
		return
	}
	yes, marked := true, *c
	marked.Authorized = &yes
	s.data.Clients[id] = &marked
	s.save()
}

// KnownSource 报告这个来源（回调地址相同的客户端）以前有没有授权过。
func (s *Store) KnownSource(c *Client) bool {
	src := c.Source()
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, o := range s.data.Clients {
		if o.Authorized != nil && *o.Authorized && o.Source() == src {
			return true
		}
	}
	return false
}

// SuggestLabel 给授权页的备注框找个默认值：同一来源（回调地址相同）的客户端已有备注
// 且只有一种时沿用它，同一个账号重新添加连接器就不用再想一遍叫什么。
// 有的平台所有用户共用一个回调地址，同来源下会出现不同账号的不同备注，这时不猜。
func (s *Store) SuggestLabel(c *Client) string {
	if c.Label != "" {
		return c.Label
	}
	src := c.Source()
	s.mu.RLock()
	defer s.mu.RUnlock()
	var label string
	for _, o := range s.data.Clients {
		if o.Label == "" || o.Source() != src {
			continue
		}
		if label != "" && label != o.Label {
			return ""
		}
		label = o.Label
	}
	return label
}

func (s *Store) ClientCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.data.Clients)
}

// ---------- 访问令牌 ----------

// IssueAccessToken 生成并保存一个访问令牌，返回原文（此后只存哈希）。
func (s *Store) IssueAccessToken(clientID, subject, scope, resource string, ttl time.Duration, refreshHash string) (string, *Token) {
	raw := idgen.Secret(32)
	tok := &Token{
		Hash: idgen.Hash(raw), ClientID: clientID, Subject: subject, Scope: scope,
		Resource: resource, IssuedAt: time.Now(), ExpiresAt: time.Now().Add(ttl),
		RefreshHash: refreshHash, Cred: s.creds[subject],
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.data.Refresh[refreshHash]; ok {
		tok.Family = r.Family
	}
	s.data.Tokens[tok.Hash] = tok
	s.gc()
	s.save()
	return raw, tok
}

// LookupAccessToken 按原文查找令牌；签发后用户被删或改过密码的视为不存在。
func (s *Store) LookupAccessToken(raw string) (*Token, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.data.Tokens[idgen.Hash(raw)]
	if !ok || !s.credOK(t.Subject, t.Cred) {
		return nil, false
	}
	return t, true
}

// RenewAccessToken 滑动续期：剩余有效期不足 ttl 的一半时，把到期时间顺延到 now+ttl。
// 只延不缩，已过期的不救。"不足一半才续"把写盘压到每个令牌每 ttl/2 至多一次。
// 记录整条替换而不原地改：并发请求手里可能还拿着旧指针在读 ExpiresAt。
func (s *Store) RenewAccessToken(hash string, ttl time.Duration) bool {
	if ttl <= 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.data.Tokens[hash]
	if !ok {
		return false
	}
	now := time.Now()
	if now.After(t.ExpiresAt) || t.ExpiresAt.Sub(now) >= ttl/2 {
		return false
	}
	renewed := *t
	renewed.ExpiresAt = now.Add(ttl)
	s.data.Tokens[hash] = &renewed
	s.save()
	return true
}

// ---------- 刷新令牌 ----------

// IssueRefreshToken 生成并保存一个刷新令牌。family 为空表示一次新的授权，轮换时传上一个的。
func (s *Store) IssueRefreshToken(clientID, subject, scope, resource, family string, ttl time.Duration) (string, *Refresh) {
	raw := idgen.Secret(32)
	r := &Refresh{
		Hash: idgen.Hash(raw), ClientID: clientID, Subject: subject,
		Scope: scope, Resource: resource, ExpiresAt: time.Now().Add(ttl), Cred: s.creds[subject],
		Family: orDefault(family, idgen.Hash(raw)),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Refresh[r.Hash] = r
	s.save()
	return raw, r
}

var (
	errRefreshUnknown  = errors.New("refresh_token 无效")
	errRefreshClient   = errors.New("refresh_token 不属于该客户端")
	errRefreshExpired  = errors.New("refresh_token 已过期，请重新授权")
	errRefreshReplayed = errors.New("refresh_token 早已用过（每次刷新都会轮换），按泄露处理，这次授权的令牌已全部吊销，请重新授权")
)

// ConsumeRefreshToken 用掉一个刷新令牌（轮换：每次刷新都换新的），返回它的内容供签发下一对。
// 先核对客户端再动它，别的客户端拿来试不会把它消耗掉。
func (s *Store) ConsumeRefreshToken(raw, clientID string) (*Refresh, error) {
	h := idgen.Hash(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, fresh := s.data.Refresh[h]
	used := s.data.Used[h]
	if used != nil {
		r = &used.Refresh
	}
	switch {
	case r == nil || !s.credOK(r.Subject, r.Cred):
		return nil, errRefreshUnknown
	case r.ClientID != clientID:
		return nil, errRefreshClient
	case r.Expired():
		return nil, errRefreshExpired
	case !fresh && time.Since(used.UsedAt) <= refreshGrace:
		return r, nil
	case !fresh:
		s.revokeFamily(r.Family)
		s.save()
		return nil, errRefreshReplayed
	}
	delete(s.data.Refresh, h)
	s.data.Used[h] = &usedRefresh{Refresh: *r, UsedAt: time.Now()}
	// 同时签发的访问令牌一并失效，避免刷新后旧令牌还能用。
	for k, t := range s.data.Tokens {
		if t.RefreshHash == h {
			delete(s.data.Tokens, k)
		}
	}
	s.save()
	return r, nil
}

// revokeFamily 删掉同一次授权轮换出来的全部令牌，包括宽限期内还能重试的。调用方持有锁。
func (s *Store) revokeFamily(family string) {
	if family == "" {
		return
	}
	for k, t := range s.data.Tokens {
		if t.Family == family {
			delete(s.data.Tokens, k)
		}
	}
	for k, r := range s.data.Refresh {
		if r.Family == family {
			delete(s.data.Refresh, k)
		}
	}
	for k, u := range s.data.Used {
		if u.Family == family {
			delete(s.data.Used, k)
		}
	}
}

// RevokeByRaw 吊销一个访问令牌或刷新令牌，连同它所属的那次授权。
func (s *Store) RevokeByRaw(raw string) bool {
	h := idgen.Hash(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	found := true
	if t, ok := s.data.Tokens[h]; ok {
		delete(s.data.Tokens, h) // 单独签发的访问令牌没有 Family
		s.revokeFamily(t.Family)
	} else if r, ok := s.data.Refresh[h]; ok {
		s.revokeFamily(r.Family)
	} else if u, ok := s.data.Used[h]; ok {
		s.revokeFamily(u.Family)
	} else {
		found = false
	}
	if found {
		s.save()
	}
	return found
}

// ---------- 浏览器会话 ----------

func (s *Store) IssueSession(subject string, ttl time.Duration) string {
	raw := idgen.Secret(24)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Sessions[idgen.Hash(raw)] = &Session{
		Hash: idgen.Hash(raw), Subject: subject, ExpiresAt: time.Now().Add(ttl), Cred: s.creds[subject],
	}
	s.save()
	return raw
}

func (s *Store) LookupSession(raw string) (*Session, bool) {
	if raw == "" {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	sess, ok := s.data.Sessions[idgen.Hash(raw)]
	if !ok || sess.Expired() || !s.credOK(sess.Subject, sess.Cred) {
		return nil, false
	}
	return sess, true
}

func (sess *Session) Expired() bool { return time.Now().After(sess.ExpiresAt) }

// ClientSummary 是 `runabout clients` 用的客户端概况。
type ClientSummary struct {
	ID, Name, Label, Source string
	CreatedAt               time.Time
	// TokenExpires 是名下最晚到期的访问令牌的到期时间；零值表示没有令牌。
	TokenExpires time.Time
}

// ReadClients 只读加载 dir 下的 OAuth 状态并按客户端汇总，不写盘。users 是配置里的用户，
// 用来略过因改密码、删用户而失效的令牌。
// 服务运行时也能调：服务写盘走临时文件 + rename，读到的总是完整的某一版。
func ReadClients(dir string, users []config.User) ([]ClientSummary, error) {
	path := filepath.Join(dir, "oauth.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s 失败: %w", path, err)
	}
	var data storeFile
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w", path, err)
	}
	creds := userCreds(users)
	expires := map[string]time.Time{}
	for _, t := range data.Tokens {
		// 没有摘要的是升级前的旧记录，服务下次启动才会补上。
		if cred, ok := creds[t.Subject]; !ok || (t.Cred != "" && t.Cred != cred) {
			continue
		}
		if t.ExpiresAt.After(expires[t.ClientID]) {
			expires[t.ClientID] = t.ExpiresAt
		}
	}
	out := make([]ClientSummary, 0, len(data.Clients))
	for _, c := range data.Clients {
		out = append(out, ClientSummary{
			ID: c.ID, Name: c.Name, Label: c.Label, Source: c.Source(),
			CreatedAt: c.CreatedAt, TokenExpires: expires[c.ID],
		})
	}
	return out, nil
}

// Stats 返回观测用的计数。
func (s *Store) Stats() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return map[string]int{
		"clients": len(s.data.Clients), "access_tokens": len(s.data.Tokens),
		"refresh_tokens": len(s.data.Refresh), "browser_sessions": len(s.data.Sessions),
	}
}
