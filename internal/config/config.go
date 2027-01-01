// Package config 定义 runabout 的配置结构、默认值与加载逻辑。
package config

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultSourceURL 是上游仓库地址，用于满足 AGPL 第 13 条的源码提供义务。
const DefaultSourceURL = "https://github.com/noir017/runabout"

type Config struct {
	// normalized 记录是否已跑过 Normalize，避免派生字段被重复追加。
	normalized bool
	// file 是加载来源的绝对路径，没有配置文件时为空；warnings 见 Warnings。
	file     string
	warnings []string

	Server Server `yaml:"server"`
	Auth   Auth   `yaml:"auth"`
	Tools  Tools  `yaml:"tools"`
	Fleet  Fleet  `yaml:"fleet"`
	Policy Policy `yaml:"policy"`
	Audit  Audit  `yaml:"audit"`
	// Extensions 是默认关闭、按配置启用的可选集成扩展工具（如 skill、fleetherd_task）。
	Extensions Extensions `yaml:"extensions,omitempty"`
	// Upstreams 是可选的上游 MCP 透传配置。空列表表示关闭（默认）。
	Upstreams []Upstream `yaml:"upstreams,omitempty"`
	// ProjectMCP 配置按项目目录 .mcp.json 动态代理的 project_mcp 元工具。默认关闭。
	ProjectMCP ProjectMCP `yaml:"project_mcp,omitempty"`
}

// ProjectMCP 配置按项目目录 .mcp.json 动态代理的元工具（project_mcp）。
// 默认关闭；启用后只允许读取 allowed_roots 白名单目录树下的 .mcp.json。
type ProjectMCP struct {
	Enabled bool `yaml:"enabled"`
	// AllowedRoots 允许读取 .mcp.json 的根目录白名单（绝对路径或 ~/...）。
	AllowedRoots []string `yaml:"allowed_roots,omitempty"`
	// AllowStdio 是否允许启动 .mcp.json 中声明的 stdio 子进程，默认 false。
	AllowStdio bool `yaml:"allow_stdio,omitempty"`
	// IdleTTL 空闲连接自动关闭回收的时间，默认 15m。
	IdleTTL time.Duration `yaml:"idle_ttl,omitempty"`
	// Timeout 单次请求（含 list/call）的超时，默认 60s。
	Timeout time.Duration `yaml:"timeout,omitempty"`
	// MaxOutputBytes 同 Upstream.MaxOutputBytes。
	MaxOutputBytes int `yaml:"max_output_bytes,omitempty"`
}

// DefaultUpstreamOutputBytes 是上游单次返回的默认上限。
const DefaultUpstreamOutputBytes = 100_000

// Upstream 是一个上游 MCP 服务（Streamable HTTP 或 stdio 子进程）。启用后，
// 白名单里的工具以 <prefix>_<工具名> 出现在 tools/list，调用原样转发给上游。
// runabout 不关心上游是什么，也不解析它的业务语义。
type Upstream struct {
	// Name 用于日志与错误信息，必须在 upstreams 里唯一。
	Name string `yaml:"name"`
	// URL 是上游的 MCP Streamable HTTP 端点（http 或 https）。
	// 与 Command 二选一。
	URL string `yaml:"url,omitempty"`
	// Command 是 stdio 上游的启动 argv，如 ["node", "/opt/example/server.mjs"]。
	// 与 URL 二选一。
	Command []string `yaml:"command,omitempty"`
	// Env 是额外注入给 stdio 子进程的环境变量（字面值）。
	// 子进程只继承 PATH、HOME、LANG，不继承 runabout 的其他环境变量。
	Env map[string]string `yaml:"env,omitempty"`
	// Workdir 是 stdio 子进程的工作目录，必须是绝对路径。
	Workdir string `yaml:"workdir,omitempty"`
	// TokenEnv 是存放 Bearer 令牌的环境变量名；留空表示不带鉴权。
	// 只用于 HTTP 上游；配置文件里永远不写明文令牌。
	TokenEnv string `yaml:"token_env,omitempty"`
	// Headers 是仅供内部动态客户端（如 project_mcp）注入的附加 HTTP 请求头；
	// 不参与 YAML 配置解析，静态 upstreams 仍只能通过 token_env 传令牌。
	Headers map[string]string `yaml:"-"`
	// Prefix 是暴露给客户端的工具名前缀，最终名字为 <prefix>_<工具名>。
	Prefix string `yaml:"prefix"`
	// Tools 是允许透传的上游工具白名单，必填。白名单之外的工具不会被暴露。
	Tools []string `yaml:"tools"`
	// ToolAnnotations 按上游工具名覆写 MCP ToolAnnotations 提示（只覆盖显式填写的字段）。
	// 用于给不返回 annotations 的上游补齐 readOnlyHint 等提示，避免客户端把只读工具当写操作弹确认。
	ToolAnnotations map[string]UpstreamToolAnnotations `yaml:"tool_annotations,omitempty"`
	// RefreshInterval 是重新拉取工具列表的间隔，默认 10m。
	RefreshInterval time.Duration `yaml:"refresh_interval,omitempty"`
	// Timeout 是单次上游请求（含 tools/call）的超时，默认 60s。
	Timeout time.Duration `yaml:"timeout,omitempty"`
	// MaxOutputBytes 以内的 tools/call 结果原样返回，超过的落盘、只返回头尾预览。
	// 0 表示用默认值 DefaultUpstreamOutputBytes。
	// 图片和音频不算在内：它们没法截头尾，也不占模型的文字上下文。
	MaxOutputBytes int `yaml:"max_output_bytes,omitempty"`
	// Instructions 为 true 时，把上游 initialize 返回的 instructions
	// 追加到 runabout 回复客户端的说明里。默认 false。
	Instructions bool `yaml:"instructions,omitempty"`
}

// UpstreamToolAnnotations 用于在配置里按工具覆写 MCP ToolAnnotations 提示。
// 未填写的字段保持 nil/空字符串，合并时保留上游原值。
// IdempotentHint 为 true 的工具，调用遇到连接重置/EOF/SSE 超时会自动重发一次。
type UpstreamToolAnnotations struct {
	Title           string `yaml:"title,omitempty"`
	ReadOnlyHint    *bool  `yaml:"read_only,omitempty"`
	DestructiveHint *bool  `yaml:"destructive,omitempty"`
	IdempotentHint  *bool  `yaml:"idempotent,omitempty"`
	OpenWorldHint   *bool  `yaml:"open_world,omitempty"`
}

// Extensions 控制可选扩展工具。所有扩展默认关闭，不改变默认工具列表。
type Extensions struct {
	Skill         SkillExtCfg         `yaml:"skill,omitempty"`
	FleetherdTask FleetherdTaskExtCfg `yaml:"fleetherd_task,omitempty"`
}

