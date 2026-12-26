package tools

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
)

// upstreamTool 是一个透传给上游 MCP 服务的工具。
// 工具名与参数定义来自配置白名单，定义内容随上游刷新而变化。
type upstreamTool struct {
	d        *Deps
	upstream string
	prefix   string
	tool     string
	// maxOutput 是单次返回的上限，见 capUpstream。
	maxOutput int
}

func (t *upstreamTool) Definition() mcp.ToolDef {
	return t.d.Upstreams.Definition(t.upstream, t.prefix, t.tool)
}

func (t *upstreamTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	res, err := t.d.Upstreams.Call(cc.Ctx, t.upstream, t.tool, raw)
	if err != nil {
		// 上游故障只影响这一个工具，按工具错误返回，让模型看到原因。
		return upstreamFailure(cc, "上游 %s 的工具 %s 调用失败: %v", t.upstream, t.tool, err), nil
	}
	return t.d.capUpstream(cc.Principal, res, t.maxOutput), nil
}

// capUpstream 给上游的返回加上大小上限。limit 以内的一个字节不动；超过时和 shell 一样，完整内容
// 落盘，只返回头尾预览和路径。正文以外的字段（structuredContent 等）截一半就不是合法的 JSON 了，
// 放不下的整个去掉并说明。图片和音频不算在内，原样保留。
func (d *Deps) capUpstream(p mcp.Principal, res *mcp.CallToolResult, limit int) *mcp.CallToolResult {
	if limit <= 0 {
		limit = config.DefaultUpstreamOutputBytes
	}
	raw := res.Raw()
	if len(raw) <= limit {
		return res
	}
	var fields map[string]json.RawMessage
	var blocks []json.RawMessage
	_ = json.Unmarshal(raw, &fields) // 能不能解析，收到上游结果时已经查过
	_ = json.Unmarshal(fields["content"], &blocks)

	var text strings.Builder
	var media []json.RawMessage
	for i, b := range blocks {
		s := string(b)
		switch c := res.Content[i]; c.Type {
		case "image", "audio":
			media = append(media, b)
			continue
		case "text":
			s = c.Text
		}
		if text.Len() > 0 && !strings.HasSuffix(text.String(), "\n") {
			text.WriteByte('\n')
		}
		text.WriteString(s)
	}
	delete(fields, "content")
	size := text.Len()
	for _, v := range fields {
		size += len(v)
	}
	if size <= limit {
		return res
	}

	preview := limit
	if n := d.Cfg.Tools.Shell.PreviewBytes; n > 0 {
		preview = min(n, limit)
	}
	save := func(name, content string) *fleet.CapWriter {
		w := fleet.NewCapWriterWithSpill(limit, d.spillConfig(p, name))
		_, _ = w.Write([]byte(content))
		w.EnsureSpill()
		_ = w.Close()
		return w
	}
	var dropped []string
	kept := 0
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		v := string(fields[k])
		if kept+len(v) <= preview {
			kept += len(v)
			continue
		}
		delete(fields, k)
		name := truncate(k, 64)
		where := d.spillWhere(p, save("upstream-"+name, v).SpillInfo(), true, false)
		if where == "" {
			where = "内容没有留存。"
		}
		dropped = append(dropped, fmt.Sprintf("⚠️ %s 有 %d 字节，已去掉；%s", name, len(v), where))
	}

	var notes []string
	body := text.String()
	if len(body) > preview {
		w := save("upstream", body)
		note := d.spillNotice(p, "", w.SpillInfo(), true, false)
		if note != "" {
			body = w.Clip(preview)
		} else if room := limit - kept; len(body) > room { // 找不回来的，给足上限
			body, note = w.Clip(room), "⚠️ 输出过长，已省略中间部分"
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	first := mcp.TextContent(strings.Join(append(append(notes, dropped...), "", body), "\n"))
	head, _ := json.Marshal(first)
	fields["content"], _ = json.Marshal(append([]json.RawMessage{head}, media...))
	out, err := json.Marshal(fields)
	if err != nil { // 各段都是解析过的 JSON，走不到这里
		return mcp.ToolError("上游的返回超过 %d 字节，截断时出错: %v", limit, err)
	}
	capped := mcp.RawResult(out)
	capped.Content, capped.IsError = []mcp.Content{first}, res.IsError
	capped.Audit = &mcp.CallAudit{Truncated: mcp.Ptr(true)}
	return capped
}

// upstreamFailure 是上游调用失败的返回。报错里已经说清楚请求发没发出去、能不能重试，
// 被叫停的在审计里标好，分发层就不再另加一段说明。
func upstreamFailure(cc *mcp.CallContext, format string, args ...any) *mcp.CallToolResult {
	res := mcp.ToolError(format, args...)
	if cause := mcp.StopCause(cc.Ctx); cause != nil {
		res.Audit = &mcp.CallAudit{}
		res.Audit.MarkStopped(cause)
	}
	return res
}

// upstreamTools 按配置为白名单里的每个上游工具注册一个 handler。
// 工具集合在启动时固定，上游不可达不会改变 tools/list 的稳定性。
func upstreamTools(d *Deps) []mcp.Handler {
	if d.Upstreams == nil {
		return nil
	}
	var out []mcp.Handler
	for _, u := range d.Cfg.Upstreams {
		for _, name := range u.Tools {
			out = append(out, &upstreamTool{d: d, upstream: u.Name, prefix: u.Prefix, tool: name, maxOutput: u.MaxOutputBytes})
		}
	}
	return out
}
