package tools

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/noir017/runabout/internal/fleet"
)

// Proc 是一个后台运行的 shell 进程。
//
// HTTP 请求有超时，长任务（编译、迁移、压测）不能占着一次工具调用不放，
// 所以 shell 支持丢到后台，再用 shell_output / shell_kill 观察和收尾。
// 前台命令超时后也会转成 Proc 继续跑（HandedOff 为 true）。
type Proc struct {
	ID      string
	Target  string
	Label   string
	Command string
	Workdir string
	Started time.Time
	// HandedOff 表示这是前台超时后转过来的进程。
	HandedOff bool

	proc fleet.Process
	out  *capWriter
	done chan struct{}

	mu         sync.Mutex
	cursor     int // shell_output 已读到的绝对字节偏移，受 mu 保护
	finished   bool
	ended      time.Time
	exitCode   int
	runErr     error
	stopReason string // 由 runabout 主动结束时的原因
}

// ProcManager 管理后台进程集合。
type ProcManager struct {
	max int

	mu    sync.Mutex
	procs map[string]*Proc
}

func NewProcManager(max int) *ProcManager {
	if max <= 0 {
		max = 16
	}
	return &ProcManager{max: max, procs: map[string]*Proc{}}
}

// Add 登记一个新进程并给它分配 id。上限只按运行中的进程算：表满时先回收已结束的记录
// （最早结束的先回收），全都还在运行才报错。
func (m *ProcManager) Add(p *Proc) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for len(m.procs) >= m.max {
		id := m.earliestFinishedLocked()
		if id == "" {
			return fmt.Errorf("后台进程已达上限：%d 个都还在运行，请先用 shell_kill 结束一些，或等它们跑完", m.max)
		}
		delete(m.procs, id)
	}
	p.ID = m.newIDLocked()
	m.procs[p.ID] = p
	return nil
}

// newIDLocked 生成一个表里没有的 8 位十六进制 id。id 要让模型原样抄回来，
// 越短越不容易抄错；同时存在的进程只有十几个，32 位随机数撞上了重抽即可。
func (m *ProcManager) newIDLocked() string {
	b := make([]byte, 4)
	for {
		if _, err := rand.Read(b); err != nil {
			panic("procmgr: 系统随机源不可用: " + err.Error())
		}
		id := hex.EncodeToString(b)
		if _, dup := m.procs[id]; !dup {
			return id
		}
	}
}

// earliestFinishedLocked 返回最早结束的进程 id；没有已结束的返回空。
func (m *ProcManager) earliestFinishedLocked() string {
	var (
		victim string
		oldest time.Time
	)
	for id, p := range m.procs {
		running, _, _, ended := p.Status()
		if running {
			continue
		}
		if victim == "" || ended.Before(oldest) {
			victim, oldest = id, ended
		}
	}
	return victim
}

func (m *ProcManager) Get(id string) (*Proc, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.procs[id]
	return p, ok
}

// Find 按模型给的 id 查进程：先精确匹配，再按唯一前缀匹配。找不到或前缀有歧义时，
// 错误里列出当前所有进程，模型抄错了 id 也能直接从里面挑。
func (m *ProcManager) Find(id string) (*Proc, error) {
	key := strings.ToLower(strings.TrimSpace(id))
	if p, ok := m.Get(key); ok {
		return p, nil
	}
	procs := m.List()
	var matched []*Proc
	if key != "" {
		for _, p := range procs {
			if strings.HasPrefix(p.ID, key) {
				matched = append(matched, p)
			}
		}
	}
	switch {
	case len(matched) == 1:
		return matched[0], nil
	case len(matched) > 1:
		return nil, fmt.Errorf("进程 id 前缀 %q 对应多个后台进程，请写完整 id：\n%s", id, describeProcs(matched))
	case len(procs) == 0:
		return nil, fmt.Errorf("找不到后台进程 %q：当前没有任何后台进程（可能已被回收或服务重启过）", id)
	default:
		return nil, fmt.Errorf("找不到后台进程 %q。当前的后台进程：\n%s", id, describeProcs(procs))
	}
}

// describeProcs 每个进程一行：id、状态、备注名与命令摘要。
func describeProcs(procs []*Proc) string {
	var sb strings.Builder
	for _, p := range procs {
		running, code, _, _ := p.Status()
		state := "running"
		if !running {
			state = fmt.Sprintf("exited(%d)", code)
		}
		label := ""
		if p.Label != "" {
			label = " [" + p.Label + "]"
		}
		fmt.Fprintf(&sb, "· %s  %s%s  %s\n", p.ID, state, label, truncate(p.Command, 80))
	}
	return strings.TrimRight(sb.String(), "\n")
}