// SkillExtCfg 配置 skill 扩展工具（桥接 fleetherd 的 BM25 技能搜索与读取）。
type SkillExtCfg struct {
	Enabled        bool          `yaml:"enabled"`
	Target         string        `yaml:"target,omitempty"`
	Binary         string        `yaml:"binary,omitempty"`
	Timeout        time.Duration `yaml:"timeout,omitempty"`
	MaxOutputBytes int           `yaml:"max_output_bytes,omitempty"`
}

// FleetherdTaskExtCfg 配置 fleetherd_task 扩展工具（受控转发 task-* 子命令）。
type FleetherdTaskExtCfg struct {
	Enabled           bool          `yaml:"enabled"`
	Target            string        `yaml:"target,omitempty"`
	Binary            string        `yaml:"binary,omitempty"`
	WebBridgeDir      string        `yaml:"web_bridge_dir,omitempty"`
	WebUIBaseURL      string        `yaml:"web_ui_base_url,omitempty"`
	EmptyTopicCommand []string      `yaml:"empty_topic_command,omitempty"`
	Timeout           time.Duration `yaml:"timeout,omitempty"`
	MaxOutputBytes    int           `yaml:"max_output_bytes,omitempty"`
}

// Fleet 是可选的机群配置。不写 hosts 时保持单机模式：工具里不出现 target 参数。
type Fleet struct {
	// ExposeLocal 控制是否把 runabout 所在的本机（local）作为可操作目标暴露给工具。
	// 留空默认 true（兼容单机模式与旧配置）；设为 false 时要求至少配置一台远端主机，
	// local 不会出现在 target 枚举与 servers 列表中，纯远端网关模式也不依赖本机 bash。
	ExposeLocal *bool `yaml:"expose_local,omitempty"`
	// LocalName 是本机在 target 枚举与 servers 里的名字，留空为 local。
	// runabout 直接装在某台机器上时，可以用那台机器自己的名字（例如 boxa），
	// 客户端原来写的 target 不用改；local 仍作为它的别名被接受。
	LocalName string `yaml:"local_name,omitempty"`
	// LocalDesc 是本机在 servers 里的用途说明，留空用内置说明。
	LocalDesc string `yaml:"local_desc,omitempty"`
	// DefaultTarget 指定省略 target 参数时的默认目标机器。
	// 留空时：ExposeLocal 为 true 则默认本机；ExposeLocal 为 false 则 target 为必填参数。
	DefaultTarget string `yaml:"default_target,omitempty"`
	// SSHCommand 是远端调用的前缀，后面依次追加 <主机> <命令>。
	SSHCommand []string `yaml:"ssh_command"`
	// ProbeTimeout 是 servers 总览里单台机器的探测超时。
	ProbeTimeout time.Duration `yaml:"probe_timeout"`
	// ApprovalCheck 用来判断需审批的机器当前是否已授权：{host} 替换成机器名，
	// 退出码 0 表示已授权。它只查询本地状态，不发起申请。
	ApprovalCheck string      `yaml:"approval_check"`
	Hosts         []FleetHost `yaml:"hosts"`
}

// LocalExposed 报告是否暴露本机（local）作为可操作目标。未配置时默认 true。
func (f Fleet) LocalExposed() bool {
	if f.ExposeLocal == nil {
		return true
	}
	return *f.ExposeLocal
}

// LocalTargetName 返回本机的 target 名：配置了 local_name 用它，否则是 local。
func (f Fleet) LocalTargetName() string {
	if n := strings.TrimSpace(f.LocalName); n != "" {
		return n
	}
	return "local"
}

// CanonTarget 把 target 别名 local 换成本机的实际名字，其余原样返回。
func (f Fleet) CanonTarget(name string) string {
	name = strings.TrimSpace(name)
	if name == "local" {
		return f.LocalTargetName()
	}
	return name
}

// FleetHost 是一台远端机器。
type FleetHost struct {
	// Name 是机器名，同时也是 ssh 别名；别名不同时用 SSH 指定。
	Name string `yaml:"name"`
	Desc string `yaml:"desc"`
	SSH  string `yaml:"ssh"`
	// Workdir 是这台机器的默认工作目录。留空表示登录用户的家目录（~）。
	Workdir string `yaml:"workdir"`
	// Approval 表示连接这台机器需要人工审批。runabout 不实现审批，
	// 它只影响 servers 是否主动去探测。
	Approval bool `yaml:"approval"`
	// DenyPaths 追加仅针对这台机器生效的敏感路径黑名单（glob，支持 ** 与 ~）。
	DenyPaths []string `yaml:"deny_paths,omitempty"`
}

type Server struct {
	// Listen 监听地址。默认只听回环，由外部反代提供 HTTPS。
	Listen string `yaml:"listen"`
	// BaseURL 对外可访问的根地址（含 scheme，不带尾斜杠）。
	// OAuth 元数据、redirect_uri 校验、资源标识都以它为准，必须与 ChatGPT 里填的地址一致。
	BaseURL string `yaml:"base_url"`
	// TrustProxy 为 true 时从 CF-Connecting-IP、X-Forwarded-For 取客户端 IP，用于登录限速、日志和审计。
	// 这些头谁都能写，前面没有会覆盖或追加它们的反代时要关掉。
	TrustProxy bool `yaml:"trust_proxy"`
	// AllowedOrigins 是允许的浏览器 Origin 白名单，用于防 DNS rebinding。
	// 空列表表示只拒绝明确不匹配 BaseURL 的 Origin；"*" 表示不校验。
	AllowedOrigins []string      `yaml:"allowed_origins"`
	ReadTimeout    time.Duration `yaml:"read_timeout"`
	WriteTimeout   time.Duration `yaml:"write_timeout"`
	// SessionTTL 是 MCP 会话空闲过期时间。
	SessionTTL time.Duration `yaml:"session_ttl"`
	// StrictSessions 为 true 时，缺少 Mcp-Session-Id 的非初始化请求直接 404。
	// 部分客户端（含 ChatGPT 的某些版本）不回传该头，默认宽松处理。
	StrictSessions bool `yaml:"strict_sessions"`
	// DataDir 存放 OAuth 客户端注册信息与令牌。开头的 ~ 会展开，相对路径按启动目录转成绝对路径。
	DataDir string `yaml:"data_dir"`
	// SourceURL 是对应源码的获取地址，展示在服务根页面上。
	// 本项目按 AGPL-3.0 授权：如果你改了代码并对外提供服务，
	// 第 13 条要求让使用者能拿到你修改后的源码，请把这里改成你自己的仓库。
	SourceURL string `yaml:"source_url"`
}

type User struct {
	Username     string `yaml:"username"`
	PasswordHash string `yaml:"password_hash"`
}

