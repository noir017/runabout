package fleet

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"
)

// outputs 是一个进程的输出收集器。
type outputs struct {
	stdout, stderr *CapWriter
	// combined 是 stdout 与 stderr 按到达顺序合并的一份，Process.Out 返回它。
	// 合并模式下三者是同一个收集器；分开收集时只有可能中途转后台（Spec.Detach）
	// 才另外维护一份，否则为 nil，免得读大文件时白白多占一份内存。
	combined *CapWriter
}

// attachOutputs 给 cmd 接上输出收集器。
func attachOutputs(cmd *exec.Cmd, spec Spec, merge bool) outputs {
	limit := spec.MaxOutputBytes
	if merge {
		out := newCapWriter(limit, spec.Binary, spec.Spill)
		cmd.Stdout, cmd.Stderr = out, out
		return outputs{stdout: out, stderr: out, combined: out}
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
	cmd.Stdout, cmd.Stderr = o.stdout, o.stderr
	if spec.Detach != nil {
		o.combined = newCapWriter(limit, spec.Binary, spec.Spill)
		cmd.Stdout = teeWriter{o.stdout, o.combined}
		cmd.Stderr = teeWriter{o.stderr, o.combined}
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
type process struct {
	cmd  *exec.Cmd
	out  outputs
	stop context.CancelFunc // 取消进程的 context，触发 cmd.Cancel 杀进程组

	done    chan struct{}
	waitErr error // done 关闭后只读
}

// startProcess 启动 cmd。cmd 必须由 ctx 构造，stop 取消它。
func startProcess(cmd *exec.Cmd, out outputs, stop context.CancelFunc) (*process, error) {
	cmd.Cancel = func() error { return killGroup(cmd) }
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Start(); err != nil {
		out.close()
		stop()
		return nil, err
	}
	p := &process{cmd: cmd, out: out, stop: stop, done: make(chan struct{})}
	go func() {
		p.waitErr = cmd.Wait()
		p.out.close()
		close(p.done)
		stop()
	}()
	return p, nil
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
	err := p.waitErr
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return exitCode(ee), err
	}
	return -1, err
}

func (p *process) Signal(sig syscall.Signal) error {
	if p.cmd.Process == nil {
		return fmt.Errorf("进程尚未启动")
	}
	if err := syscall.Kill(-p.cmd.Process.Pid, sig); err != nil {
		return p.cmd.Process.Signal(sig)
	}
	return nil
}

// runProcess 启动 cmd 并等它结束，供本机与 ssh 的 Run 共用。cmd 必须由一个
// 不随 ctx 结束的 context 构造（stop 取消它）：进程中途交出去以后，本次调用
// 的 ctx 结束不能把它带走。
//
// ctx 结束时：如果是超时且 spec.Detach 接手了进程，立即返回 Detached 结果，
// 进程继续运行；否则杀掉进程组并等它退出。
func runProcess(ctx context.Context, spec Spec, cmd *exec.Cmd, out outputs, stop context.CancelFunc) (Result, error) {
	start := time.Now()
	p, err := startProcess(cmd, out, stop)
	if err != nil {
		return Result{}, err
	}
	killed := false
	select {
	case <-p.done:
	case <-ctx.Done():
		select {
		case <-p.done:
		// 恰好在同一时刻结束，按正常结束算。
		default:
			if errors.Is(ctx.Err(), context.DeadlineExceeded) && spec.Detach != nil && spec.Detach(p) {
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
			p.stop()
			<-p.done
		}
	}
	// 前台正常结束或被终止：备用的 combined 落盘不再需要，立即清理。
	if out.combined != nil && out.combined != out.stdout && out.combined != out.stderr {
		out.combined.DiscardSpill()
	}
	res := Result{Duration: time.Since(start)}
	if killed {
		res.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		res.Canceled = !res.TimedOut
		if res.Canceled {
			// 调用方已经走了，没人会来查落盘文件。
			out.discardAllSpills()
		}
	}
	out.collect(&res, spec)
	if p.waitErr == nil {
		return res, nil
	}
	var ee *exec.ExitError
	switch {
	case errors.As(p.waitErr, &ee):
		res.ExitCode = exitCode(ee)
	case killed:
		// Cancel 没来得及生效时 Wait 直接返回 context 错误，按超时处理。
		res.ExitCode = 124
	default:
		return res, p.waitErr
	}
	return res, nil
}

func killGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	return nil
}

func exitCode(ee *exec.ExitError) int {
	code := ee.ExitCode()
	if code < 0 {
		return 128
	}
	return code
}
