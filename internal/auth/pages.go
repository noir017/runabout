package auth

import (
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// 登录页与错误页。刻意做成自包含的单个模板：不引外部字体/CSS，
// 反代后面、内网、离线环境都能正常渲染。
type loginView struct {
	ReqID      string
	ClientName string
	Scope      string
	Username   string
	Error      string
	// Label 是备注框的预填值。
	Label string
	// SessionUser 非空时是确认页：浏览器已登录为此人，不显示用户名密码。
	SessionUser string
	// RedirectURI 是授权码会发到的地址，页面展示它的主机，CSP 放行它的协议。
	RedirectURI string
	// FirstTime 表示这个来源以前没授权过。
	FirstTime bool
	// Suggested 表示 Label 是从同来源的其它客户端沿用来的，页面要提醒核对。
	Suggested bool
}

// Callback 是页面上展示的回调去向。注册的名字可以随便填，只有它做不了假。
func (v loginView) Callback() string { return callbackHost(v.RedirectURI) }

// csp 返回登录页的安全策略。浏览器拿 form-action 检查表单提交后的每一跳，回调用的协议不在
// 里面，点了授权页面就停住不动。只按协议放行：https 本来就全放，精确到主机没有多少保护，
// 还得应付 CSP 不支持 IPv6 字面量、回调之后再跳到别处这些情况。
func (v loginView) csp() string {
	csp := "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https:"
	if u, err := url.Parse(v.RedirectURI); err == nil && u.Scheme != "" && u.Scheme != "https" {
		csp += " " + u.Scheme + ":"
	}
	return csp
}

type errorView struct {
	Title  string
	Detail string
}

const pageStyle = `
:root { color-scheme: light dark; --bg:#f6f7f9; --card:#fff; --fg:#1a1c1f; --muted:#6b7280;
        --border:#e4e6eb; --accent:#2f6feb; --danger:#c0362c; }
@media (prefers-color-scheme: dark) {
  :root { --bg:#16181d; --card:#1f2228; --fg:#e6e8eb; --muted:#9aa2ad;
          --border:#31353d; --accent:#4c8dff; --danger:#ff6b5e; }
}
* { box-sizing: border-box; }
body { margin:0; min-height:100vh; display:flex; align-items:center; justify-content:center;
       background:var(--bg); color:var(--fg); padding:24px;
       font:15px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI","Noto Sans CJK SC","PingFang SC",sans-serif; }
.card { background:var(--card); border:1px solid var(--border); border-radius:12px;
        padding:32px; width:100%; max-width:400px; }
h1 { font-size:19px; margin:0 0 6px; }
p.sub { color:var(--muted); font-size:13px; margin:0 0 24px; }
label { display:block; font-size:13px; color:var(--muted); margin:16px 0 6px; }
input { width:100%; padding:10px 12px; border:1px solid var(--border); border-radius:8px;
        background:var(--bg); color:var(--fg); font-size:15px; }
input:focus { outline:2px solid var(--accent); outline-offset:1px; border-color:var(--accent); }
button { width:100%; margin-top:24px; padding:11px; border:0; border-radius:8px;
         background:var(--accent); color:#fff; font-size:15px; font-weight:500; cursor:pointer; }
button:hover { filter:brightness(1.08); }
.err { margin:16px 0 0; padding:10px 12px; border-radius:8px; font-size:13px;
       background:color-mix(in srgb, var(--danger) 14%, transparent); color:var(--danger); }
.meta { margin-top:24px; padding-top:16px; border-top:1px solid var(--border);
        font-size:12px; color:var(--muted); }
.dest { margin:0 0 16px; padding:10px 12px; border:1px solid var(--border); border-radius:8px; font-size:13px; }
.dest strong { display:block; font-size:16px; overflow-wrap:anywhere; }
.warn { margin:0 0 16px; padding:10px 12px; border-radius:8px; font-size:13px;
        background:color-mix(in srgb, var(--danger) 14%, transparent); }
.hint { margin:6px 0 0; font-size:12px; color:var(--muted); }
code { background:var(--bg); padding:1px 5px; border-radius:4px; font-size:12px; }
`

var loginTmpl = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>授权 · runabout</title><style>` + pageStyle + `</style></head>
<body><form class="card" method="post" action="` + PathLogin + `">
  <h1>授权访问服务器工具</h1>
  <p class="sub"><strong>{{.ClientName}}</strong> 请求连接到这台机器的 runabout。
     授权后它将能执行 shell 命令、读写文件。</p>
  <p class="dest">授权后，凭证会发给<strong>{{.Callback}}</strong></p>
  {{if .FirstTime}}<p class="warn"><strong>首次连接</strong>：这个地址以前没有授权过。上面的名字是对方自己填的，请核对地址，确认是你自己刚发起的连接再输密码。</p>{{end}}
  <input type="hidden" name="req_id" value="{{.ReqID}}">
  {{if .SessionUser}}
  <p class="sub">已登录为 <strong>{{.SessionUser}}</strong>。给这个连接器写个备注，以后好认出是哪个账号。</p>
  <label for="l">备注（可选，例如：工作号）</label>
  <input id="l" name="label" maxlength="64" autofocus value="{{.Label}}">
  {{if .Suggested}}<p class="hint">沿用了同来源上次填的备注，不是这个账号就改掉。</p>{{end}}
  {{else}}
  <label for="u">用户名</label>
  <input id="u" name="username" autocomplete="username" autofocus required value="{{.Username}}">
  <label for="p">密码</label>
  <input id="p" name="password" type="password" autocomplete="current-password" required>
  <label for="l">备注（可选，例如：工作号，用来认出是哪个账号）</label>
  <input id="l" name="label" maxlength="64" autocomplete="off" value="{{.Label}}">
  {{if .Suggested}}<p class="hint">沿用了同来源上次填的备注，不是这个账号就改掉。</p>{{end}}
  {{end}}
  {{if .Error}}<p class="err">{{.Error}}</p>{{end}}
  <button type="submit">授权</button>
  <p class="meta">权限范围：<code>{{.Scope}}</code>（全部工具）。
     所有调用都会写入服务端审计日志。不是你本人操作的话，直接关掉此页面。</p>
</form></body></html>`))

var errorTmpl = template.Must(template.New("err").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} · runabout</title><style>` + pageStyle + `</style></head>
<body><div class="card">
  <h1>{{.Title}}</h1>
  <p class="sub">{{.Detail}}</p>
</div></body></html>`))

// callbackHost 返回授权页上展示的回调去向：网页回调是主机名（含端口），
// 自定义协议没有可信的主机，连协议名一起写。非 ASCII 字符转义掉，免得用形近字冒充。
func callbackHost(redirectURI string) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return "（无法识别的地址）"
	}
	dest := u.Host
	if u.Scheme != "https" && u.Scheme != "http" {
		dest = u.Scheme + "://" + u.Host
	}
	return strings.Trim(strconv.QuoteToASCII(dest), `"`)
}

func (s *Server) renderLogin(w http.ResponseWriter, v loginView) {
	s.renderLoginWithStatus(w, v, http.StatusOK)
}

func (s *Server) renderLoginWithStatus(w http.ResponseWriter, v loginView, status int) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", v.csp())
	w.WriteHeader(status)
	if err := loginTmpl.Execute(w, v); err != nil {
		s.log.Error("渲染登录页失败", "err", err)
	}
}

func (s *Server) renderError(w http.ResponseWriter, status int, title, detail string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := errorTmpl.Execute(w, errorView{Title: title, Detail: detail}); err != nil {
		s.log.Error("渲染错误页失败", "err", err)
	}
}