type Auth struct {
	// Enabled 为 false 时完全关闭鉴权，仅适合本机调试。
	Enabled bool   `yaml:"enabled"`
	Issuer  string `yaml:"issuer"`
	Users   []User `yaml:"users"`
	// AllowDynamicRegistration 打开 RFC 7591 动态客户端注册，ChatGPT 依赖它自助接入。
	AllowDynamicRegistration bool `yaml:"allow_dynamic_registration"`
	// RegistrationToken 非空时，/register 需要携带该 Bearer 令牌。
	RegistrationToken string        `yaml:"registration_token"`
	AccessTokenTTL    time.Duration `yaml:"access_token_ttl"`
	RefreshTokenTTL   time.Duration `yaml:"refresh_token_ttl"`
	AuthCodeTTL       time.Duration `yaml:"auth_code_ttl"`
	SessionCookieTTL  time.Duration `yaml:"session_cookie_ttl"`
	// AccessTokenSliding 打开访问令牌滑动续期（默认开）：令牌被使用时剩余有效期不足
	// access_token_ttl 的一半，就顺延到"现在 + access_token_ttl"。在用的连接器不会到期掉线，
	// access_token_ttl 实际成了闲置上限。有些客户端令牌过期后不会用 refresh_token 换新，
	// 而是直接要用户重新授权，靠它才能长期挂着。关掉则令牌从签发起满 access_token_ttl 即失效。
	AccessTokenSliding bool `yaml:"access_token_sliding"`
	// StaticTokens 是绕过 OAuth 的长期令牌，方便 curl 调试或别的 agent 直连。
	StaticTokens []StaticToken `yaml:"static_tokens"`
	// ClientPolicies 按 OAuth client_id 或 client_name 限制可访问的 target 白名单。
	// 重新添加连接器后 client_id 会变，client_name 由客户端自己上报；要保证没命中的客户端
	// 也受限，加一条 client_name: "*" 兜底。
	ClientPolicies []ClientPolicy `yaml:"client_policies,omitempty"`
	// AllowUnauthenticatedInitialize 放行不带令牌的 initialize 握手（仅它一个）。
	//
	// 有些客户端在"验证这个 URL 是不是 MCP 服务器"的阶段会先裸发一次 initialize，
	// 拿到 401 就直接判定无效，根本不会去读 WWW-Authenticate 里的 OAuth 入口
	// —— Gemini 的自定义连接器实测就是这样（User-Agent: Google，服务端直连，
	// 不带 Origin 也不带 Authorization）。打开后它才走得到"下一步"那个授权页。
	//
	// 代价：serverInfo（名字、版本）与 instructions 文本对匿名访问可见。
	// 工具清单不受影响 —— tools/list 与 tools/call 仍然要求 Bearer。
	AllowUnauthenticatedInitialize bool `yaml:"allow_unauthenticated_initialize"`
}

type StaticToken struct {
	Name           string   `yaml:"name"`
	Token          string   `yaml:"token"`
	AllowedTargets []string `yaml:"allowed_targets,omitempty"`
}

// ClientPolicy 为特定 OAuth 客户端配置 target 访问白名单。
type ClientPolicy struct {
	ClientID string `yaml:"client_id,omitempty"`
	// ClientName 按名字精确匹配；"*" 是兜底，只用于没命中别的策略的客户端。
	ClientName     string   `yaml:"client_name,omitempty"`
	AllowedTargets []string `yaml:"allowed_targets,omitempty"`
}

// IsFallback 报告这条策略是不是兜底：只在别的策略都没命中时生效。
func (p ClientPolicy) IsFallback() bool { return p.ClientID == "" && p.ClientName == "*" }

type Tools struct {
	// Disabled 列出要下线的工具名。
	Disabled []string  `yaml:"disabled"`
	Shell    ShellCfg  `yaml:"shell"`
	FS       FSCfg     `yaml:"fs"`
	Search   SearchCfg `yaml:"search"`
	Query    QueryCfg  `yaml:"query"`
}

// QueryCfg 控制只读查询工具。默认关闭，打开后只接受 AST 判定为只读的命令。
type QueryCfg struct {
	Enabled bool `yaml:"enabled"`
}

type ShellCfg struct {
	Path           string        `yaml:"path"`
	DefaultTimeout time.Duration `yaml:"default_timeout"`
	MaxTimeout     time.Duration `yaml:"max_timeout"`
	DefaultWorkdir string        `yaml:"default_workdir"`
	// MaxOutputBytes 以内的输出（stdout 与 stderr 合计）原样返回，超过才截断。
	MaxOutputBytes int `yaml:"max_output_bytes"`
	// PreviewBytes 是输出超限且已落盘时返回的头尾合计字节数，不写就和 MaxOutputBytes 一样多，
	// 设 0 也是。想省上下文可以调小，代价是模型更常要再去打开落盘文件；没能落盘时不缩。
	PreviewBytes int `yaml:"preview_bytes"`
	// MaxSpillBytes 是超限输出自动落盘的单个文件硬上限（默认 10 MiB）；设 0 关闭落盘。
	MaxSpillBytes int64 `yaml:"max_spill_bytes"`
	// MaxBackground 限制同时运行的后台进程数。
	MaxBackground int `yaml:"max_background"`
	// BackgroundOnTimeout 为 true（默认）时，前台命令超时不杀，而是转成后台进程继续跑，
	// 返回进程 id 供 shell_output / shell_kill 使用；后台进程已满时照旧杀掉。
	// 转后台的进程和 run_in_background 一样不受 MaxTimeout 限制：MaxTimeout 只管一次调用最多等多久。
	BackgroundOnTimeout bool `yaml:"background_on_timeout"`
	// LongJobHint 是运维写给调用方的一句话：长命令该交给什么去跑（比如网关的后台任务，跑完会唤醒调用方）。
	// 设了它，shell 说明里关于长命令的那条、后台启动与超时转后台的返回、调用方断开的报错都改为指向它，
	// run_in_background 只留给要在本轮里边跑边看输出的情况。留空（默认）时行为不变。
	LongJobHint string `yaml:"long_job_hint"`
	// Env 是注入到每条命令的额外环境变量。
	Env map[string]string `yaml:"env"`
	// EnvStripPrefixes 列出不从 runabout 自身环境传给子进程（本机命令、ssh 进程、
	// approval_check）的变量名前缀。runabout 若是在某个 agent 会话里被重启的，会继承
	// 那个会话的令牌，再传给命令里调用的 CLI 就会拿着失效令牌报错。
	// 只作用于继承来的变量，Env 与调用方显式传入的 env 不受影响；写 [] 表示不剔除。
	EnvStripPrefixes []string `yaml:"env_strip_prefixes"`
}

