package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/noir017/runabout/internal/audit"
	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/idgen"
)

// 端点路径。改动这些会让已接入的客户端需要重新走一次发现流程。
const (
	PathProtectedResource = "/.well-known/oauth-protected-resource"
	PathAuthServerMeta    = "/.well-known/oauth-authorization-server"
	PathOpenIDConfig      = "/.well-known/openid-configuration"
	PathRegister          = "/oauth/register"
	PathAuthorize         = "/oauth/authorize"
	PathToken             = "/oauth/token"
	PathRevoke            = "/oauth/revoke"
	PathLogin             = "/oauth/login"

	sessionCookie = "runabout_session"
	// ScopeDefault 是本服务唯一的作用域：拿到即拥有全部工具。
	// 细粒度 scope 留给以后真有需要时再加，现在多一层只会让接入更容易出错。
	ScopeDefault = "mcp"
)

// pendingAuth 是一次尚未完成登录的授权请求。
type pendingAuth struct {
	clientID      string
	redirectURI   string
	state         string
	codeChallenge string
	scope         string
	resource      string
	createdAt     time.Time
	// sessionSubject 非空表示浏览器已有登录态，这次只是确认页（填备注），不验密码。
	sessionSubject string
	// firstTime 表示这个来源没授权过，页面要提醒核对回调地址。
	firstTime bool
}

// authCode 是已签发、待兑换的授权码。
type authCode struct {
	clientID      string
	redirectURI   string
	codeChallenge string
	subject       string
	scope         string
	resource      string
	expiresAt     time.Time
}

// Server 是内置的 OAuth 授权服务器与 Bearer 校验器。
type Server struct {
	cfg   *config.Config
	store *Store
	audit *audit.Logger
	log   *slog.Logger

	logins loginLimiter
	// fakeHash 供用户名不存在时比对，见 verifyUser。
	fakeHash string

	mu      sync.Mutex
	pending map[string]*pendingAuth
	codes   map[string]*authCode
}

func New(cfg *config.Config, store *Store, aud *audit.Logger, log *slog.Logger) (*Server, error) {
	for i, u := range cfg.Auth.Users {
		if u.Username == "" || u.PasswordHash == "" {
			return nil, fmt.Errorf("auth.users[%d] 缺少 username 或 password_hash", i)
		}
		if !strings.HasPrefix(u.PasswordHash, "$2") {
			return nil, fmt.Errorf("auth.users[%d] 的 password_hash 不是 bcrypt 格式；"+
				"用 `runabout hash-password` 生成", i)
		}
	}
	s := &Server{
		cfg: cfg, store: store, audit: aud, log: log,
		pending: map[string]*pendingAuth{}, codes: map[string]*authCode{},
		fakeHash: fakeHashFor(cfg.Auth.Users),
	}
	// 关掉鉴权的调试实例不碰这一步：它可能没配用户，会把旧授权全标成失效。
	if cfg.Auth.Enabled {
		if n := store.BindUsers(cfg.Auth.Users); n > 0 {
			log.Info("有授权因用户已删除或密码已改而失效", "count", n)
		}
	}
	s.applyRevocations()
	go s.reap()
	go s.watchRevocations()
	return s, nil
}

func (s *Server) reap() {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for range tick.C {
		now := time.Now()
		s.mu.Lock()
		for k, v := range s.pending {
			if now.Sub(v.createdAt) > 15*time.Minute {
				delete(s.pending, k)
			}
		}
		for k, v := range s.codes {
			if now.After(v.expiresAt) {
				delete(s.codes, k)
			}
		}
		s.mu.Unlock()
		s.store.Sweep()
	}
}

