package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/media"
	"github.com/noir017/runabout/internal/upstream"
)

// TestDecodeArgsAcceptsNumericStrings 确认整数字段收到数字字符串时按数字接受。
func TestDecodeArgsAcceptsNumericStrings(t *testing.T) {
	type inner struct {
		Depth uint `json:"depth"`
	}
	type args struct {
		inner
		Path   string `json:"path"`
		Limit  int    `json:"limit"`
		Offset *int   `json:"offset"`
		Name   string `json:"name"`
	}
	var a args
	raw := `{"path":"a.txt","Limit":"200","offset":" -3 ","depth":"2","name":"42"}`
	if err := decodeArgs(json.RawMessage(raw), &a); err != nil {
		t.Fatalf("数字字符串应被接受: %v", err)
	}
	if a.Limit != 200 || a.Offset == nil || *a.Offset != -3 || a.Depth != 2 || a.Path != "a.txt" || a.Name != "42" {
		t.Errorf("解析结果不对: %+v offset=%v", a, a.Offset)
	}

	for _, bad := range []string{
		`{"limit":"abc"}`,
		`{"limit":"1.5"}`,
		`{"limit":""}`,
		`{"depth":"-1"}`,
		`{"limit":true}`,
	} {
		var b args
		err := decodeArgs(json.RawMessage(bad), &b)
		if err == nil || !strings.Contains(err.Error(), "参数格式不正确") {
			t.Errorf("%s 应报参数格式不正确，实际 %v", bad, err)
		}
	}
}

func TestReadAcceptsNumericStringLimit(t *testing.T) {
	d, dir := newTestDeps(t)
	p := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(p, []byte("l1\nl2\nl3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, isErr := call(t, &readTool{d: d}, map[string]any{"path": p, "offset": "2", "limit": "1"})
	if isErr || !strings.Contains(out, "l2") || strings.Contains(out, "l3") {
		t.Errorf("offset/limit 传字符串也应生效: isErr=%v %s", isErr, out)
	}
}

// callErr 返回调用报的错，不论是协议级错误还是工具结果里的错误；成功时为 nil。
func callErr(h mcp.Handler, args map[string]any) error {
	raw, _ := json.Marshal(args)
	res, err := h.Call(&mcp.CallContext{Ctx: context.Background(), Principal: mcp.Principal{Subject: "tester"}}, raw)
	if err == nil && res.IsError {
		err = errors.New(res.Content[0].Text)
	}
	return err
}

// 参数名写错要说出来并列出可用的，不能当没看见照样执行。
func TestUnknownArgumentIsRejected(t *testing.T) {
	d, dir := newTestDeps(t)
	mark := filepath.Join(dir, "mark")
	err := callErr(&shellTool{d: d}, map[string]any{"command": "touch '" + mark + "'", "timeout": 1})
	if err == nil || !strings.Contains(err.Error(), "timeout") || !strings.Contains(err.Error(), "timeout_ms") || !strings.Contains(err.Error(), "workdir") {
		t.Errorf("应点出写错的参数并列出可用的: %v", err)
	}
	if exists(mark) {
		t.Error("参数写错时命令不该执行")
	}

	// cwd 是常见的叫法，当作 workdir；两个都给就说不准要哪个，报错。
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, isErr := call(t, &shellTool{d: d}, map[string]any{"command": "pwd", "cwd": sub}); isErr || !strings.Contains(out, sub) {
		t.Errorf("cwd 应当作 workdir: %s", out)
	}
	if err := callErr(&shellTool{d: d}, map[string]any{"command": "pwd", "cwd": sub, "workdir": dir}); err == nil || !strings.Contains(err.Error(), "cwd") {
		t.Errorf("cwd 和 workdir 都给应报错: %v", err)
	}
	// 没有 workdir 的工具不认 cwd；键名不分大小写照旧。
	f := filepath.Join(dir, "f.txt")
	writeTestFile(t, f, "hello\n")
	if err := callErr(&readTool{d: d}, map[string]any{"path": f, "cwd": sub}); err == nil {
		t.Error("read 没有 cwd，应报错")
	}
	if out, isErr := call(t, &readTool{d: d}, map[string]any{"Path": f, "LIMIT": "1"}); isErr || !strings.Contains(out, "hello") {
		t.Errorf("键名大小写不同应照常接受: %s", out)
	}
}

// 每个工具对外写出来的参数都得收，写错时列出的也得是全的。
func TestEveryDeclaredArgumentIsAccepted(t *testing.T) {
	d, _ := newFleetDeps(t, config.Fleet{})
	d.Cfg.Tools.Query.Enabled = true
	d.Cfg.Extensions.Skill.Enabled = true
	d.Cfg.Extensions.FleetherdTask.Enabled = true
	d.ProjectMCP = &upstream.ProjectPool{}
	d.Media = &media.Store{}
	tools := append(All(d), &writeTool{d: d}, &listDirTool{d: d})
	if len(tools) < 13 {
		t.Fatalf("工具没有全部启用，只有 %d 个", len(tools))
	}
	for _, h := range tools {
		def := h.Definition()
		err := callErr(h, map[string]any{"no_such_arg": 1})
		if err == nil || !strings.Contains(err.Error(), "no_such_arg") {
			t.Errorf("%s: 不认识的参数应报错: %v", def.Name, err)
			continue
		}
		_, listed, _ := strings.Cut(err.Error(), "可用的参数")
		for name := range def.InputSchema.(map[string]any)["properties"].(map[string]any) {
			if !regexp.MustCompile(`\b` + name + `\b`).MatchString(listed) {
				t.Errorf("%s: 参数 %s 写在说明里却不认: %v", def.Name, name, err)
			}
		}
	}
}
