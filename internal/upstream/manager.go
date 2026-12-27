package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
)

const (
	// retryBaseDelay 是刷新失败后的首次重试间隔，之后指数退避。
	retryBaseDelay = 5 * time.Second
	// retryMaxDelay 是退避的上限。
	retryMaxDelay = time.Minute
	// maxInstructionsPerUpstream 限制单个上游追加到说明里的文本长度。
	maxInstructionsPerUpstream = 40 << 10
	instructionsTruncated      = "\n…（上游使用说明过长，已截断）"
	// defaultFirstWait 是第一批客户端最多等上游首次拉取多久，见 WaitFirst。
	defaultFirstWait = 3 * time.Second
)

// Manager 持有所有上游连接与最近一次拉取到的工具定义。
//
// 对外暴露的工具集合由配置里的白名单决定，因此 tools/list 在启动瞬间
// 就能给出稳定结果；上游不可达时只是定义退化为占位符、调用返回错误，
// 不影响 runabout 自身的工具。
type Manager struct {
	log *slog.Logger
	eps map[string]*endpoint
	// order 保持配置顺序，便于日志与测试。
	order []*endpoint

	startOnce sync.Once
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup

	// pending 是还没结束首次拉取的上游数，ready 在归零时关闭；没 Start 过时 ready 为 nil。
	pending   atomic.Int64
	ready     chan struct{}
	firstWait time.Duration
	waitOnce  sync.Once
	waitCtx   context.Context
}

type endpoint struct {
	cfg    config.Upstream
	client client
	// allowed 是白名单集合，转发前再复查一次，避免绕过工具注册直接调用。
	allowed map[string]bool

	mu      sync.RWMutex
	defs    map[string]mcp.ToolDef // 上游工具名 -> 对外定义
	fetched bool
	// warned 记录已经 warn 过的工具和原因（超限、上游没有），避免每次刷新都重复刷日志。
	warned map[string]string
}

// New 构造 Manager。cfgs 为空时所有方法都是安全的空操作。
func New(cfgs []config.Upstream, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	m := &Manager{log: log, eps: map[string]*endpoint{}, firstWait: defaultFirstWait}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	for _, cfg := range cfgs {
		// 允许直接构造未经过 Normalize 的配置（测试、嵌入使用）。
		if cfg.Timeout <= 0 {
			cfg.Timeout = 60 * time.Second
		}
		if cfg.RefreshInterval <= 0 {
			cfg.RefreshInterval = 10 * time.Minute
		}
		ep := &endpoint{
			cfg:     cfg,
			client:  newClient(cfg, log),
			allowed: make(map[string]bool, len(cfg.Tools)),
			defs:    map[string]mcp.ToolDef{},
			warned:  map[string]string{},
		}
		for _, name := range cfg.Tools {
			ep.allowed[name] = true
		}
		m.eps[cfg.Name] = ep
		m.order = append(m.order, ep)
	}
	return m
}

// newClient 按配置选择传输方式：有 command 走 stdio 子进程，否则走 HTTP。
func newClient(cfg config.Upstream, log *slog.Logger) client {
	if len(cfg.Command) > 0 {
		return newStdioClient(cfg, log)
	}
	return NewClient(cfg)
}

// Start 启动后台刷新：每个上游立即拉一次，之后按 refresh_interval 周期刷新。
func (m *Manager) Start() {
	if len(m.order) == 0 {
		return
	}
	m.startOnce.Do(func() {
		m.ready = make(chan struct{})
		m.pending.Store(int64(len(m.order)))
		for _, ep := range m.order {
			m.wg.Add(1)
			go func(ep *endpoint) {
				defer m.wg.Done()
				m.loop(m.ctx, ep)
			}(ep)
		}
	})
}

// WaitFirst 等各上游第一次拉取结束（成功或失败都算），好让刚重启就连上来的客户端拿到完整的
// 工具定义和说明，而不是占位。最多等 firstWait，而且从第一个来等的人算起、大家共用这一次：
// 某个上游一直没反应时，后来的客户端不会人人都等满。在 Start 之后调用。
func (m *Manager) WaitFirst(ctx context.Context) {
	if m.ready == nil {
		return
	}
	m.waitOnce.Do(func() {
		wctx, cancel := context.WithTimeout(m.ctx, m.firstWait)
		context.AfterFunc(wctx, cancel)
		m.waitCtx = wctx
	})
	select {
	case <-m.ready:
	case <-m.waitCtx.Done():
	case <-ctx.Done():
	}
}

