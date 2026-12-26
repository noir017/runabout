package app_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/noir017/runabout/internal/auth"
	"github.com/noir017/runabout/internal/config"
)

const flowVerifier = "verifier-0123456789-0123456789-0123456789"

// flow 是一个 OAuth 客户端加它背后的浏览器，按步骤走授权，便于在中间插断言。
type flow struct {
	t        *testing.T
	base     string
	browser  *http.Client
	callback string

	id, secret      string
	access, refresh string
}

func newFlow(h *harness, callback string) *flow {
	jar, _ := cookiejar.New(nil)
	return &flow{t: h.t, base: h.base, callback: callback, browser: &http.Client{Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// at 把同一个客户端和浏览器搬到另一个实例上，模拟服务重启。
func (f *flow) at(h *harness) *flow {
	moved := *f
	moved.t, moved.base = h.t, h.base
	from, _ := url.Parse(f.base)
	to, _ := url.Parse(h.base)
	moved.browser.Jar.SetCookies(to, f.browser.Jar.Cookies(from))
	return &moved
}

func (f *flow) do(resp *http.Response, err error) (int, string, *url.URL) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	return resp.StatusCode, string(body), loc
}

func (f *flow) postRegister(meta map[string]any) (int, string) {
	f.t.Helper()
	raw, _ := json.Marshal(meta)
	status, body, _ := f.do(f.browser.Post(f.base+"/oauth/register", "application/json", strings.NewReader(string(raw))))
	return status, body
}

func (f *flow) register(name string) *flow {
	f.t.Helper()
	status, body := f.postRegister(map[string]any{"client_name": name, "redirect_uris": []string{f.callback}})
	var reg struct {
		ID     string `json:"client_id"`
		Secret string `json:"client_secret"`
	}
	if json.Unmarshal([]byte(body), &reg); status != http.StatusCreated || reg.ID == "" {
		f.t.Fatalf("注册失败（%d）: %s", status, body)
	}
	f.id, f.secret = reg.ID, reg.Secret
	return f
}

// open 打开授权页，返回状态码、页面和跳转地址（直接签码时才有）。
func (f *flow) open() (int, string, *url.URL) {
	f.t.Helper()
	sum := sha256.Sum256([]byte(flowVerifier))
	return f.do(f.browser.Get(f.base + "/oauth/authorize?" + url.Values{
		"response_type": {"code"}, "client_id": {f.id}, "redirect_uri": {f.callback}, "state": {"s"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}.Encode()))
}

var reqIDRE = regexp.MustCompile(`name="req_id" value="([^"]+)"`)

// submit 提交授权页上的表单，fields 里不用带 req_id。
func (f *flow) submit(page string, fields url.Values) (int, string, *url.URL) {
	f.t.Helper()
	m := reqIDRE.FindStringSubmatch(page)
	if m == nil {
		f.t.Fatalf("页面里没有 req_id:\n%s", page)
	}
	form := url.Values{"req_id": {m[1]}}
	for k, v := range fields {
		form[k] = v
	}
	return f.do(f.browser.PostForm(f.base+"/oauth/login", form))
}

func (f *flow) token(form url.Values) (status int, access, refresh string) {
	f.t.Helper()
	form.Set("client_id", f.id)
	form.Set("client_secret", f.secret)
	status, body, _ := f.do(f.browser.PostForm(f.base+"/oauth/token", form))
	var tok struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	_ = json.Unmarshal([]byte(body), &tok)
	return status, tok.Access, tok.Refresh
}

func (f *flow) useRefresh(raw string) (status int, access, refresh string) {
	f.t.Helper()
	return f.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {raw}})
}

// exchange 用回调地址里的授权码换令牌，存进 f。
func (f *flow) exchange(loc *url.URL) *flow {
	f.t.Helper()
	code := loc.Query().Get("code")
	if code == "" {
		f.t.Fatalf("没有拿到授权码: %s", loc)
	}
	var status int
	status, f.access, f.refresh = f.token(url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {f.callback}, "code_verifier": {flowVerifier}})
	if status != http.StatusOK || f.access == "" || f.refresh == "" {
		f.t.Fatalf("换令牌失败: %d", status)
	}
	return f
}

// connect 注册并用密码走完授权。
func (f *flow) connect(name, user, password string) *flow {
	f.t.Helper()
	f.register(name)
	_, page, _ := f.open()
	status, body, loc := f.submit(page, url.Values{"username": {user}, "password": {password}, "label": {name}})
	if status != http.StatusFound {
		f.t.Fatalf("登录应成功，实际 %d:\n%s", status, body)
	}
	return f.exchange(loc)
}

