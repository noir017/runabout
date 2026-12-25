package upstream

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
)

const (
	// defaultShutdownWait 是关停时等待子进程处理完在飞请求的时间。
	defaultShutdownWait = 5 * time.Second
	// defaultExitGrace 是主进程退出后，等它的输出管道读完的时间；到点还没完，是它拉起的子进程占着管道。
	defaultExitGrace = 3 * time.Second
	// maxSilentLists 是 tools/list 连续超时多少次、期间一点声音都没有，就判定上游卡死。
	maxSilentLists = 2
	// maxStderrLineBytes 限制单条 stderr 日志的长度，避免上游刷屏。
	maxStderrLineBytes = 4 << 10
)

// stdioClient 是一个 stdio 上游的最小客户端：按行分隔的 JSON-RPC，
// 所有请求共用一条 stdin/stdout，并发多路复用并按 id 匹配响应。
type stdioClient struct {
	cfg     config.Upstream
	log     *slog.Logger
	allowed map[string]bool

	// startMu 串行化"启动进程 + initialize"，保证同一时刻只有一个进程在握手。
	startMu sync.Mutex

	mu           sync.Mutex
	proc         *stdioProc
	instructions string
	// retryAt 是下一次允许重启进程的时间，按 retryDelay 退避。
	retryAt   time.Time
	failCount int
	closed    bool
	// silentLists 是 tools/list 连续超时、且期间没收到任何消息的次数。
	silentLists int

	// life 在 Close 时结束，用来打断正在进行的启动。
	life context.Context
	stop context.CancelFunc

	shutdownWait time.Duration
	exitGrace    time.Duration // 见 defaultExitGrace
}

func newStdioClient(cfg config.Upstream, log *slog.Logger) *stdioClient {
	if log == nil {
		log = slog.Default()
	}
	allowed := make(map[string]bool, len(cfg.Tools))
	for _, name := range cfg.Tools {
		allowed[name] = true
	}
	life, stop := context.WithCancel(context.Background())
	return &stdioClient{
		life:         life,
		stop:         stop,
		cfg:          cfg,
		log:          log,
		allowed:      allowed,
		shutdownWait: defaultShutdownWait,
		exitGrace:    defaultExitGrace,
	}
}

func (c *stdioClient) ListTools(ctx context.Context) (ToolList, error) {
	return listTools(ctx, c.allowed, maxToolsListPageBytes, maxToolsListBytes,
		func(ctx context.Context, params map[string]any, limit int64) (json.RawMessage, int64, error) {
			p, err := c.session(ctx)
			if err != nil {
				return nil, 0, err
			}
			begin := time.Now()
			raw, size, err := p.request(ctx, "tools/list", params, limit)
			c.checkAlive(p, begin, err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded))
			return raw, size, err
		})
}

// checkAlive 根据一次 tools/list 的结果判断进程是不是卡死了：连续 maxSilentLists 次超时、
// 期间一条消息都没收到，就杀掉整组进程，之后按退避重启。只看 tools/list 不看 tools/call：
// 慢工具超时很正常，不能误杀。
func (c *stdioClient) checkAlive(p *stdioProc, begin time.Time, timedOut bool) {
	c.mu.Lock()
	if timedOut && p.lastHeard.Load() < begin.UnixNano() {
		c.silentLists++
	} else {
		c.silentLists = 0
	}
	wedged := c.silentLists >= maxSilentLists
	if wedged {
		c.silentLists = 0
	}
	c.mu.Unlock()
	if wedged {
		p.fail(fmt.Errorf("连续 %d 次 tools/list 没有任何回应，判定卡死", maxSilentLists))
		p.kill()
	}
}

func (c *stdioClient) CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	arguments := args
	if len(arguments) == 0 {
		arguments = json.RawMessage("{}")
	}
	p, err := c.session(ctx)
	if err != nil {
		return nil, unsent(err)
	}
	params := map[string]any{"name": name, "arguments": arguments}
	raw, _, err := p.request(ctx, "tools/call", params, maxResponseBytes)
	if err != nil {
		return nil, err
	}
	if !isJSONObject(raw) {
		return nil, sent(fmt.Errorf("上游 result 不是 JSON 对象"))
	}
	return raw, nil
}

