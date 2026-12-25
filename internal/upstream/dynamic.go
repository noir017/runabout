package upstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
)

const (
	// maxMCPJSONBytes 限制单个 .mcp.json 文件的最大体积，防止误读超大文件。
	maxMCPJSONBytes = 256 << 10
	// maxProjectMCPWalk 限制向上查找 .mcp.json 的最大目录层数。
	maxProjectMCPWalk = 32
)

// ProjectServerInfo 是 .mcp.json 中单个 MCP 服务的脱敏摘要。
type ProjectServerInfo struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`        // "http" 或 "stdio"
	Target    string `json:"target,omitempty"` // HTTP 为脱敏 URL，stdio 为可执行文件名
	Allowed   bool   `json:"allowed"`          // 当前配置是否允许调用（如 allow_stdio=false 时 stdio 为 false）
	Reason    string `json:"reason,omitempty"` // 不允许或配置不合法时的说明
}

// ProjectTools 是项目 MCP 服务的工具列表，连同它握手时给出的使用说明（超长截断）。
type ProjectTools struct {
	ToolList
	Instructions string
}

type projectMCPFile struct {
	MCPServers map[string]projectMCPServer `json:"mcpServers"`
}

type projectMCPServer struct {
	Type    string            `json:"type"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	Cwd     string            `json:"cwd"`
}

// StdioLaunch 描述 project_mcp 即将启动的 stdio 子进程，供调用方在启动前做策略检查。
// 刻意不带 env 的内容：.mcp.json 的 env 里常有令牌，不能进策略说明和审计日志；
// 只给一个摘要，让确认令牌能认出 env 变没变。
type StdioLaunch struct {
	MCPPath string
	Server  string
	Argv    []string
	Workdir string
	// EnvDigest 是展开后 env 的摘要，没有 env 时为空。
	EnvDigest string
}

// LaunchGate 在新建 stdio 子进程之前调用；返回非 nil 就不启动，错误原样交回给调用方。
// 已经建好并缓存的连接不会再过一遍；这个服务的配置改动后重建时会重新检查。
type LaunchGate func(StdioLaunch) error

type dynamicEntry struct {
	client   client
	hash     string // 这个服务展开后的配置的摘要
	lastUsed time.Time
	// active 是正在用这条连接的调用数。换新或空闲回收时还有人在用，就放进 retired，用完再关。
	active int
}