// callStatus 用访问令牌调一次 tools/list，返回 HTTP 状态码。
func (f *flow) callStatus(access string) int {
	f.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.base+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+access)
	status, _, _ := f.do(f.browser.Do(req))
	return status
}

func hashPassword(t *testing.T, pw string) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(h)
}

// TestPasswordChangeInvalidatesGrants 验证改密码、删用户之后，之前发出的访问令牌、刷新令牌、
// 浏览器登录态全部失效；配置没变的重启和别的用户不受影响。
func TestPasswordChangeInvalidatesGrants(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	alice := config.User{Username: "alice", PasswordHash: hashPassword(t, "alice-password")}
	bob := config.User{Username: "bob", PasswordHash: hashPassword(t, "bob-password")}
	start := func(users ...config.User) *harness {
		return newHarnessWith(t, func(cfg *config.Config) {
			cfg.Server.DataDir = dataDir
			cfg.Auth.Users = users
		})
	}
	const cb = "https://client.example/callback"
	h := start(alice, bob)
	a := newFlow(h, cb).connect("a", "alice", "alice-password")
	b := newFlow(h, cb).connect("b", "bob", "bob-password")

	check := func(label string, h *harness, f *flow, valid bool) {
		t.Helper()
		f = f.at(h)
		if got := f.callStatus(f.access); (got == http.StatusOK) != valid {
			t.Errorf("%s：访问令牌应有效=%v，实际 %d", label, valid, got)
		}
		// 已有备注的客户端凭登录态直接签码；登录态失效就该退回密码页。
		status, page, _ := f.open()
		if direct := status == http.StatusFound; direct != valid || (!valid && !strings.Contains(page, `name="password"`)) {
			t.Errorf("%s：登录态应有效=%v，实际授权页状态 %d", label, valid, status)
		}
		if valid {
			return // 刷新会轮换令牌，留给失效的情形去试
		}
		if status, _, _ := f.useRefresh(f.refresh); status != http.StatusBadRequest {
			t.Errorf("%s：刷新令牌应失效，实际 %d", label, status)
		}
	}

	h = start(alice, bob)
	check("配置没变的重启 alice", h, a, true)
	check("配置没变的重启 bob", h, b, true)

	changed := config.User{Username: "alice", PasswordHash: hashPassword(t, "new-password")}
	h = start(changed, bob)
	check("alice 改了密码", h, a, false)
	check("alice 改密码不该影响 bob", h, b, true)

	h = start(bob)
	check("alice 被删掉", h, a, false)
	check("删 alice 不该影响 bob", h, b, true)
}

// TestRevokeRunningClient 验证服务运行中吊销一个客户端：很快就 401，重启后仍是 401，别的客户端不受影响。
func TestRevokeRunningClient(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	users := []config.User{{Username: "alice", PasswordHash: hashPassword(t, "alice-password")}}
	tweak := func(cfg *config.Config) {
		cfg.Server.DataDir = dataDir
		cfg.Auth.Users = users
	}
	h := newHarnessWith(t, tweak)
	bad := newFlow(h, "https://a.example/cb").connect("bad", "alice", "alice-password")
	good := newFlow(h, "https://b.example/cb").connect("good", "alice", "alice-password")

	if _, err := auth.RequestRevoke(dataDir, bad.id[:16], users); err != nil {
		t.Fatal(err)
	}
	if !auth.WaitRevoked(dataDir, bad.id, 5*time.Second) {
		t.Fatal("运行中的服务没有处理吊销请求")
	}
	check := func(when string, h *harness) {
		t.Helper()
		b, g := bad.at(h), good.at(h)
		if got := b.callStatus(b.access); got != http.StatusUnauthorized {
			t.Errorf("%s：被吊销的访问令牌应 401，实际 %d", when, got)
		}
		if got, _, _ := b.useRefresh(b.refresh); got != http.StatusUnauthorized {
			t.Errorf("%s：被吊销客户端刷新应 401，实际 %d", when, got)
		}
		if got, _, _ := b.open(); got != http.StatusBadRequest {
			t.Errorf("%s：被吊销的客户端不能凭登录态重新拿到授权，实际 %d", when, got)
		}
		if got := g.callStatus(g.access); got != http.StatusOK {
			t.Errorf("%s：别的客户端应不受影响，实际 %d", when, got)
		}
	}
	check("运行中", h)
	check("重启后", newHarnessWith(t, tweak))
	if raw, _ := os.ReadFile(h.auditPath); !strings.Contains(string(raw), "client_revoked") {
		t.Error("吊销应留下审计记录")
	}
}

