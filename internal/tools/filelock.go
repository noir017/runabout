package tools

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/noir017/runabout/internal/mcp"
)

// fileLocks 让同一台机器上同一个文件的改动排队：从读内容到写回都在同一把锁里，
// 同时发来的几个 edit / apply_patch 才不会各改各的、最后只留下一份。零值可用。
type fileLocks struct {
	mu sync.Mutex
	m  map[fileKey]*fileLock
}

// fileKey 是一把锁的身份。path 要先解开软链，同一个文件的不同写法才落在同一把锁上。
type fileKey struct{ target, path string }

type fileLock struct {
	held chan struct{} // 容量 1，放得进去就是拿到了锁
	refs int           // 持有和等待的总数，归零就从表里删掉
}

// lockFiles 在读内容、写回之前排队。最多等 tools.shell.default_timeout，和远端每一步的时限一样：
// 机器卡住时排在前面的要到点才放开，后面的不能一个接一个地等下去。没排到时返回给调用方的说明。
func (d *Deps) lockFiles(cc *mcp.CallContext, target targetInfo, paths ...string) (func(), *mcp.CallToolResult) {
	limit := cmp.Or(d.Cfg.Tools.Shell.DefaultTimeout, 2*time.Minute)
	ctx, cancel := context.WithTimeout(cc.Ctx, limit)
	defer cancel()
	unlock, err := d.files.lock(ctx, target.name, paths...)
	if err == nil {
		return unlock, nil
	}
	if res := stoppedUntouched(cc, target); res != nil {
		return nil, res
	}
	return nil, mcp.ToolError("%s等了 %s，前一个改同一文件的调用还没做完，这次没有改动任何文件。先看看机器或磁盘是不是卡住了，再重试。",
		label(target), limit)
}

// stoppedUntouched 在调用还没动手写就被叫停时返回给调用方的说明，没被叫停返回 nil。
// 不自己说明的话，分发层会按最坏情况写"可能已经生效"。
func stoppedUntouched(cc *mcp.CallContext, target targetInfo) *mcp.CallToolResult {
	cause := mcp.StopCause(cc.Ctx)
	if cause == nil {
		return nil
	}
	res := mcp.ToolError("%s%s，没有改动任何文件。", label(target), cause)
	res.Audit = &mcp.CallAudit{}
	res.Audit.MarkStopped(cause)
	return res
}

// lock 锁住 target 上的全部 paths，返回解锁函数。多个文件按路径排序后依次加锁，
// 两个补丁以不同顺序涉及同一批文件时不会互相等死。等待期间 ctx 结束则放弃。
func (l *fileLocks) lock(ctx context.Context, target string, paths ...string) (func(), error) {
	paths = slices.Clone(paths)
	slices.Sort(paths)
	paths = slices.Compact(paths)
	var got []fileKey
	unlock := func() {
		for _, k := range got {
			l.release(k, true)
		}
	}
	for _, p := range paths {
		k := fileKey{target, p}
		if err := l.acquire(ctx, k); err != nil {
			unlock()
			return nil, err
		}
		got = append(got, k)
	}
	return unlock, nil
}

func (l *fileLocks) acquire(ctx context.Context, k fileKey) error {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[fileKey]*fileLock{}
	}
	f := l.m[k]
	if f == nil {
		f = &fileLock{held: make(chan struct{}, 1)}
		l.m[k] = f
	}
	f.refs++
	l.mu.Unlock()
	select {
	case f.held <- struct{}{}:
		return nil
	case <-ctx.Done():
		l.release(k, false)
		return ctx.Err()
	}
}

func (l *fileLocks) release(k fileKey, held bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.m[k]
	if held {
		<-f.held
	}
	if f.refs--; f.refs == 0 {
		delete(l.m, k)
	}
}
