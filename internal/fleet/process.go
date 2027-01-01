package fleet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// 测试时会调小。
var (
	// killGrace 是发 TERM 之后留给进程自己收尾的时间。
	killGrace = 3 * time.Second
	// outputGrace 是主进程结束后，等仍占着输出的子进程收尾的时间。
	outputGrace = 3 * time.Second
)

// outputs 是一个进程的输出收集器。
type outputs struct {
	stdout, stderr *CapWriter
	// combined 是 stdout 与 stderr 按到达顺序合并的一份，Process.Out 返回它。
	// 合并模式下三者是同一个收集器；分开收集时只有可能中途转后台（Spec.Detach）
	// 才另外维护一份，否则为 nil，免得读大文件时白白多占一份内存。
	combined *CapWriter

	// 进程的两个输出流各写到哪里。合并模式下 errTo 为 nil，两个流共用一根管道，
	// 才能保住先后顺序。
	outTo, errTo io.Writer
}

// newOutputs 按 spec 建输出收集器。
func newOutputs(spec Spec, merge bool) outputs {
	limit := spec.MaxOutputBytes
	if merge {
		out := newCapWriter(limit, spec.Binary, spec.Spill)
		out.keepFullTail()
		return outputs{stdout: out, stderr: out, combined: out, outTo: out}
	}
	stdoutSpill, stderrSpill := spec.Spill, spec.Spill
	if stdoutSpill.MaxBytes > 0 {
		stdoutSpill.Prefix = joinSpillPrefix(spec.Spill.Prefix, "stdout")
	}
	if stderrSpill.MaxBytes > 0 {
		stderrSpill.Prefix = joinSpillPrefix(spec.Spill.Prefix, "stderr")
	}
	o := outputs{
		stdout: newCapWriter(limit, spec.Binary, stdoutSpill),
		stderr: newCapWriter(limit, spec.Binary, stderrSpill),
	}
	o.outTo, o.errTo = o.stdout, o.stderr
	if spec.Detach != nil {
		o.combined = newCapWriter(limit, spec.Binary, spec.Spill)
		o.combined.keepFullTail()
		o.outTo, o.errTo = teeWriter{o.stdout, o.combined}, teeWriter{o.stderr, o.combined}
	}
	return o
}

func (o outputs) close() {
	if o.stdout != nil {
		_ = o.stdout.Close()
	}
	if o.stderr != nil && o.stderr != o.stdout {
		_ = o.stderr.Close()
	}
	if o.combined != nil && o.combined != o.stdout && o.combined != o.stderr {
		_ = o.combined.Close()
	}
}

func (o outputs) discardAllSpills() {
	if o.stdout != nil {
		o.stdout.DiscardSpill()
	}
	if o.stderr != nil && o.stderr != o.stdout {
		o.stderr.DiscardSpill()
	}
	if o.combined != nil && o.combined != o.stdout && o.combined != o.stderr {
		o.combined.DiscardSpill()
	}
}

// collect 在进程结束后把输出填进 res，按 spec 的上限裁剪。
func (o outputs) collect(res *Result, spec Spec) {
	so, se := o.stdout, o.stderr
	res.Stdout, res.Stderr = so.String(), se.String()
	res.Truncated = so.Truncated() || se.Truncated()
	if spec.PreviewBytes > 0 && so != se && so.Total()+se.Total() > so.limit {
		soN, seN := splitBudget(so.Total(), se.Total(), spec.PreviewBytes)
		if (so.Total() > soN && !so.EnsureSpill()) || (se.Total() > seN && !se.EnsureSpill()) {
			soN, seN = splitBudget(so.Total(), se.Total(), so.limit)
		}
		res.Stdout, res.Stderr = so.Clip(soN), se.Clip(seN)
		res.Truncated = true
	}
	res.StdoutSpill, res.StderrSpill = so.SpillInfo(), se.SpillInfo()
}

// splitBudget 把 n 字节分给大小为 a、b 的两段：各得一半，用不完的让给另一段。
func splitBudget(a, b, n int) (int, int) {
	half := n / 2
	switch {
	case a <= half:
		return a, n - a
	case b <= half:
		return n - b, b
	default:
		return n - half, half
	}
}

// teeWriter 把同一段输出写进两个收集器。CapWriter 总是整段接收，不会短写。
type teeWriter struct{ a, b *CapWriter }

func (t teeWriter) Write(p []byte) (int, error) {
	t.a.Write(p)
	return t.b.Write(p)
}