// TestAuthorizePageShowsCallback 验证授权页写明授权码会发到哪里；没授权过的来源即使浏览器
// 已登录也要输密码，授权过的来源再次连接照旧免密。
func TestAuthorizePageShowsCallback(t *testing.T) {
	h := newHarnessWith(t, func(cfg *config.Config) {
		cfg.Auth.Users = []config.User{{Username: "alice", PasswordHash: hashPassword(t, "alice-password")}}
	})
	mine := newFlow(h, "https://chat.example/connector/cb").connect("ChatGPT", "alice", "alice-password")

	evil := *mine // 同一个浏览器，已有登录态
	evil.callback = "https://evil.example:8443/cb"
	evil.register("ChatGPT")
	status, page, _ := evil.open()
	if status != http.StatusOK || !strings.Contains(page, "evil.example:8443") {
		t.Errorf("授权页应写明回调主机（%d）:\n%s", status, page)
	}
	if !strings.Contains(page, `name="password"`) || !strings.Contains(page, "首次连接") {
		t.Errorf("没授权过的来源应提示首次连接并要密码:\n%s", page)
	}
	status, page, _ = evil.submit(page, url.Values{"label": {"x"}})
	if status != http.StatusUnauthorized || !strings.Contains(page, "evil.example:8443") || !strings.Contains(page, "首次连接") {
		t.Errorf("不输密码直接点授权应 401，重出的页面仍要有来源提示（%d）:\n%s", status, page)
	}

	again := *mine
	again.register("ChatGPT")
	status, page, _ = again.open()
	if status != http.StatusOK || strings.Contains(page, `name="password"`) || strings.Contains(page, "首次连接") ||
		!strings.Contains(page, "chat.example") {
		t.Errorf("授权过的来源应免密并照样写明回调主机（%d）:\n%s", status, page)
	}

	// 输了密码授权过一次之后，这个来源就算认识了。
	_, page, _ = evil.open()
	if status, _, _ = evil.submit(page, url.Values{"username": {"alice"}, "password": {"alice-password"}}); status != http.StatusFound {
		t.Fatalf("输对密码应能授权，实际 %d", status)
	}
	evil.register("ChatGPT")
	if _, page, _ = evil.open(); strings.Contains(page, `name="password"`) {
		t.Errorf("授权过一次的来源应免密:\n%s", page)
	}
}

