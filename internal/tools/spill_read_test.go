package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleettest"
)

// 超过 max_read_bytes 的文件带 offset/limit 能一段段读完，内容、行号都对；不带的照旧拒绝。
func TestReadPagesThroughOversizedFile(t *testing.T) {
	type setup struct {
		name string
		args map[string]any
		d    *Deps
	}
	dir := t.TempDir()
	setups := []setup{}
	for _, sh := range fleettest.Shells(t) {
		ssh := fleettest.NewShell(t, sh)
		d, _ := newFleetDepsWithSSH(t, config.Fleet{Hosts: []config.FleetHost{{Name: "web1"}}}, nil, ssh.Path)
		if len(setups) == 0 {
			setups = append(setups, setup{"local", map[string]any{"target": "local"}, d})
		}
		setups = append(setups, setup{sh.Name, map[string]any{"target": "web1"}, d})
	}
	var want strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&want, "%04d-%s\n", i, strings.Repeat("汉", i%20))
	}
	want.WriteString(strings.Repeat("z", 9000) + "\nlast-no-newline") // 一行就超过 max_read_bytes
	path := filepath.Join(dir, "it's big.log")
	writeTestFile(t, path, want.String())

	for _, s := range setups {
		t.Run(s.name, func(t *testing.T) {
			s.d.Cfg.Tools.FS.MaxReadBytes = 8000
			s.d.Cfg.Tools.FS.MaxOutputBytes = 12000
			s.d.Cfg.Tools.FS.MaxLineChars = 100
			read := func(offset, limit int) (map[string]any, string, bool) {
				args := map[string]any{"path": path, "target": s.args["target"], "raw": true}
				if offset > 0 {
					args["offset"], args["limit"] = offset, limit
				}
				res, out := callWithResult(t, &readTool{d: s.d}, args)
				if res.IsError {
					return nil, out, true
				}
				return structuredMap(t, res), out, false
			}
			if _, out, isErr := read(0, 0); !isErr || !strings.Contains(out, "offset/limit") {
				t.Errorf("不带 offset 应提示分段读: %s", out)
			}
			var got []string
			for offset, pages := 1, 0; ; pages++ {
				if pages > 60 {
					t.Fatal("续读没有往前走")
				}
				meta, out, isErr := read(offset, 150)
				if isErr {
					t.Fatalf("offset=%d: %s", offset, out)
				}
				_, body, _ := strings.Cut(out, "\n\n")
				got = append(got, strings.Split(body, "\n")...)
				if meta["start_line"] != offset {
					t.Fatalf("起始行应为 %d: %v", offset, meta)
				}
				if meta["truncated_lines"] != true {
					if !strings.Contains(out, "已到文件末尾") || meta["total_lines"] != 202 {
						t.Errorf("读到底应说明并给出总行数: %v\n%s", meta, out)
					}
					break
				}
				offset = meta["next_offset"].(int)
			}
			lines := strings.Split(want.String(), "\n")
			if len(got) != len(lines) {
				t.Fatalf("拼起来应有 %d 行，得到 %d", len(lines), len(got))
			}
			for i, l := range lines {
				if i != 200 && got[i] != l {
					t.Fatalf("第 %d 行不对: %q", i+1, got[i])
				}
			}
			if !strings.HasPrefix(got[200], strings.Repeat("z", 90)) || !strings.Contains(got[200], "已截断") {
				t.Errorf("超长行应截断显示: %.120q", got[200])
			}
			if _, out, isErr := read(5000, 10); !isErr || !strings.Contains(out, "没有第 5000 行") {
				t.Errorf("超出末尾应说明: %s", out)
			}
		})
	}
}

// 用不了本机的凭据读不到落盘文件：不落盘，也不给路径，工具说明里也不提。
func TestNoSpillWhenLocalUnavailable(t *testing.T) {
	expose := false
	d, _ := newFleetDeps(t, config.Fleet{ExposeLocal: &expose, DefaultTarget: "web1", Hosts: []config.FleetHost{{Name: "web1"}}})
	t.Cleanup(d.Procs.KillAll)
	d.SpillDir = filepath.Join(t.TempDir(), "spill")
	d.Cfg.Tools.Shell.MaxOutputBytes = 1000
	sh := &shellTool{d: d}
	hasNot(t, sh.Definition().Description+(&queryTool{d: d}).Definition().Description, "落盘")

	res, out := callWithResult(t, sh, map[string]any{"command": "seq 1 2000"})
	has(t, out, "已省略中间部分", "2000")
	hasNot(t, out, "落盘", d.SpillDir)
	if m := structuredMap(t, res); m["stdout_spill_path"] != nil {
		t.Errorf("不该给出读不到的路径: %v", m)
	}
	_, out = callWithResult(t, sh, map[string]any{"command": "seq 1 2000", "run_in_background": true})
	res, out = callWithResult(t, &shellOutputTool{d: d}, map[string]any{"process_id": procIDOf(out), "wait_ms": 5000})
	hasNot(t, out, "落盘", d.SpillDir)
	if m := structuredMap(t, res); m["spill_path"] != nil {
		t.Errorf("不该给出读不到的路径: %v", m)
	}
	if es, _ := os.ReadDir(d.SpillDir); len(es) != 0 {
		t.Errorf("不该落盘: %v", es)
	}
}

// 任务结束后落盘文件被清理掉了，就如实说，不再让人去读。
func TestSpillNoticeWhenFileGone(t *testing.T) {
	d := previewDeps(t)
	_, out := callWithResult(t, &shellTool{d: d}, map[string]any{"command": "seq 1 1000", "run_in_background": true})
	id := map[string]any{"process_id": procIDOf(out), "wait_ms": 5000}
	res, out := callWithResult(t, &shellOutputTool{d: d}, id)
	has(t, out, "已落盘至")
	if err := os.Remove(structuredMap(t, res)["spill_path"].(string)); err != nil {
		t.Fatal(err)
	}
	_, out = callWithResult(t, &shellOutputTool{d: d}, id)
	has(t, out, "已经被清理")
	hasNot(t, out, "可用 read")
}