func (c *stdioClient) Instructions() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.instructions
}

// Close 关停子进程：先关 stdin 让它处理完在飞请求，超时再杀进程组。
func (c *stdioClient) Close() {
	c.stop()
	// 与启动流程互斥，避免关停的同时又拉起一个新进程。
	c.startMu.Lock()
	defer c.startMu.Unlock()

	c.mu.Lock()
	p := c.proc
	c.proc = nil
	c.closed = true
	c.mu.Unlock()
	if p != nil {
		p.shutdown(c.shutdownWait)
	}
}

// session 返回可用的子进程，不在就启动。进程是大家共用的，所以启动不跟着哪个调用方走：
// ctx 结束只是这一个不再等，启动照常进行。
func (c *stdioClient) session(ctx context.Context) (*stdioProc, error) {
	c.mu.Lock()
	p, closed := c.proc, c.closed
	c.mu.Unlock()
	if p != nil && !closed && !p.isDead() {
		return p, ctx.Err()
	}
	type result struct {
		p   *stdioProc
		err error
	}
	ch := make(chan result, 1)
	go func() {
		p, err := c.ensure()
		ch <- result{p, err}
	}()
	select {
	case r := <-ch:
		return r.p, r.err
	case <-ctx.Done():
		return nil, fmt.Errorf("等上游 %s 启动时中断: %w", c.cfg.Name, ctx.Err())
	}
}

// ensure 确保子进程在运行；进程不在或刚崩溃时按退避策略重启并重新 initialize。
func (c *stdioClient) ensure() (*stdioProc, error) {
	c.startMu.Lock()
	defer c.startMu.Unlock()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("上游 %s 已关闭", c.cfg.Name)
	}
	p := c.proc
	retryAt := c.retryAt
	c.mu.Unlock()

	if p != nil && !p.isDead() {
		return p, nil
	}
	if p != nil && retryAt.IsZero() {
		// 第一次观察到进程退出：从退出时刻起按 retryDelay 退避后再重启。
		delay := retryDelay(c.failCount, c.cfg.RefreshInterval)
		retryAt = p.diedAtTime().Add(delay)
		c.failCount++
		c.mu.Lock()
		c.retryAt = retryAt
		c.mu.Unlock()
		c.log.Warn("上游进程退出", "upstream", c.cfg.Name, "err", p.err(), "retry_in", delay)
	}
	if wait := time.Until(retryAt); wait > 0 {
		return nil, fmt.Errorf("上游 %s 的进程已退出，%s 后重试", c.cfg.Name, wait.Round(time.Millisecond))
	}

	timeout := c.cfg.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(c.life, timeout)
	defer cancel()
	p, err := c.start(ctx)
	if err != nil {
		delay := retryDelay(c.failCount, c.cfg.RefreshInterval)
		c.failCount++
		c.mu.Lock()
		c.retryAt = time.Now().Add(delay)
		c.mu.Unlock()
		return nil, err
	}
	c.mu.Lock()
	c.proc = p
	c.retryAt = time.Time{}
	c.failCount = 0
	c.instructions = p.instructions()
	c.mu.Unlock()
	return p, nil
}