// Close 停止后台刷新，等待在途请求退出，并释放上游连接（stdio 子进程在这里关停）。
func (m *Manager) Close() {
	m.cancel()
	m.wg.Wait()
	for _, ep := range m.order {
		ep.client.Close()
	}
}

func (m *Manager) loop(ctx context.Context, ep *endpoint) {
	attempt := 0
	for first := true; ; first = false {
		cctx, cancel := context.WithTimeout(ctx, ep.cfg.Timeout)
		err := m.refresh(cctx, ep)
		cancel()
		if first && m.pending.Add(-1) == 0 {
			close(m.ready)
		}

		wait := ep.cfg.RefreshInterval
		if err != nil {
			if ctx.Err() == nil {
				m.log.Warn("拉取上游工具列表失败", "upstream", ep.cfg.Name, "err", err)
			}
			// 失败后短退避重试，不等满 refresh_interval。
			wait = retryDelay(attempt, ep.cfg.RefreshInterval)
			attempt++
		} else {
			attempt = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// retryDelay 计算第 attempt 次失败后的等待时间：从 5s 指数退避到 1m，
// 且不超过正常的刷新间隔。
func retryDelay(attempt int, interval time.Duration) time.Duration {
	d := retryBaseDelay
	for i := 0; i < attempt && d < retryMaxDelay; i++ {
		d *= 2
	}
	if d > retryMaxDelay {
		d = retryMaxDelay
	}
	if interval > 0 && d > interval {
		d = interval
	}
	if d <= 0 {
		d = retryBaseDelay
	}
	return d
}

// RefreshAll 同步刷新所有上游，主要供测试与自检使用。
func (m *Manager) RefreshAll(ctx context.Context) error {
	var errs []error
	for _, ep := range m.order {
		cctx, cancel := context.WithTimeout(ctx, ep.cfg.Timeout)
		if err := m.refresh(cctx, ep); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ep.cfg.Name, err))
		}
		cancel()
	}
	return errors.Join(errs...)
}

func (m *Manager) refresh(ctx context.Context, ep *endpoint) error {
	list, err := ep.client.ListTools(ctx)
	if err != nil {
		return err
	}
	byName := make(map[string]Tool, len(list.Tools))
	for _, t := range list.Tools {
		byName[t.Name] = t
	}

	// 先取上一版定义：本次超限的工具沿用旧定义，而不是让整次刷新失败。
	ep.mu.RLock()
	prev := make(map[string]mcp.ToolDef, len(ep.defs))
	for name, def := range ep.defs {
		prev[name] = def
	}
	ep.mu.RUnlock()

	type badTool struct{ name, reason string }
	var bad []badTool
	problems := map[string]string{} // 工具名 -> 要提示的问题
	defs := make(map[string]mcp.ToolDef, len(ep.cfg.Tools))
	for _, name := range ep.cfg.Tools {
		if reason, rejected := list.Rejected[name]; rejected {
			def, ok := prev[name]
			if !ok {
				def = ep.oversizedDef(name)
			}
			defs[name] = def
			bad = append(bad, badTool{name: name, reason: reason})
			problems[name] = "oversized"
			continue
		}
		t, ok := byName[name]
		if !ok {
			problems[name] = "missing"
			continue
		}
		defs[name] = ep.buildDef(t)
	}

	ep.mu.Lock()
	ep.defs = defs
	ep.fetched = true
	// 只提示新出现的问题；工具恢复正常后记录随之清掉，下次再出问题会重新提示。
	warned := ep.warned
	ep.warned = problems
	ep.mu.Unlock()

	for _, b := range bad {
		if warned[b.name] != "oversized" {
			m.log.Warn("上游工具定义超限，跳过本次更新", "upstream", ep.cfg.Name, "tool", b.name, "reason", b.reason)
		}
	}
	for _, name := range ep.cfg.Tools {
		if problems[name] == "missing" && warned[name] != "missing" {
			m.log.Warn("白名单里的工具在上游不存在，可能改了名；调用它会报错", "upstream", ep.cfg.Name,
				"tool", name, "available", mcp.Truncate(strings.Join(slices.Sorted(maps.Keys(byName)), ","), 2000))
		}
	}
	m.log.Info("上游工具列表已刷新", "upstream", ep.cfg.Name, "exposed", len(defs), "skipped", len(bad),
		"missing", len(problems)-len(bad))
	return nil
}