// Routes 把 OAuth 相关端点注册到 mux 上。
func (s *Server) Routes(mux *http.ServeMux) {
	// 元数据、注册、令牌、吊销这四类是给程序调的公开端点，浏览器里的 MCP
	// 客户端会跨源直接 fetch，所以必须放开 CORS 并正确回预检。
	mux.HandleFunc(PathProtectedResource, publicCORS(s.handleProtectedResource))
	// RFC 9728 规定资源标识带路径时，元数据挂在 /.well-known/... 之后拼上该路径。
	mux.HandleFunc(PathProtectedResource+"/mcp", publicCORS(s.handleProtectedResource))
	mux.HandleFunc(PathAuthServerMeta, publicCORS(s.handleAuthServerMeta))
	mux.HandleFunc(PathAuthServerMeta+"/mcp", publicCORS(s.handleAuthServerMeta))
	mux.HandleFunc(PathOpenIDConfig, publicCORS(s.handleAuthServerMeta))
	mux.HandleFunc(PathRegister, publicCORS(s.handleRegister))
	mux.HandleFunc(PathToken, publicCORS(s.handleToken))
	mux.HandleFunc(PathRevoke, publicCORS(s.handleRevoke))
	// authorize/login 是给人看的页面，靠 Cookie 维持登录态，
	// 刻意不放开跨源——放开等于把登录页暴露给别人的站点去 fetch。
	mux.HandleFunc(PathAuthorize, s.handleAuthorize)
	mux.HandleFunc(PathLogin, s.handleLogin)
}

// publicCORS 给公开端点加上通配 CORS 并短路预检。
// 用 "*" 而不是回显 Origin 是刻意的：这些端点不靠 Cookie 鉴权，
// 因此不能也不需要 Allow-Credentials（两者同时出现按规范无效）。
func publicCORS(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Access-Control-Max-Age", "600")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h(w, r)
	}
}

func (s *Server) base() string { return strings.TrimRight(s.cfg.Server.BaseURL, "/") }

// ---------- 元数据 ----------

func (s *Server) handleProtectedResource(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                              s.base() + "/mcp",
		"authorization_servers":                 []string{s.base()},
		"scopes_supported":                      []string{ScopeDefault},
		"bearer_methods_supported":              []string{"header"},
		"resource_name":                         "runabout",
		"resource_documentation":                s.base() + "/",
		"authorization_details_types_supported": []string{},
	})
}

func (s *Server) handleAuthServerMeta(w http.ResponseWriter, r *http.Request) {
	meta := map[string]any{
		"issuer":                                s.cfg.Auth.Issuer,
		"authorization_endpoint":                s.base() + PathAuthorize,
		"token_endpoint":                        s.base() + PathToken,
		"revocation_endpoint":                   s.base() + PathRevoke,
		"response_types_supported":              []string{"code"},
		"response_modes_supported":              []string{"query"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
		"scopes_supported":                      []string{ScopeDefault},
		"service_documentation":                 s.base() + "/",
	}
	if s.cfg.Auth.AllowDynamicRegistration {
		meta["registration_endpoint"] = s.base() + PathRegister
	}
	writeJSON(w, http.StatusOK, meta)
}

// ---------- 动态客户端注册 (RFC 7591) ----------

type registerRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope"`
}

