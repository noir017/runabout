package app_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/app"
	"github.com/noir017/runabout/internal/fleettest"
)

// 测试二进制自己扮演 runabout：停机、强杀要对着一个真进程发信号才测得出来。
func TestMain(m *testing.M) {
	if cfg := os.Getenv("RB_APP_HELPER_CONFIG"); cfg != "" {
		if err := app.Run(cfg); err != nil {
			fmt.Fprintln(os.Stderr, "错误:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// service 是一个跑在子进程里的 runabout，关掉鉴权，数据目录可以跨重启复用。
type service struct {
	t     *testing.T
	dir   string
	base  string
	cmd   *exec.Cmd
	exit  chan error
	extra string // 追加到配置文件的内容
}

func newService(t *testing.T, extra string) *service {
	t.Helper()
	t.Parallel() // 每个用例一个子进程、一个数据目录，互不相干
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	s := &service{t: t, dir: t.TempDir(), base: "http://" + addr, extra: extra}
	conf := fmt.Sprintf("server:\n  listen: %q\n  base_url: %q\n  data_dir: %q\nauth:\n  enabled: false\ntools:\n  shell:\n    default_workdir: %q\n%s",
		addr, s.base, filepath.Join(s.dir, "data"), s.dir, extra)
	if err := os.WriteFile(filepath.Join(s.dir, "config.yaml"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.stop(syscall.SIGKILL) })
	s.start()
	return s
}

func (s *service) start() {
	s.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		s.t.Fatal(err)
	}
	s.cmd = exec.Command(exe)
	s.cmd.Env = append(os.Environ(), "RB_APP_HELPER_CONFIG="+filepath.Join(s.dir, "config.yaml"), "HOME="+s.dir)
	s.cmd.Stderr = &lockedBuffer{}
	if err := s.cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.exit = make(chan error, 1)
	go func(c *exec.Cmd, ch chan error) { ch <- c.Wait() }(s.cmd, s.exit)
	waitFor(s.t, "服务启动", func() bool {
		resp, err := http.Get(s.base + "/healthz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return true
	})
}

// stop 发信号并等进程退出，返回退出码和用时；没在跑时什么都不做。
func (s *service) stop(sig syscall.Signal) (int, time.Duration) {
	if s.cmd == nil {
		return 0, 0
	}
	begin := time.Now()
	_ = s.cmd.Process.Signal(sig)
	select {
	case <-s.exit:
	case <-time.After(20 * time.Second):
		_ = s.cmd.Process.Kill()
		s.t.Errorf("进程 20 秒没退出:\n%s", s.cmd.Stderr)
	}
	code := s.cmd.ProcessState.ExitCode()
	s.cmd = nil
	return code, time.Since(begin)
}

// post 发一条 JSON-RPC，session 为空就不带会话头；返回响应体（SSE 时是整个流）。
func (s *service) post(session, body string) (string, error) {
	req, _ := http.NewRequest(http.MethodPost, s.base+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return string(raw), err
}

func toolCallBody(id int, tool string, args map[string]any) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args}})
	return string(b)
}

type reply struct {
	body string
	err  error
}

// callAsync 在后台调一次工具，结果从返回的 channel 取。
func (s *service) callAsync(session string, id int, tool string, args map[string]any) <-chan reply {
	ch := make(chan reply, 1)
	go func() {
		body, err := s.post(session, toolCallBody(id, tool, args))
		ch <- reply{body, err}
	}()
	return ch
}

// audit 读回审计文件里某类事件的全部记录，每一行都必须能解析。
func (s *service) audit(event string) []map[string]any {
	s.t.Helper()
	raw, err := os.ReadFile(filepath.Join(s.dir, "data", "audit.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		s.t.Fatal(err)
	}
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var rec map[string]any
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			s.t.Fatalf("审计里有解析不了的行 %q: %v", sc.Text(), err)
		}
		if rec["event"] == event {
			out = append(out, rec)
		}
	}
	return out
}

// job 返回一条先写下自己进程号、睡一会儿再留下痕迹的命令，以及等它跑起来、查它还在不在的函数。
func (s *service) job(name string, seconds int) (cmd string, started func(), alive func() bool, mark string) {
	pidFile, mark := filepath.Join(s.dir, name+".pid"), filepath.Join(s.dir, name+".mark")
	pid := func() int {
		raw, _ := os.ReadFile(pidFile)
		n, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		return n
	}
	s.t.Cleanup(func() {
		if n := pid(); n > 1 {
			_ = syscall.Kill(-n, syscall.SIGKILL)
		}
	})
	return fmt.Sprintf("echo $$ > %s; sleep %d; touch %s", pidFile, seconds, mark),
		func() { s.t.Helper(); waitFor(s.t, name+" 跑起来", func() bool { return pid() > 1 }) },
		func() bool { return syscall.Kill(-pid(), 0) == nil },
		mark
}

