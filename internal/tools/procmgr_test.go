package tools

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/mcp"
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
	if _, ok := m.Get(b.ID); ok {
		t.Error("应先回收最早结束的 b")
	}
	if _, ok := m.Get(a.ID); !ok {
		t.Error("a 结束得晚，这次不该被回收")
	}
	if err := m.Add(testProc("e")); err != nil {
		t.Fatalf("还有已结束的 a 可回收: %v", err)
	}
	if _, ok := m.Get(a.ID); ok {
		t.Error("第二次应回收 a")
	}
	if err := m.Add(testProc("f")); err == nil {
		t.Fatal("c、d、e 都在运行，应拒绝")
	}
	if got := len(m.List()); got != 3 {
		t.Errorf("表里应正好 3 条，得到 %d", got)
	}
}

// 进程 id 是 8 位十六进制；查找时精确匹配优先，其次唯一前缀，找不到时列出所有进程。
func TestProcManagerShortIDAndFind(t *testing.T) {
	m := NewProcManager(16)
	idRE := regexp.MustCompile(`^[0-9a-f]{8}$`)
	seen := map[string]bool{}
	var procs []*Proc
	for i := 0; i < 16; i++ {
		p := testProc("x")
		if err := m.Add(p); err != nil {
			t.Fatal(err)
		}
		if !idRE.MatchString(p.ID) {
			t.Fatalf("id 应为 8 位十六进制，得到 %q", p.ID)
		}
		if seen[p.ID] {
			t.Fatalf("id 重复: %s", p.ID)
		}
		seen[p.ID] = true
		procs = append(procs, p)
	}
	first := procs[0]
	if got, err := m.Find(mcp.Principal{}, " "+strings.ToUpper(first.ID)+"\n"); err != nil || got != first {
		t.Fatalf("完整 id（带空白、大写）应精确命中: %v", err)
	}

	// 构造确定的前缀关系：ab12cd34 与 ab12ffff 共享前缀 ab12。
	m2 := NewProcManager(4)
	p1, p2 := testProc("1"), testProc("2")
	p1.Label = "构建"
	m2.procs["ab12cd34"], p1.ID = p1, "ab12cd34"
	m2.procs["ab12ffff"], p2.ID = p2, "ab12ffff"
	if got, err := m2.Find(mcp.Principal{}, "ab12c"); err != nil || got != p1 {
		t.Fatalf("唯一前缀应命中: %v", err)
	}
	if _, err := m2.Find(mcp.Principal{}, "ab12"); err == nil || !strings.Contains(err.Error(), "多个") ||
		!strings.Contains(err.Error(), "ab12cd34") || !strings.Contains(err.Error(), "ab12ffff") {
		t.Fatalf("前缀有歧义时应列出候选: %v", err)
	}
	// 模型把 id 抄成了一长串：找不到，但要把现有进程列出来。
	_, err := m2.Find(mcp.Principal{}, "ab12cd34-9f8e7d6c5b4a39281706f5e4d3c2b1a0")
	if err == nil || !strings.Contains(err.Error(), "ab12cd34") || !strings.Contains(err.Error(), "构建") {
		t.Fatalf("找不到时应列出当前所有进程: %v", err)
	}
	if _, err := m2.Find(mcp.Principal{}, ""); err == nil {
		t.Fatal("空 id 不能当前缀匹配")
	}
	if _, err := NewProcManager(4).Find(mcp.Principal{}, "deadbeef"); err == nil || !strings.Contains(err.Error(), "没有任何后台进程") {
		t.Fatalf("表空时应说明没有后台进程: %v", err)
	}
}

