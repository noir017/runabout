package auth

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
)

// initProbeLimit 是为判断"这是不是 initialize"而预读的上限。
// 握手包只有一两百字节，超过这个量的一定不是，不必把整个 body 读进内存。
const initProbeLimit = 64 << 10

// sessionCloser 由 MCP 传输层（mcp.HTTPTransport）实现：报告请求是不是在关闭一个现存会话。
// Protect 包着的 handler 实现了它，才会放行不带令牌的关会话请求。
type sessionCloser interface {
	IsSessionClose(r *http.Request) bool
}

// Protect 是资源服务器侧的 Bearer 校验中间件。
//
// 关键细节：401 必须带上 WWW-Authenticate: Bearer resource_metadata="…"。
// MCP 客户端（含 ChatGPT）正是靠这个头发现"该找哪个授权服务器",
// 少了它就只会显示一个没有下文的连接失败。
func (s *Server) Protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// CORS 预检不带 Authorization —— 浏览器规范就不允许它带。
		// 在这里 401 掉，浏览器侧的 MCP 客户端只会看到一个没有下文的
		// "unexpected error"，而服务端日志里只有一条 Debug 级的 401，
		// 极难定位。预检交给下游 transport 处理（它只回 204 + CORS 头，不碰数据）。
		if r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		if !s.cfg.Auth.Enabled {
			next.ServeHTTP(w, mcp.RequestWithPrincipal(r, mcp.Principal{
				Subject: "anonymous", Method: "disabled",
			}))
			return
		}
		raw := bearer(r)
		if raw == "" {
			// 见 config.Auth.AllowUnauthenticatedInitialize：只放握手本身，
			// 别的方法一律照旧要令牌，匿名会话在下一跳就会被这里挡住。
			if s.cfg.Auth.AllowUnauthenticatedInitialize && isHandshake(r) {
				next.ServeHTTP(w, mcp.RequestWithPrincipal(r, mcp.Principal{
					Subject: "anonymous", Method: "anon-handshake",
				}))
				return
			}
			// 关会话的 DELETE：有些客户端（如 Gemini）关会话时不带令牌，401 掉只会刷日志，
			// 会话还得等 TTL 才回收。下游确认这是在关闭一个现存会话才放行；这种请求只能
			// 删掉请求头指名的那个会话，不执行任何方法。会话不存在照旧 401。
			if sc, ok := next.(sessionCloser); ok && sc.IsSessionClose(r) {
				next.ServeHTTP(w, mcp.RequestWithPrincipal(r, mcp.Principal{
					Subject: "anonymous", Method: "session-close",
				}))
				return
			}
			s.challenge(w, "invalid_request", "缺少 Authorization: Bearer <token> 请求头")
			return
		}
		// 静态令牌：给 curl 调试和不方便走 OAuth 的客户端留的后门（需显式配置）。
		for _, st := range s.cfg.Auth.StaticTokens {
			if st.Token != "" && subtle.ConstantTimeCompare([]byte(st.Token), []byte(raw)) == 1 {
				next.ServeHTTP(w, mcp.RequestWithPrincipal(r, mcp.Principal{
					Subject:        orDefault(st.Name, "static"),
					Method:         "static",
					AllowedTargets: append([]string(nil), st.AllowedTargets...),
				}))
				return
			}
		}
		tok, ok := s.store.LookupAccessToken(raw)
		if !ok {
			s.challenge(w, "invalid_token", "令牌无效")
			return
		}
		if tok.Expired() {
			s.challenge(w, "invalid_token", "令牌已过期，请用 refresh_token 换新的")
			return
		}
		// 见 config.Auth.AccessTokenSliding。先在锁外粗筛，绝大多数请求不进写锁。
		if ttl := s.cfg.Auth.AccessTokenTTL; s.cfg.Auth.AccessTokenSliding && time.Until(tok.ExpiresAt) < ttl/2 {
			if s.store.RenewAccessToken(tok.Hash, ttl) {
				s.audit.Auth("token_renewed", tok.Subject, tok.ClientID, s.clientIP(r), "")
			}
		}
		// 受众核对：只记录不拒绝。自签自用场景下签发方就是本服务，
		// 严格拒绝反而容易因为客户端把 resource 写成 base_url 少个 /mcp 而连不上。
		if tok.Resource != "" && !s.resourceMatches(tok.Resource) {
			s.log.Warn("令牌的 resource 与本服务不一致", "token_resource", tok.Resource, "expected", s.base()+"/mcp")
		}
		var client *Client
		if tok.ClientID != "" {
			// 登记没了就是被吊销了。令牌本该一起删掉，这里兜住吊销那一刻正在签发的。
			if client, ok = s.store.Client(tok.ClientID); !ok {
				s.challenge(w, "invalid_token", "客户端已被吊销")
				return
			}
		}
		var label string
		if client != nil {
			label = client.Label
		}
		next.ServeHTTP(w, mcp.RequestWithPrincipal(r, mcp.Principal{
			Subject:        tok.Subject,
			ClientID:       tok.ClientID,
			ClientLabel:    label,
			TokenID:        tok.Hash[:12],
			Method:         "oauth",
			AllowedTargets: s.allowedTargetsForClient(client, tok.ClientID),
		}))
	})
}

