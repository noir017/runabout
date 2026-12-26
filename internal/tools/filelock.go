package tools

import (
	"context"
	"slices"
	"sync"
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