// 注册请求的各项上限。接口对外开放，写进 oauth.json 和审计的内容必须有界。
const (
	maxRegisterBody    = 64 << 10
	maxRedirectURIs    = 10
	maxRedirectURILen  = 2 << 10
	maxClientNameRunes = 200
	maxMetadataLen     = 2 << 10 // scope、grant_types、token_endpoint_auth_method 合计
)

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if !s.cfg.Auth.AllowDynamicRegistration {
		oauthError(w, http.StatusForbidden, "access_denied", "本服务已关闭动态客户端注册；新客户端要接入，先打开 auth.allow_dynamic_registration，注册完再关")
		return
	}
	if tok := s.cfg.Auth.RegistrationToken; tok != "" {
		if bearer(r) != tok {
			oauthError(w, http.StatusUnauthorized, "invalid_token", "注册需要携带 auth.registration_token")
			return
		}
	}
	var req registerRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRegisterBody)).Decode(&req); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "请求体不是合法 JSON: "+err.Error())
		return
	}
	if len(req.RedirectURIs) == 0 {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris 不能为空")
		return
	}
	if len(req.RedirectURIs) > maxRedirectURIs {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("redirect_uris 最多 %d 个", maxRedirectURIs))
		return
	}
	if utf8.RuneCountInString(req.ClientName) > maxClientNameRunes {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", fmt.Sprintf("client_name 不能超过 %d 个字", maxClientNameRunes))
		return
	}
	if len(req.Scope)+len(strings.Join(req.GrantTypes, ","))+len(req.TokenEndpointAuthMethod) > maxMetadataLen {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "scope、grant_types、token_endpoint_auth_method 过长")
		return
	}
	for _, u := range req.RedirectURIs {
		if len(u) > maxRedirectURILen {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("单个 redirect_uri 不能超过 %d 字节", maxRedirectURILen))
			return
		}
		parsed, err := url.Parse(u)
		if err != nil || !parsed.IsAbs() {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uri 必须是绝对地址: "+u)
			return
		}
	}

	method := req.TokenEndpointAuthMethod
	if method == "" {
		method = "client_secret_post"
	}
	c := &Client{
		ID:              idgen.New("client"),
		Name:            orDefault(req.ClientName, "未命名客户端"),
		RedirectURIs:    req.RedirectURIs,
		GrantTypes:      orSlice(req.GrantTypes, []string{"authorization_code", "refresh_token"}),
		TokenAuthMethod: method,
		Scope:           orDefault(req.Scope, ScopeDefault),
		CreatedAt:       time.Now(),
		Dynamic:         true,
		Authorized:      new(bool),
	}
	resp := map[string]any{
		"client_id":                  c.ID,
		"client_name":                c.Name,
		"redirect_uris":              c.RedirectURIs,
		"grant_types":                c.GrantTypes,
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": c.TokenAuthMethod,
		"scope":                      c.Scope,
		"client_id_issued_at":        c.CreatedAt.Unix(),
	}
	if method != "none" {
		secret := idgen.Secret(32)
		hash, err := bcrypt.GenerateFromPassword([]byte(secret), bcrypt.DefaultCost)
		if err != nil {
			oauthError(w, http.StatusInternalServerError, "server_error", "生成客户端密钥失败")
			return
		}
		c.SecretHash = string(hash)
		resp["client_secret"] = secret
		resp["client_secret_expires_at"] = 0
	}
	s.store.SaveClient(c)
	redirects := strings.Join(c.RedirectURIs, ", ")
	if r := []rune(redirects); len(r) > 300 {
		redirects = string(r[:300]) + "…"
	}
	s.audit.Auth("oauth_register", "", c.ID, s.clientIP(r), "动态注册: "+c.Name+" → "+redirects)
	s.log.Info("动态客户端注册", "client_id", c.ID, "name", c.Name, "redirect", redirects)
	writeJSON(w, http.StatusCreated, resp)
}

// ---------- 授权端点 ----------

func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")

	client, ok := s.store.Client(clientID)
	if !ok {
		// 这两类错误不能重定向回去（无法确认 redirect_uri 可信），只能直接展示。
		s.renderError(w, http.StatusBadRequest, "未知的 client_id",
			"客户端 "+clientID+" 没有注册过。如果是 ChatGPT 端的连接器，请删掉重新添加一次。")
		return
	}
	if redirectURI == "" && len(client.RedirectURIs) == 1 {
		redirectURI = client.RedirectURIs[0]
	}
	if !client.AllowsRedirect(redirectURI) {
		s.renderError(w, http.StatusBadRequest, "redirect_uri 不匹配",
			"客户端注册的回调地址是："+strings.Join(client.RedirectURIs, "、")+"，本次请求给的是 "+redirectURI)
		return
	}

	state := q.Get("state")
	if rt := q.Get("response_type"); rt != "code" {
		redirectError(w, r, redirectURI, state, "unsupported_response_type", "只支持 response_type=code")
		return
	}
	challenge := q.Get("code_challenge")
	method := q.Get("code_challenge_method")
	if challenge == "" {
		redirectError(w, r, redirectURI, state, "invalid_request",
			"缺少 code_challenge：本服务按 OAuth 2.1 要求强制 PKCE")
		return
	}
	if method != "S256" {
		redirectError(w, r, redirectURI, state, "invalid_request",
			"code_challenge_method 必须是 S256（收到 "+orDefault(method, "空")+"）")
		return
	}

	scope := orDefault(q.Get("scope"), ScopeDefault)
	resource := q.Get("resource")

	// 已有浏览器登录态就不再要密码。已有备注的客户端直接签码；还没备注的先过一道
	// 确认页把备注补上，否则同名客户端（同一平台的多个账号）事后分不清谁是谁。
	// 来源没授权过的照样要密码：注册对外开放、名字随便填，谁都能注册一个叫 ChatGPT、
	// 回调指向自己域名的客户端再把链接发过来，不能让一次误点就把授权码送出去。
	var sessionSubject, username string
	firstTime := !s.store.KnownSource(client)
	if sess, ok := s.browserSession(r); ok {
		if client.Label != "" {
			s.completeAuthorize(w, r, client, redirectURI, state, challenge, scope, resource, sess.Subject)
			return
		}
		if firstTime {
			username = sess.Subject
		} else {
			sessionSubject = sess.Subject
		}
	}

	reqID := idgen.Secret(18)
	s.mu.Lock()
	s.pending[reqID] = &pendingAuth{
		clientID: clientID, redirectURI: redirectURI, state: state,
		codeChallenge: challenge, scope: scope, resource: resource, createdAt: time.Now(),
		sessionSubject: sessionSubject, firstTime: firstTime,
	}
	s.mu.Unlock()

	label := s.store.SuggestLabel(client)
	s.renderLogin(w, loginView{
		ReqID: reqID, ClientName: client.Name, Scope: scope,
		RedirectURI: redirectURI, FirstTime: firstTime, Username: username,
		Label: label, Suggested: label != "" && client.Label == "", SessionUser: sessionSubject,
	})
}

