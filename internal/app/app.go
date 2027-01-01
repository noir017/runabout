// Package app 负责把各层装配成一个可运行的 HTTP 服务。
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/noir017/runabout/internal/audit"
	"github.com/noir017/runabout/internal/auth"
	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/media"
	"github.com/noir017/runabout/internal/policy"
	"github.com/noir017/runabout/internal/tools"
	"github.com/noir017/runabout/internal/upstream"
)

// Version 由构建时通过 -ldflags 注入。
var Version = "dev"

const fleetInstructions = `你连着用户的一组服务器，机器列表见各工具的 target 参数，实时状态用 servers 查。

用户问到任何机器的状态、服务、日志、配置、网络、磁盘时：先调工具拿到真实数据再回答，
不要只给命令让用户自己去跑。不知道在哪台机器上：先调 servers。

危险命令会被拦下并返回 confirm_token：先向用户说明后果，用户同意后再带上 token 重发。

改远端文件用 edit（改一处）或 apply_patch（多处、多文件），它们只动指定的地方，不会覆盖没读过的内容。`

const singleInstructions = `这是一台 Linux 服务器上的基础工具集，你可以用它直接操作这台机器。

工具分工：
- shell：执行任意 bash 命令。长任务用 run_in_background=true，再配合 shell_output / shell_kill。
- read / edit / apply_patch：读文件和改文件。read 默认带行号，要看几个文件或几段时用 files 一次读完；edit 把一段原文换成新文本，改一处用它；
  apply_patch 靠上下文定位，一次改多处、多个文件。
- search：按内容搜正则。glob：按文件名模式找文件。

建议的工作方式：先用 glob / search 摸清情况，用 read 确认要改的内容，
再用 edit 或 apply_patch 落改动，最后用 shell 跑测试或重启服务验证。

关于安全拦截：绝大多数命令直接执行。少数破坏性操作会被拦下并返回 confirm_token，
这时应当先向用户说明这条命令会做什么、有什么后果，得到同意后再带 token 重发。
不要在用户没表态的情况下自己确认。`

func serverInstructions(f *fleet.Fleet) string {
	if !f.Enabled() {
		return singleInstructions
	}
	switch def := f.DefaultTarget(); def {
	case f.LocalName():
		return fmt.Sprintf("%s\n\n文件工具也有 target，默认 %s（runabout 所在的机器，本机直接执行）。", fleetInstructions, def)
	case "":
		return fleetInstructions + "\n\n所有命令与文件工具都必须显式指定 target。"
	default:
		return fmt.Sprintf("%s\n\n命令与文件工具的默认 target 为 %s，操作其它机器时显式指定 target。", fleetInstructions, def)
	}
}

// Built 是装配好的服务：一个 http.Handler 加上关停时要做的清理。
type Built struct {
	Handler http.Handler
	Tools   []string
	// Stop 叫停正在执行的工具调用、收掉 GET 下行流，不等它们结束。要在 http.Server.Shutdown
	// 之前调：后者只等请求自己结束，等不来就一直拖到超时；先叫停，结果还来得及回给客户端。
	Stop func()
	// Close 等调用写完审计，再关掉上游、后台任务和审计日志。
	Close func()
}

const (
	// shutdownTimeout 是停机时等 HTTP 请求结束的上限。本机命令最多约 3 秒就停；远端命令要另开
	// ssh 去停，机器连不上时最多 12 秒，超出这里的部分由 drainTimeout 接着等。
	shutdownTimeout = 10 * time.Second
	// drainTimeout 是之后等还没写完审计的调用的上限。
	// 两个加上后台任务的 5 秒，要小于部署文件里给的 20 秒停机时限。
	drainTimeout = 4 * time.Second
)