func (c *stdioClient) start(ctx context.Context) (*stdioProc, error) {
	cmd := exec.Command(c.cfg.Command[0], c.cfg.Command[1:]...)
	cmd.Dir = c.cfg.Workdir
	cmd.Env = childEnv(c.cfg.Env)
	// 独立进程组：关停时可以连同子进程派生的进程一起杀掉。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("创建上游 stdin 失败: %w", err)
	}
	// 不用 StdoutPipe：那样 cmd.Wait 要排在读完管道之后，主进程退出了也发现不了。
	stdout, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("创建上游 stdout 失败: %w", err)
	}
	stderr, stderrW, err := os.Pipe()
	if err != nil {
		stdout.Close()
		stdoutW.Close()
		return nil, fmt.Errorf("创建上游 stderr 失败: %w", err)
	}
	cmd.Stdout, cmd.Stderr = stdoutW, stderrW
	err = cmd.Start()
	stdoutW.Close()
	stderrW.Close()
	if err != nil {
		stdout.Close()
		stderr.Close()
		return nil, fmt.Errorf("启动上游进程 %s 失败: %w", c.cfg.Name, err)
	}

	p := &stdioProc{
		name:         c.cfg.Name,
		log:          c.log,
		cmd:          cmd,
		stdin:        stdin,
		pending:      map[int64]chan rpcResult{},
		exited:       make(chan struct{}),
		writeTimeout: c.cfg.Timeout,
	}
	// 先登记两个读端，再启动 goroutine；waitLoop 会等它们读完，不丢子进程退出前写出的最后一段输出。
	p.readers.Add(2)
	go p.readLoop(stdout)
	go p.logStderr(stderr)
	go p.waitLoop(c.exitGrace, stdout, stderr)

	if err := p.initialize(ctx); err != nil {
		p.kill()
		p.waitExit(defaultShutdownWait)
		return nil, err
	}
	return p, nil
}

// childEnv 构造子进程环境：只保留 PATH、HOME、LANG，再叠加配置里的字面值。
func childEnv(extra map[string]string) []string {
	env := make(map[string]string, len(extra)+3)
	for _, name := range []string{"PATH", "HOME", "LANG"} {
		if v, ok := os.LookupEnv(name); ok {
			env[name] = v
		}
	}
	for name, value := range extra {
		env[name] = value
	}
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, name+"="+env[name])
	}
	return out
}

// rpcResult 是一条响应或一次失败。
type rpcResult struct {
	raw json.RawMessage
	err error
}

// stdioProc 是一个运行中的上游子进程。
type stdioProc struct {
	name  string
	log   *slog.Logger
	cmd   *exec.Cmd
	stdin io.WriteCloser

	writeMu sync.Mutex

	mu       sync.Mutex
	pending  map[int64]chan rpcResult
	dead     bool
	deathErr error
	diedAt   time.Time
	instr    string

	// writeTimeout 是单次写入的硬上限：即使调用方没给 ctx 截止时间，
	// 子进程不读 stdin 时也不能让写入无限阻塞。
	writeTimeout time.Duration

	// lastHeard 是最近一次收到上游消息（包括通知）的时间，UnixNano。
	lastHeard atomic.Int64

	failOnce sync.Once
	// exited 在进程被回收后关闭。
	exited chan struct{}
	// readers 跟踪 stdout/stderr 的读取 goroutine。
	readers sync.WaitGroup
	nextID  atomic.Int64
}

func (p *stdioProc) isDead() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dead
}

func (p *stdioProc) err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deathErr
}

func (p *stdioProc) diedAtTime() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.diedAt
}

func (p *stdioProc) instructions() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.instr
}

// fail 把进程标记为已退出，并让所有在飞请求立即失败。
func (p *stdioProc) fail(err error) {
	p.failOnce.Do(func() {
		p.mu.Lock()
		p.dead = true
		p.deathErr = err
		p.diedAt = time.Now()
		pending := p.pending
		p.pending = nil
		p.mu.Unlock()
		for _, ch := range pending {
			ch <- rpcResult{err: err}
		}
	})
}

// waitLoop 回收进程并读完剩下的输出。主进程退出后最多再等 grace：它拉起的子进程可能还占着管道，
// 等不到 EOF；到点就杀掉同组的，再关掉读端。
func (p *stdioProc) waitLoop(grace time.Duration, outputs ...io.Closer) {
	reason := "exit 0"
	if err := p.cmd.Wait(); err != nil {
		reason = err.Error()
	}
	exited := fmt.Errorf("上游进程已退出（%s）", reason)
	drained := make(chan struct{})
	go func() {
		p.readers.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(grace):
		p.log.Warn("上游主进程已退出，它的子进程还占着输出管道，一并结束", "upstream", p.name)
		p.fail(exited)
		p.kill()
	}
	for _, o := range outputs {
		_ = o.Close()
	}
	<-drained
	p.fail(exited)
	close(p.exited)
}