// browserSession 取请求里仍然有效的浏览器登录态。
func (s *Server) browserSession(r *http.Request) (*Session, bool) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, false
	}
	return s.store.LookupSession(cookie.Value)
}

// handleLogin 处理登录表单提交。
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		s.renderError(w, http.StatusBadRequest, "表单解析失败", err.Error())
		return
	}
	reqID := r.PostFormValue("req_id")
	s.mu.Lock()
	pend, ok := s.pending[reqID]
	if ok {
		delete(s.pending, reqID)
	}
	s.mu.Unlock()
	if !ok {
		s.renderError(w, http.StatusBadRequest, "授权请求已过期",
			"请回到客户端重新发起一次连接（授权请求 15 分钟内有效）。")
		return
	}
	client, ok := s.store.Client(pend.clientID)
	if !ok {
		s.renderError(w, http.StatusBadRequest, "客户端已失效", "请重新添加连接器。")
		return
	}

	label := CleanLabel(r.PostFormValue("label"))
	// retry 把请求放回 pending 再出一次登录页，让用户可以再试。
	retry := func(username, msg string, status int) {
		newID := idgen.Secret(18)
		pend.createdAt = time.Now()
		s.mu.Lock()
		s.pending[newID] = pend
		s.mu.Unlock()
		s.renderLoginWithStatus(w, loginView{
			ReqID: newID, ClientName: client.Name, Scope: pend.scope,
			RedirectURI: pend.redirectURI, FirstTime: pend.firstTime,
			Error: msg, Username: username, Label: label, SessionUser: pend.sessionSubject,
		}, status)
	}

	ip := s.clientIP(r)
	var username, how string
	if pend.sessionSubject != "" {
		// 确认页：凭登录态放行，提交这一刻登录态得还在、还是同一个人。
		if sess, ok := s.browserSession(r); !ok || sess.Subject != pend.sessionSubject {
			pend.sessionSubject = ""
			retry("", "登录状态已失效，请输入密码", http.StatusUnauthorized)
			return
		}
		username, how = pend.sessionSubject, "凭登录态确认"
	} else {
		username = strings.TrimSpace(r.PostFormValue("username"))
		key := loginKey(username, ip)
		if wait := s.logins.begin(key, time.Now()); wait > 0 {
			secs := int((wait + time.Second - 1) / time.Second)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			retry(username, fmt.Sprintf("输错次数太多，请 %d 秒后再试", secs), http.StatusTooManyRequests)
			return
		}
		if !s.verifyUser(username, r.PostFormValue("password")) {
			s.audit.Auth("login_failed", username, pend.clientID, ip, "用户名或密码错误")
			s.log.Warn("登录失败", "user", username, "client", pend.clientID, "ip", ip)
			retry(username, "用户名或密码不正确", http.StatusUnauthorized)
			return
		}
		s.logins.succeed(key)
		// 设浏览器登录态，后续再授权免密。
		if ttl := s.cfg.Auth.SessionCookieTTL; ttl > 0 {
			raw := s.store.IssueSession(username, ttl)
			http.SetCookie(w, &http.Cookie{
				Name: sessionCookie, Value: raw, Path: "/", HttpOnly: true,
				Secure: strings.HasPrefix(s.base(), "https://"), SameSite: http.SameSiteLaxMode,
				Expires: time.Now().Add(ttl),
			})
		}
	}

	if label != "" {
		s.store.SetClientLabel(client.ID, label)
		how = strings.TrimPrefix(how+"；备注="+label, "；")
	}
	s.audit.Auth("login_ok", username, pend.clientID, ip, how)
	s.completeAuthorize(w, r, client, pend.redirectURI, pend.state, pend.codeChallenge,
		pend.scope, pend.resource, username)
}