// TestRefreshRetryAndReplay 验证刷新响应丢了可以在宽限期内重试、并发刷新都成功；
// 拿错客户端来刷新不会把令牌消耗掉。
func TestRefreshRetryAndReplay(t *testing.T) {
	h := newHarnessWith(t, func(cfg *config.Config) {
		cfg.Auth.Users = []config.User{{Username: "alice", PasswordHash: hashPassword(t, "alice-password")}}
	})
	f := newFlow(h, "https://a.example/cb").connect("a", "alice", "alice-password")

	other := newFlow(h, "https://b.example/cb").register("b")
	if status, _, _ := other.useRefresh(f.refresh); status != http.StatusBadRequest {
		t.Errorf("别的客户端拿来刷新应 400，实际 %d", status)
	}

	type result struct {
		status          int
		access, refresh string
	}
	results := make(chan result, 4)
	for range cap(results) {
		go func() {
			form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {f.refresh},
				"client_id": {f.id}, "client_secret": {f.secret}}
			resp, err := http.PostForm(f.base+"/oauth/token", form)
			if err != nil {
				results <- result{}
				return
			}
			defer resp.Body.Close()
			var tok struct {
				Access  string `json:"access_token"`
				Refresh string `json:"refresh_token"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&tok)
			results <- result{resp.StatusCode, tok.Access, tok.Refresh}
		}()
	}
	for range cap(results) {
		r := <-results
		if r.status != http.StatusOK {
			t.Errorf("并发刷新应都成功，实际 %d", r.status)
			continue
		}
		if got := f.callStatus(r.access); got != http.StatusOK {
			t.Errorf("每次刷新拿到的访问令牌都该能用，实际 %d", got)
		}
	}
	if status, access, _ := f.useRefresh(f.refresh); status != http.StatusOK || f.callStatus(access) != http.StatusOK {
		t.Errorf("宽限期内重试应再拿到一对可用的令牌，实际 %d", status)
	}
	if got := f.callStatus(f.access); got != http.StatusUnauthorized {
		t.Errorf("刷新后旧访问令牌应失效，实际 %d", got)
	}
}

// TestRegistrationLimits 验证匿名注册的各项上限：超长的元数据返回 400，
// 反复注册不会让登记无限增长，已授权的客户端不受影响。
func TestRegistrationLimits(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	h := newHarnessWith(t, func(cfg *config.Config) {
		cfg.Server.DataDir = dataDir
		cfg.Auth.Users = []config.User{{Username: "alice", PasswordHash: hashPassword(t, "alice-password")}}
	})
	mine := newFlow(h, "https://a.example/cb").connect("a", "alice", "alice-password")

	uris := func(n, size int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "https://x.example/" + strings.Repeat("a", size-len("https://x.example/"))
		}
		return out
	}
	base := func(extra map[string]any) map[string]any {
		meta := map[string]any{"client_name": "x", "redirect_uris": uris(1, 100), "token_endpoint_auth_method": "none"}
		for k, v := range extra {
			meta[k] = v
		}
		return meta
	}
	for name, tc := range map[string]struct {
		extra map[string]any
		want  int
	}{
		"刚好在上限":  {map[string]any{"client_name": strings.Repeat("名", 200), "redirect_uris": uris(10, 2048)}, http.StatusCreated},
		"回调太多":   {map[string]any{"redirect_uris": uris(11, 100)}, http.StatusBadRequest},
		"回调太长":   {map[string]any{"redirect_uris": uris(1, 2049)}, http.StatusBadRequest},
		"名字太长":   {map[string]any{"client_name": strings.Repeat("名", 201)}, http.StatusBadRequest},
		"作用域太长":  {map[string]any{"scope": strings.Repeat("s", 20_000)}, http.StatusBadRequest},
		"整个请求太大": {map[string]any{"logo_uri": strings.Repeat("l", 200_000)}, http.StatusBadRequest},
	} {
		if status, body := mine.postRegister(base(tc.extra)); status != tc.want {
			t.Errorf("%s：应 %d，实际 %d %.200s", name, tc.want, status, body)
		}
	}

	var last string
	for range 150 {
		_, body := mine.postRegister(base(map[string]any{"redirect_uris": uris(10, 2048)}))
		last = body
	}
	fi, err := os.Stat(filepath.Join(dataDir, "oauth.json"))
	if err != nil || fi.Size() > 3<<20 {
		t.Errorf("反复注册后 oauth.json 应有上限，实际 %d 字节（%v）", fi.Size(), err)
	}
	if fi, err = os.Stat(h.auditPath); err != nil || fi.Size() > 200<<10 {
		t.Errorf("注册的审计记录不该带上全部回调地址，实际 %d 字节（%v）", fi.Size(), err)
	}
	if got := mine.callStatus(mine.access); got != http.StatusOK {
		t.Errorf("已授权的客户端不该被挤掉，实际 %d", got)
	}
	// 新注册的总能接着走授权，被清掉的是最早那些。
	var reg struct {
		ID string `json:"client_id"`
	}
	_ = json.Unmarshal([]byte(last), &reg)
	fresh := *mine
	fresh.id, fresh.callback = reg.ID, uris(1, 2048)[0]
	if status, _, _ := fresh.open(); status != http.StatusOK {
		t.Errorf("刚注册的客户端应能打开授权页，实际 %d", status)
	}
}

// fromIP 让请求带上反代写的来源头。
type fromIP string

func (ip fromIP) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("CF-Connecting-IP", string(ip))
	return http.DefaultTransport.RoundTrip(r)
}

// TestLoginThrottled 验证连续输错密码后要等，等待期内输对也不行；别的来源不受影响，
// 等够了再输对就恢复。来源头只在 trust_proxy 打开时采信。
func TestLoginThrottled(t *testing.T) {
	for _, trust := range []bool{true, false} {
		t.Run(fmt.Sprintf("trust_proxy=%v", trust), func(t *testing.T) {
			h := newHarnessWith(t, func(cfg *config.Config) {
				cfg.Server.TrustProxy = trust
				cfg.Auth.Users = []config.User{{Username: "alice", PasswordHash: hashPassword(t, "alice-password")}}
			})
			from := func(ip string) *flow {
				f := newFlow(h, "https://a.example/cb").register("a")
				f.browser.Transport = fromIP(ip)
				return f
			}
			login := func(f *flow, password string) int {
				_, page, _ := f.open()
				status, page, _ := f.submit(page, url.Values{"username": {"alice"}, "password": {password}})
				if status == http.StatusTooManyRequests && (!strings.Contains(page, "秒后再试") || !strings.Contains(page, "req_id")) {
					t.Errorf("被限速时应说明等多久，并能接着登录:\n%s", page)
				}
				return status
			}
			// 两个客户端都先注册好：第一次等待只有 1 秒，注册要算一次密钥哈希，
			// 开着竞态检测时就把这 1 秒占完了。
			attacker, other := from("203.0.113.7"), from("203.0.113.8")
			for i := range 5 {
				if got := login(attacker, "wrong"); got != http.StatusUnauthorized {
					t.Fatalf("第 %d 次输错应 401，实际 %d", i+1, got)
				}
			}
			if got := login(attacker, "alice-password"); got != http.StatusTooManyRequests {
				t.Errorf("连续输错 5 次后应要求等待，实际 %d", got)
			}
			want := http.StatusFound
			if !trust {
				want = http.StatusTooManyRequests // 头是客户端自己写的，不能靠换它绕开
			}
			if got := login(other, "alice-password"); got != want {
				t.Errorf("换一个来源头登录应 %d，实际 %d", want, got)
			}
			time.Sleep(1100 * time.Millisecond)
			if got := login(attacker, "alice-password"); got != http.StatusFound {
				t.Errorf("等够之后输对应能登录，实际 %d", got)
			}
			if got := login(from("203.0.113.7"), "wrong"); got != http.StatusUnauthorized {
				t.Errorf("登录成功后应重新计数，实际 %d", got)
			}
		})
	}
}

// TestAuthorizePageAllowsCallbackScheme 验证授权页的 CSP 放行这次回调用的协议。浏览器会拿
// form-action 检查表单提交后的跳转，不放行的话点了授权页面停住不动，登录失败重出的页面也一样。
func TestAuthorizePageAllowsCallbackScheme(t *testing.T) {
	h := newHarness(t)
	for callback, want := range map[string]string{
		"https://a.example/cb":        "form-action 'self' https:",
		"http://127.0.0.1:43123/cb":   "form-action 'self' https: http:",
		"http://[::1]:43123/cb":       "form-action 'self' https: http:",
		"cursor://some.extension/cb":  "form-action 'self' https: cursor:",
		"com.example.app:/oauth/back": "form-action 'self' https: com.example.app:",
	} {
		f := newFlow(h, callback).register("cli")
		var csp string
		f.browser.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			resp, err := http.DefaultTransport.RoundTrip(r)
			if err == nil {
				csp = resp.Header.Get("Content-Security-Policy")
			}
			return resp, err
		})
		_, page, _ := f.open()
		if !strings.HasSuffix(csp, "; "+want) {
			t.Errorf("%s：授权页的 CSP 应以 %q 结尾，实际 %q", callback, want, csp)
		}
		csp = ""
		if status, _, _ := f.submit(page, url.Values{"username": {"tester"}, "password": {"wrong"}}); status != http.StatusUnauthorized || !strings.HasSuffix(csp, "; "+want) {
			t.Errorf("%s：重出的登录页（%d）CSP 应以 %q 结尾，实际 %q", callback, status, want, csp)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// 登录成功和失败的审计都带来源 IP，和限速用的是同一个。
func TestLoginAuditRecordsIP(t *testing.T) {
	h := newHarness(t)
	f := newFlow(h, "https://a.example/cb").register("a")
	f.browser.Transport = fromIP("203.0.113.7")
	for _, password := range []string{"wrong", testPassword} {
		_, page, _ := f.open()
		f.submit(page, url.Values{"username": {"tester"}, "password": {password}})
	}
	raw, _ := os.ReadFile(h.auditPath)
	seen := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var r struct{ Event, IP string }
		_ = json.Unmarshal([]byte(line), &r)
		seen[r.Event] = r.IP
	}
	for _, event := range []string{"login_failed", "login_ok"} {
		if seen[event] != "203.0.113.7" {
			t.Errorf("%s 应记来源 IP，得到 %q", event, seen[event])
		}
	}
}
