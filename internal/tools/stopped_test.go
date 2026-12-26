package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
)

// 还在排队就被叫停的改文件调用：说清楚没有改动，不能又说"可能已经生效"。
func TestFileChangeStoppedInQueueSaysUntouched(t *testing.T) {
	for _, tool := range []string{"edit", "apply_patch"} {
		d, dir := newTestDeps(t)
		f := filepath.Join(dir, "a.txt")
		writeTestFile(t, f, "one\n")
		unlock, err := d.files.lock(context.Background(), d.fleetOrLocal().LocalName(), f)
		if err != nil {
			t.Fatal(err)
		}
		srv := mcp.NewServer(mcp.Implementation{}, nil, d.Log)
		srv.Register(&editTool{d: d}, &applyPatchTool{d: d})
		args := map[string]any{"path": f, "old_string": "one", "new_string": "1"}
		if tool == "apply_patch" {
			args = map[string]any{"patch": "*** Begin Patch\n*** Update File: " + f + "\n@@\n-one\n+1\n*** End Patch"}
		}
		params, _ := json.Marshal(map[string]any{"name": tool, "arguments": args})
		reply := make(chan string, 1)
		go func() {
			resp := srv.Dispatch(context.Background(), "s", "", &mcp.Message{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/call", Params: params})
			out, _ := json.Marshal(resp)
			reply <- string(out)
		}()
		time.Sleep(100 * time.Millisecond) // 等它排上队
		srv.StopCalls()
		text := <-reply
		unlock()
		has(t, text, "停机或重启", "没有改动")
		hasNot(t, text, "可能已经生效", "可能还在")
		if got, _ := os.ReadFile(f); string(got) != "one\n" {
			t.Errorf("%s: 文件不该变: %q", tool, got)
		}
	}
}

// 前面的改动一直没完，排队也有个头：到点报错、不改动，后面的照样能用。
func TestFileChangeQueueIsBounded(t *testing.T) {
	d, dir := newTestDeps(t)
	d.Cfg.Tools.Shell.DefaultTimeout = 200 * time.Millisecond
	f := filepath.Join(dir, "a.txt")
	writeTestFile(t, f, "one\n")
	unlock, err := d.files.lock(context.Background(), d.fleetOrLocal().LocalName(), f)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"edit", "apply_patch"} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if out, isErr := changeFile(t, d, tool, "", f, "one", "1"); !isErr || !strings.Contains(out, "200ms") || !strings.Contains(out, "没有改动") {
				t.Errorf("%s 应说明等了多久、没有改动: %s", tool, out)
			}
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s 一直在排队", tool)
		}
	}
	unlock()
	if out, isErr := changeFile(t, d, "edit", "", f, "one", "1"); isErr {
		t.Errorf("放开之后应能改: %s", out)
	}
}

// 还没连上就被叫停的远端命令：明确说没有执行。退避重连途中、ssh 报连不上时也一样。
func TestShellRemoteStoppedBeforeStart(t *testing.T) {
	keyRace := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(keyRace, []byte("#!/bin/sh\necho 'identity_sign: private key k contents do not match public' >&2\n"+
		"echo 'user@web1: Permission denied (publickey).' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	refused := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(refused, []byte("#!/bin/sh\ntrap 'echo ssh: connect to host web1: Connection refused >&2; exit 255' TERM\nsleep 5 & wait\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, ssh := range map[string]string{"退避重连": keyRace, "报连不上": refused} {
		d, _ := newFleetDepsWithSSH(t, config.Fleet{}, nil, ssh)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(300*time.Millisecond, cancel)
		res, err := (&shellTool{d: d}).Call(&mcp.CallContext{Ctx: ctx}, json.RawMessage(`{"target":"web1","command":"touch x"}`))
		if err != nil {
			t.Fatal(err)
		}
		if text := resultText(res); !strings.Contains(text, "没有执行") || strings.Contains(text, "连不上") {
			t.Errorf("%s: 应说没有执行: %s", name, text)
		}
		if res.Audit == nil || !res.Audit.ClientGone {
			t.Errorf("%s: 审计应记客户端断开: %+v", name, res.Audit)
		}
	}
}