type FSCfg struct {
	MaxReadBytes int `yaml:"max_read_bytes"`
	// MaxOutputBytes 是 read 单次返回文本的字节上限，按整行截断并给出续读的 offset。
	// 只有行数与行宽限制时，长行多的文件一次就能返回几百 KB。
	MaxOutputBytes int `yaml:"max_output_bytes"`
	MaxLineChars   int `yaml:"max_line_chars"`
	DefaultLines   int `yaml:"default_lines"`
	MaxWriteBytes  int `yaml:"max_write_bytes"`
	// MaxImageBytes 是处理后图片的体积上限，超过会降质量或继续缩小。
	MaxImageBytes int `yaml:"max_image_bytes"`
	// MaxImageSourceBytes 是图片原始文件的大小上限。图片不套用 max_read_bytes，
	// 否则一张几 MB 的截图会在压缩前就被拒绝。
	MaxImageSourceBytes int `yaml:"max_image_source_bytes"`
	// ImageMaxEdge 是读图时自动缩放的长边上限（像素）。
	ImageMaxEdge int `yaml:"image_max_edge"`
	// MaxImagePixels 是解码前的像素数上限，用来挡住解压炸弹。
	MaxImagePixels int `yaml:"max_image_pixels"`
	// MaxImageConcurrency 限制同时处理的图片张数。
	MaxImageConcurrency int `yaml:"max_image_concurrency"`
	// Vision 是读图后的可选视觉描述。BaseURL 与 Model 都非空才启用。
	Vision VisionCfg `yaml:"vision"`
	// ImageURL 是可选的按需临时图片链接，默认关闭。
	ImageURL ImageURLCfg `yaml:"image_url"`
}

// ImageURLCfg 控制 read 的按需临时图片链接。启用后 read 多一个 image_url 参数：
// 调用方显式传 true 时，处理后的图片放进内存临时仓库，返回
// <server.base_url>/media/<token> 下载链接而不是 MCP image 块；不传时行为不变。
// 下载端点不走 OAuth，靠 256-bit 随机 token 与短 TTL 保护。
type ImageURLCfg struct {
	Enabled bool `yaml:"enabled"`
	// TTL 是链接有效期，默认 5m。
	TTL time.Duration `yaml:"ttl"`
	// OneTime 为 true 时链接下载一次即失效，默认 false（只靠 TTL 过期）。
	OneTime bool `yaml:"one_time"`
	// MaxItems 是内存里同时保留的图片张数上限，超出淘汰最旧的，默认 32。
	MaxItems int `yaml:"max_items"`
	// MaxTotalBytes 是内存里图片的总字节上限，超出淘汰最旧的，默认 64MB。
	MaxTotalBytes int64 `yaml:"max_total_bytes"`
}

// VisionCfg 指向一个 OpenAI 兼容的 /chat/completions 接口。
type VisionCfg struct {
	BaseURL string `yaml:"base_url"`
	Model   string `yaml:"model"`
	// APIKeyEnv 是存放 API key 的环境变量名；留空表示接口不需要鉴权。
	APIKeyEnv string        `yaml:"api_key_env"`
	Timeout   time.Duration `yaml:"timeout"`
}

type SearchCfg struct {
	// UseRipgrep 优先调用 rg（尊重 .gitignore、速度快），找不到时回退内置实现。
	UseRipgrep    bool          `yaml:"use_ripgrep"`
	RipgrepPath   string        `yaml:"ripgrep_path"`
	MaxResults    int           `yaml:"max_results"`
	Timeout       time.Duration `yaml:"timeout"`
	MaxFileBytes  int64         `yaml:"max_file_bytes"`
	IgnoreDirs    []string      `yaml:"ignore_dirs"`
	MaxGlobResult int           `yaml:"max_glob_results"`
}

type Policy struct {
	// ConfirmTTL 是二次确认令牌的有效期。
	ConfirmTTL time.Duration `yaml:"confirm_ttl"`
	// WriteDenyPaths 命中即拒绝写入/删除（glob，支持 ** 与 ~）。
	WriteDenyPaths []string `yaml:"write_deny_paths"`
	// ReadDenyPaths 命中即拒绝通过文件工具读取（凭据类文件）。
	ReadDenyPaths []string `yaml:"read_deny_paths"`
	// DenyPaths 全局追加的敏感路径黑名单（glob，支持 ** 与 ~），同时作用于读写与 shell 检查，
	// 与内置规则做并集合并，不会覆盖默认黑名单。
	// 这里和其它几份黑名单一样：写目录名就连里面的东西一起挡，写坏的通配拒绝启动。
	DenyPaths []string `yaml:"deny_paths,omitempty"`
	// TargetDenyPaths 按 target 机器名追加的敏感路径黑名单（键为 target 名，如 boxa）。
	TargetDenyPaths map[string][]string `yaml:"target_deny_paths,omitempty"`
	// ExtraShellRules 追加到内置 shell 规则之后。
	ExtraShellRules []ShellRule `yaml:"extra_shell_rules"`
	// DisabledShellRules 按 id 关闭内置规则。
	DisabledShellRules []string `yaml:"disabled_shell_rules"`
	// DowngradeToConfirm 把内置的 deny 规则降级为需要二次确认。
	DowngradeToConfirm []string `yaml:"downgrade_to_confirm"`
}

// ShellRule 是一条自定义 shell 拦截规则。
type ShellRule struct {
	ID       string `yaml:"id"`
	Action   string `yaml:"action"` // deny | confirm
	Reason   string `yaml:"reason"`
	Hint     string `yaml:"hint"`
	Command  string `yaml:"command"`   // 匹配的命令名，空表示任意
	ArgRegex string `yaml:"arg_regex"` // 匹配整条命令文本的正则
}

type Audit struct {
	Enabled bool   `yaml:"enabled"`
	File    string `yaml:"file"`
	// LogArgs 为 false 时只记录参数摘要，不落原文。
	LogArgs bool `yaml:"log_args"`
	MaxArgs int  `yaml:"max_args"`
}

