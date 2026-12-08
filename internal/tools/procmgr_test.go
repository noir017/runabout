package tools

import (
	"strings"
	"testing"
	"time"
)

// testProc 造一个不对应真实进程的后台记录，只用来测登记与查找。
func testProc(id string) *Proc {
	return &Proc{ID: id, Command: "sleep " + id, Started: time.Now(),
		out: newCapWriter(1 << 10), done: make(chan struct{})}
}

// finishAt 把记录标成已结束，并把结束时间改成指定时刻。
func finishAt(p *Proc, ended time.Time) {
	p.markDone(0, nil)
	p.mu.Lock()
	p.ended = ended
	p.mu.Unlock()
}

// 上限只按运行中的进程算：刚结束的记录不能占着名额让新进程起不来。
func TestProcManagerLimitCountsRunningOnly(t *testing.T) {
	m := NewProcManager(3)
	a, b, c := testProc("a"), testProc("b"), testProc("c")
	for _, p := range []*Proc{a, b, c} {
		if err := m.Add(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Add(testProc("d")); err == nil || !strings.Contains(err.Error(), "都还在运行") {
		t.Fatalf("3 个都在运行时应拒绝第 4 个，得到 %v", err)
	}

	// b 先结束、a 后结束，都在 30 分钟以内。
	now := time.Now()
	finishAt(b, now.Add(-2*time.Minute))
	finishAt(a, now.Add(-time.Minute))
	if err := m.Add(testProc("d")); err != nil {
		t.Fatalf("有已结束的记录时应回收它给新进程让位: %v", err)
	}
	if _, ok := m.Get("b"); ok {
		t.Error("应先回收最早结束的 b")
	}
	if _, ok := m.Get("a"); !ok {
		t.Error("a 结束得晚，这次不该被回收")
	}
	if err := m.Add(testProc("e")); err != nil {
		t.Fatalf("还有已结束的 a 可回收: %v", err)
	}
	if _, ok := m.Get("a"); ok {
		t.Error("第二次应回收 a")
	}
	if err := m.Add(testProc("f")); err == nil {
		t.Fatal("c、d、e 都在运行，应拒绝")
	}
	if got := len(m.List()); got != 3 {
		t.Errorf("表里应正好 3 条，得到 %d", got)
	}
}
