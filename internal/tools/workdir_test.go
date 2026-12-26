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
	"github.com/noir017/runabout/internal/upstream"
)

// 进不去 workdir 时，shell（前台、后台，本机、远端）和 query 都不能执行命令，更不能报成功。
func TestShellMissingWorkdirRunsNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	d, _ := newFleetDeps(t, config.Fleet{Hosts: []config.FleetHost{{Name: "web1"}}})
	ran := filepath.Join(home, "ran")
	for _, target := range []string{"local", "web1"} {
		args := map[string]any{"target": target, "workdir": "/no/such/dir", "command": "echo step1; touch " + ran}
		res := callResult(t, &shellTool{d: d}, args)
		if text := resultText(res); !res.IsError || strings.Contains(text, "exit_code: 0") || strings.Contains(text, "step1") {
			t.Errorf("%s: 应报错且不执行: %s", target, text)
		}
		args["run_in_background"] = true
		res = callResult(t, &shellTool{d: d}, args)
		if !res.IsError {
			id, _ := res.StructuredContent.(map[string]any)["process_id"].(string)
			out := resultText(callResult(t, &shellOutputTool{d: d}, map[string]any{"process_id": id, "wait_ms": 5000}))
			if strings.Contains(out, "exit_code=0") || strings.Contains(out, "step1") || !strings.Contains(out, "exit_code=1") {
				t.Errorf("%s: 后台任务应以非零退出且不执行: %s", target, out)
			}
		}
		res = callResult(t, &queryTool{d: d}, map[string]any{"target": target, "workdir": "/no/such/dir", "command": "false || echo step1"})
		if text := resultText(res); !res.IsError || strings.Contains(text, "step1") {
			t.Errorf("%s: query 应报错且不执行: %s", target, text)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Fatalf("%s: 命令还是执行了", target)
		}
	}
}

// project_mcp 的 stdio 服务：.mcp.json 所在目录、cwd 进不去时进程不能在别处起来。
func TestProjectMCPMissingWorkdirStartsNothing(t *testing.T) {
	root := t.TempDir()
	proj, locked := filepath.Join(root, "proj"), filepath.Join(root, "locked")
	for dir, mode := range map[string]os.FileMode{proj: 0o755, locked: 0o600} {
		if err := os.Mkdir(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	ran := filepath.Join(root, "ran")
	servers := map[string]any{}
	for name, cwd := range map[string]string{"missing": filepath.Join(root, "nope"), "locked": locked} {
		servers[name] = map[string]any{"type": "stdio", "command": "/usr/bin/touch", "args": []string{ran}, "cwd": cwd}
	}
	data, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".mcp.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	pool := upstream.NewProjectPool(config.ProjectMCP{
		Enabled: true, AllowedRoots: []string{root}, AllowStdio: true, Timeout: 5 * time.Second,
	}, nil, nil)
	defer pool.Close()
	d, _ := newFleetDeps(t, config.Fleet{Hosts: []config.FleetHost{{Name: "web1"}}})
	d.ProjectMCP = pool
	cases := []map[string]any{
		{"action": "list", "server": "missing", "workdir": proj},
		{"action": "list", "server": "missing", "workdir": filepath.Join(root, "nope")},
	}
	if os.Geteuid() != 0 { // root 不受目录权限限制
		cases = append(cases, map[string]any{"action": "list", "server": "locked", "workdir": proj})
	}
	for _, args := range cases {
		raw, _ := json.Marshal(args)
		res, err := (&projectMCPTool{d: d}).Call(&mcp.CallContext{Ctx: context.Background()}, raw)
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			t.Errorf("%v: 应报错: %s", args, resultText(res))
		}
		if _, err := os.Stat(ran); err == nil {
			t.Fatalf("%v: 进程还是起来了", args)
		}
	}
}