// List 返回按启动时间倒序排列的进程。
func (m *ProcManager) List() []*Proc {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Proc, 0, len(m.procs))
	for _, p := range m.procs {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.After(out[j].Started) })
	return out
}

func (m *ProcManager) Remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.procs, id)
}

// KillAll 在服务退出时结束所有后台进程。
func (m *ProcManager) KillAll() {
	for _, p := range m.List() {
		_ = p.Signal(syscall.SIGTERM)
	}
}

// Running 报告进程是否仍在运行。
func (p *Proc) Running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.finished
}

// Status 返回状态快照。
func (p *Proc) Status() (running bool, exitCode int, runErr error, ended time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.finished, p.exitCode, p.runErr, p.ended
}

// markDone 记录退出状态。
func (p *Proc) markDone(exitCode int, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finished = true
	p.ended = time.Now()
	p.exitCode = exitCode
	p.runErr = err
	if p.stopReason != "" {
		if err != nil {
			p.runErr = fmt.Errorf("%s（%v）", p.stopReason, err)
		} else {
			p.runErr = errors.New(p.stopReason)
		}
	}
	close(p.done)
}

// watch 在后台等进程结束并记下退出状态，之后调用 cleanup（可为 nil）。
// limit > 0 时，进程从现在起运行满 limit 还没结束就结束它。
func (p *Proc) watch(log *slog.Logger, limit time.Duration, cleanup func()) {
	if limit > 0 {
		go p.stopAfter(limit, fmt.Sprintf("运行总时长到达上限 %s，已被结束", (time.Since(p.Started)+limit).Round(time.Second)))
	}
	go func() {
		if cleanup != nil {
			defer cleanup()
		}
		code, err := p.proc.Wait()
		p.markDone(code, err)
		log.Info("后台任务结束", "id", p.ID, "target", p.Target, "exit", code, "dur", time.Since(p.Started))
	}()
}

// stopAfter 等 d 之后进程还在就先 TERM、5 秒后仍未退出再 KILL 整个进程组。
func (p *Proc) stopAfter(d time.Duration, reason string) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-p.done:
		return
	case <-timer.C:
	}
	p.mu.Lock()
	p.stopReason = reason
	p.mu.Unlock()
	_ = p.Signal(syscall.SIGTERM)
	if !p.Wait(5 * time.Second) {
		_ = p.Signal(syscall.SIGKILL)
	}
}

// Output 返回全部已捕获输出。
func (p *Proc) Output() string { return p.out.String() }

// TakeNew 返回自上次 TakeNew 以来新增的输出，并推进游标。
// 游标是 capWriter 的绝对写入偏移，不是快照字符串的下标：输出被截断后，
// 省略标记和 tail 的位置都会变化，字符串下标会指向错误的字节，导致漏输出。
// 快照与游标必须在同一把锁内：否则并发时旧快照会让游标回退，重复交付输出。
func (p *Proc) TakeNew() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out, _, next := p.out.Since(p.cursor)
	p.cursor = next
	return out
}

// Signal 给整个进程组发信号：后台任务常常自己再拉子进程，只杀父进程会留孤儿。
func (p *Proc) Signal(sig syscall.Signal) error {
	if p.proc == nil {
		return fmt.Errorf("进程尚未启动")
	}
	return p.proc.Signal(sig)
}

// Wait 等待进程结束或超时。
func (p *Proc) Wait(timeout time.Duration) bool {
	select {
	case <-p.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// WaitNew 的去抖参数：有了未读输出且 newOutputQuiet 内没再增加就返回；输出一直不停时，
// 从发现未读输出起最多再等 newOutputMaxHold，免得刷屏的进程把 wait_ms 等满。
var (
	newOutputQuiet   = time.Second
	newOutputMaxHold = 5 * time.Second
	newOutputPoll    = 100 * time.Millisecond
)

// WaitNew 是 only_new 读取前的等待：进程结束、有了未读的新输出并稳定下来、
// 或 timeout 到期，先到先返回。agent 常用很长的 wait_ms 轮询，有输出就该尽快交给它。
func (p *Proc) WaitNew(timeout time.Duration) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(newOutputPoll)
	defer tick.Stop()
	last, lastGrow := p.out.Total(), time.Now()
	var pendingSince time.Time
	for {
		select {
		case <-p.done:
			return
		case <-deadline.C:
			return
		case now := <-tick.C:
			total := p.out.Total()
			if total != last {
				last, lastGrow = total, now
			}
			if total <= p.readCursor() {
				pendingSince = time.Time{}
				continue
			}
			if pendingSince.IsZero() {
				pendingSince = now
			}
			if now.Sub(lastGrow) >= newOutputQuiet || now.Sub(pendingSince) >= newOutputMaxHold {
				return
			}
		}
	}
}

// readCursor 返回 only_new 已读到的绝对偏移。
func (p *Proc) readCursor() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cursor
}
