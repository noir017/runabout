package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/audit"
	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleettest"
	"github.com/noir017/runabout/internal/policy"
)

func numbered(n int) string {
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "line-%d\n", i)
	}
	return sb.String()
}

func segMetas(t *testing.T, sc any) []map[string]any {
	t.Helper()
	return sc.(map[string]any)["files"].([]map[string]any)
}

// 一次读多个文件、多段；夹着的坏段各自说明原因，不影响别的。本机和远端一样，
// 被黑名单挡住的每段都记审计，远端总共只连固定的几次。
func TestReadFiles(t *testing.T) {
	for _, target := range []string{"", "web1"} {
		t.Run("target="+target, func(t *testing.T) {
			ssh := fleettest.New(t)
			d, dir := newFleetDepsWithSSH(t, config.Fleet{}, nil, ssh.Path)
			t.Setenv("HOME", dir)
			d.Paths = policy.NewPathGuard(d.Cfg.Policy, dir)
			logFile := filepath.Join(dir, "audit.jsonl")
			aud, err := audit.New(config.Audit{Enabled: true, File: logFile, LogArgs: true}, d.Log)
			if err != nil {
				t.Fatal(err)
			}
			d.Audit = aud
			at := func(p string) string { return filepath.Join(dir, p) }
			mustWrite(t, at("a.txt"), numbered(300))
			mustWrite(t, at("b.txt"), "only\n")
			mustWrite(t, at("empty.txt"), "")
			mustWrite(t, at("bin"), "\x00\x01\x02")
			mustWrite(t, at(".ssh/id_rsa"), "KEY-MATERIAL\n")
			if err := os.Symlink(at(".ssh/id_rsa"), at("notes.txt")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(at("b.txt"), at("good-link")); err != nil {
				t.Fatal(err)
			}
			writeTestImage(t, at("p.png"))

			args := map[string]any{"files": []any{
				map[string]any{"path": at("a.txt"), "offset": 10, "limit": 3},
				map[string]any{"path": at(".ssh/id_rsa")},
				map[string]any{"path": at("notes.txt")},
				map[string]any{"path": at("missing.txt")},
				map[string]any{"path": at("a.txt"), "offset": "299", "limit": 50},
				map[string]any{"path": at("good-link")},
				map[string]any{"path": at("empty.txt")},
				map[string]any{"path": at("bin")},
				map[string]any{"path": at("p.png")},
				map[string]any{"path": at("a.txt"), "offset": 999},
				map[string]any{"path": dir},
				map[string]any{"path": at("b.txt"), "start": 3},
				map[string]any{"path": at("missing2.txt")},
				map[string]any{"path": " "},
			}}
			if target != "" {
				args["target"] = target
			}
			before := ssh.Connections(t)
			res, out := callWithResult(t, &readTool{d: d}, args)
			if res.IsError {
				t.Fatalf("有成功的段就不该整体算失败:\n%s", out)
			}
			hasNot(t, out, "KEY-MATERIAL", "没给全", "line-13\n", "line-298")
			has(t, out, "共 14 段，其中 10 段失败",
				"[1/14] "+at("a.txt"), "第 10-12 行，后面还有", "    10\tline-10\n", "    12\tline-12",
				"第 299-300 行，到文件末尾", "   300\tline-300", "\tonly", "空文件")
			metas := segMetas(t, res.StructuredContent)
			for i, want := range map[int]string{
				1: "敏感路径", 2: "敏感路径", 3: "无法访问", 7: "二进制", 8: "path 单独读", 9: "没有第 999 行",
				10: "是目录", 11: "不认识的参数：start", 12: "无法访问", 13: "路径不能为空",
			} {
				if msg := fmt.Sprint(metas[i]["error"]); !strings.Contains(msg, want) || !strings.Contains(out, msg) {
					t.Errorf("第 %d 段应说明 %q，得到 %q", i+1, want, msg)
				}
			}
			for _, i := range []int{0, 4, 5, 6} {
				if metas[i]["error"] != nil {
					t.Errorf("第 %d 段应成功: %v", i+1, metas[i])
				}
			}

			var deniedPaths []string
			for _, line := range strings.Split(strings.TrimSpace(readFile(t, logFile)), "\n") {
				var r map[string]any
				if err := json.Unmarshal([]byte(line), &r); err != nil {
					t.Fatal(err)
				}
				if r["event"] == "policy" && r["decision"] == "denied" && r["tool"] == "read" && strings.TrimSpace(fmt.Sprint(r["command"])) != "" {
					deniedPaths = append(deniedPaths, fmt.Sprint(r["command"]))
				}
			}
			if got, want := strings.Join(deniedPaths, " "), at(".ssh/id_rsa")+" "+at("notes.txt"); got != want {
				t.Errorf("两段被拦的都要记审计，得到 %q", got)
			}
			if n := ssh.Connections(t) - before; target != "" && n > 3 { // 看状态、取内容，加一次找候选文件名
				t.Errorf("远端一批最多连 3 次，实际 %d 次", n)
			}
		})
	}
}

func writeTestImage(t *testing.T, path string) {
	t.Helper()
	mustWrite(t, path, "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
}

// 总量超限：整批不超过上限，没给全的列出能直接照抄的参数，照着续读能不重不漏地读完。
func TestReadFilesSharesOutputCap(t *testing.T) {
	for _, target := range []string{"", "web1"} {
		d, dir := newFleetDeps(t, config.Fleet{})
		d.Cfg.Tools.FS.MaxOutputBytes = 3000
		a, b := filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.txt")
		mustWrite(t, a, numbered(250))
		mustWrite(t, b, numbered(40))
		files := []any{
			map[string]any{"path": a, "offset": 1, "limit": 240},
			map[string]any{"path": b},
			map[string]any{"path": a, "offset": 245, "limit": 2},
		}
		got := map[string]int{}
		line := regexp.MustCompile(`(?m)^ *\d+\t(line-\d+)$`)
		rounds := 0
		for ; len(files) > 0 && rounds < 10; rounds++ {
			args := map[string]any{"files": files}
			if target != "" {
				args["target"] = target
			}
			out, isErr := call(t, &readTool{d: d}, args)
			if isErr {
				t.Fatal(out)
			}
			head, body, _ := strings.Cut(out, "\n\n===")
			if len(body) > 3000 {
				t.Errorf("正文 %d 字节，超过上限", len(body))
			}
			for _, part := range strings.Split(body, "\n\n=== ") {
				name := "b"
				if strings.Contains(strings.SplitN(part, "\n", 2)[0], a) {
					name = "a"
				}
				for _, m := range line.FindAllStringSubmatch(part, -1) {
					got[name+m[1]]++
				}
			}
			files = nil
			if _, next, ok := strings.Cut(head, "files="); ok {
				if err := json.Unmarshal([]byte(next), &files); err != nil {
					t.Fatalf("接着读的参数应能直接用: %v\n%s", err, head)
				}
				if rounds == 0 {
					has(t, head, "没给全", "3000")
				}
			}
		}
		if rounds < 2 || rounds >= 10 {
			t.Errorf("应分几次读完，实际 %d 次", rounds)
		}
		if len(got) != 240+40+2 {
			t.Errorf("target=%q 应恰好读到 282 行，得到 %d 行", target, len(got))
		}
		for k, n := range got {
			if n != 1 {
				t.Errorf("%s 给了 %d 次", k, n)
			}
		}
	}
}

// 没写 limit 的一段到了默认行数、大文件、特别长的行：都说明没给全，从哪接着读。
func TestReadFilesLargeInputs(t *testing.T) {
	d, dir := newTestDeps(t)
	d.Cfg.Tools.FS.DefaultLines = 50
	d.Cfg.Tools.FS.MaxReadBytes = 100_000
	big, wide := filepath.Join(dir, "big.txt"), filepath.Join(dir, "wide.txt")
	mustWrite(t, big, numbered(30_000))
	mustWrite(t, wide, strings.Repeat("x", 300_000)+"\nsecond\n")
	res, out := callWithResult(t, &readTool{d: d}, map[string]any{"files": []any{
		map[string]any{"path": big}, map[string]any{"path": big, "offset": 29_999}, map[string]any{"path": wide},
		map[string]any{"path": wide, "offset": 2},
	}})
	m := segMetas(t, res.StructuredContent)
	if m[0]["next_offset"] != 51 || m[1]["next_offset"] != nil || m[2]["next_offset"] != 2 || m[3]["next_offset"] != nil {
		t.Errorf("续读行号不对: %v", m)
	}
	has(t, out, fmt.Sprintf(`files=[{"path":%q,"offset":51},{"path":%q,"offset":2}]`, big, wide), "line-30000", "     2\tsecond")
	if len(out) > 20_000 {
		t.Errorf("长行应截断，返回了 %d 字节", len(out))
	}
}

// 参数给错时说清楚；原来的单个用法不受新参数影响。
func TestReadFilesArguments(t *testing.T) {
	d, dir := newTestDeps(t)
	f := filepath.Join(dir, "a.txt")
	mustWrite(t, f, "hello\n")
	one := []any{map[string]any{"path": f}}
	for name, c := range map[string]struct {
		args map[string]any
		want string
	}{
		"都不给":      {map[string]any{}, "读一段给 path，读多段给 files"},
		"空数组":      {map[string]any{"files": []any{}}, "读一段给 path，读多段给 files"},
		"都给":       {map[string]any{"path": f, "files": one}, "不能一起给"},
		"外层 limit": {map[string]any{"limit": 5, "files": one}, "不能一起给"},
		"太多段":      {map[string]any{"files": make([]any, maxReadParts+1)}, "最多 20 段"},
		"全失败":      {map[string]any{"files": []any{"a.txt", map[string]any{}}}, "共 2 段，其中 2 段失败"},
	} {
		if out, isErr := call(t, &readTool{d: d}, c.args); !isErr || !strings.Contains(out, c.want) {
			t.Errorf("%s：应报错并包含 %q，得到 %v %s", name, c.want, isErr, out)
		}
	}
	// 有的客户端把没用到的参数也填上空值。
	if out, isErr := call(t, &readTool{d: d}, map[string]any{"path": f, "files": []any{}}); isErr || !strings.Contains(out, "共 1 行") {
		t.Errorf("空的 files 应当没给: %s", out)
	}
	if out, isErr := call(t, &readTool{d: d}, map[string]any{"path": "", "offset": 0, "files": one, "raw": true}); isErr || !strings.Contains(out, "===\nhello") {
		t.Errorf("空的 path 应当没给，raw 对每段都有效: %s", out)
	}
}

// 连不上时整批只报一次，不逐段重复。
func TestReadFilesUnreachable(t *testing.T) {
	ssh := fleettest.New(t)
	d, dir := newFleetDepsWithSSH(t, config.Fleet{}, nil, ssh.Path)
	ssh.Down(t, true)
	p := map[string]any{"path": filepath.Join(dir, "a")}
	out, isErr := call(t, &readTool{d: d}, map[string]any{"target": "web1", "files": []any{p, p, p}})
	if !isErr || strings.Count(out, "连不上") != 1 || ssh.Connections(t) != 1 {
		t.Errorf("应只连一次、报一次（连了 %d 次）:\n%s", ssh.Connections(t), out)
	}
}