// allowedTargetsForClient 解析 OAuth 客户端的 target 白名单。client 是 store 里查到的
// 客户端，查不到时为 nil。同时检查客户端自身的 allowed_targets 与配置里的
// auth.client_policies；多条命中时取交集（最严格），没有交集就一台都不许。
// 一条都没命中时用 client_name 为 "*" 的兜底策略，没配兜底才返回 nil（不限制）。
func (s *Server) allowedTargetsForClient(client *Client, clientID string) []string {
	var result []string
	hasRestriction := false
	intersect := func(next []string) {
		if len(next) == 0 {
			return
		}
		if !hasRestriction {
			hasRestriction = true
			result = append([]string(nil), next...)
			return
		}
		set := make(map[string]bool, len(next))
		for _, t := range next {
			set[t] = true
		}
		filtered := result[:0]
		for _, t := range result {
			if set[t] {
				filtered = append(filtered, t)
			}
		}
		result = filtered
	}
	if client != nil {
		intersect(client.AllowedTargets)
	}
	var fallback []config.ClientPolicy
	for _, cp := range s.cfg.Auth.ClientPolicies {
		if cp.IsFallback() {
			fallback = append(fallback, cp)
			continue
		}
		if cp.ClientID != "" && cp.ClientID != clientID {
			continue
		}
		if cp.ClientName != "" && cp.ClientName != "*" && (client == nil || client.Name != cp.ClientName) {
			continue
		}
		intersect(cp.AllowedTargets)
	}
	if !hasRestriction {
		for _, cp := range fallback {
			intersect(cp.AllowedTargets)
		}
	}
	switch {
	case !hasRestriction:
		return nil
	case len(result) == 0:
		return mcp.NoTargets()
	}
	return result
}

// isHandshake 判断请求体是不是 MCP 握手（initialize 或紧随其后的
// notifications/initialized）。读过的字节会原样接回 r.Body，下游照常能再读一遍。
func isHandshake(r *http.Request) bool {
	if r.Method != http.MethodPost || r.Body == nil {
		return false
	}
	orig := r.Body
	head, err := io.ReadAll(io.LimitReader(orig, initProbeLimit))
	// 无论解析结果如何都要把流接回去：前半截来自已读缓冲，后半截还在原 Body 里。
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), orig), orig}
	if err != nil {
		return false
	}
	var probe struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(head, &probe) != nil {
		return false
	}
	return probe.Method == "initialize" || probe.Method == "notifications/initialized"
}

func (s *Server) resourceMatches(res string) bool {
	res = strings.TrimRight(res, "/")
	base := s.base()
	return res == base || res == base+"/mcp"
}

func (s *Server) challenge(w http.ResponseWriter, errCode, desc string) {
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(
		`Bearer realm="runabout", error=%q, error_description=%q, resource_metadata=%q`,
		errCode, desc, s.base()+PathProtectedResource))
	oauthError(w, http.StatusUnauthorized, errCode, desc)
}