// only_new 的等待：有了新输出并稳定下来就返回，输出不停时最多攒 newOutputMaxHold，
// 已经读过的输出不算新输出，没有新输出就等满。
func TestProcWaitNewReturnsOnFreshOutput(t *testing.T) {
	q, h, poll := newOutputQuiet, newOutputMaxHold, newOutputPoll
	newOutputQuiet, newOutputMaxHold, newOutputPoll = 200*time.Millisecond, 600*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { newOutputQuiet, newOutputMaxHold, newOutputPoll = q, h, poll })

	elapsed := func(f func()) time.Duration {
		start := time.Now()
		f()
		return time.Since(start)
	}

	p := testProc("idle")
	if d := elapsed(func() { p.WaitNew(context.Background(), 400*time.Millisecond) }); d < 400*time.Millisecond {
		t.Errorf("没有新输出应等满，只等了 %s", d)
	}

	burst := testProc("burst")
	time.AfterFunc(100*time.Millisecond, func() { burst.out.Write([]byte("一段输出\n")) })
	if d := elapsed(func() { burst.WaitNew(context.Background(), 5*time.Second) }); d < 300*time.Millisecond || d > 2*time.Second {
		t.Errorf("有新输出后应在安静期过后返回，用了 %s", d)
	}
	if got := burst.TakeNew(); got != "一段输出\n" {
		t.Errorf("应读到新输出，得到 %q", got)
	}
	// 上面已经读走了，不再算新输出。
	if d := elapsed(func() { burst.WaitNew(context.Background(), 400*time.Millisecond) }); d < 400*time.Millisecond {
		t.Errorf("已读过的输出不应触发提前返回，只等了 %s", d)
	}

	// 每段用自己的变量：后台写入的协程要是捕获共用的 p，p 换成下一段的对象时就会数据竞争。
	chatty := testProc("chatty")
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				chatty.out.Write([]byte("x"))
			}
		}
	}()
	if d := elapsed(func() { chatty.WaitNew(context.Background(), 5*time.Second) }); d > 2*time.Second {
		t.Errorf("输出不停时最多攒 newOutputMaxHold 就该返回，用了 %s", d)
	}

	done := testProc("done")
	time.AfterFunc(50*time.Millisecond, func() { done.markDone(0, nil) })
	if d := elapsed(func() { done.WaitNew(context.Background(), 5*time.Second) }); d > time.Second {
		t.Errorf("进程结束应立即返回，用了 %s", d)
	}
}

// 只许用 boxa 的凭据看不到、读不到、也杀不掉 boxb 上的后台任务，
// 而且无权的 id 与不存在的 id 得到同样的话，不泄露它存在。
func TestShellProcsScopedToAllowedTargets(t *testing.T) {
	d, _ := newTestDeps(t)
	d.Procs = NewProcManager(8)
	onA, onA2, onB := testProc("a"), testProc("a2"), testProc("b")
	onA.Target, onA2.Target, onB.Target = "boxa", "boxa", "boxb"
	onA.Command, onB.Command = "make on-a", "secret-job on-b"
	for id, p := range map[string]*Proc{"aa110000": onA, "aa220000": onA2, "aa330000": onB} {
		p.ID, d.Procs.procs[id] = id, p
	}
	onB.out.Write([]byte("boxb 的输出"))

	callAs := func(h mcp.Handler, p mcp.Principal, args string) (string, bool) {
		t.Helper()
		res, err := h.Call(&mcp.CallContext{Ctx: context.Background(), Principal: p}, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return res.Content[0].Text, res.IsError
	}
	limited := mcp.Principal{Subject: "x", AllowedTargets: []string{"boxa"}}
	out, kill, list := &shellOutputTool{d: d}, &shellKillTool{d: d}, &shellListTool{d: d}

	for _, h := range []mcp.Handler{out, kill} {
		name := h.Definition().Name
		denied, isErr := callAs(h, limited, `{"process_id":"aa330000"}`)
		if !isErr {
			t.Fatalf("%s 不该碰到 boxb 的任务: %s", name, denied)
		}
		missing, _ := callAs(h, limited, `{"process_id":"ffffffff"}`)
		if strings.ReplaceAll(denied, "aa330000", "ID") != strings.ReplaceAll(missing, "ffffffff", "ID") {
			t.Errorf("%s 对无权的 id 与不存在的 id 应说同样的话:\n%s\n%s", name, denied, missing)
		}
		ambiguous, isErr := callAs(h, limited, `{"process_id":"aa"}`)
		if !isErr || !strings.Contains(ambiguous, "多个") {
			t.Errorf("%s 前缀有歧义应报错: %s", name, ambiguous)
		}
		for _, text := range []string{denied, missing, ambiguous} {
			if strings.Contains(text, "secret-job") || !strings.Contains(text, "make on-a") {
				t.Errorf("%s 只该列出 boxa 的任务: %s", name, text)
			}
		}
	}
	if text, _ := callAs(list, limited, `{}`); strings.Contains(text, "secret-job") || !strings.Contains(text, "make on-a") {
		t.Errorf("shell_list 只该列出 boxa 的任务: %s", text)
	}
	// 前缀在看得见的范围内唯一就算命中。
	if text, isErr := callAs(out, limited, `{"process_id":"aa1"}`); isErr {
		t.Errorf("同一白名单内应照常能读: %s", text)
	}
	// 一台都看不到时，与表空说同样的话。
	other := mcp.Principal{Subject: "y", AllowedTargets: []string{"boxc"}}
	if text, _ := callAs(out, other, `{"process_id":"aa330000"}`); !strings.Contains(text, "没有任何后台进程") {
		t.Errorf("看不到任何任务时应说没有后台进程: %s", text)
	}
	// 不受限的凭据照旧。
	if text, isErr := callAs(out, mcp.Principal{Subject: "z"}, `{"process_id":"aa330000"}`); isErr || !strings.Contains(text, "boxb 的输出") {
		t.Errorf("不受限的凭据应能读: %s", text)
	}
}
