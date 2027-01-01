package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/mcp"
)

// 单次等待的上限跟着 max_timeout 走：schema、说明和实际等待三处一致，不再卡在 60 秒。
func TestShellOutputWaitFollowsMaxTimeout(t *testing.T) {
	d, _ := newTestDeps(t)
	t.Cleanup(d.Procs.KillAll)
	tool := &shellOutputTool{d: d}
	d.Cfg.Tools.Shell.MaxTimeout = 270 * time.Second
	def := tool.Definition()
	props := def.InputSchema.(map[string]any)["properties"].(map[string]any)
	if got := props["wait_ms"].(map[string]any)["maximum"]; got != 270_000 {
		t.Errorf("schema 上限应为 270000，得到 %v", got)
	}
	has(t, def.Description, "270000 毫秒", "4m30s")
	hasNot(t, def.Description, "60000", "240000")
	for ms, want := range map[int]time.Duration{200_000: 200 * time.Second, 900_000: 270 * time.Second, 0: 0, -5: -5 * time.Millisecond} {
		if got := tool.waitFor(ms); got != want {
			t.Errorf("wait_ms=%d 应等 %s，得到 %s", ms, want, got)
		}
	}
	d.Cfg.Tools.Shell.MaxTimeout = time.Hour
	has(t, tool.Definition().Description, "3600000 毫秒", "别超过 240000")

	// 超过上限的按上限等，两种读法都是。
	d.Cfg.Tools.Shell.MaxTimeout = 400 * time.Millisecond
	out, _ := call(t, &shellTool{d: d}, map[string]any{"command": "sleep 30", "run_in_background": true})
	for _, onlyNew := range []bool{false, true} {
		start := time.Now()
		out, _ := call(t, tool, map[string]any{"process_id": procIDOf(out), "wait_ms": 600_000, "only_new": onlyNew})
		if took := time.Since(start); took < 350*time.Millisecond || took > 5*time.Second {
			t.Errorf("only_new=%v 应等到上限 400ms，实际 %s", onlyNew, took)
		}
		has(t, out, "仍在运行")
	}
}

// watched 在每次调用结束后把它的错误送进 ended。
type watched struct {
	*shellOutputTool
	ended chan error
}

func (w watched) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	res, err := w.shellOutputTool.Call(cc, raw)
	w.ended <- err
	return res, err
}

// 等待中客户端被 RST 断开（转成 SSE 保活之前、之后）或发来取消通知：后台进程照跑，
// 当时已经有、还没给出去的输出和之后的输出，下一次 only_new 都拿得到。
func TestShellOutputSurvivesDisconnectWhileWaiting(t *testing.T) {
	for _, how := range []string{"reset", "reset-after-sse", "cancel"} {
		t.Run(how, func(t *testing.T) {
			d, dir := newTestDeps(t)
			t.Cleanup(d.Procs.KillAll)
			tool := watched{&shellOutputTool{d: d}, make(chan error, 4)}
			srv := mcp.NewServer(mcp.Implementation{Name: "test"}, nil, d.Log)
			srv.Register(tool)
			delay := time.Minute
			if how == "reset-after-sse" {
				delay = 50 * time.Millisecond
			}
			ts := httptest.NewServer(mcp.NewHTTPTransport(srv, mcp.HTTPOptions{
				SSEKeepaliveDelay: delay, SSEKeepaliveInterval: 50 * time.Millisecond, Log: d.Log}))
			t.Cleanup(ts.Close)

			out, _ := call(t, &shellTool{d: d}, map[string]any{"run_in_background": true,
				"command": "echo 断开前; while [ ! -e go ]; do sleep 0.05; done; echo 断开后"})
			p, err := d.Procs.Find(mcp.Principal{}, procIDOf(out))
			if err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(5 * time.Second); p.out.Total() == 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("后台进程没有输出")
				}
			}

			body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{
				"name": "shell_output", "arguments": map[string]any{"process_id": p.ID, "only_new": true, "wait_ms": 60_000}}})
			conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: x\r\nAccept: application/json, text/event-stream\r\n"+
				"Mcp-Session-Id: s1\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			if how == "reset-after-sse" {
				if line, err := bufio.NewReader(conn).ReadString('\n'); err != nil || !strings.Contains(line, "200") {
					t.Fatalf("应已转成 SSE: %q %v", line, err)
				}
			} else {
				time.Sleep(200 * time.Millisecond) // 新输出要稳定 1 秒才返回，此时一定还在等
			}
			if how == "cancel" {
				req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(
					`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`))
				req.Header.Set("Mcp-Session-Id", "s1")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
			} else {
				_ = conn.(*net.TCPConn).SetLinger(0) // 关闭时发 RST 而不是 FIN
				conn.Close()
			}
			select {
			case err := <-tool.ended:
				if err == nil {
					t.Fatal("等待应被中断，而不是正常返回")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("断开后等待没有结束")
			}
			if !p.Running() || p.readCursor() != 0 {
				t.Fatalf("进程应还在跑、游标不动：running=%v cursor=%d", p.Running(), p.readCursor())
			}

			mustWrite(t, filepath.Join(dir, "go"), "")
			if !p.Wait(context.Background(), 5*time.Second) {
				t.Fatal("后台进程没有跑完")
			}
			out, _ = call(t, &shellOutputTool{d: d}, map[string]any{"process_id": p.ID, "only_new": true})
			has(t, out, "断开前", "断开后", "exit_code=0")
		})
	}
}

// 远端任务的 ssh 断过之后，读输出前要先连回去查命令还在不在，可能卡上十几秒；这期间客户端走了也不能丢输出。
func TestShellOutputKeepsCursorWhenGoneDuringRecheck(t *testing.T) {
	d, ssh, dir := fateDeps(t)
	out, _ := call(t, &shellTool{d: d}, map[string]any{"target": "web1", "workdir": dir, "command": longJob, "run_in_background": true})
	remotePid(t, dir)
	p, err := d.Procs.Find(mcp.Principal{}, procIDOf(out))
	if err != nil {
		t.Fatal(err)
	}
	for p.out.Total() == 0 && p.Running() {
		time.Sleep(10 * time.Millisecond)
	}
	ssh.Down(t, true)
	ssh.Cut(t)
	if !p.Wait(context.Background(), 10*time.Second) || !p.Fate().MaybeRunning() {
		t.Fatal("前提不成立：连接应已断开、命令下落不明")
	}
	ssh.Down(t, false)
	ssh.Hang(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, func() { cancel(); ssh.Hang(t, false) })
	raw, _ := json.Marshal(map[string]any{"process_id": p.ID, "only_new": true})
	if _, err := (&shellOutputTool{d: d}).Call(&mcp.CallContext{Ctx: ctx}, raw); err == nil || p.readCursor() != 0 {
		t.Errorf("客户端已走，不该推进游标：err=%v cursor=%d", err, p.readCursor())
	}
	out, _ = call(t, &shellOutputTool{d: d}, map[string]any{"process_id": p.ID, "only_new": true})
	has(t, out, "begin", "命令还在 [web1] 上运行")
}