func (p *stdioProc) readLoop(r io.Reader) {
	defer p.readers.Done()

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), maxResponseBytes)
	for scanner.Scan() {
		p.handleLine(scanner.Bytes())
	}
	// 无论是 EOF 还是读错误，只要进程还没标记退出，就让在飞请求立即失败，
	// 并杀掉进程；否则请求会被继续发给一个再也读不到响应的进程。
	if err := scanner.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
		p.log.Warn("读取上游输出失败", "upstream", p.name, "err", err)
		p.fail(fmt.Errorf("读取上游输出失败: %w", err))
	} else {
		p.fail(fmt.Errorf("上游 stdout 已关闭"))
	}
	p.kill()
}

func (p *stdioProc) handleLine(line []byte) {
	var resp rpcResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		p.log.Debug("忽略无法解析的上游输出", "upstream", p.name, "err", err)
		return
	}
	p.lastHeard.Store(time.Now().UnixNano())
	// 上游发来的通知或服务端请求，本客户端不处理。
	if len(resp.ID) == 0 || resp.Method != "" {
		return
	}
	id, ok := parseRPCID(resp.ID)
	if !ok {
		return
	}
	p.mu.Lock()
	ch := p.pending[id]
	delete(p.pending, id)
	p.mu.Unlock()
	if ch == nil {
		return
	}
	raw, err := resp.result()
	ch <- rpcResult{raw: raw, err: err}
}

func parseRPCID(raw json.RawMessage) (int64, bool) {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	id, err := strconv.ParseInt(s, 10, 64)
	return id, err == nil
}

// request 发送一条 JSON-RPC 请求并等待匹配 id 的响应。
// limit 是单条响应的大小上限，超限按错误处理。
func (p *stdioProc) request(ctx context.Context, method string, params any, limit int64) (_ json.RawMessage, _ int64, err error) {
	id := p.nextID.Add(1)
	if method == "tools/call" {
		defer func() {
			var ce *callError
			if ctx.Err() != nil && errors.As(err, &ce) && ce.sent {
				p.cancelRemote(ctx, id)
			}
		}()
	}
	payload, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params})
	if err != nil {
		return nil, 0, err
	}

	ch := make(chan rpcResult, 1)
	p.mu.Lock()
	if p.dead {
		err := p.deathErr
		p.mu.Unlock()
		if err == nil {
			err = fmt.Errorf("上游进程已退出")
		}
		return nil, 0, unsent(err)
	}
	p.pending[id] = ch
	p.mu.Unlock()

	if err := p.write(ctx, payload); err != nil {
		p.removePending(id)
		return nil, 0, err
	}

	select {
	case res := <-ch:
		var answered *answeredError
		if errors.As(res.err, &answered) {
			return nil, 0, res.err
		}
		if res.err != nil {
			return nil, 0, sent(res.err) // 进程中途没了，做到哪一步不知道
		}
		size := int64(len(res.raw))
		if size > limit {
			return nil, 0, sent(fmt.Errorf("上游响应超过 %d 字节上限", limit))
		}
		return res.raw, size, nil
	case <-ctx.Done():
		p.removePending(id)
		return nil, 0, sent(fmt.Errorf("等待上游 %s 响应超时: %w", method, ctx.Err()))
	}
}

// cancelRemote 告诉上游不用再执行 id 这次请求了。正常情况下写管道一瞬间就完，
// 稍等一下，免得紧接着的关停先把 stdin 关了；管道堵着就不等。
func (p *stdioProc) cancelRemote(ctx context.Context, id int64) {
	payload, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: "notifications/cancelled", Params: cancelParams(ctx, id)})
	if err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = p.write(context.Background(), payload)
	}()
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
	}
}

func (p *stdioProc) removePending(id int64) {
	p.mu.Lock()
	delete(p.pending, id)
	p.mu.Unlock()
}