// ProjectPool 按项目目录 .mcp.json 动态创建并缓存 MCP 客户端，
// 服务的配置变化时自动重建，空闲超过 idle_ttl 后自动回收。
type ProjectPool struct {
	cfg   config.ProjectMCP
	roots []string // 已解析 symlink 后的白名单根目录
	// stripEnv 是 tools.shell.env_strip_prefixes：这些前缀的变量对子 shell 不可见，
	// .mcp.json 里的 ${VAR} 也不能把它们展开出来。
	stripEnv []string
	log      *slog.Logger

	mu      sync.Mutex
	entries map[string]*dynamicEntry // key: mcpJSONPath + "\x00" + serverName
	// retired 是已经换下来、但还有调用在用的连接。
	retired map[*dynamicEntry]struct{}

	startOnce sync.Once
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

// NewProjectPool 构造动态项目 MCP 连接池。未启用时返回 nil。
// stripEnv 是不允许经 ${VAR} 展开的环境变量前缀（与 tools.shell.env_strip_prefixes 一致）。
func NewProjectPool(cfg config.ProjectMCP, stripEnv []string, log *slog.Logger) *ProjectPool {
	if !cfg.Enabled {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = 15 * time.Minute
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 60 * time.Second
	}
	roots := make([]string, 0, len(cfg.AllowedRoots))
	for _, r := range cfg.AllowedRoots {
		r = filepath.Clean(r)
		if realR, err := filepath.EvalSymlinks(r); err == nil {
			roots = append(roots, filepath.Clean(realR))
		} else {
			roots = append(roots, r)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &ProjectPool{
		cfg:      cfg,
		roots:    roots,
		stripEnv: append([]string(nil), stripEnv...),
		log:      log,
		entries:  map[string]*dynamicEntry{},
		retired:  map[*dynamicEntry]struct{}{},
		ctx:      ctx,
		cancel:   cancel,
	}
}

// Start 启动空闲连接回收协程。
func (p *ProjectPool) Start() {
	if p == nil {
		return
	}
	p.startOnce.Do(func() {
		interval := p.cfg.IdleTTL / 2
		if interval > time.Minute {
			interval = time.Minute
		}
		if interval < time.Second {
			interval = time.Second
		}
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			t := time.NewTicker(interval)
			defer t.Stop()
			for {
				select {
				case <-p.ctx.Done():
					return
				case <-t.C:
					p.evictIdle(time.Now())
				}
			}
		}()
	})
}

// Close 停止回收协程并关闭所有已缓存的动态连接。
func (p *ProjectPool) Close() {
	if p == nil {
		return
	}
	p.cancel()
	p.wg.Wait()
	p.mu.Lock()
	var all []client
	for _, e := range p.entries {
		all = append(all, e.client)
	}
	for e := range p.retired {
		all = append(all, e.client)
	}
	p.entries, p.retired = map[string]*dynamicEntry{}, map[*dynamicEntry]struct{}{}
	p.mu.Unlock()
	for _, c := range all {
		c.Close()
	}
}

// release 归还 acquire 借出的连接；已经换下来的，最后一个用完的负责关。
func (p *ProjectPool) release(e *dynamicEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e.active--
	e.lastUsed = time.Now()
	if _, waiting := p.retired[e]; waiting && e.active == 0 {
		delete(p.retired, e)
		// 关 stdio 上游最多要等几秒，不拖住这次调用的返回。
		p.wg.Go(e.client.Close)
	}
}

func (p *ProjectPool) evictIdle(now time.Time) {
	var stale []client
	p.mu.Lock()
	for k, e := range p.entries {
		if e.active == 0 && now.Sub(e.lastUsed) >= p.cfg.IdleTTL {
			stale = append(stale, e.client)
			delete(p.entries, k)
		}
	}
	p.mu.Unlock()
	for _, c := range stale {
		c.Close()
	}
}

// Servers 列出 workdir 对应 .mcp.json 中的所有 MCP 服务摘要（已脱敏）。
func (p *ProjectPool) Servers(workdir string) (string, []ProjectServerInfo, error) {
	mcpPath, cfgFile, err := p.loadMCPFile(workdir)
	if err != nil {
		return "", nil, err
	}
	names := make([]string, 0, len(cfgFile.MCPServers))
	for name := range cfgFile.MCPServers {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ProjectServerInfo, 0, len(names))
	for _, name := range names {
		srv := cfgFile.MCPServers[name]
		out = append(out, p.describeServer(name, srv))
	}
	return mcpPath, out, nil
}

// ListTools 拉取指定项目 MCP 服务的工具列表与使用说明。gate 为 nil 时不做启动前检查。
// 说明在握手时拿到，tools/list 之前一定已握手，所以和列表一起取。
func (p *ProjectPool) ListTools(ctx context.Context, workdir, server string, gate LaunchGate) (ProjectTools, error) {
	e, err := p.acquire(workdir, server, gate)
	if err != nil {
		return ProjectTools{}, err
	}
	defer p.release(e)
	cli := e.client
	cctx, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	defer cancel()
	list, err := cli.ListTools(cctx)
	if err != nil {
		return ProjectTools{}, err
	}
	text := strings.TrimSpace(cli.Instructions())
	if len(text) > maxInstructionsPerUpstream {
		text = truncateUTF8(text, maxInstructionsPerUpstream) + "…"
		p.log.Warn("项目 MCP 的 instructions 超过长度上限，已截断",
			"server", server, "limit", maxInstructionsPerUpstream)
	}
	return ProjectTools{ToolList: list, Instructions: text}, nil
}

// CallTool 调用指定项目 MCP 服务的工具并原样返回 CallToolResult。gate 为 nil 时不做启动前检查。
func (p *ProjectPool) CallTool(ctx context.Context, workdir, server, tool string, args json.RawMessage, gate LaunchGate) (*mcp.CallToolResult, error) {
	e, err := p.acquire(workdir, server, gate)
	if err != nil {
		return nil, err
	}
	defer p.release(e)
	cli := e.client
	cctx, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	defer cancel()
	raw, err := cli.CallTool(cctx, tool, args)
	if err != nil {
		timedOut := ctx.Err() == nil && errors.Is(cctx.Err(), context.DeadlineExceeded)
		return nil, explainCallError(ctx, err, p.cfg.Timeout, timedOut)
	}
	var parsed struct {
		Content []mcp.Content `json:"content"`
		IsError bool          `json:"isError"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("上游结果不是合法的 CallToolResult: %w", err)
	}
	res := mcp.RawResult(raw)
	res.Content = parsed.Content
	res.IsError = parsed.IsError
	return res, nil
}

func (p *ProjectPool) describeServer(name string, srv projectMCPServer) ProjectServerInfo {
	transport := detectTransport(srv)
	info := ProjectServerInfo{Name: name, Transport: transport, Allowed: true}
	switch transport {
	case "http":
		// 和真正建连接时一样先展开 ${VAR}，否则 url 写成变量的服务会被误报成不可用。
		rawURL := strings.TrimSpace(p.expand(srv.URL))
		info.Target = redactURL(rawURL)
		if err := validateProjectHTTPURL(rawURL); err != nil {
			info.Allowed = false
			info.Reason = err.Error()
		}
	case "stdio":
		cmdName := strings.TrimSpace(p.expand(srv.Command))
		info.Target = filepath.Base(cmdName)
		if !p.cfg.AllowStdio {
			info.Allowed = false
			info.Reason = "project_mcp.allow_stdio 未开启"
		} else if cmdName == "" {
			info.Allowed = false
			info.Reason = "command 为空"
		}
	default:
		info.Allowed = false
		info.Reason = fmt.Sprintf("不支持的传输类型 %q", srv.Type)
	}
	return info
}

// acquire 取出（必要时新建）一个服务的连接，用完要 release。
func (p *ProjectPool) acquire(workdir, server string, gate LaunchGate) (*dynamicEntry, error) {
	server = strings.TrimSpace(server)
	if server == "" {
		return nil, fmt.Errorf("server 不能为空")
	}
	mcpPath, cfgFile, err := p.loadMCPFile(workdir)
	if err != nil {
		return nil, err
	}
	srv, ok := cfgFile.MCPServers[server]
	if !ok {
		avail := make([]string, 0, len(cfgFile.MCPServers))
		for k := range cfgFile.MCPServers {
			avail = append(avail, k)
		}
		sort.Strings(avail)
		return nil, fmt.Errorf("%s 中不存在 server %q（可用：%s）", mcpPath, server, strings.Join(avail, ", "))
	}
	upCfg, err := p.resolveServer(mcpPath, server, srv)
	if err != nil {
		return nil, err
	}

	key, hash := mcpPath+"\x00"+server, configDigest(upCfg)
	if e := p.borrow(key, hash); e != nil {
		return e, nil
	}
	if len(upCfg.Command) > 0 && gate != nil {
		launch := StdioLaunch{MCPPath: mcpPath, Server: server, Argv: append([]string(nil), upCfg.Command...),
			Workdir: upCfg.Workdir, EnvDigest: envDigest(upCfg.Env)}
		if err := gate(launch); err != nil {
			return nil, err
		}
	}
	cli := newClient(upCfg, p.log)

	p.mu.Lock()
	prev := p.entries[key]
	if prev != nil && prev.hash == hash {
		// 并发竞争时已有协程建好了同一版本的客户端，复用它并关掉刚建的。
		prev.active++
		p.mu.Unlock()
		cli.Close()
		return prev, nil
	}
	e := &dynamicEntry{client: cli, hash: hash, lastUsed: time.Now(), active: 1}
	p.entries[key] = e
	inUse := prev != nil && prev.active > 0
	if inUse {
		p.retired[prev] = struct{}{}
	}
	p.mu.Unlock()
	if prev != nil && !inUse {
		prev.client.Close()
	}
	return e, nil
}

// borrow 借出缓存里配置没变的连接，没有返回 nil。
func (p *ProjectPool) borrow(key, hash string) *dynamicEntry {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entries[key]
	if e == nil || e.hash != hash {
		return nil
	}
	e.active++
	return e
}

// configDigest 算一个服务展开后的配置的摘要：只有它自己变了才需要重建连接。
func configDigest(cfg config.Upstream) string {
	b, _ := json.Marshal(cfg)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// resolveServer 展开并校验一个服务的配置。
func (p *ProjectPool) resolveServer(mcpPath, server string, srv projectMCPServer) (config.Upstream, error) {
	out := config.Upstream{Name: "project:" + server, Timeout: p.cfg.Timeout}
	switch transport := detectTransport(srv); transport {
	case "http":
		out.URL = strings.TrimSpace(p.expand(srv.URL))
		if err := validateProjectHTTPURL(out.URL); err != nil {
			return out, fmt.Errorf("server %q: %w", server, err)
		}
		out.Headers = make(map[string]string, len(srv.Headers))
		for k, v := range srv.Headers {
			if k = strings.TrimSpace(k); k != "" {
				out.Headers[k] = p.expand(v)
			}
		}
		return out, nil

	case "stdio":
		if !p.cfg.AllowStdio {
			return out, fmt.Errorf("server %q 使用 stdio 传输，但 project_mcp.allow_stdio 未开启", server)
		}
		cmdName := strings.TrimSpace(p.expand(srv.Command))
		if cmdName == "" {
			return out, fmt.Errorf("server %q 的 command 不能为空", server)
		}
		out.Command = append(make([]string, 0, 1+len(srv.Args)), cmdName)
		for _, a := range srv.Args {
			out.Command = append(out.Command, p.expand(a))
		}
		out.Env = make(map[string]string, len(srv.Env))
		for k, v := range srv.Env {
			out.Env[k] = p.expand(v)
		}
		out.Workdir = filepath.Dir(mcpPath)
		if strings.TrimSpace(srv.Cwd) != "" {
			resolvedCwd, err := p.resolveAllowedDir(p.expand(srv.Cwd))
			if err != nil {
				return out, fmt.Errorf("server %q 的 cwd 不允许: %w", server, err)
			}
			out.Workdir = resolvedCwd
		}
		return out, nil

	default:
		return out, fmt.Errorf("server %q 使用了不支持的传输类型 %q", server, srv.Type)
	}
}

// envDigest 算 env 的摘要；json 按键排序，同样的内容摘要总是一样。
func envDigest(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	b, _ := json.Marshal(env)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// loadMCPFile 校验 workdir 在白名单根目录下，查找并解析 .mcp.json。
func (p *ProjectPool) loadMCPFile(workdir string) (string, projectMCPFile, error) {
	realDir, err := p.resolveAllowedDir(workdir)
	if err != nil {
		return "", projectMCPFile{}, err
	}
	mcpPath, err := p.findMCPJSON(realDir)
	if err != nil {
		return "", projectMCPFile{}, err
	}
	realMCP, err := filepath.EvalSymlinks(mcpPath)
	if err != nil {
		return "", projectMCPFile{}, fmt.Errorf("无法解析 %s: %w", mcpPath, err)
	}
	if !p.isUnderAllowedRoot(realMCP) {
		return "", projectMCPFile{}, fmt.Errorf("%s 指向白名单目录之外，已拒绝", mcpPath)
	}
	f, err := os.Open(realMCP)
	if err != nil {
		return "", projectMCPFile{}, fmt.Errorf("读取 %s 失败: %w", mcpPath, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxMCPJSONBytes+1))
	if err != nil {
		return "", projectMCPFile{}, fmt.Errorf("读取 %s 失败: %w", mcpPath, err)
	}
	if len(data) > maxMCPJSONBytes {
		return "", projectMCPFile{}, fmt.Errorf("%s 超过 %d 字节上限", mcpPath, maxMCPJSONBytes)
	}
	var parsed projectMCPFile
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", projectMCPFile{}, fmt.Errorf("解析 %s 失败: %w", mcpPath, err)
	}
	return realMCP, parsed, nil
}

func (p *ProjectPool) resolveAllowedDir(raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		return "", fmt.Errorf("workdir 不能为空")
	}
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", fmt.Errorf("无法展开 ~")
		}
		dir = filepath.Join(home, strings.TrimPrefix(dir, "~"))
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("workdir 必须是绝对路径，当前为 %q", raw)
	}
	realDir, err := filepath.EvalSymlinks(filepath.Clean(dir))
	if err != nil {
		return "", fmt.Errorf("workdir 不存在或无法访问: %w", err)
	}
	st, err := os.Stat(realDir)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("workdir %q 不是目录", raw)
	}
	if !p.isUnderAllowedRoot(realDir) {
		return "", fmt.Errorf("workdir %q 不在 project_mcp.allowed_roots 白名单内", raw)
	}
	return realDir, nil
}

func (p *ProjectPool) isUnderAllowedRoot(absPath string) bool {
	absPath = filepath.Clean(absPath)
	for _, root := range p.roots {
		rel, err := filepath.Rel(root, absPath)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

// findMCPJSON 从 dir 向上查找 .mcp.json，停在 .git 根目录或白名单根目录边界。
func (p *ProjectPool) findMCPJSON(dir string) (string, error) {
	cur := filepath.Clean(dir)
	for i := 0; i < maxProjectMCPWalk; i++ {
		if !p.isUnderAllowedRoot(cur) {
			break
		}
		cand := filepath.Join(cur, ".mcp.json")
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return "", fmt.Errorf("在 %s 及其项目根目录下未找到 .mcp.json", dir)
}

func detectTransport(srv projectMCPServer) string {
	t := strings.ToLower(strings.TrimSpace(srv.Type))
	switch t {
	case "http", "streamable-http", "streamable_http":
		return "http"
	case "stdio":
		return "stdio"
	case "":
		if strings.TrimSpace(srv.URL) != "" {
			return "http"
		}
		if strings.TrimSpace(srv.Command) != "" {
			return "stdio"
		}
		return ""
	default:
		return t
	}
}

func validateProjectHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("url 必须是 http(s) 绝对地址")
	}
	if u.User != nil {
		return fmt.Errorf("url 不能包含 userinfo 凭据")
	}
	return nil
}

var envRefRE = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// expand 按 ${VAR} / ${VAR:-默认值} 展开 runabout 进程环境里的变量。
// 带 stripEnv 前缀的变量当作不存在：它们本来就不给子进程，不能借 .mcp.json 绕出去。
func (p *ProjectPool) expand(s string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	return envRefRE.ReplaceAllStringFunc(s, func(match string) string {
		m := envRefRE.FindStringSubmatch(match)
		if len(m) < 2 {
			return match
		}
		if val, ok := p.lookupEnv(m[1]); ok && val != "" {
			return val
		}
		if len(m) >= 3 && strings.Contains(match, ":-") {
			return m[2]
		}
		return match
	})
}

func (p *ProjectPool) lookupEnv(name string) (string, bool) {
	for _, prefix := range p.stripEnv {
		if prefix != "" && strings.HasPrefix(name, prefix) {
			return "", false
		}
	}
	return os.LookupEnv(name)
}
