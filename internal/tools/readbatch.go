package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
)

const (
	// maxReadParts 是 read 一次最多读几段。
	maxReadParts = 20
	// maxReadLine 只为防止行号相加溢出。
	maxReadLine = 1 << 30
	// segNoteBytes 是每段标题里除路径外的说明（大小、行号、给全没有）最多占多少字节。
	segNoteBytes = 100
)

// readItem 是 read 的 files 里的一项，也用来写出"接着读"的参数。
type readItem struct {
	Path   string `json:"path"`
	Offset int    `json:"offset,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// readSeg 是一段的进展。problem 非空表示这段读不了。
type readSeg struct {
	readItem
	abs     string
	st      fleet.FileInfo
	max     int // 最多取回这么多字节：一批合计约等于单个文件的读取上限
	data    fleet.PartData
	problem string
}

// readFiles 一次读多段。每段的路径检查、审计和单个读取是同一套（resolvePath、statProblem）；
// 远端先用一条 ssh 看全部文件的状态，查过真实位置之后，再用一条 ssh 把能读的都取回来。
func (t *readTool) readFiles(cc *mcp.CallContext, target targetInfo, a readArgs) *mcp.CallToolResult {
	if strings.TrimSpace(a.Path) != "" || a.Offset > 0 || a.Limit > 0 {
		return mcp.ToolError("path、offset、limit 和 files 不能一起给，没有读取：读一段用 path，读多段全部写进 files，每项各有自己的 path、offset、limit")
	}
	if len(a.Files) > maxReadParts {
		return mcp.ToolError("files 一次最多 %d 段，这次给了 %d 段，没有读取；请分几次读", maxReadParts, len(a.Files))
	}
	fs := t.d.Cfg.Tools.FS
	fsys, guard := t.d.fsFor(target)
	segs := make([]*readSeg, len(a.Files))

	index := map[string]int{} // 同一个文件只看一次状态
	var paths []string
	for i, raw := range a.Files {
		s := &readSeg{}
		segs[i] = s
		if err := decodeArgs(raw, &s.readItem); err != nil {
			s.problem = err.Error()
			continue
		}
		s.Offset, s.Limit = min(max(s.Offset, 1), maxReadLine), min(max(s.Limit, 0), maxReadLine)
		if s.abs, s.problem = t.resolvePath(cc, target, guard, s.Path); s.problem != "" {
			continue
		}
		if _, ok := index[s.abs]; !ok {
			index[s.abs] = len(paths)
			paths = append(paths, s.abs)
		}
	}
	stats, err := fsys.StatMany(cc.Ctx, paths)
	if err != nil {
		return t.batchError(target, err)
	}

	var parts []fleet.Part
	var ready []*readSeg
	hint := true
	for _, s := range segs {
		if s.problem != "" {
			continue
		}
		r := stats[index[s.abs]]
		s.st = r.Info
		if s.problem = t.statProblem(cc, target, guard, s.Path, s.abs, r.Info, r.Err, hint); s.problem != "" {
			// 找候选文件名在远端要多一条 ssh，一批里只找一次。
			hint = hint && !(target.remote && r.Err != nil)
			continue
		}
		n := s.Limit
		if n == 0 {
			n = fs.DefaultLines
		}
		s.max = max(fs.MaxReadBytes/len(segs), fs.MaxOutputBytes)
		ready = append(ready, s)
		parts = append(parts, fleet.Part{
			Path: s.abs, From: s.Offset, N: n + 1, // 多要一行，用来判断后面还有没有
			MaxBytes: s.max,
		})
	}
	data, err := fsys.ReadParts(cc.Ctx, parts)
	if err != nil {
		return t.batchError(target, err)
	}
	for i, s := range ready {
		s.data = data[i]
		s.problem = contentProblem(target, s)
	}
	return t.renderFiles(target, segs, a)
}

func (t *readTool) batchError(target targetInfo, err error) *mcp.CallToolResult {
	if isConnectError(err) {
		return mcp.ToolError("%s", targetError(target.name, err))
	}
	return mcp.ToolError("%s读取失败：%v", label(target), err)
}

// contentProblem 说明取回来的内容为什么不能按文本显示，能显示返回空。
func contentProblem(target targetInfo, s *readSeg) string {
	switch {
	case s.data.Err != nil:
		return fmt.Sprintf("%s读取 %s 失败：%v", label(target), s.abs, s.data.Err)
	case isImageHead(s.data.Head):
		return fmt.Sprintf("%s%s 是图片，files 里不返回图片；请用 path 单独读它", label(target), s.abs)
	case isBinary(s.data.Head):
		return binaryNote(target, s.abs, s.st.Size, s.data.Head)
	case len(s.data.Lines) == 0 && s.Offset > 1:
		return fmt.Sprintf("%s%s（%s）没有第 %d 行，文件没有这么长", label(target), s.abs, humanBytes(s.st.Size), s.Offset)
	}
	return ""
}

func isImageHead(head []byte) bool {
	_, ok := sniffImageMime(head)
	return ok
}

// renderFiles 按顺序拼出各段，合计不超过 max_output_bytes；没给全的在开头列出接着读的参数。
func (t *readTool) renderFiles(target targetInfo, segs []*readSeg, a readArgs) *mcp.CallToolResult {
	fs := t.d.Cfg.Tools.FS
	var body strings.Builder
	var rest []readItem
	metas := make([]map[string]any, len(segs))
	failed, shown := 0, 0
	// left 是正文还能放多少字节：每段的标题和报错一定会给，先留出来。
	left := fs.MaxOutputBytes
	titles := make([]string, len(segs))
	for i, s := range segs {
		name := s.abs
		if name == "" {
			name = truncate(s.Path, 300)
		}
		metas[i] = map[string]any{"path": name}
		titles[i] = fmt.Sprintf("\n\n=== [%d/%d] %s", i+1, len(segs), name)
		left -= len(titles[i]) + len(s.problem) + segNoteBytes
	}
	for i, s := range segs {
		title, meta := titles[i], metas[i]
		if s.problem != "" {
			failed++
			meta["error"] = s.problem
			fmt.Fprintf(&body, "%s 失败 ===\n%s", title, s.problem)
			continue
		}
		meta["size_bytes"] = s.st.Size

		data, limit := s.data.Lines, s.Limit
		if limit == 0 {
			limit = fs.DefaultLines
		}
		capped := len(data) >= s.max
		if j := bytes.LastIndexByte(data, '\n'); capped && j >= 0 {
			data = data[:j+1] // 最后一行没取全，留给下一次
		}
		text, m := formatLines(string(data), s.Offset-1, 1, limit, fs.MaxLineChars, max(left, 1), a.Raw)
		if shown > 0 && len(text) > left { // 连一行都放不下了；第一段总会给，保证接着读能往前走
			rest = append(rest, readItem{s.abs, s.Offset, s.Limit})
			meta["omitted"], meta["next_offset"] = true, s.Offset
			fmt.Fprintf(&body, "%s（%s）没给：放不下了 ===", title, humanBytes(s.st.Size))
			continue
		}
		shown++
		left -= len(text)
		start, end := m["start_line"].(int), m["end_line"].(int)
		more := capped || m["truncated_lines"] == true
		meta["start_line"], meta["end_line"], meta["truncated_lines"] = start, end, more
		span := fmt.Sprintf("第 %d-%d 行", start, end)
		if end < start {
			span = "空文件"
		}
		switch given := end - start + 1; {
		case !more:
			if end >= start {
				span += "，到文件末尾"
			}
		case s.Limit > 0 && given >= s.Limit: // 要的都给了，只是文件还没完
			meta["next_offset"] = end + 1
			span += "，后面还有"
		default:
			meta["next_offset"] = end + 1
			span += "，没给全"
			next := readItem{Path: s.abs, Offset: end + 1}
			if s.Limit > 0 {
				next.Limit = s.Limit - given
			}
			rest = append(rest, next)
		}
		fmt.Fprintf(&body, "%s（%s）%s ===\n%s", title, humanBytes(s.st.Size), span, text)
	}

	var head strings.Builder
	fmt.Fprintf(&head, "%s共 %d 段", label(target), len(segs))
	if failed > 0 {
		fmt.Fprintf(&head, "，其中 %d 段失败", failed)
	}
	if len(rest) > 0 {
		var list bytes.Buffer
		enc := json.NewEncoder(&list)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(rest)
		fmt.Fprintf(&head, "\n有 %d 段没给全（单次最多返回约 %d 字节，没写 limit 的一段最多 %d 行）；接着读用 files=%s",
			len(rest), fs.MaxOutputBytes, fs.DefaultLines, strings.TrimSpace(list.String()))
	}
	if a.ImageURL {
		head.WriteString("\n注意：image_url 对 files 不生效，本次已忽略")
	}
	meta := map[string]any{"files": metas}
	if target.labeled {
		meta["target"] = target.name
	}
	res := mcp.Text(head.String() + body.String()).WithStructured(meta)
	res.IsError = failed == len(segs)
	return res
}