func Default() *Config {
	home, _ := os.UserHomeDir()
	return &Config{
		Server: Server{
			Listen:         "127.0.0.1:8484",
			BaseURL:        "http://127.0.0.1:8484",
			TrustProxy:     true,
			AllowedOrigins: []string{"https://chatgpt.com", "https://chat.openai.com", "https://claude.ai"},
			ReadTimeout:    0,
			WriteTimeout:   0,
			SessionTTL:     2 * time.Hour,
			StrictSessions: false,
			DataDir:        filepath.Join(home, ".local", "share", "runabout"),
			SourceURL:      DefaultSourceURL,
		},
		Auth: Auth{
			Enabled:                  true,
			AllowDynamicRegistration: true,
			AccessTokenTTL:           time.Hour,
			AccessTokenSliding:       true,
			RefreshTokenTTL:          30 * 24 * time.Hour,
			AuthCodeTTL:              5 * time.Minute,
			SessionCookieTTL:         12 * time.Hour,
		},
		Tools: Tools{
			Shell: ShellCfg{
				Path:           "/bin/bash",
				DefaultTimeout: 120 * time.Second,
				MaxTimeout:     time.Hour,
				MaxOutputBytes: 16_000,
				PreviewBytes:   math.MaxInt, // 没写就跟随 MaxOutputBytes，Normalize 里收到它那么大
				MaxSpillBytes:  10 << 20,
				MaxBackground:  16,
				// 网页端常不传 timeout_ms，被默认超时杀掉的长命令只能从头再跑一遍。
				BackgroundOnTimeout: true,
				// 会话级令牌（轮次令牌、远端 CLI 入口）只属于启动 runabout 的那个会话。
				EnvStripPrefixes: []string{"FLEETHERD_", "TALKCODE_"},
			},
			FS: FSCfg{
				MaxReadBytes:        4 << 20,
				MaxOutputBytes:      40_000,
				MaxLineChars:        2000,
				DefaultLines:        2000,
				MaxWriteBytes:       8 << 20,
				MaxImageBytes:       1536 << 10,
				MaxImageSourceBytes: 32 << 20,
				ImageMaxEdge:        1568,
				MaxImagePixels:      30_000_000,
				MaxImageConcurrency: 2,
				Vision:              VisionCfg{Timeout: 30 * time.Second},
				ImageURL: ImageURLCfg{
					TTL: 5 * time.Minute, MaxItems: 32, MaxTotalBytes: 64 << 20,
				},
			},
			Search: SearchCfg{
				UseRipgrep:    true,
				MaxResults:    200,
				Timeout:       60 * time.Second,
				MaxFileBytes:  4 << 20,
				MaxGlobResult: 500,
				IgnoreDirs: []string{".git", "node_modules", "vendor", ".venv", "venv",
					"__pycache__", "dist", "build", "target", ".next", ".cache", ".mypy_cache"},
			},
		},
		Fleet: Fleet{
			SSHCommand:   []string{"ssh", "-o", "BatchMode=yes"},
			ProbeTimeout: 10 * time.Second,
		},
		Policy: Policy{
			ConfirmTTL: 5 * time.Minute,
			WriteDenyPaths: []string{
				"/proc/**", "/sys/**", "/dev/**", "/boot/**", "/run/**",
				"/etc/shadow", "/etc/gshadow", "/etc/sudoers", "/etc/sudoers.d/**",
				"**/.ssh/authorized_keys",
			},
			ReadDenyPaths: []string{
				"/etc/shadow", "/etc/gshadow",
				"**/.ssh/id_*", "**/.ssh/*_rsa", "**/.ssh/*_ed25519", "**/.ssh/*_ecdsa",
				"**/.aws/credentials", "**/.config/gh/hosts.yml", "**/.docker/config.json",
				"**/.kube/config", "**/.netrc",
				"**/.fleetherd/web-bridge/**",
			},
		},
		Audit: Audit{Enabled: true, LogArgs: true, MaxArgs: 4000},
	}
}

// Load 读取 YAML 配置并与默认值合并；path 为空时只用默认值。
func Load(path string) (*Config, error) {
	cfg := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取配置 %s: %w", path, err)
		}
		dec := yaml.NewDecoder(strings.NewReader(string(raw)))
		dec.KnownFields(true)
		// 空文件或只有注释时 Decode 返回 EOF，等于什么都没改。
		if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("解析配置 %s: %w", path, err)
		}
		if cfg.file, err = filepath.Abs(path); err != nil {
			return nil, fmt.Errorf("解析配置路径 %s: %w", path, err)
		}
		if w := loosePermission(cfg.file); w != "" {
			cfg.warnings = append(cfg.warnings, w)
		}
	}
	applyEnv(cfg)
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// applyEnv 允许用环境变量覆盖最常改的几项，方便容器部署。
func applyEnv(cfg *Config) {
	if v := os.Getenv("RB_LISTEN"); v != "" {
		cfg.Server.Listen = v
	}
	if v := os.Getenv("RB_BASE_URL"); v != "" {
		cfg.Server.BaseURL = v
	}
	if v := os.Getenv("RB_DATA_DIR"); v != "" {
		cfg.Server.DataDir = v
	}
	if v := os.Getenv("RB_AUTH_DISABLED"); v == "1" || v == "true" {
		cfg.Auth.Enabled = false
	}
	if u, p := os.Getenv("RB_USER"), os.Getenv("RB_PASSWORD_HASH"); u != "" && p != "" {
		// 同名就覆盖：环境变量优先。只追加的话登录仍认排在前面的旧哈希。
		if i := slices.IndexFunc(cfg.Auth.Users, func(x User) bool { return x.Username == u }); i >= 0 {
			cfg.Auth.Users[i].PasswordHash = p
		} else {
			cfg.Auth.Users = append(cfg.Auth.Users, User{Username: u, PasswordHash: p})
		}
	}
	if v := os.Getenv("RB_STATIC_TOKEN"); v != "" {
		cfg.Auth.StaticTokens = append(cfg.Auth.StaticTokens, StaticToken{Name: "env", Token: v})
	}
	if v := os.Getenv("RB_ALLOW_ANON_INITIALIZE"); v == "1" || v == "true" {
		cfg.Auth.AllowUnauthenticatedInitialize = true
	}
}