// write 把一条消息写进子进程 stdin。写操作放在独立 goroutine 里：调用方中途离开只是不再等，
// 这一行照样写完，否则半行会把后面别人的请求也弄坏。只有子进程一直不读、单次写入超过
// writeTimeout 才判定失联并 kill，免得 writeMu 被永久占住。
func (p *stdioProc) write(ctx context.Context, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return unsent(err)
	}
	buf := make([]byte, 0, len(payload)+1)
	buf = append(buf, payload...)
	buf = append(buf, '\n')

	timeout := p.writeTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	// claimed 决定排队时离开的那条还写不写：写的一方和离开的一方谁先置位听谁的。
	var claimed atomic.Bool
	done := make(chan error, 1)
	go func() {
		p.writeMu.Lock()
		defer p.writeMu.Unlock()
		if !claimed.CompareAndSwap(false, true) {
			return
		}
		watchdog := time.AfterFunc(timeout, func() {
			p.fail(fmt.Errorf("上游进程 %s 没有读取输入，判定失联", timeout))
			p.kill()
		})
		_, err := p.stdin.Write(buf)
		watchdog.Stop()
		if err != nil {
			err = fmt.Errorf("写入上游进程失败: %w", err)
			p.fail(err)
			err = unsent(err) // 整行没写完，上游解析不出这条请求
		}
		done <- err
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		err := fmt.Errorf("写入上游进程超时: %w", ctx.Err())
		if claimed.CompareAndSwap(false, true) {
			return unsent(err)
		}
		return sent(err)
	}
}

func (p *stdioProc) initialize(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion": mcp.ProtocolLatest,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "runabout", "version": "1.0"},
	}
	raw, _, err := p.request(ctx, "initialize", params, maxResponseBytes)
	if err != nil {
		return fmt.Errorf("initialize 失败: %w", err)
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
		Instructions    string `json:"instructions"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("initialize 结果无法解析: %w", err)
	}
	payload, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: "notifications/initialized"})
	if err != nil {
		return err
	}
	if err := p.write(ctx, payload); err != nil {
		return fmt.Errorf("发送 initialized 通知失败: %w", err)
	}
	p.mu.Lock()
	p.instr = res.Instructions
	p.mu.Unlock()
	proto := strings.TrimSpace(res.ProtocolVersion)
	if proto == "" {
		proto = mcp.ProtocolLatest
	}
	p.log.Debug("上游进程已初始化", "upstream", p.name, "protocol", proto)
	return nil
}

// logStderr 把子进程 stderr 按行写进日志，单行超长时截断。
func (p *stdioProc) logStderr(r io.Reader) {
	defer p.readers.Done()

	br := bufio.NewReaderSize(r, 32<<10)
	var buf []byte
	truncated := false
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			room := maxStderrLineBytes - len(buf)
			if room > 0 {
				piece := chunk
				if len(piece) > room {
					piece = piece[:room]
					truncated = true
				}
				buf = append(buf, piece...)
			} else {
				truncated = true
			}
			if err == nil {
				p.logStderrLine(buf, truncated)
				buf, truncated = buf[:0], false
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if len(buf) > 0 {
				p.logStderrLine(buf, truncated)
			}
			return
		}
	}
}

func (p *stdioProc) logStderrLine(line []byte, truncated bool) {
	s := strings.TrimRight(string(line), "\r\n")
	if strings.TrimSpace(s) == "" {
		return
	}
	if truncated {
		s += "…（已截断）"
	}
	p.log.Info("上游 stderr", "upstream", p.name, "line", s)
}

// kill 杀掉整个进程组；进程组不可用时退回单进程 kill。
func (p *stdioProc) kill() {
	// pid 为 0 或负数时 kill(-pid) 会命中 runabout 自己的进程组，必须先挡住。
	if p.cmd.Process == nil || p.cmd.Process.Pid <= 0 {
		return
	}
	pid := p.cmd.Process.Pid
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		_ = p.cmd.Process.Kill()
	}
}

func (p *stdioProc) waitExit(d time.Duration) {
	select {
	case <-p.exited:
	case <-time.After(d):
		p.kill()
		select {
		case <-p.exited:
		case <-time.After(d):
		}
	}
}

// shutdown 先关 stdin 让子进程处理完在飞请求，超过 wait 再杀进程组。
func (p *stdioProc) shutdown(wait time.Duration) {
	_ = p.stdin.Close()
	p.waitExit(wait)
}