func (s *Server) completeAuthorize(w http.ResponseWriter, r *http.Request, client *Client,
	redirectURI, state, challenge, scope, resource, subject string) {
	s.store.MarkAuthorized(client.ID)
	code := idgen.Secret(24)
	s.mu.Lock()
	s.codes[code] = &authCode{
		clientID: client.ID, redirectURI: redirectURI, codeChallenge: challenge,
		subject: subject, scope: scope, resource: resource,
		expiresAt: time.Now().Add(s.cfg.Auth.AuthCodeTTL),
	}
	s.mu.Unlock()

	u, err := url.Parse(redirectURI)
	if err != nil {
		s.renderError(w, http.StatusBadRequest, "回调地址非法", err.Error())
		return
	}
	q := u.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	s.log.Info("签发授权码", "client", client.ID, "user", subject, "redirect", redirectURI)
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Server) verifyUser(username, password string) bool {
	if username == "" || password == "" {
		return false
	}
	for _, u := range s.cfg.Auth.Users {
		if u.Username != username {
			continue
		}
		return bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) == nil
	}
	// 用户名不存在时也走一次 bcrypt，避免通过响应时间探测用户名是否存在。
	_ = bcrypt.CompareHashAndPassword([]byte(s.fakeHash), []byte(password))
	return false
}

// fakeHashFor 返回一个谁也对不上的哈希，强度取已配置用户里最高的：强度每加 1 耗时翻倍，
// 和真用户不一致的话，光看响应时间就能分出用户名存不存在。
func fakeHashFor(users []config.User) string {
	cost := 0
	for _, u := range users {
		if c, err := bcrypt.Cost([]byte(u.PasswordHash)); err == nil {
			cost = max(cost, c)
		}
	}
	if cost == 0 {
		cost = 12 // hash-password 用的强度
	}
	return fmt.Sprintf("$2a$%02d$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy", cost)
}

// ---------- 令牌端点 ----------

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "表单解析失败: "+err.Error())
		return
	}
	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		s.grantAuthorizationCode(w, r)
	case "refresh_token":
		s.grantRefreshToken(w, r)
	case "":
		oauthError(w, http.StatusBadRequest, "invalid_request", "缺少 grant_type")
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type",
			"只支持 authorization_code 与 refresh_token")
	}
}

// authenticateClient 校验客户端身份，支持 none / client_secret_post / basic。
func (s *Server) authenticateClient(r *http.Request) (*Client, error) {
	id, secret := r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	if bid, bsecret, ok := r.BasicAuth(); ok {
		id, secret = bid, bsecret
	}
	if id == "" {
		return nil, fmt.Errorf("缺少 client_id")
	}
	c, ok := s.store.Client(id)
	if !ok {
		return nil, fmt.Errorf("未知的 client_id")
	}
	if c.SecretHash == "" {
		return c, nil // 公开客户端，靠 PKCE 保证安全
	}
	if secret == "" {
		return nil, fmt.Errorf("该客户端需要 client_secret")
	}
	if bcrypt.CompareHashAndPassword([]byte(c.SecretHash), []byte(secret)) != nil {
		return nil, fmt.Errorf("client_secret 不正确")
	}
	return c, nil
}

