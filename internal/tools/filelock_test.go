package tools

import (
	"context"
	"errors"
	"testing"
	"time"
)

// 排队时调用方走了就放弃，不留下锁，也不影响后面的人。
func TestFileLocksWaitHonorsContext(t *testing.T) {
	var l fileLocks
	unlock, err := l.lock(context.Background(), "local", "/b", "/a", "/b")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := l.lock(ctx, "local", "/0", "/a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("等不到锁应随 ctx 结束，得到 %v", err)
	}
	// 别的机器上的同名路径不相干。
	other, err := l.lock(context.Background(), "web1", "/a")
	if err != nil {
		t.Fatal(err)
	}
	other()
	unlock()
	if len(l.m) != 0 {
		t.Errorf("全部释放后不该留下记录: %d 条", len(l.m))
	}
}