// Normalize 校验配置并填好派生字段。Load 会自动调用；直接在代码里构造
// Config（测试、嵌入使用）时需要自己调一次。重复调用是安全的。
func (c *Config) Normalize() error {
	if c.normalized {
		return nil
	}
	c.normalized = true
	c.Server.BaseURL = strings.TrimRight(c.Server.BaseURL, "/")
	if c.Server.BaseURL == "" {
		if c.Tools.FS.ImageURL.Enabled {
			return fmt.Errorf("tools.fs.image_url.enabled 为 true 时必须配置 server.base_url：" +
				"临时图片链接拼成 <base_url>/media/<token>，需填客户端能访问到的地址，如 https://mcp.example.com")
		}
		return fmt.Errorf("server.base_url 不能为空")
	}
	u, err := url.Parse(c.Server.BaseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("server.base_url 必须是形如 https://host[:port] 的绝对地址，当前为 %q", c.Server.BaseURL)
	}
	if strings.TrimSpace(c.Server.SourceURL) == "" {
		c.Server.SourceURL = DefaultSourceURL
	}
	if c.Auth.Issuer == "" {
		c.Auth.Issuer = c.Server.BaseURL
	}
	c.Auth.Issuer = strings.TrimRight(c.Auth.Issuer, "/")
	if c.Auth.Enabled && len(c.Auth.Users) == 0 && len(c.Auth.StaticTokens) == 0 {
		return fmt.Errorf("auth.enabled 为 true 时必须配置至少一个 auth.users 或 auth.static_tokens；" +
			"用 `runabout hash-password` 生成 password_hash")
	}
	for i, u := range c.Auth.Users {
		if j := slices.IndexFunc(c.Auth.Users, func(x User) bool { return x.Username == u.Username }); j < i {
			return fmt.Errorf("auth.users[%d] 与 auth.users[%d] 的用户名都是 %q：两个密码只有一个会生效，删掉不用的那条", i, j, u.Username)
		}
	}
	if c.Tools.Shell.Path == "" {
		c.Tools.Shell.Path = "/bin/bash"
	}
	if c.Tools.Shell.DefaultWorkdir == "" {
		if wd, err := os.Getwd(); err == nil {
			c.Tools.Shell.DefaultWorkdir = wd
		} else {
			c.Tools.Shell.DefaultWorkdir = "/"
		}
	}
	if c.Tools.Shell.MaxTimeout < c.Tools.Shell.DefaultTimeout {
		c.Tools.Shell.MaxTimeout = c.Tools.Shell.DefaultTimeout
	}
	if c.Tools.Shell.MaxOutputBytes <= 0 {
		c.Tools.Shell.MaxOutputBytes = 16_000
	}
	c.Tools.Shell.PreviewBytes = min(max(c.Tools.Shell.PreviewBytes, 0), c.Tools.Shell.MaxOutputBytes)
	if c.Tools.Shell.MaxSpillBytes < 0 {
		c.Tools.Shell.MaxSpillBytes = 0
	}
	// 空前缀会匹配所有变量（连 PATH 都剔掉），只当写错了忽略。
	prefixes := c.Tools.Shell.EnvStripPrefixes[:0:0]
	for _, p := range c.Tools.Shell.EnvStripPrefixes {
		if p = strings.TrimSpace(p); p != "" {
			prefixes = append(prefixes, p)
		}
	}
	c.Tools.Shell.EnvStripPrefixes = prefixes
	if c.Tools.FS.MaxOutputBytes <= 0 {
		c.Tools.FS.MaxOutputBytes = 40_000
	}
	if c.Tools.FS.MaxImageSourceBytes <= 0 {
		c.Tools.FS.MaxImageSourceBytes = 32 << 20
	}
	if c.Tools.FS.ImageMaxEdge <= 0 {
		c.Tools.FS.ImageMaxEdge = 1568
	}
	if c.Tools.FS.MaxImagePixels <= 0 {
		c.Tools.FS.MaxImagePixels = 30_000_000
	}
	if c.Tools.FS.MaxImageConcurrency <= 0 {
		c.Tools.FS.MaxImageConcurrency = 2
	}
	if c.Tools.FS.Vision.Timeout <= 0 {
		c.Tools.FS.Vision.Timeout = 30 * time.Second
	}
	iu := &c.Tools.FS.ImageURL
	if iu.TTL <= 0 {
		iu.TTL = 5 * time.Minute
	}
	if iu.MaxItems <= 0 {
		iu.MaxItems = 32
	}
	if iu.MaxTotalBytes <= 0 {
		iu.MaxTotalBytes = 64 << 20
	}
	if err := c.normalizeDataDir(); err != nil {
		return err
	}
	if err := c.normalizeAuditFile(); err != nil {
		return err
	}
	if err := c.normalizeFleet(); err != nil {
		return err
	}
	if err := c.normalizeDenyPaths(); err != nil {
		return err
	}
	if err := c.normalizeAuthPolicies(); err != nil {
		return err
	}
	if err := c.normalizeExtensions(); err != nil {
		return err
	}
	if err := c.normalizeUpstreams(); err != nil {
		return err
	}
	if err := c.normalizeProjectMCP(); err != nil {
		return err
	}
	// 服务自身的数据目录永远不允许被文件工具改写，否则 agent 可以自签令牌。
	for _, dir := range uniq(c.Server.DataDir, realPath(c.Server.DataDir)) {
		dir = escapeGlob(dir)
		c.Policy.WriteDenyPaths = append(c.Policy.WriteDenyPaths, dir, dir+"/**")
		c.Policy.ReadDenyPaths = append(c.Policy.ReadDenyPaths, dir+"/**")
	}
	// 进程的环境变量里常有令牌，runabout 自己的也在内：env_strip_prefixes 剔掉的不能从这里读回去。
	c.Policy.ReadDenyPaths = append(c.Policy.ReadDenyPaths, "/proc/**/environ")
	// 配置文件同理：写黑名单不必重复加，写入时两份名单都会查。
	if c.file != "" {
		c.Policy.ReadDenyPaths = append(c.Policy.ReadDenyPaths, configFilePatterns(c.file)...)
	}
	return nil
}

// normalizeFleet 补齐机群默认值并校验机器名。
func (c *Config) normalizeFleet() error {
	f := &c.Fleet
	if len(f.SSHCommand) == 0 {
		f.SSHCommand = []string{"ssh", "-o", "BatchMode=yes"}
	}
	if f.ProbeTimeout <= 0 {
		f.ProbeTimeout = 10 * time.Second
	}
	if !f.LocalExposed() && len(f.Hosts) == 0 {
		return fmt.Errorf("fleet.expose_local 为 false 时必须至少配置一台 fleet.hosts")
	}
	f.LocalName = strings.TrimSpace(f.LocalName)
	f.LocalDesc = strings.TrimSpace(f.LocalDesc)
	localName := f.LocalTargetName()
	// local 永远保留：它是本机的别名，哪怕本机改了名字。
	seen := map[string]bool{"local": true, localName: true}
	validTargets := map[string]bool{}
	if f.LocalExposed() {
		validTargets[localName] = true
	}
	for i := range f.Hosts {
		h := &f.Hosts[i]
		h.Name = strings.TrimSpace(h.Name)
		if h.Name == "" {
			return fmt.Errorf("fleet.hosts[%d].name 不能为空", i)
		}
		if h.Name == "local" || h.Name == localName {
			return fmt.Errorf("fleet.hosts 里不能用本机的名字 %q（本机见 fleet.local_name）", h.Name)
		}
		if seen[h.Name] {
			return fmt.Errorf("fleet.hosts 里的机器名 %q 重复", h.Name)
		}
		seen[h.Name] = true
		validTargets[h.Name] = true
		h.Workdir = strings.TrimSpace(h.Workdir)
		if h.Workdir != "" && !validRemoteWorkdir(h.Workdir) {
			return fmt.Errorf("fleet.hosts[%d].workdir 必须是绝对路径、~ 或 ~/...，当前为 %q", i, h.Workdir)
		}
		if strings.TrimSpace(h.SSH) == "" {
			h.SSH = h.Name
		}
		deny, err := denyPatterns(fmt.Sprintf("fleet.hosts[%d].deny_paths", i), h.DenyPaths)
		if err != nil {
			return err
		}
		if len(deny) > 0 {
			if c.Policy.TargetDenyPaths == nil {
				c.Policy.TargetDenyPaths = map[string][]string{}
			}
			c.Policy.TargetDenyPaths[h.Name] = append(c.Policy.TargetDenyPaths[h.Name], deny...)
		}
	}
	f.DefaultTarget = f.CanonTarget(f.DefaultTarget)
	if f.DefaultTarget != "" {
		if f.DefaultTarget == localName && !f.LocalExposed() {
			return fmt.Errorf("fleet.expose_local 为 false 时不能将 fleet.default_target 设为本机 %q", f.DefaultTarget)
		}
		if !validTargets[f.DefaultTarget] {
			return fmt.Errorf("fleet.default_target %q 不在可用目标列表中", f.DefaultTarget)
		}
	}
	return nil
}