// Build 按配置装配整个服务，但不监听端口。抽出来是为了让集成测试能用
// httptest 跑完整的 OAuth + MCP 链路，而不必去猜端口。
func Build(cfg *config.Config, log *slog.Logger) (*Built, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	aud, err := audit.New(cfg.Audit, log)
	if err != nil {
		return nil, fmt.Errorf("初始化审计日志失败: %w", err)
	}

	store, err := auth.OpenStore(cfg.Server.DataDir)
	if err != nil {
		return nil, err
	}
	authSrv, err := auth.New(cfg, store, aud, log)
	if err != nil {
		return nil, err
	}

	shellGuard, err := policy.NewShellGuard(cfg.Policy, selfNames())
	if err != nil {
		return nil, fmt.Errorf("加载 shell 策略失败: %w", err)
	}
	upMgr := upstream.New(cfg.Upstreams, log)
	projMCP := upstream.NewProjectPool(cfg.ProjectMCP, cfg.Tools.Shell.EnvStripPrefixes, log)
	procs := tools.NewProcManager(cfg.Tools.Shell.MaxBackground)
	procs.Audit = aud
	deps := &tools.Deps{
		Cfg:        cfg,
		Paths:      policy.NewPathGuard(cfg.Policy, cfg.Tools.Shell.DefaultWorkdir),
		Shell:      shellGuard,
		Confirm:    policy.NewConfirmStore(cfg.Policy.ConfirmTTL),
		Audit:      aud,
		Procs:      procs,
		Fleet:      fleet.New(cfg.Fleet, cfg.Tools.Shell),
		Upstreams:  upMgr,
		ProjectMCP: projMCP,
		Log:        log,
	}
	if iu := cfg.Tools.FS.ImageURL; iu.Enabled {
		deps.Media = media.New(media.Options{
			TTL: iu.TTL, OneTime: iu.OneTime, MaxItems: iu.MaxItems, MaxTotalBytes: iu.MaxTotalBytes,
		})
		log.Info("临时图片链接已启用", "ttl", iu.TTL, "one_time", iu.OneTime)
	}

	mcpSrv := mcp.NewServer(mcp.Implementation{
		Name: "runabout", Title: "服务器基础工具集", Version: Version,
	}, func() string {
		// 每次 initialize 现算：上游可能刚连上，说明要跟着变。
		return serverInstructions(deps.Fleet) + upMgr.Instructions()
	}, log)
	mcpSrv.SetAuditor(aud)
	mcpSrv.SetWarmup(upMgr.WaitFirst)
	mcpSrv.Register(tools.All(deps)...)
	// 工具集合已注册；后台立即拉取上游定义并按周期刷新。
	upMgr.Start()
	projMCP.Start()
	if len(cfg.Upstreams) > 0 {
		log.Info("上游 MCP 透传已启用", "upstreams", len(cfg.Upstreams))
	}
	if cfg.ProjectMCP.Enabled {
		log.Info("项目 MCP 动态代理已启用", "roots", len(cfg.ProjectMCP.AllowedRoots), "allow_stdio", cfg.ProjectMCP.AllowStdio)
	}

	transport := mcp.NewHTTPTransport(mcpSrv, mcp.HTTPOptions{
		BaseURL:        cfg.Server.BaseURL,
		AllowedOrigins: cfg.Server.AllowedOrigins,
		SessionTTL:     cfg.Server.SessionTTL,
		StrictSessions: cfg.Server.StrictSessions,
		Log:            log,
	})

	mux := http.NewServeMux()
	authSrv.Routes(mux)
	mux.Handle("/mcp", authSrv.Protect(transport))
	// 有些客户端习惯在末尾带斜杠。
	mux.Handle("/mcp/", authSrv.Protect(transport))
	if deps.Media != nil {
		// 不挂 OAuth：拿到链接去下载的一方（客户端侧的下载工具）没有 Bearer。
		// 保护靠 256-bit 随机 token + 短 TTL，token 不进日志（见 logPath）。
		mux.Handle(media.PathPrefix, deps.Media.Handler())
	}
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"status": "ok", "version": Version,
			"license": "AGPL-3.0-or-later", "source": cfg.Server.SourceURL,
			"tools": mcpSrv.ToolNames(), "auth": cfg.Auth.Enabled,
			"pending_confirms": deps.Confirm.Pending(),
			"oauth":            store.Stats(),
			// 审计写不进去不影响执行命令，status 仍是 ok；要告警就盯这一项。
			"audit": aud.State(),
		})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		renderLanding(w, cfg, mcpSrv.ToolNames())
	})

	return &Built{
		Handler: withRecover(withRequestLog(log, mux)),
		Tools:   mcpSrv.ToolNames(),
		Stop: func() {
			mcpSrv.StopCalls()
			transport.CloseStreams()
		},
		Close: func() {
			ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
			defer cancel()
			mcpSrv.Shutdown(ctx)
			// 各自都可能要等上几秒，一起关，免得加起来超过外层给的停机时限。
			var wg sync.WaitGroup
			for _, stop := range []func(){upMgr.Close, projMCP.Close, deps.Procs.KillAll} {
				wg.Go(stop)
			}
			wg.Wait()
			if deps.Media != nil {
				deps.Media.Close()
			}
			_ = aud.Close()
		},
	}, nil
}

