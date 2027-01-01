package tools

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/upstream"
)

// cannedUpstream 是一个上游，工具 get 总是原样返回 *result 这段 JSON。
func cannedUpstream(t *testing.T, result *string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := `{"protocolVersion":"2025-06-18"}`
		switch req.Method {
		case "tools/list":
			out = `{"tools":[{"name":"get","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			out = *result
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, out)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// upstreamCases 让同一段检查在 upstreams 和 project_mcp 两条路上各跑一遍。
func upstreamCases(t *testing.T, check func(t *testing.T, d *Deps, call func(result string) (*mcp.CallToolResult, string))) {
	for _, kind := range []string{"upstreams", "project_mcp"} {
		t.Run(kind, func(t *testing.T) {
			var result string
			url := cannedUpstream(t, &result)
			d, dir := newTestDeps(t)
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			d.Cfg.Tools.Shell.PreviewBytes = 1000
			var h mcp.Handler
			args := map[string]any{}
			if kind == "upstreams" {
				u := config.Upstream{Name: "ci", URL: url, Prefix: "ci", Tools: []string{"get"}, MaxOutputBytes: 5000}
				d.Cfg.Upstreams = []config.Upstream{u}
				d.Upstreams = upstream.New(d.Cfg.Upstreams, log)
				t.Cleanup(d.Upstreams.Close)
				h = upstreamTools(d)[0]
			} else {
				d.Cfg.ProjectMCP = config.ProjectMCP{Enabled: true, AllowedRoots: []string{dir}, MaxOutputBytes: 5000}
				writeTestFile(t, filepath.Join(dir, ".mcp.json"), `{"mcpServers":{"ci":{"type":"http","url":"`+url+`"}}}`)
				d.ProjectMCP = upstream.NewProjectPool(d.Cfg.ProjectMCP, nil, log)
				t.Cleanup(d.ProjectMCP.Close)
				h = &projectMCPTool{d: d}
				args = map[string]any{"action": "call", "workdir": dir, "server": "ci", "tool": "get"}
			}
			check(t, d, func(r string) (*mcp.CallToolResult, string) {
				t.Helper()
				result = r
				res := callResult(t, h, args)
				out, err := json.Marshal(res)
				if err != nil {
					t.Fatal(err)
				}
				return res, string(out)
			})
		})
	}
}

var spillPathRE = regexp.MustCompile(`落盘至 ([^\s（]+)`)

// 没超限的逐字节不变，图片不算在内，也不落盘。
func TestUpstreamResultUnderLimitIsUntouched(t *testing.T) {
	img := `{"type":"image","data":"` + strings.Repeat("QUJD", 5000) + `","mimeType":"image/png"}`
	upstreamCases(t, func(t *testing.T, d *Deps, call func(string) (*mcp.CallToolResult, string)) {
		for _, raw := range []string{
			`{"content":[{"type":"text","text":"a<b>&é中"},{"type":"weird","x":{"y":1}}],"structuredContent":{"b":1,"a":2},"_meta":{"k":"v"},"future":true}`,
			`{"content":[{"type":"text","text":` + quoteJSON(strings.Repeat("x", 4900)) + `}],"isError":false}`,
			`{"content":[{"type":"text","text":"` + strings.Repeat(`\u4e2d`, 1500) + `"}]}`, // 转义后 9000 字节，实际 4500
			`{"content":[{"type":"text","text":"看图"},` + img + `]}`,
		} {
			// 有没有转义由协议层序列化时决定，这里和直接透传的写法比。
			want, _ := json.Marshal(json.RawMessage(raw))
			res, got := call(raw)
			if got != string(want) {
				t.Errorf("不该改动: %.200s\n得到 %.200s", want, got)
			}
			if res.Audit != nil {
				t.Errorf("没截断不该标 truncated: %+v", res.Audit)
			}
		}
		if _, err := os.Stat(d.SpillDir); !os.IsNotExist(err) {
			t.Errorf("没超限不该落盘: %v", err)
		}
	})
}

// 超限时返回头尾和路径，文件里是完整内容；structuredContent 去掉并说明；图片、isError 和其它小字段保留。
func TestUpstreamResultOverLimit(t *testing.T) {
	var lines strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&lines, "第 %d 行\n", i)
	}
	long := lines.String()
	img := `{"type":"image","data":"QUJD","mimeType":"image/png"}`
	big := `{"rows":"` + strings.Repeat("r", 6000) + `"}`
	upstreamCases(t, func(t *testing.T, d *Deps, call func(string) (*mcp.CallToolResult, string)) {
		res, out := call(`{"content":[{"type":"text","text":` + quoteJSON(long) + `},` + img + `,{"type":"text","text":"尾巴"}],` +
			`"structuredContent":` + big + `,"isError":true,"_meta":{"k":"v"}}`)
		if len(out) > 3000 {
			t.Errorf("应只剩预览，实际 %d 字节", len(out))
		}
		has(t, out, "第 0 行", "尾巴", "中间省略", "structuredContent 有 6011 字节，已去掉", `"isError":true`, `"_meta":{"k":"v"}`, img)
		hasNot(t, out, `"structuredContent":`, "rrrr")
		if !res.IsError || res.Audit == nil || res.Audit.Truncated == nil || !*res.Audit.Truncated {
			t.Errorf("isError 应保留，审计应标 truncated: %+v", res)
		}
		paths := spillPathRE.FindAllStringSubmatch(resultText(res), -1)
		if len(paths) != 2 {
			t.Fatalf("应给出两个文件: %s", resultText(res))
		}
		for i, want := range []string{long + "尾巴", big} {
			if data, err := os.ReadFile(paths[i][1]); err != nil || string(data) != want {
				t.Errorf("第 %d 个文件应是完整内容: %d 字节, %v", i+1, len(data), err)
			}
		}

		// 正文很短、只有 structuredContent 大：正文原样，structuredContent 去掉。
		_, out = call(`{"content":[{"type":"text","text":"共 1 行"}],"structuredContent":` + big + `}`)
		has(t, out, "共 1 行", "structuredContent 有 6011 字节，已去掉", "落盘至")
		hasNot(t, out, "省略")
		// 正文大、structuredContent 小：留着，翻页游标之类的还用得上。
		_, out = call(`{"content":[{"type":"text","text":` + quoteJSON(long) + `}],"structuredContent":{"next":"abc"}}`)
		has(t, out, `"structuredContent":{"next":"abc"}`, "落盘至")
		// 认不得的内容块按原始 JSON 写进文件。
		res, _ = call(`{"content":[{"type":"resource","resource":{"uri":"x://1","text":` + quoteJSON(strings.Repeat("z", 6000)) + `}}]}`)
		p := spillPathRE.FindStringSubmatch(resultText(res))
		if p == nil {
			t.Fatalf("应给出路径: %s", resultText(res))
		}
		if data, _ := os.ReadFile(p[1]); !strings.Contains(string(data), "x://1") || strings.Count(string(data), "z") != 6000 {
			t.Errorf("文件里应有整个内容块: %d 字节", len(data))
		}
	})
}

// 没法落盘时找不回来：头尾给足上限，照实说没有留存。
func TestUpstreamResultOverLimitWithoutSpill(t *testing.T) {
	upstreamCases(t, func(t *testing.T, d *Deps, call func(string) (*mcp.CallToolResult, string)) {
		d.Cfg.Tools.Shell.MaxSpillBytes = 0
		_, out := call(`{"content":[{"type":"text","text":` + quoteJSON(strings.Repeat("Z", 9000)) + `}],"structuredContent":{"r":"` + strings.Repeat("r", 6000) + `"}}`)
		if n := strings.Count(out, "Z"); n < 4900 || n > 5000 {
			t.Errorf("应给足 5000 字节，实际 %d", n)
		}
		has(t, out, "已省略中间部分", "没有留存")
		hasNot(t, out, "落盘")
	})
}

// 没配上限时默认 100 KB。
func TestUpstreamResultDefaultLimit(t *testing.T) {
	d, _ := newTestDeps(t)
	result := func(n int) *mcp.CallToolResult {
		res := mcp.RawResult(json.RawMessage(`{"content":[{"type":"text","text":"` + strings.Repeat("x", n) + `"}]}`))
		res.Content = []mcp.Content{mcp.TextContent(strings.Repeat("x", n))}
		return res
	}
	if in := result(100_000); d.capUpstream(mcp.Principal{}, in, 0) != in {
		t.Error("正好 100000 字节应原样返回")
	}
	if out := resultText(d.capUpstream(mcp.Principal{}, result(100_001), 0)); len(out) > 17_000 || !strings.Contains(out, "落盘至") {
		t.Errorf("超过应只给预览: %d 字节", len(out))
	}
}