// dead 等进程组消失；子进程可能晚一点才被 init 回收，所以留 3 秒。
func dead(alive func() bool) bool {
	for deadline := time.Now().Add(3 * time.Second); alive(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("等不到：%s", what)
		}
	}
}

// 停机时开着下行流、跑着命令：很快以 0 退出，命令被终止，客户端收到说明，每次调用一条审计。
func TestShutdownStopsRunningCalls(t *testing.T) {
	s := newService(t, "")

	req, _ := http.NewRequest(http.MethodGet, s.base+"/mcp", nil)
	req.Header.Set("Accept", "text/event-stream")
	stream, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()

	cmdA, startedA, aliveA, markA := s.job("a", 60)
	cmdB, startedB, aliveB, markB := s.job("b", 60)
	a := s.callAsync("", 1, "shell", map[string]any{"command": cmdA})
	b := s.callAsync("", 1, "shell", map[string]any{"command": cmdB})
	startedA()
	startedB()
	if n := len(s.audit("tool_call")); n != 0 {
		t.Fatalf("没结束的调用不该有 tool_call，得到 %d 条", n)
	}

	code, took := s.stop(syscall.SIGTERM)
	if code != 0 || took > 6*time.Second {
		t.Errorf("应很快以 0 退出，实际退出码 %d，用时 %s", code, took)
	}
	for name, ch := range map[string]<-chan reply{"a": a, "b": b} {
		if r := <-ch; r.err != nil || !strings.Contains(r.body, "停机或重启") {
			t.Errorf("%s 的客户端应收到停机说明，得到 %q, %v", name, r.body, r.err)
		}
	}
	if !dead(aliveA) || !dead(aliveB) || exists(markA) || exists(markB) {
		t.Error("命令应随停机终止，没有残留进程")
	}
	recs := s.audit("tool_call")
	if len(recs) != 2 {
		t.Fatalf("两次调用应各有一条审计，得到 %d 条: %v", len(recs), recs)
	}
	for _, r := range recs {
		if r["shutdown"] != true || r["client_gone"] != nil || r["is_error"] != true {
			t.Errorf("应标成停机终止，而不是客户端断开: %v", r)
		}
	}

	// 正常停过的调用，重启后不会再补一条。
	s.start()
	if n := len(s.audit("tool_call")); n != 2 {
		t.Errorf("重启后应还是 2 条，得到 %d 条", n)
	}
}

// 正在 shell_output 里等输出的调用，停机时不能把 wait_ms 等满。
func TestShutdownInterruptsWaitingForOutput(t *testing.T) {
	s := newService(t, "")
	cmd, started, alive, _ := s.job("bg", 60)
	cmd = "trap '' TERM; " + cmd // 不理会 TERM 的也不能留下
	out, err := s.post("", toolCallBody(1, "shell", map[string]any{"command": cmd, "run_in_background": true}))
	if err != nil {
		t.Fatal(err)
	}
	started()
	id := regexp.MustCompile(`"process_id":"([0-9a-f]+)"`).FindStringSubmatch(out)
	if id == nil {
		t.Fatalf("没有进程 id: %s", out)
	}
	waiting := s.callAsync("", 2, "shell_output", map[string]any{"process_id": id[1], "wait_ms": 60000})
	time.Sleep(300 * time.Millisecond)
	if code, took := s.stop(syscall.SIGTERM); code != 0 || took > 6*time.Second {
		t.Errorf("应很快以 0 退出，实际退出码 %d，用时 %s", code, took)
	}
	if r := <-waiting; !strings.Contains(r.body, "可以重试") {
		t.Errorf("只读调用应说可以重试: %q, %v", r.body, r.err)
	}
	if !dead(alive) {
		t.Error("后台任务应随服务结束")
	}
}