// Run 启动服务并阻塞直到收到退出信号。
func Run(cfgPath string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	log := newLogger()
	for _, w := range cfg.Warnings() {
		log.Warn(w)
	}

	built, err := Build(cfg, log)
	if err != nil {
		return err
	}
	defer built.Close()

	srv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           built.Handler,
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
		// 后台任务与 SSE 需要长连接，空闲超时不能太短。
		IdleTimeout: 10 * time.Minute,
	}

	log.Info("runabout 启动",
		"version", Version, "listen", cfg.Server.Listen, "base_url", cfg.Server.BaseURL,
		"auth", cfg.Auth.Enabled, "tools", len(built.Tools))
	if !cfg.Auth.Enabled {
		log.Warn("鉴权已关闭：任何能访问该端口的人都可以在这台机器上执行命令，仅限本机调试使用")
	}
	if strings.HasPrefix(cfg.Server.BaseURL, "http://") &&
		!strings.Contains(cfg.Server.BaseURL, "127.0.0.1") && !strings.Contains(cfg.Server.BaseURL, "localhost") {
		log.Warn("base_url 不是 https，ChatGPT 无法连接；请在反代层配置 TLS", "base_url", cfg.Server.BaseURL)
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	select {
	case err := <-errCh:
		return fmt.Errorf("监听 %s 失败: %w", cfg.Server.Listen, err)
	case <-ctx.Done():
		log.Info("收到退出信号，正在关闭")
	}

	built.Stop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

func newLogger() *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(os.Getenv("RB_LOG_LEVEL")) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler = slog.NewTextHandler(os.Stderr, opts)
	if strings.EqualFold(os.Getenv("RB_LOG_FORMAT"), "json") {
		h = slog.NewJSONHandler(os.Stderr, opts)
	}
	l := slog.New(h)
	slog.SetDefault(l)
	return l
}

// selfNames 给 shell 策略提供"本服务自身"的名字，用于识别自杀式命令。
func selfNames() []string {
	names := []string{"runabout"}
	if exe, err := os.Executable(); err == nil {
		if base := baseName(exe); base != "" && base != "runabout" {
			names = append(names, base)
		}
	}
	return names
}

func baseName(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// withRecover 兜住 handler 里的 panic，避免单个请求打崩进程。
func withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("HTTP handler panic", "panic", rec, "path", logPath(r.URL.Path))
				http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Flush 透传给底层，SSE 依赖它。
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func withRequestLog(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(rec, r)
		durMs := time.Since(start).Milliseconds()
		ctxErr := r.Context().Err()
		if r.URL.Path == "/healthz" && rec.status < 400 && ctxErr == nil {
			return
		}
		p := logPath(r.URL.Path)
		switch {
		case rec.status == http.StatusUnauthorized && r.Method == http.MethodDelete && r.Header.Get("Authorization") == "":
			// 不带令牌关会话、会话又已不在（过期回收、服务重启过）：客户端收尾的噪音，不值得 WARN。
			log.Debug("http 关会话未授权", "method", r.Method, "path", p, "status", rec.status, "dur_ms", durMs)
		case rec.status >= 400:
			log.Warn("http 异常响应", "method", r.Method, "path", p, "status", rec.status, "dur_ms", durMs)
		case ctxErr != nil && r.Method != http.MethodGet:
			log.Warn("http 请求中止", "method", r.Method, "path", p, "status", rec.status, "dur_ms", durMs, "err", ctxErr)
		default:
			log.Debug("http", "method", r.Method, "path", p, "status", rec.status, "dur_ms", durMs)
		}
	})
}

// logPath 抹掉路径里的凭据：/media/<token> 的 token 本身就是下载凭据，不能落日志。
// 先 Clean 再判断，"//media/<token>" 这类会被 mux 重定向的写法也一并抹掉。
func logPath(p string) string {
	if strings.HasPrefix(path.Clean(p)+"/", media.PathPrefix) {
		return media.PathPrefix + "[redacted]"
	}
	return p
}