// normalizeAuthPolicies 清理并校验静态令牌与 OAuth 客户端的 allowed_targets 白名单。
func (c *Config) normalizeAuthPolicies() error {
	known := map[string]bool{}
	if c.Fleet.LocalExposed() {
		known[c.Fleet.LocalTargetName()] = true
	}
	for _, h := range c.Fleet.Hosts {
		known[h.Name] = true
	}
	cleanTargets := func(label string, list []string) ([]string, error) {
		if len(list) == 0 {
			return nil, nil
		}
		out := make([]string, 0, len(list))
		seen := map[string]bool{}
		for _, raw := range list {
			t := c.Fleet.CanonTarget(raw)
			if t == "" {
				continue
			}
			if !known[t] {
				return nil, fmt.Errorf("%s.allowed_targets 包含未知 target %q", label, t)
			}
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
		if len(out) == 0 {
			// 空名单的意思是不限制，写了内容却清理成空，放过去就等于把限制关了。
			return nil, fmt.Errorf("%s.allowed_targets 里只有空白项；要限制就写机器名，不限制就删掉这一项", label)
		}
		return out, nil
	}
	for i := range c.Auth.StaticTokens {
		cleaned, err := cleanTargets(fmt.Sprintf("auth.static_tokens[%d]", i), c.Auth.StaticTokens[i].AllowedTargets)
		if err != nil {
			return err
		}
		c.Auth.StaticTokens[i].AllowedTargets = cleaned
	}
	for i := range c.Auth.ClientPolicies {
		cp := &c.Auth.ClientPolicies[i]
		cp.ClientID = strings.TrimSpace(cp.ClientID)
		cp.ClientName = strings.TrimSpace(cp.ClientName)
		if cp.ClientID == "" && cp.ClientName == "" {
			return fmt.Errorf("auth.client_policies[%d] 至少要指定 client_id 或 client_name", i)
		}
		if len(cp.AllowedTargets) == 0 {
			return fmt.Errorf("auth.client_policies[%d].allowed_targets 不能为空：这条策略等于没写，对应客户端不受限制", i)
		}
		cleaned, err := cleanTargets(fmt.Sprintf("auth.client_policies[%d]", i), cp.AllowedTargets)
		if err != nil {
			return err
		}
		cp.AllowedTargets = cleaned
	}
	return nil
}

// normalizeExtensions 补齐扩展工具默认值，并在启用时校验目标机器与安全黑名单。
func (c *Config) normalizeExtensions() error {
	localName := c.Fleet.LocalTargetName()
	known := map[string]bool{localName: true}
	for _, h := range c.Fleet.Hosts {
		known[h.Name] = true
	}

	sk := &c.Extensions.Skill
	sk.Target = c.Fleet.CanonTarget(sk.Target)
	if sk.Target == "" {
		sk.Target = localName
	}
	sk.Binary = strings.TrimSpace(sk.Binary)
	if sk.Binary == "" {
		sk.Binary = "fleetherd"
	}
	if sk.Timeout <= 0 {
		sk.Timeout = 30 * time.Second
	}
	if sk.MaxOutputBytes <= 0 {
		sk.MaxOutputBytes = 40_000
	}
	if sk.Enabled && !known[sk.Target] {
		return fmt.Errorf("extensions.skill.target 指向未知机器 %q", sk.Target)
	}

	ft := &c.Extensions.FleetherdTask
	ft.Target = c.Fleet.CanonTarget(ft.Target)
	if ft.Target == "" {
		ft.Target = localName
	}
	ft.Binary = strings.TrimSpace(ft.Binary)
	if ft.Binary == "" {
		ft.Binary = "fleetherd"
	}
	ft.WebBridgeDir = strings.TrimSpace(ft.WebBridgeDir)
	if ft.WebBridgeDir == "" {
		ft.WebBridgeDir = "~/.fleetherd/web-bridge"
	}
	ft.WebUIBaseURL = strings.TrimRight(strings.TrimSpace(ft.WebUIBaseURL), "/")
	if ft.Timeout <= 0 {
		ft.Timeout = 60 * time.Second
	}
	if ft.MaxOutputBytes <= 0 {
		ft.MaxOutputBytes = 40_000
	}
	if ft.Enabled {
		if !known[ft.Target] {
			return fmt.Errorf("extensions.fleetherd_task.target 指向未知机器 %q", ft.Target)
		}
		// 安全不变量：启用 fleetherd_task 时强制将 web_bridge_dir 纳入全局 deny_paths，
		// 防止模型通过 read / search / edit / apply_patch / shell 重定向直读明文 token。
		pat := strings.TrimRight(ft.WebBridgeDir, "/") + "/**"
		c.Policy.DenyPaths = append(c.Policy.DenyPaths, pat)
	}
	return nil
}

// upstreamNameRE 约束上游名与工具前缀：都只允许字母、数字、下划线、连字符。
var (
	upstreamNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	upstreamToolRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	envNameRE      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// reservedToolNames 是 runabout 自己实现过的工具名。上游工具加了前缀后
// 仍可能撞上（例如 prefix=shell、tool=output），启动前直接拒绝。
var reservedToolNames = map[string]bool{
	"shell": true, "shell_output": true, "shell_kill": true, "shell_list": true,
	"read": true, "write": true, "edit": true, "apply_patch": true, "search": true, "glob": true,
	"list_dir": true, "servers": true, "query": true, "skill": true, "fleetherd_task": true,
	"project_mcp": true,
}

// normalizeUpstreams 校验上游 MCP 透传配置并补齐默认值。
func (c *Config) normalizeUpstreams() error {
	seenName := map[string]bool{}
	// exposed 记录已占用的对外工具名，值为上游名，便于报错时定位。
	exposed := map[string]string{}
	for i := range c.Upstreams {
		u := &c.Upstreams[i]
		u.Name = strings.TrimSpace(u.Name)
		if u.Name == "" {
			return fmt.Errorf("upstreams[%d].name 不能为空", i)
		}
		if !upstreamNameRE.MatchString(u.Name) {
			return fmt.Errorf("upstreams[%d].name 只能包含字母、数字、下划线与连字符，当前为 %q", i, u.Name)
		}
		if seenName[u.Name] {
			return fmt.Errorf("upstreams 里的名字 %q 重复", u.Name)
		}
		seenName[u.Name] = true

		u.URL = strings.TrimSpace(u.URL)
		u.Workdir = strings.TrimSpace(u.Workdir)
		switch {
		case u.URL != "" && len(u.Command) > 0:
			return fmt.Errorf("upstreams[%d] 的 url 与 command 只能二选一", i)
		case u.URL == "" && len(u.Command) == 0:
			return fmt.Errorf("upstreams[%d] 必须配置 url（HTTP 上游）或 command（stdio 上游）", i)
		}
		if len(u.Command) > 0 {
			u.Command[0] = strings.TrimSpace(u.Command[0])
			if u.Command[0] == "" {
				return fmt.Errorf("upstreams[%d].command 的第一项不能为空", i)
			}
			if strings.TrimSpace(u.TokenEnv) != "" {
				return fmt.Errorf("upstreams[%d].token_env 只用于 HTTP 上游，stdio 上游请用 env 传凭据", i)
			}
			if u.Workdir != "" && !filepath.IsAbs(u.Workdir) {
				return fmt.Errorf("upstreams[%d].workdir 必须是绝对路径，当前为 %q", i, u.Workdir)
			}
			for k := range u.Env {
				if !envNameRE.MatchString(k) {
					return fmt.Errorf("upstreams[%d].env 里的变量名 %q 不合法", i, k)
				}
			}
		} else {
			parsed, err := url.Parse(u.URL)
			if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
				return fmt.Errorf("upstreams[%d].url 必须是 http(s) 绝对地址，当前为 %q", i, redactURL(u.URL))
			}
			if parsed.User != nil {
				return fmt.Errorf("upstreams[%d].url 里不要写凭据，令牌请用 token_env", i)
			}
			// query 与 fragment 不参与 MCP 端点定位，且容易夹带凭据，直接拒绝。
			if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" {
				return fmt.Errorf("upstreams[%d].url 不能带 query 或 fragment，当前为 %q", i, redactURL(u.URL))
			}
			if len(u.Env) > 0 {
				return fmt.Errorf("upstreams[%d].env 只用于 stdio 上游（配置 command）", i)
			}
			if u.Workdir != "" {
				return fmt.Errorf("upstreams[%d].workdir 只用于 stdio 上游（配置 command）", i)
			}
		}

		u.Prefix = strings.TrimSpace(u.Prefix)
		if !upstreamNameRE.MatchString(u.Prefix) {
			return fmt.Errorf("upstreams[%d].prefix 只能包含字母、数字、下划线与连字符，当前为 %q", i, u.Prefix)
		}
		u.TokenEnv = strings.TrimSpace(u.TokenEnv)
		if u.TokenEnv != "" && !envNameRE.MatchString(u.TokenEnv) {
			return fmt.Errorf("upstreams[%d].token_env 不是合法的环境变量名: %q", i, u.TokenEnv)
		}

		if len(u.Tools) == 0 {
			return fmt.Errorf("upstreams[%d].tools 白名单不能为空（按需列出要透传的上游工具）", i)
		}
		cleaned := make([]string, 0, len(u.Tools))
		seenTool := map[string]bool{}
		for _, raw := range u.Tools {
			tool := strings.TrimSpace(raw)
			if !upstreamToolRE.MatchString(tool) {
				return fmt.Errorf("upstreams[%d].tools 里的工具名 %q 不合法", i, raw)
			}
			if seenTool[tool] {
				continue
			}
			seenTool[tool] = true
			full := u.Prefix + "_" + tool
			if len(full) > 128 {
				return fmt.Errorf("upstreams[%d] 暴露的工具名 %q 超过 128 个字符", i, full)
			}
			if reservedToolNames[full] {
				return fmt.Errorf("upstreams[%d] 暴露的工具名 %q 与内置工具重名", i, full)
			}
			if owner, ok := exposed[full]; ok {
				return fmt.Errorf("上游工具名 %q 与 %s 重复", full, owner)
			}
			exposed[full] = u.Name
			cleaned = append(cleaned, tool)
		}
		u.Tools = cleaned

		if len(u.ToolAnnotations) > 0 {
			cleanedAnn := make(map[string]UpstreamToolAnnotations, len(u.ToolAnnotations))
			for rawName, ann := range u.ToolAnnotations {
				tool := strings.TrimSpace(rawName)
				if !seenTool[tool] {
					return fmt.Errorf("upstreams[%d].tool_annotations 里的工具名 %q 不在 tools 白名单中", i, rawName)
				}
				if _, dup := cleanedAnn[tool]; dup {
					return fmt.Errorf("upstreams[%d].tool_annotations 里的工具名 %q 重复", i, tool)
				}
				ann.Title = strings.TrimSpace(ann.Title)
				cleanedAnn[tool] = ann
			}
			u.ToolAnnotations = cleanedAnn
		}

		if u.RefreshInterval <= 0 {
			u.RefreshInterval = 10 * time.Minute
		}
		if u.Timeout <= 0 {
			u.Timeout = 60 * time.Second
		}
	}
	return nil
}