// process 是一个已启动的进程。启动后立刻有一个 goroutine 等它退出，
// 所以 Wait 可以被多次调用，前台执行中途把进程交给别人时也不会重复 Wait。
//
// 输出管道由这里自己建、自己读，不交给 exec：exec 在主进程结束后等不到输出关闭就会把
// 管道掐断，`npm run dev &` 这样留在后台的程序下次输出时就死了。
type process struct {
	cmd *exec.Cmd
	out outputs
	// remote 非 nil 时 cmd 是本地的 ssh，真正的命令在远端：结束 ssh 只是断开连接。
	remote  *remoteProc
	lostWhy sync.Once

	exited  chan struct{} // 主进程结束时关闭
	waitErr error         // exited 关闭后只读
	done    chan struct{} // 主进程结束，且输出读完或不再等它时关闭

	giveUp   chan struct{} // 关闭后不再等输出读完
	giveOnce sync.Once
	dropped  atomic.Bool // 之后读到的输出丢掉，只为不让还在写的程序卡住或被 SIGPIPE 杀掉
}

// startProcess 启动 cmd，输出收进 out。
func startProcess(cmd *exec.Cmd, out outputs, remote *remoteProc) (*process, error) {
	p := &process{
		cmd: cmd, out: out, remote: remote,
		exited: make(chan struct{}), done: make(chan struct{}), giveUp: make(chan struct{}),
	}
	// 只管 stdin：主进程结束后，还有子进程占着它不读时，不再等。
	cmd.WaitDelay = outputGrace

	var readEnds, writeEnds []*os.File
	closeAll := func(files []*os.File) {
		for _, f := range files {
			_ = f.Close()
		}
	}
	pipe := func() (*os.File, error) {
		r, w, err := os.Pipe()
		if err == nil {
			readEnds, writeEnds = append(readEnds, r), append(writeEnds, w)
		}
		return w, err
	}
	w, err := pipe()
	cmd.Stdout, cmd.Stderr = w, w
	if err == nil && out.errTo != nil {
		w, err = pipe()
		cmd.Stderr = w
	}
	sinks := []io.Writer{out.outTo, out.errTo}[:len(readEnds)]
	var feed *os.File
	if remote != nil && err == nil {
		var stdin *os.File
		if stdin, feed, err = os.Pipe(); err == nil {
			cmd.Stdin, writeEnds = stdin, append(writeEnds, stdin)
		}
		for i := range sinks {
			sinks[i] = &markFilter{r: remote, next: sinks[i]}
		}
	}
	if err == nil {
		err = cmd.Start()
	}
	closeAll(writeEnds)
	if err != nil {
		if feed != nil {
			_ = feed.Close()
		}
		closeAll(readEnds)
		out.close()
		return nil, err
	}
	if remote != nil {
		go remote.feed(feed, p.exited)
	}

	var readers sync.WaitGroup
	for i, to := range sinks {
		readers.Go(func() { p.pump(readEnds[i], to) })
	}
	drained := make(chan struct{})
	go func() { readers.Wait(); close(drained) }()
	go func() {
		p.waitErr = cmd.Wait()
		close(p.exited)
		var enough <-chan time.Time
		if remote != nil {
			// ssh 一退出就不会再有输出，还占着管道的只能是常驻的共享连接。
			enough = time.After(outputGrace)
		}
		select {
		case <-drained:
		case <-enough:
			p.dropped.Store(true)
		case <-p.giveUp:
			p.dropped.Store(true)
		}
		p.out.close()
		close(p.done)
	}()
	return p, nil
}

// pump 把一根管道读到底。
func (p *process) pump(r *os.File, to io.Writer) {
	defer r.Close()
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 && !p.dropped.Load() {
			_, _ = to.Write(buf[:n])
		}
		if err != nil {
			if m, ok := to.(*markFilter); ok && !p.dropped.Load() {
				m.flush()
			}
			return
		}
	}
}

// stopWaiting 不再等输出读完：主进程已经结束，占着输出的是它留下的子进程，由它们自己跑。
func (p *process) stopWaiting() { p.giveOnce.Do(func() { close(p.giveUp) }) }

// lingering 报告主进程是否已经结束、而输出还被它留下的子进程占着。
func (p *process) lingering() bool {
	select {
	case <-p.done:
		return false
	case <-p.exited:
		return p.remote == nil
	default:
		return false
	}
}

func (p *process) Pid() int { return p.cmd.Process.Pid }

func (p *process) Out() *CapWriter {
	if p.out.combined != nil {
		return p.out.combined
	}
	return p.out.stdout
}

func (p *process) Wait() (int, error) {
	<-p.done
	if p.remote != nil {
		p.lostWhy.Do(func() { p.traceLost(p.Out()) })
	}
	return p.exit()
}

func (p *process) Fate() Fate {
	if p.remote == nil {
		return Fate{}
	}
	return p.remote.getFate()
}

