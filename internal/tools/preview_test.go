package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
)

func previewDeps(t *testing.T) *Deps {
	t.Helper()
	d, _ := newTestDeps(t)
	t.Cleanup(d.Procs.KillAll)
	d.SpillDir = filepath.Join(t.TempDir(), "spill")
	d.Cfg.Tools.Shell.MaxOutputBytes = 1000
	d.Cfg.Tools.Shell.PreviewBytes = 200
	return d
}

func TestShellPreviewSharedAcrossStreams(t *testing.T) {
	d := previewDeps(t)
	sh := &shellTool{d: d}

	// 合计没超限：原样返回，不落盘。
	res, out := callWithResult(t, sh, map[string]any{"command": "printf 'o%.0s' $(seq 1 600); printf 'e%.0s' $(seq 1 300) >&2"})
	if structuredMap(t, res)["truncated"] != false || strings.Count(out, "o") < 600 || strings.Count(out, "e") < 300 {
		t.Fatalf("合计 900 字节应原样返回:\n%s", out)
	}
	if _, err := os.Stat(d.SpillDir); !os.IsNotExist(err) {
		t.Fatalf("没超限不应建落盘目录: %v", err)
	}

	// 单个流都没超限、合计超限：缩成预览，两份完整内容都能找回来。
	res, out = callWithResult(t, sh, map[string]any{"command": "printf 'O%.0s' $(seq 1 600); printf 'E%.0s' $(seq 1 600) >&2"})
	if o, e := strings.Count(out, "OO"), strings.Count(out, "EE"); o > 60 || e > 60 || o == 0 || e == 0 {
		t.Fatalf("合计超限应只给 200 字节预览: OO=%d EE=%d\n%s", o, e, out)
	}
	meta := structuredMap(t, res)
	for key, want := range map[string]string{"stdout_spill_path": strings.Repeat("O", 600), "stderr_spill_path": strings.Repeat("E", 600)} {
		path, _ := meta[key].(string)
		if data, err := os.ReadFile(path); err != nil || string(data) != want || !strings.Contains(out, path) {
			t.Fatalf("%s=%q 应是完整内容且写进提示: len=%d err=%v", key, path, len(data), err)
		}
	}
}

// 调用方读不到本机的落盘文件时，省掉的内容找不回来，不能缩成预览。
func TestShellPreviewNotUsedWhenSpillUnreadable(t *testing.T) {
	d, _ := newFleetDeps(t, config.Fleet{})
	d.SpillDir = filepath.Join(t.TempDir(), "spill")
	d.Cfg.Tools.Shell.MaxOutputBytes = 1000
	d.Cfg.Tools.Shell.PreviewBytes = 200
	raw, _ := json.Marshal(map[string]any{"target": "web1", "command": "seq -f 'Q%09g' 1 400 | tr -d '\\n'"})
	count := func(allowed []string) int {
		t.Helper()
		res, err := (&shellTool{d: d}).Call(&mcp.CallContext{
			Ctx: t.Context(), Principal: mcp.Principal{Subject: "tester", AllowedTargets: allowed},
		}, raw)
		if err != nil || res.IsError {
			t.Fatalf("远端命令失败: %v %+v", err, res)
		}
		return strings.Count(res.Content[0].Text, "Q0")
	}
	if n := count(nil); n == 0 || n > 21 {
		t.Errorf("能读本机时应只给 200 字节预览（约 20 段），得到 %d 段", n)
	}
	if n := count([]string{"web1"}); n < 95 {
		t.Errorf("读不到本机时应给足 1000 字节（约 100 段），得到 %d 段", n)
	}
}

func TestSpillNoticeHintsLongLines(t *testing.T) {
	d := previewDeps(t)
	sh := &shellTool{d: d}
	_, out := callWithResult(t, sh, map[string]any{"command": "head -c 5000 /dev/zero | tr '\\0' 'J'"})
	if !strings.Contains(out, "单行很长") {
		t.Errorf("单行 5000 字节应提示改用 shell 取:\n%s", out)
	}
	_, out = callWithResult(t, sh, map[string]any{"command": "seq 1 1000"})
	if strings.Contains(out, "单行很长") || !strings.Contains(out, "已落盘") {
		t.Errorf("普通多行输出不应提示单行过长:\n%s", out)
	}
}

func TestShellOutputPreview(t *testing.T) {
	d := previewDeps(t)
	shOut := &shellOutputTool{d: d}
	start, isErr := call(t, &shellTool{d: d}, map[string]any{
		"command": "seq -f 'L%04g' 1 1000; read -r _; echo small-tail", "run_in_background": true, "stdin": "",
	})
	if isErr {
		t.Fatal(start)
	}
	id := procIDOf(start)

	res, out := callWithResult(t, shOut, map[string]any{"process_id": id, "wait_ms": 5000})
	if n := strings.Count(out, "\nL"); n == 0 || n > 40 || !strings.Contains(out, "L0001") || !strings.Contains(out, "small-tail") {
		t.Fatalf("应只给头尾共 200 字节，得到 %d 行:\n%s", n, out)
	}
	meta := structuredMap(t, res)
	if _, dup := meta["output"]; dup {
		t.Fatal("structuredContent 不应再放一份输出")
	}
	if meta["spill_path"] == nil || meta["total_bytes"] == nil {
		t.Fatalf("应保留 spill_path 与 total_bytes: %+v", meta)
	}

	// only_new：大量新增给预览并提示去查文件；之后没有新增，不再重复提示。
	if _, out = callWithResult(t, shOut, map[string]any{"process_id": id, "only_new": true}); strings.Count(out, "\nL") > 40 || !strings.Contains(out, "已落盘") {
		t.Fatalf("only_new 大量新增应给预览与落盘提示:\n%s", out)
	}
	if _, out = callWithResult(t, shOut, map[string]any{"process_id": id, "only_new": true}); strings.Contains(out, "已省略") {
		t.Fatalf("没有省略内容时不应提示已省略:\n%s", out)
	}
	// tail_lines 是明确点名要的，不再缩成预览。
	if _, out = callWithResult(t, shOut, map[string]any{"process_id": id, "tail_lines": 60}); strings.Count(out, "\nL") < 55 {
		t.Fatalf("tail_lines=60 应给足 60 行:\n%s", out)
	}
}