// normalizeProjectMCP 补齐 project_mcp 默认值并校验根目录白名单。
func (c *Config) normalizeProjectMCP() error {
	pm := &c.ProjectMCP
	if pm.IdleTTL <= 0 {
		pm.IdleTTL = 15 * time.Minute
	}
	if pm.Timeout <= 0 {
		pm.Timeout = 60 * time.Second
	}
	if !pm.Enabled {
		return nil
	}
	if len(pm.AllowedRoots) == 0 {
		return fmt.Errorf("project_mcp.enabled 为 true 时必须配置 project_mcp.allowed_roots 白名单")
	}
	home, _ := os.UserHomeDir()
	cleaned := make([]string, 0, len(pm.AllowedRoots))
	seen := map[string]bool{}
	for i, raw := range pm.AllowedRoots {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if p == "~" || strings.HasPrefix(p, "~/") {
			if home == "" {
				return fmt.Errorf("project_mcp.allowed_roots[%d] 无法展开 ~（未找到用户主目录）", i)
			}
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
		if !filepath.IsAbs(p) {
			return fmt.Errorf("project_mcp.allowed_roots[%d] 必须是绝对路径或 ~/...，当前为 %q", i, raw)
		}
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			cleaned = append(cleaned, p)
		}
	}
	if len(cleaned) == 0 {
		return fmt.Errorf("project_mcp.enabled 为 true 时必须配置有效的 project_mcp.allowed_roots")
	}
	pm.AllowedRoots = cleaned
	return nil
}

// redactURL 只保留 scheme、host 与 path，避免错误信息回显 query 里的凭据。
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(invalid url)"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	u.RawFragment = ""
	u.ForceQuery = false
	return u.String()
}

// validRemoteWorkdir 只接受远端可判定的路径：绝对路径、~ 或 ~/...。
// 相对路径和 ~user 形式会绕过绝对路径黑名单，直接拒绝。
func validRemoteWorkdir(p string) bool {
	if p == "~" || strings.HasPrefix(p, "~/") {
		return true
	}
	if strings.HasPrefix(p, "~") {
		return false
	}
	return path.IsAbs(p)
}

// IsToolDisabled 报告某工具是否被配置关闭。
func (c *Config) IsToolDisabled(name string) bool {
	for _, d := range c.Tools.Disabled {
		if strings.EqualFold(strings.TrimSpace(d), name) {
			return true
		}
	}
	return false
}