// 被强杀时来不及写审计：下次启动补一条，写明可能还在执行；再重启也不会重复补。
func TestKilledServiceBackfillsAudit(t *testing.T) {
	s := newService(t, "")
	if _, err := s.post("", toolCallBody(1, "shell", map[string]any{"command": "echo done"})); err != nil {
		t.Fatal(err)
	}
	cmd, started, _, _ := s.job("orphan", 60)
	call := s.callAsync("", 2, "shell", map[string]any{"command": cmd})
	started()
	s.stop(syscall.SIGKILL)
	<-call

	for round := 1; round <= 2; round++ {
		s.start()
		recs := s.audit("tool_call")
		if len(recs) != 2 {
			t.Fatalf("第 %d 次重启后应共 2 条（一条正常、一条补的），得到 %d 条: %v", round, len(recs), recs)
		}
		got := recs[1]
		if got["interrupted"] != true || got["is_error"] != true || got["exit_code"] != nil ||
			!strings.Contains(fmt.Sprint(got["message"]), "可能还在执行") {
			t.Errorf("补的记录应标 interrupted 并写明可能还在执行: %v", got)
		}
		if args, _ := json.Marshal(got["args"]); !strings.Contains(string(args), "orphan.mark") {
			t.Errorf("补的记录应带原来的参数: %v", got)
		}
		if got["started_at"] == nil || got["tool"] != "shell" || got["call_id"] == nil {
			t.Errorf("补的记录应带开始时间、工具名和编号: %v", got)
		}
		s.stop(syscall.SIGKILL)
	}
}

func (s *service) cancel(session, id string) {
	s.t.Helper()
	if _, err := s.post(session, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":`+id+`,"reason":"用户点了停止"}}`); err != nil {
		s.t.Fatal(err)
	}
}