func (p *process) Recheck() Fate {
	if f := p.Fate(); !f.MaybeRunning() {
		return f
	}
	f, _ := p.remote.control("query")
	return f
}

func (p *process) Begun() bool { return p.remote == nil || p.remote.started() }

// traceLost 在 ssh 自己结束之后判断：命令是正常结束的，还是连接断了、命令也许还在跑。
// ssh 用 255 表示自己出错，但远端命令也可能返回 255，所以拿不准时连回去看一眼。
// msgs 是 ssh 的报错所在的输出。
func (p *process) traceLost(msgs *CapWriter) {
	r := p.remote
	if code, _ := p.exit(); code != 255 || r.getFate().State != RemoteUntracked {
		return
	}
	if !r.started() {
		r.setFate(Fate{State: RemoteNotStarted})
		return
	}
	looksLost := looksLikeConnectError(msgs.Clip(4 << 10))
	switch f, _ := r.control("query"); {
	case f.State == RemoteRunning, looksLost:
		f.Lost = true
		r.setFate(f)
	default:
		// 没有断线的迹象，也没查到它还在跑：255 就是命令自己的退出码。
		r.setFate(Fate{})
	}
}

func (p *process) Lingering() (int, bool) {
	if !p.lingering() {
		return 0, false
	}
	code, _ := p.exit()
	return code, true
}

// exit 是主进程的退出码，非零时带上原因；exited 关闭后才能调用。
func (p *process) exit() (int, error) {
	var ee *exec.ExitError
	switch {
	case p.waitErr == nil, errors.Is(p.waitErr, exec.ErrWaitDelay): // 后者是正常结束，只是 stdin 还被子进程占着
		return 0, nil
	case errors.As(p.waitErr, &ee):
		return exitCode(ee), p.waitErr
	}
	return -1, p.waitErr
}

// Signal 给整个进程组发信号。远端命令的信号发到远端；要结束它却送不到时断开连接，
// 下落见 Fate。
func (p *process) Signal(sig syscall.Signal) error {
	if p.remote != nil {
		return p.signalRemote(sig)
	}
	select {
	case <-p.done:
		return os.ErrProcessDone
	default:
	}
	if !p.lingering() {
		if syscall.Kill(-p.Pid(), sig) == nil {
			return nil
		}
		return p.cmd.Process.Signal(sig)
	}
	// 主进程已经结束，组号只要还有成员就不会被别人用；同号的进程又出现了，说明组早就空了。
	reused := !errors.Is(syscall.Kill(p.Pid(), 0), syscall.ESRCH)
	if reused || syscall.Kill(-p.Pid(), sig) != nil {
		// 占着输出的是自己另开会话的守护进程，够不着，也不用再等它。
		p.stopWaiting()
	}
	return nil
}

func (p *process) signalRemote(sig syscall.Signal) error {
	name, ok := signalNames[sig]
	if !ok {
		return fmt.Errorf("不支持向远端发送信号 %v", sig)
	}
	fatal := sig == syscall.SIGTERM || sig == syscall.SIGKILL || sig == syscall.SIGINT || sig == syscall.SIGQUIT
	select {
	case <-p.done:
		// 连接早就断了，但命令可能还在远端跑：连回去发。
		if !p.remote.getFate().MaybeRunning() {
			return os.ErrProcessDone
		}
		if f, sent := p.remote.control(name); !sent && f.State == RemoteUnknown {
			return fmt.Errorf("信号没有送到远端：%s", f.Detail)
		}
		return nil
	default:
	}
	if !p.remote.started() {
		if !fatal {
			return errors.New("命令还没有在远端开始执行，收不到信号")
		}
		p.terminate()
		return nil
	}
	f, sent := p.remote.control(name)
	switch {
	case sent:
		return nil
	case f.State == RemoteRunning:
		p.remote.setFate(Fate{}) // 连接还在，它的下落以后自然知道
		return nil
	case f.State == RemoteStopped:
		// 远端已经停了，ssh 随后自己退出；还不退就断开它。
		select {
		case <-p.done:
		case <-time.After(outputGrace):
			p.hangUp()
		}
		return nil
	case fatal:
		p.hangUp()
		return nil
	}
	return fmt.Errorf("信号没有送到远端：%s", f.Detail)
}

// stopWith 让 ctx 结束时进程也结束。
func (p *process) stopWith(ctx context.Context) {
	go func() {
		select {
		case <-p.done:
		case <-ctx.Done():
			p.terminate()
		}
	}()
}