func (s *Server) grantAuthorizationCode(w http.ResponseWriter, r *http.Request) {
	client, err := s.authenticateClient(r)
	if err != nil {
		oauthError(w, http.StatusUnauthorized, "invalid_client", err.Error())
		return
	}
	code := r.PostFormValue("code")
	s.mu.Lock()
	ac, ok := s.codes[code]
	if ok {
		delete(s.codes, code) // 授权码一次性
	}
	s.mu.Unlock()
	if !ok {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "授权码无效或已被使用")
		return
	}
	if time.Now().After(ac.expiresAt) {
		oauthError(w, http.StatusBadRequest, "invalid_grant",
			fmt.Sprintf("授权码已过期（有效期 %s）", s.cfg.Auth.AuthCodeTTL))
		return
	}
	if ac.clientID != client.ID {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "授权码不属于该客户端")
		return
	}
	if ru := r.PostFormValue("redirect_uri"); ru != "" && ru != ac.redirectURI {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri 与授权时不一致")
		return
	}
	verifier := r.PostFormValue("code_verifier")
	if verifier == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "缺少 code_verifier")
		return
	}
	if !verifyPKCE(verifier, ac.codeChallenge) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier 与 code_challenge 不匹配")
		return
	}

	s.issueTokenPair(w, client.ID, ac.subject, ac.scope, ac.resource, "")
	s.audit.Auth("token_issued", ac.subject, client.ID, s.clientIP(r), "授权码兑换")
	if len(s.cfg.Auth.ClientPolicies) > 0 && s.allowedTargetsForClient(client, client.ID) == nil {
		s.log.Warn(`客户端没有命中任何 auth.client_policies，可访问全部机器；要兜底就加一条 client_name: "*"`,
			"client", client.ID, "name", client.Name)
	}
}

func (s *Server) grantRefreshToken(w http.ResponseWriter, r *http.Request) {
	client, err := s.authenticateClient(r)
	if err != nil {
		oauthError(w, http.StatusUnauthorized, "invalid_client", err.Error())
		return
	}
	raw := r.PostFormValue("refresh_token")
	if raw == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "缺少 refresh_token")
		return
	}
	ref, err := s.store.ConsumeRefreshToken(raw, client.ID)
	if err != nil {
		if errors.Is(err, errRefreshReplayed) {
			s.audit.Auth("refresh_replayed", "", client.ID, s.clientIP(r), "已轮换的刷新令牌又被使用，整串吊销")
			s.log.Warn("已轮换的刷新令牌又被使用，按泄露处理", "client", client.ID)
		}
		oauthError(w, http.StatusBadRequest, "invalid_grant", err.Error())
		return
	}
	s.issueTokenPair(w, client.ID, ref.Subject, ref.Scope, ref.Resource, ref.Family)
	s.audit.Auth("token_refreshed", ref.Subject, client.ID, s.clientIP(r), "")
}

func (s *Server) issueTokenPair(w http.ResponseWriter, clientID, subject, scope, resource, family string) {
	refreshRaw, ref := s.store.IssueRefreshToken(clientID, subject, scope, resource, family, s.cfg.Auth.RefreshTokenTTL)
	accessRaw, tok := s.store.IssueAccessToken(clientID, subject, scope, resource, s.cfg.Auth.AccessTokenTTL, ref.Hash)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  accessRaw,
		"token_type":    "Bearer",
		"expires_in":    int(time.Until(tok.ExpiresAt).Seconds()),
		"refresh_token": refreshRaw,
		"scope":         orDefault(scope, ScopeDefault),
	})
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	token := r.PostFormValue("token")
	if token == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "缺少 token")
		return
	}
	// RFC 7009：无论令牌是否存在都返回 200，避免成为探测接口。
	if s.store.RevokeByRaw(token) {
		s.audit.Auth("token_revoked", "", r.PostFormValue("client_id"), s.clientIP(r), "")
	}
	w.WriteHeader(http.StatusOK)
}

// verifyPKCE 校验 S256 挑战。
func verifyPKCE(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:]) == challenge
}

// ---------- 工具函数 ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]any{"error": code, "error_description": desc})
}

func redirectError(w http.ResponseWriter, r *http.Request, redirectURI, state, code, desc string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		oauthError(w, http.StatusBadRequest, code, desc)
		return
	}
	q := u.Query()
	q.Set("error", code)
	q.Set("error_description", desc)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "只接受 "+allow)
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// clientIP 返回请求的来源地址，不带端口。代理头谁都能自己写，只在 server.trust_proxy
// 打开时采信。X-Forwarded-For 取最右边那个：那是反代追加的，左边的可以由客户端自己填。
func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.Server.TrustProxy {
		xff := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		for _, v := range []string{r.Header.Get("CF-Connecting-IP"), xff[strings.LastIndex(xff, ",")+1:]} {
			if a, err := netip.ParseAddr(strings.TrimSpace(v)); err == nil {
				return a.String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func orSlice(v, def []string) []string {
	if len(v) == 0 {
		return def
	}
	return v
}