func TestReadByteLimitPagesThroughWholeFile(t *testing.T) {
	d, dir := newTestDeps(t)
	d.Cfg.Tools.FS.MaxOutputBytes = 1000
	var want strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&want, "%03d-%s\n", i, strings.Repeat("汉", i%30))
	}
	want.WriteString(strings.Repeat("z", 1500) + "\nend\n") // 单行就超过上限也要能读过去
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(want.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	rd := &readTool{d: d}
	var got strings.Builder
	offset, pages := 1, 0
	for {
		if pages++; pages > 50 {
			t.Fatal("续读没有往前走")
		}
		res, out := callWithResult(t, rd, map[string]any{"path": "big.txt", "offset": offset, "raw": true})
		meta := structuredMap(t, res)
		header, body, _ := strings.Cut(out, "\n\n")
		if len(body) > 1000 && meta["start_line"] != meta["end_line"] {
			t.Fatalf("单页 %d 字节，超过上限", len(body))
		}
		got.WriteString(body + "\n")
		if meta["truncated_lines"] != true {
			break
		}
		if meta["byte_limited"] != true || !strings.Contains(header, "单次最多返回约 1000 字节") {
			t.Fatalf("按字节截断应说明原因: %s", header)
		}
		offset = meta["next_offset"].(int)
	}
	if got.String() != want.String() || pages < 5 {
		t.Fatalf("分页拼起来应等于原文: pages=%d got=%d want=%d", pages, got.Len(), want.Len())
	}

	// 只被 limit 截断时不提字节上限。
	if _, out := callWithResult(t, rd, map[string]any{"path": "big.txt", "limit": 2}); strings.Contains(out, "单次最多") {
		t.Errorf("行数截断不应提字节上限:\n%s", out)
	}
}

// 默认配置下超限时头尾合计给到 max_output_bytes：只超一点的输出不能反而少一半。
func TestOverLimitKeepsFullBudget(t *testing.T) {
	d, _ := newTestDeps(t)
	t.Cleanup(d.Procs.KillAll)
	sh, shOut := &shellTool{d: d}, &shellOutputTool{d: d}
	limit := d.Cfg.Tools.Shell.MaxOutputBytes
	if doc := sh.outputLimitDoc(mcp.Principal{}); !strings.Contains(doc, fmt.Sprintf("超过 %d 字节时只返回头尾共 %d 字节", limit, limit)) {
		t.Errorf("说明里的数字不对: %s", doc)
	}
	gen := func(n int, ch string) string { return fmt.Sprintf("head -c %d /dev/zero | tr '\\0' %s", n, ch) }

	for _, n := range []int{limit, limit + 1, limit * 10} {
		res, out := callWithResult(t, sh, map[string]any{"command": gen(n, "Q")})
		path, _ := structuredMap(t, res)["stdout_spill_path"].(string)
		if got := strings.Count(out, "Q"); got != limit || (path != "") != (n > limit) {
			t.Errorf("输出 %d 字节：返回 %d，落盘 %q", n, got, path)
		}
		if path != "" {
			if data, err := os.ReadFile(path); err != nil || len(data) != n {
				t.Errorf("落盘应是完整的 %d 字节: %d %v", n, len(data), err)
			}
		}
	}
	_, out := callWithResult(t, sh, map[string]any{"command": gen(limit, "Q") + "; " + gen(limit, "Z") + " >&2"})
	if q, z := strings.Count(out, "Q"), strings.Count(out, "Z"); q+z != limit || q != z {
		t.Errorf("两个流应平分 %d 字节，得到 %d + %d", limit, q, z)
	}

	// 后台任务：整体读、只读新增都一样给足。
	flag := filepath.Join(t.TempDir(), "go")
	start, isErr := call(t, sh, map[string]any{"run_in_background": true,
		"command": gen(limit*2, "Q") + "; until [ -e " + flag + " ]; do sleep 0.05; done; " + gen(limit*3, "Z")})
	if isErr {
		t.Fatal(start)
	}
	id := procIDOf(start)
	if _, out := callWithResult(t, shOut, map[string]any{"process_id": id, "only_new": true, "wait_ms": 10000}); strings.Count(out, "Q") != limit {
		t.Errorf("第一次 only_new 应给足 %d 字节，得到 %d", limit, strings.Count(out, "Q"))
	}
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, out := callWithResult(t, shOut, map[string]any{"process_id": id, "only_new": true, "wait_ms": 10000}); strings.Count(out, "Z") != limit {
		t.Errorf("之后的 only_new 也应给足 %d 字节，得到 %d", limit, strings.Count(out, "Z"))
	}
	if _, out := callWithResult(t, shOut, map[string]any{"process_id": id, "wait_ms": 10000}); strings.Count(out, "Q")+strings.Count(out, "Z") != limit {
		t.Errorf("整体读应给足 %d 字节", limit)
	}
}