// 客户端取消：同一会话的才认；没带会话头的按凭据加请求 id 认，对应多个就不动。
func TestCancelNotificationStopsCall(t *testing.T) {
	s := newService(t, "")
	run := func(name, session string) (<-chan reply, func() bool, string) {
		cmd, started, alive, mark := s.job(name, 60)
		ch := s.callAsync(session, 7, "shell", map[string]any{"command": cmd})
		started()
		return ch, alive, mark
	}

	call, alive, mark := run("mine", "sess-a")
	s.cancel("sess-b", "7")
	s.cancel("", "7")
	s.cancel("sess-a", "8")
	s.cancel("sess-a", `"7"`)
	time.Sleep(300 * time.Millisecond)
	if !alive() {
		t.Fatal("别的会话、不带会话头、别的 id、类型不同的 id 都不该取消到它")
	}
	s.cancel("sess-a", "7")
	select {
	case r := <-call:
		if r.err != nil || strings.TrimSpace(r.body) != "" {
			t.Errorf("取消的请求按规范不回结果，得到 %q, %v", r.body, r.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("取消后 3 秒内没有结束")
	}
	if !dead(alive) || exists(mark) {
		t.Error("命令应已终止")
	}

	// 两个没带会话头的客户端用了同一个 id：分不清是谁的，都不动。
	_, aliveA, _ := run("anon-a", "")
	_, aliveB, _ := run("anon-b", "")
	s.cancel("", "7")
	time.Sleep(300 * time.Millisecond)
	if !aliveA() || !aliveB() {
		t.Fatal("对应多个调用时不该取消")
	}
	recs := s.audit("tool_call")
	if len(recs) != 1 || recs[0]["canceled"] != true || recs[0]["client_gone"] != nil {
		t.Fatalf("应只有被取消的那条审计，标 canceled: %v", recs)
	}
	s.stop(syscall.SIGTERM)

	s.start()
	only, aliveOnly, _ := run("anon", "")
	s.cancel("", "7")
	select {
	case <-only:
	case <-time.After(3 * time.Second):
		t.Fatal("没带会话头、但只对应一个调用时应取消")
	}
	if !dead(aliveOnly) {
		t.Error("命令应已终止")
	}
}

// fleetConf 给服务配两台假机器，默认走 web1：桩脚本把"远端"命令放在本机执行。
func fleetConf(t *testing.T) string {
	t.Helper()
	stub := filepath.Join(t.TempDir(), "stub-ssh")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nfor last; do :; done\nexec sh -c \"$last\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("fleet:\n  ssh_command: [%q]\n  default_target: web1\n  hosts:\n    - {name: web1, ssh: web1}\n    - {name: nas, ssh: nas}\n", stub)
}

// slowUpstream 是一个上游，工具 deploy 带自己的 target 参数，收到请求后一直不回。
func slowUpstream(t *testing.T) (conf string, called <-chan struct{}) {
	t.Helper()
	ch := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		result := `{}`
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-06-18"}`
		case "tools/list":
			result = `{"tools":[{"name":"deploy","description":"发布","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			ch <- struct{}{}
			<-r.Context().Done()
			return
		default:
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	t.Cleanup(srv.Close)
	return fmt.Sprintf("upstreams:\n  - {name: ci, url: %q, prefix: ci, tools: [deploy]}\n", srv.URL), ch
}

// 审计要说得清在哪台机器、哪个上游、怎么结束的，不从参数里猜。
func TestAuditRecordsWhatActuallyHappened(t *testing.T) {
	upConf, upCalled := slowUpstream(t)
	s := newService(t, fleetConf(t)+upConf)
	call := func(tool string, args map[string]any) string {
		t.Helper()
		out, err := s.post("", toolCallBody(1, tool, args))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	call("shell", map[string]any{"command": "true"})
	call("read", map[string]any{"path": "/etc/hostname", "target": "nas"})
	out := call("shell", map[string]any{"command": "sleep 0.2; exit 7", "run_in_background": true})
	id := regexp.MustCompile(`"process_id":"([0-9a-f]+)"`).FindStringSubmatch(out)
	if id == nil {
		t.Fatalf("没有进程 id: %s", out)
	}
	call("shell_output", map[string]any{"process_id": id[1], "wait_ms": 5000})
	call("no_such_tool", map[string]any{"x": 1})

	// 上游调用中途客户端离开。
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, s.base+"/mcp",
		strings.NewReader(toolCallBody(2, "ci_deploy", map[string]any{"target": "prod"})))
	go func() { <-upCalled; cancel() }()
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
	waitFor(t, "上游调用写完审计", func() bool { return len(s.audit("tool_call")) == 6 })

	recs := s.audit("tool_call")
	for i, want := range []map[string]any{
		{"tool": "shell", "target": "web1"}, // 省略 target 时记实际用的默认机器
		{"tool": "read", "target": "nas"},
		{"tool": "shell", "target": "web1", "process_id": id[1]},
		{"tool": "shell_output", "target": "web1"},
		{"tool": "no_such_tool", "is_error": true},
		{"tool": "ci_deploy", "target": nil, "upstream": "ci", "client_gone": true}, // target 是上游工具自己的参数
	} {
		for k, v := range want {
			if recs[i][k] != v {
				t.Errorf("第 %d 条的 %s 应为 %v: %v", i+1, k, v, recs[i])
			}
		}
	}

	ends := s.audit("process_end")
	if len(ends) != 1 {
		t.Fatalf("后台任务结束应有一条 process_end: %v", ends)
	}
	for k, v := range map[string]any{"process_id": id[1], "exit_code": float64(7), "target": "web1", "auth": "disabled",
		"call_id": recs[2]["call_id"], "is_error": true} {
		if ends[0][k] != v {
			t.Errorf("process_end 的 %s 应为 %v: %v", k, v, ends[0])
		}
	}
}

// 远端命令不管怎么收场，每次调用恰好一条审计，返回和审计都照实说远端停没停。
func TestRemoteCallsAuditedOnce(t *testing.T) {
	ssh := fleettest.New(t)
	s := newService(t, fmt.Sprintf("fleet:\n  ssh_command: [%q]\n  default_target: web1\n  hosts:\n    - {name: web1, ssh: web1}\n", ssh.Path))
	run := func(name string, id int, args map[string]any) (<-chan reply, func() bool) {
		cmd, started, alive, _ := s.job(name, 60)
		if args == nil {
			args = map[string]any{}
		}
		args["command"] = cmd
		ch := s.callAsync("sess", id, "shell", args)
		started()
		return ch, alive
	}

	canceled, canceledAlive := run("canceled", 1, nil)
	s.cancel("sess", "1")
	<-canceled
	if !dead(canceledAlive) {
		t.Error("取消后远端命令应已停掉")
	}
	lost, lostAlive := run("lost", 2, nil)
	ssh.Cut(t)
	if r := <-lost; !strings.Contains(r.body, "命令还在 [web1] 上运行") || !lostAlive() {
		t.Errorf("断线后命令还在跑，应照实说: %q", r.body)
	}
	handed, handedAlive := run("handed", 3, map[string]any{"timeout_ms": 1000})
	if r := <-handed; !strings.Contains(r.body, "已转为后台进程") {
		t.Errorf("超时应转后台: %q", r.body)
	}
	last, lastAlive := run("last", 4, nil)
	if code, took := s.stop(syscall.SIGTERM); code != 0 || took > 8*time.Second {
		t.Errorf("应以 0 退出，实际退出码 %d，用时 %s", code, took)
	}
	if r := <-last; !strings.Contains(r.body, "停机或重启") || !strings.Contains(r.body, "已被终止") {
		t.Errorf("停机时应说明命令已停掉: %q", r.body)
	}
	if !dead(lastAlive) || !dead(handedAlive) {
		t.Error("停机后远端不该留下命令")
	}

	recs, ids := s.audit("tool_call"), map[any]bool{}
	if len(recs) != 4 {
		t.Fatalf("四次调用应各有一条审计，得到 %d 条: %v", len(recs), recs)
	}
	for i, key := range []string{"canceled", "exit_code", "backgrounded", "shutdown"} {
		ids[recs[i]["call_id"]] = true
		if recs[i][key] == nil || recs[i]["target"] != "web1" {
			t.Errorf("第 %d 条应有 %s: %v", i+1, key, recs[i])
		}
	}
	if len(ids) != 4 {
		t.Errorf("编号应各不相同: %v", ids)
	}
	ends := s.audit("process_end")
	if len(ends) != 1 || ends[0]["shutdown"] != true || ends[0]["call_id"] != recs[2]["call_id"] ||
		strings.Contains(fmt.Sprint(ends[0]["message"]), "可能还在") {
		t.Errorf("转后台的任务应有一条 process_end，且已确认停掉: %v", ends)
	}
}

// 后台任务没等到自己结束：停机时标 shutdown；服务被强杀的，下次启动补一条。
func TestProcessEndSurvivesServiceExit(t *testing.T) {
	s := newService(t, "")
	background := func(name string) {
		cmd, started, _, _ := s.job(name, 60)
		if _, err := s.post("", toolCallBody(1, "shell", map[string]any{"command": cmd, "run_in_background": true})); err != nil {
			t.Fatal(err)
		}
		started()
	}
	background("one")
	s.stop(syscall.SIGTERM)
	if ends := s.audit("process_end"); len(ends) != 1 || ends[0]["shutdown"] != true || ends[0]["process_id"] == nil {
		t.Fatalf("停机结束的后台任务应有一条标 shutdown 的记录: %v", ends)
	}
	s.start()
	background("two")
	s.stop(syscall.SIGKILL)
	s.start()
	ends := s.audit("process_end")
	if len(ends) != 2 || ends[1]["interrupted"] != true || ends[1]["process_id"] == nil ||
		!strings.Contains(fmt.Sprint(ends[1]["message"]), "可能还在执行") {
		t.Fatalf("强杀后应补一条并写明可能还在执行: %v", ends)
	}
}

// 审计写不进去时命令照常执行，但 /healthz 要能看出来；恢复后变回 ok。
func TestHealthzReportsFailingAudit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.Symlink("/dev/full", path); err != nil {
		t.Fatal(err)
	}
	s := newService(t, fmt.Sprintf("audit:\n  file: %q\n", path))
	health := func() string {
		resp, err := http.Get(s.base + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var h map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&h)
		return fmt.Sprint(h["status"], " ", h["audit"])
	}
	run := func() {
		out, err := s.post("", toolCallBody(1, "shell", map[string]any{"command": "echo hello"}))
		if err != nil || !strings.Contains(out, "hello") {
			t.Fatalf("命令应照常执行: %s, %v", out, err)
		}
	}
	run()
	if got := health(); got != "ok failing" {
		t.Errorf("写不进去时应是 ok failing，得到 %s", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	run()
	if got := health(); got != "ok ok" {
		t.Errorf("恢复后应是 ok ok，得到 %s", got)
	}
}

// 刚重启就连上来的客户端，第一次 initialize 和 tools/list 等上游取完定义再回，不给占位说明。
func TestFirstListWaitsForUpstreams(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		result := `{"tools":[{"name":"deploy","description":"发布一个版本","inputSchema":{"type":"object"}}]}`
		if req.Method == "initialize" {
			time.Sleep(700 * time.Millisecond)
			result = `{"protocolVersion":"2025-06-18","instructions":"先看版本再发布"}`
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, orNull(req.ID), result)
	}))
	defer up.Close()
	s := newService(t, fmt.Sprintf("upstreams:\n  - {name: ci, url: %q, prefix: ci, tools: [deploy], instructions: true}\n", up.URL))
	replies := make(chan string, 2)
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
	} {
		go func() { out, _ := s.post("", body); replies <- out }()
	}
	got := <-replies + <-replies
	if !strings.Contains(got, "发布一个版本") || !strings.Contains(got, "先看版本再发布") {
		t.Errorf("首个列表和说明应来自上游:\n%s", got)
	}
}

func orNull(id json.RawMessage) string {
	if len(id) == 0 {
		return "null"
	}
	return string(id)
}