// Definition 返回某个白名单工具的对外定义；上游定义还没拉到时返回占位定义。
// prefix 由调用方从配置传入，保证上游未配置时占位名也带前缀。
func (m *Manager) Definition(upstreamName, prefix, tool string) mcp.ToolDef {
	ep := m.eps[upstreamName]
	if ep == nil {
		return mcp.ToolDef{
			Name:        prefix + "_" + tool,
			Description: "上游工具（配置里找不到对应上游）",
			InputSchema: fallbackSchema(),
		}
	}
	ep.mu.RLock()
	def, ok := ep.defs[tool]
	fetched := ep.fetched
	ep.mu.RUnlock()
	if ok {
		return def
	}
	return ep.fallbackDef(tool, fetched)
}

// Call 把调用原样转发给上游，返回上游结果。
func (m *Manager) Call(ctx context.Context, upstreamName, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	ep := m.eps[upstreamName]
	if ep == nil {
		return nil, fmt.Errorf("未知上游 %q", upstreamName)
	}
	if !ep.allowed[tool] {
		return nil, fmt.Errorf("工具 %s 不在上游 %s 的白名单里", tool, upstreamName)
	}
	raw, timedOut, err := ep.callOnce(ctx, tool, args)
	if err != nil && ctx.Err() == nil && ep.retrySafe(tool) && transientCallError(err, timedOut) {
		m.log.Warn("上游调用遇到连接错误，重试一次", "upstream", ep.cfg.Name, "tool", tool, "err", err)
		raw, timedOut, err = ep.callOnce(ctx, tool, args)
		if err != nil {
			err = fmt.Errorf("%w（已重试一次）", err)
		}
	}
	if err != nil {
		return nil, explainCallError(ctx, err, ep.cfg.Timeout, timedOut)
	}
	// 解析一份用于审计与协议层判定，序列化时仍输出上游原始 JSON。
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

// callOnce 带单次超时调用一次上游；timedOut 表示是这次自己的超时到了（调用方没取消）。
func (ep *endpoint) callOnce(ctx context.Context, tool string, args json.RawMessage) (json.RawMessage, bool, error) {
	cctx, cancel := context.WithTimeout(ctx, ep.cfg.Timeout)
	defer cancel()
	raw, err := ep.client.CallTool(cctx, tool, args)
	timedOut := err != nil && ctx.Err() == nil && errors.Is(cctx.Err(), context.DeadlineExceeded)
	return raw, timedOut, err
}

// retrySafe 报告这个工具能否在连接故障后重发：只认配置里显式标了 idempotent: true 的。
// read_only 不算——它常被用来免掉客户端的确认弹窗，标了的工具未必真没有副作用，
// 重发可能把一次写操作做两遍。
func (ep *endpoint) retrySafe(tool string) bool {
	ov, ok := ep.cfg.ToolAnnotations[tool]
	return ok && ov.IdempotentHint != nil && *ov.IdempotentHint
}

// transientCallError 报告上游调用失败是否属于连接层的偶发故障：连接被重置、
// 对端提前断开（EOF），或 SSE 流读到一半超时。上游返回的业务错误、HTTP 状态码错误、
// 鉴权失败等重发也没用，不在此列。
func transientCallError(err error, timedOut bool) bool {
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return timedOut && errors.Is(err, errSSERead)
}

// Instructions 汇总开启了 instructions 且已握手成功的上游说明。
// 每段带段头，写明上游名与工具名前缀；还没连上的上游直接跳过。
func (m *Manager) Instructions() string {
	var b strings.Builder
	for _, ep := range m.order {
		if !ep.cfg.Instructions {
			continue
		}
		text := strings.TrimSpace(ep.client.Instructions())
		if text == "" {
			continue
		}
		if len(text) > maxInstructionsPerUpstream {
			text = truncatedInstructions(text)
			m.log.Warn("上游 instructions 超过长度上限，已截断",
				"upstream", ep.cfg.Name, "limit", maxInstructionsPerUpstream)
		}
		b.WriteString("\n\n## 上游 ")
		b.WriteString(ep.cfg.Name)
		b.WriteString(" 的说明（工具名前缀 ")
		b.WriteString(ep.cfg.Prefix)
		b.WriteString("_）\n\n")
		b.WriteString(text)
	}
	return b.String()
}

// 截断提示也算在上限内，项目级与全局上游采用同一口径。
func truncatedInstructions(text string) string {
	return truncateUTF8(text, maxInstructionsPerUpstream-len(instructionsTruncated)) + instructionsTruncated
}

// truncateUTF8 按字节截断但保证不切开一个 UTF-8 字符。
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (ep *endpoint) buildDef(t Tool) mcp.ToolDef {
	def := mcp.ToolDef{
		Name:        ep.cfg.Prefix + "_" + t.Name,
		Title:       t.Title,
		Description: t.Description,
		InputSchema: schemaOrFallback(t.InputSchema),
	}
	if def.Description == "" {
		def.Description = fmt.Sprintf("上游 %s 的工具 %s", ep.cfg.Name, t.Name)
	}
	if len(t.Annotations) > 0 {
		var ann mcp.ToolAnnotations
		if err := json.Unmarshal(t.Annotations, &ann); err == nil {
			def.Annotations = &ann
		}
	}
	def.Annotations = ep.mergeAnnotations(t.Name, def.Annotations)
	return def
}

func (ep *endpoint) fallbackDef(tool string, fetched bool) mcp.ToolDef {
	desc := fmt.Sprintf("上游 %s 的工具 %s。尚未取到上游工具定义，调用时参数会原样转发。", ep.cfg.Name, tool)
	if fetched {
		desc = fmt.Sprintf("上游 %s 当前的工具列表里没有 %s，调用会返回上游错误。", ep.cfg.Name, tool)
	}
	return mcp.ToolDef{
		Name:        ep.cfg.Prefix + "_" + tool,
		Description: desc,
		InputSchema: fallbackSchema(),
		Annotations: ep.mergeAnnotations(tool, nil),
	}
}

// oversizedDef 是定义超限且没有上一版时的占位定义。
// 工具本身仍在上游列表里，调用会原样转发，因此不能用"列表里没有"的描述。
func (ep *endpoint) oversizedDef(tool string) mcp.ToolDef {
	return mcp.ToolDef{
		Name: ep.cfg.Prefix + "_" + tool,
		Description: fmt.Sprintf(
			"上游 %s 的工具 %s 定义超过大小上限，本次未更新；调用仍会原样转发。",
			ep.cfg.Name, tool),
		InputSchema: fallbackSchema(),
		Annotations: ep.mergeAnnotations(tool, nil),
	}
}

// mergeAnnotations 把配置里显式填写的 tool_annotations 字段叠加到上游 annotations 上；
// 未配置的字段保留上游原值，两者都为空时返回 nil。
func (ep *endpoint) mergeAnnotations(tool string, base *mcp.ToolAnnotations) *mcp.ToolAnnotations {
	ov, ok := ep.cfg.ToolAnnotations[tool]
	if !ok {
		return base
	}
	if ov.Title == "" && ov.ReadOnlyHint == nil && ov.DestructiveHint == nil &&
		ov.IdempotentHint == nil && ov.OpenWorldHint == nil {
		return base
	}
	var merged mcp.ToolAnnotations
	if base != nil {
		merged = *base
	}
	if ov.Title != "" {
		merged.Title = ov.Title
	}
	if ov.ReadOnlyHint != nil {
		merged.ReadOnlyHint = mcp.Ptr(*ov.ReadOnlyHint)
	}
	if ov.DestructiveHint != nil {
		merged.DestructiveHint = mcp.Ptr(*ov.DestructiveHint)
	}
	if ov.IdempotentHint != nil {
		merged.IdempotentHint = mcp.Ptr(*ov.IdempotentHint)
	}
	if ov.OpenWorldHint != nil {
		merged.OpenWorldHint = mcp.Ptr(*ov.OpenWorldHint)
	}
	return &merged
}

func fallbackSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"properties":           map[string]any{},
		"additionalProperties": true,
	}
}

// schemaOrFallback 只接受 JSON 对象形式的 inputSchema，其余情况给一个宽松 schema，
// 避免把上游的脏数据原样发给客户端导致 tools/list 失效。
func schemaOrFallback(raw json.RawMessage) any {
	if len(raw) > 0 {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err == nil && obj != nil {
			return raw
		}
	}
	return fallbackSchema()
}