// terminate 结束命令并等它退出。远端命令先到远端去停，再断开连接。
func (p *process) terminate() {
	switch r := p.remote; {
	case r == nil:
	case r.refuse():
		r.setFate(Fate{State: RemoteNotStarted})
	default:
		if f, _ := r.control("stop"); f.State == RemoteStopped {
			select { // 让 ssh 把最后的输出送完，自己退出
			case <-p.done:
			case <-time.After(time.Second):
			}
		}
	}
	p.hangUp()
}

// hangUp 结束本机的进程（远端命令则是断开它的 ssh）并等它退出：先 TERM，killGrace 后
// 组里还有进程就 KILL。只看主进程不够：它退了，不理 TERM 的子进程可能还在。
func (p *process) hangUp() {
	select {
	case <-p.done:
		return
	default:
	}
	if p.remote != nil || !p.lingering() {
		_ = syscall.Kill(-p.Pid(), syscall.SIGTERM)
	} else {
		_ = p.Signal(syscall.SIGTERM)
	}
	deadline := time.Now().Add(killGrace)
	select {
	case <-p.exited:
	case <-time.After(killGrace):
	}
	// settled 等到组里没有进程了，或者过了 until。
	settled := func(until time.Time) bool {
		for syscall.Kill(-p.Pid(), 0) == nil {
			if p.remote != nil || time.Now().After(until) {
				return false
			}
			time.Sleep(20 * time.Millisecond)
		}
		return true
	}
	if !settled(deadline) {
		_ = syscall.Kill(-p.Pid(), syscall.SIGKILL)
		settled(time.Now().Add(500 * time.Millisecond)) // KILL 也要一会儿才生效
	}
	<-p.exited
	select {
	case <-p.done:
	case <-time.After(200 * time.Millisecond): // 管道里剩下的读完就够，不等跑掉的子进程
		p.stopWaiting()
		<-p.done
	}
}

// runProcess 启动 cmd 并等它结束，供本机与 ssh 的 Run 共用。
//
// ctx 结束时：如果是超时且 spec.Detach 接手了进程，立即返回 Detached 结果，
// 进程继续运行；否则杀掉进程组并等它退出。
func runProcess(ctx context.Context, spec Spec, cmd *exec.Cmd, out outputs, remote *remoteProc) (Result, error) {
	start := time.Now()
	p, err := startProcess(cmd, out, remote)
	if err != nil {
		return Result{}, err
	}
	killed, lingering := false, false
	select {
	case <-p.done:
	case <-p.exited:
		// 主进程结束了就算结束；子进程还占着输出的话稍等一下，不等它跑完。
		select {
		case <-p.done:
		case <-time.After(outputGrace):
			lingering = remote == nil
			p.stopWaiting()
			<-p.done
		}
	case <-ctx.Done():
		if p.lingering() {
			lingering = true
			p.stopWaiting()
			<-p.done
			break
		}
		select {
		case <-p.done:
		// 恰好在同一时刻结束，按正常结束算。
		default:
			// 还没在远端开始的命令不转后台：那会变成"正在运行"，过一阵连上了才突然执行。
			begun := remote == nil || !remote.refuse()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) && spec.Detach != nil && begun && spec.Detach(p) {
				// 转交后台后，后续只读 combined；立即清理并关闭 stdout/stderr 的落盘分支。
				if out.stdout != nil && out.stdout != out.combined {
					out.stdout.DiscardSpill()
				}
				if out.stderr != nil && out.stderr != out.combined {
					out.stderr.DiscardSpill()
				}
				return Result{
					Stdout:    out.stdout.String(),
					Stderr:    out.stderr.String(),
					Duration:  time.Since(start),
					TimedOut:  true,
					Truncated: out.stdout.Truncated() || out.stderr.Truncated(),
					Detached:  true,
				}, nil
			}
			killed = true
			p.terminate()
		}
	}
	// 前台正常结束或被终止：备用的 combined 落盘不再需要，立即清理。
	if out.combined != nil && out.combined != out.stdout && out.combined != out.stderr {
		out.combined.DiscardSpill()
	}
	res := Result{Duration: time.Since(start), Lingering: lingering}
	if killed {
		res.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		res.Canceled = !res.TimedOut
		if res.Canceled {
			// 调用方已经走了，没人会来查落盘文件。
			out.discardAllSpills()
		}
	}
	out.collect(&res, spec)
	if remote != nil {
		if !killed {
			p.lostWhy.Do(func() { p.traceLost(out.stderr) })
		}
		res.Remote = remote.getFate()
	}
	code, err := p.exit()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return res, err
	}
	res.ExitCode = code
	return res, nil
}

// exitCode 取退出码；被信号杀死的按 shell 的惯例记成 128 加信号编号。
func exitCode(ee *exec.ExitError) int {
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ee.ExitCode()
}
