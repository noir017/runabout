package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
)

// edit 按"原文 → 新文本"替换改文件（业界常说的 str_replace）。Claude Code、
// Gemini CLI 都用这种格式，非 OpenAI 模型用它比 V4A 补丁更少出错；
// 一次改多处、多文件、重命名和删除仍交给 apply_patch。

type editTool struct{ d *Deps }

type editArgs struct {
	Target     string `json:"target"`
	Path       string `json:"path"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

func (t *editTool) Definition() mcp.ToolDef {
	return t.DefinitionFor(mcp.Principal{})
}

func (t *editTool) DefinitionFor(p mcp.Principal) mcp.ToolDef {
	return mcp.ToolDef{
		Name:  "edit",
		Title: "替换文件中的文本",
		Description: `把文件里的 old_string 换成 new_string，改一处时用它最省事。

- old_string 要和文件内容一字不差（含缩进和换行），且在文件里只出现一次；出现多次时多带几行上下文让它唯一，或设 replace_all=true 全部替换。
- 从 read 的输出里抄原文时，去掉每行前面的行号和 tab。
- 只差行首、行尾空白时会按整行放宽匹配，结果里会提示。
- 成功后回显改动附近的新内容（带行号），可直接核对缩进，不必再 read。
- old_string 留空表示新建文件，new_string 就是全部内容；文件已存在时拒绝。
- 一次改多处或多个文件、重命名、删除文件，用 apply_patch。`,
		InputSchema: t.d.schemaWithTargetFor(p, map[string]any{
			"path":        strProp("文件路径，绝对或相对（相对于默认工作目录）"),
			"old_string":  strProp("要替换的原文，须与文件内容完全一致；留空表示新建文件"),
			"new_string":  strProp("替换成的新文本；留空表示删掉 old_string"),
			"replace_all": boolProp("替换所有出现的 old_string，默认 false（要求只出现一次）"),
		}, "path", "old_string", "new_string"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: mcp.Ptr(true)},
	}
}

func (t *editTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var a editArgs
	if err := decodeArgs(raw, &a); err != nil {
		return nil, mcp.Errorf(mcp.CodeInvalidParams, "%s", err.Error())
	}
	if a.OldString == a.NewString {
		return mcp.ToolError("old_string 和 new_string 相同，没有要改的内容"), nil
	}
	target, err := t.d.resolveTargetFor(cc.Principal, a.Target)
	if err != nil {
		return mcp.ToolError("%s", err.Error()), nil
	}
	fsys, guard := t.d.fsFor(target)
	abs, err := resolveWritePath(t.d, target, guard, a.Path)
	if err != nil {
		t.d.Audit.PolicyTarget(cc.Principal, cc.SessionID, "edit", auditTarget(target), "denied", "path-deny", a.Path, "", err.Error())
		return mcp.ToolError("%s", err.Error()), nil
	}
	st, statErr := fsys.Stat(cc.Ctx, abs)
	if statErr != nil && isConnectError(statErr) {
		return mcp.ToolError("%s", targetError(target.name, statErr)), nil
	}
	if statErr == nil && st.IsDir {
		return mcp.ToolError("%s%s 是目录", label(target), abs), nil
	}
	if a.OldString == "" && (statErr == nil || errors.Is(statErr, os.ErrNotExist)) {
		return t.create(cc, target, fsys, abs, statErr == nil, a.NewString), nil
	}
	if statErr != nil {
		msg := fmt.Sprintf("%s无法访问 %s：%v", label(target), abs, statErr)
		if hint := missingFileHint(cc.Ctx, t.d, target, guard, abs, statErr); hint != "" {
			msg += "\n" + hint
		}
		return mcp.ToolError("%s", msg), nil
	}
	if err := editable(st); err != nil {
		return mcp.ToolError("%s%s %s", label(target), abs, err.Error()), nil
	}
	if limit := int64(t.d.Cfg.Tools.FS.MaxReadBytes); st.Size > limit {
		return mcp.ToolError("%s%s 有 %s，超过 edit 能处理的上限 %s",
			label(target), abs, humanBytes(st.Size), humanBytes(limit)), nil
	}
	// 从这里到写完都在同一把锁里：同时改这个文件的其它调用排在后面，读到的是改过的内容。
	unlock, err := t.d.files.lock(cc.Ctx, target.name, st.RealPath)
	if err != nil {
		return mcp.ToolError("%s等待 %s 的其它改动时调用已结束，没有改动", label(target), abs), nil
	}
	defer unlock()
	data, err := fsys.ReadFile(cc.Ctx, st.RealPath)
	if err != nil {
		if isConnectError(err) {
			return mcp.ToolError("%s", targetError(target.name, err)), nil
		}
		return mcp.ToolError("%s读取 %s 失败：%v", label(target), abs, err), nil
	}
	if isBinary(data) {
		return mcp.ToolError("%s%s 是二进制文件，无法按文本替换", label(target), abs), nil
	}

	res, err := replaceText(string(data), a.OldString, a.NewString, a.ReplaceAll)
	if err != nil {
		return mcp.ToolError("%s%s：%s\n\n（文件没有被改动）", label(target), abs, err.Error()), nil
	}
	if err := fsys.Replace(cc.Ctx, st.RealPath, data, []byte(res.content)); err != nil {
		return mcp.ToolError("%s写入 %s 失败：%s", label(target), abs, writeFailure(err)), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s已修改 %s：替换 %d 处", label(target), abs, res.count)
	if res.count > 1 {
		fmt.Fprintf(&sb, "（原文件%s）", lineList(res.lines))
	}
	if res.how != "exact" {
		fmt.Fprintf(&sb, "\n提示：按%s匹配（文件里的空白与 old_string 不完全一致），new_string 原样写入，请核对下面的缩进", res.how)
	}
	sb.WriteString("\n\n" + editSnippet(res.content, res.start, res.end, t.d.Cfg.Tools.FS.MaxLineChars))

	meta := map[string]any{
		"path": abs, "replacements": res.count, "match": res.how,
		"start_line": res.start, "end_line": res.end,
	}
	if target.labeled {
		meta["target"] = target.name
	}
	return mcp.Text(sb.String()).WithStructured(meta), nil
}

func (t *editTool) create(cc *mcp.CallContext, target targetInfo, fsys fleet.FS, abs string, exists bool, content string) *mcp.CallToolResult {
	if exists {
		return mcp.ToolError("%s%s 已存在。old_string 留空只用于新建文件；要改动请在 old_string 里给出要替换的原文",
			label(target), abs)
	}
	if err := fsys.MkdirAll(cc.Ctx, filepath.Dir(abs)); err != nil {
		if isConnectError(err) {
			return mcp.ToolError("%s", targetError(target.name, err))
		}
		return mcp.ToolError("%s创建目录 %s 失败：%v", label(target), filepath.Dir(abs), err)
	}
	if err := fsys.Create(cc.Ctx, abs, []byte(content)); err != nil {
		return mcp.ToolError("%s新建 %s 失败：%s", label(target), abs, writeFailure(err))
	}
	lines := lineCount(content)
	meta := map[string]any{"path": abs, "created": true, "lines": lines}
	if target.labeled {
		meta["target"] = target.name
	}
	return mcp.Text(fmt.Sprintf("%s已新建 %s（%d 行）", label(target), abs, lines)).WithStructured(meta)
}

// editable 报告一个已有的路径能不能按文本改；错误接在路径后面读。
func editable(st fleet.FileInfo) error {
	switch {
	case st.Special != "":
		return fmt.Errorf("是%s，不是普通文件，不能按文本改", st.Special)
	case st.RealPath == "":
		return errors.New("是软链，而这台机器没有 readlink，查不出它指向哪；请直接给出真实路径")
	}
	return nil
}

// writeFailure 说明一次写入为什么没成、文件现在是什么样、接下来怎么办。
func writeFailure(err error) string {
	var unsure *fleet.UncertainError
	var refused *fleet.RefusedError
	switch {
	case errors.As(err, &refused):
		return err.Error() + "\n文件没有改动。确定要改的话，可以用 shell 原地写（cat > 文件），但写到一半失败会损坏它，先留好备份。"
	case errors.As(err, &unsure):
		msg := err.Error() + "。\n请先用 read 确认是哪一种，再决定要不要重做。"
		if isConnectError(err) {
			msg += connectHint()
		}
		return msg
	case isConnectError(err):
		return err.Error() + "\n文件没有改动。" + connectHint()
	case errors.Is(err, fleet.ErrConflict):
		return err.Error() + "。\n请重新 read 一遍，按现在的内容再改。"
	}
	return err.Error() + "\n文件没有改动。"
}

// editResult 是一次文本替换的结果。
type editResult struct {
	content string
	count   int    // 替换了几处
	lines   []int  // 每处在原文件里的起始行号（1-based）
	how     string // "exact" 或 lineMatchers 里放宽规则的名字
	// start/end 是第一处改动在新内容里的行范围（1-based，闭区间），用于回显。
	start, end int
}

// replaceText 先按原文精确替换；找不到时按整行放宽空白再找一次（规则与 apply_patch 相同）。
// 匹配到多处而没要求 replace_all 时报错，并列出各处行号。
func replaceText(original, old, repl string, all bool) (editResult, error) {
	// 模型给的文本总是 \n 换行；文件是 CRLF 时换成文件的写法再匹配和写入。
	if strings.Contains(original, "\r\n") && !strings.Contains(old, "\r\n") {
		old, repl = toCRLF(old), toCRLF(repl)
	}

	if n := strings.Count(original, old); n > 0 {
		at := occurrenceLines(original, old)
		if n > 1 && !all {
			return editResult{}, fmt.Errorf("old_string 在文件里出现了 %d 次（%s）。"+
				"请多带几行上下文让它只出现一次，或设 replace_all=true 全部替换", n, lineList(at))
		}
		start := at[0]
		return editResult{
			content: strings.ReplaceAll(original, old, repl), count: n, lines: at, how: "exact",
			start: start, end: start + strings.Count(repl, "\n"),
		}, nil
	}

	fileLines := splitKeepEnding(original)
	oldLines := splitKeepEnding(old)
	if slices.ContainsFunc(oldLines, func(l string) bool { return strings.TrimSpace(l) != "" }) {
		for _, m := range lineMatchers[1:] {
			starts := findAllBlocks(fileLines, oldLines, m.eq)
			if len(starts) == 0 {
				continue
			}
			at := make([]int, len(starts))
			for i, s := range starts {
				at[i] = s + 1
			}
			if len(starts) > 1 && !all {
				return editResult{}, fmt.Errorf("按%s放宽后，old_string 能对上 %d 处（%s）。"+
					"请多带几行上下文让它只对上一处，或设 replace_all=true 全部替换", m.name, len(starts), lineList(at))
			}
			newLines := splitKeepEnding(repl)
			lines := slices.Clone(fileLines)
			for i := len(starts) - 1; i >= 0; i-- {
				s := starts[i]
				nl := newLines
				// old_string 常从缩进之后开始抄（精确匹配时缩进会原样留下）；整行替换时
				// 若新旧首行都没带缩进，就沿用文件那一行的缩进，别把它吃掉。
				if len(nl) > 0 && nl[0] != "" && leadingWS(oldLines[0]) == "" && leadingWS(nl[0]) == "" {
					nl = slices.Clone(nl)
					nl[0] = leadingWS(fileLines[s]) + nl[0]
				}
				lines = slices.Replace(lines, s, s+len(oldLines), nl...)
			}
			content := strings.Join(lines, "\n")
			if len(lines) > 0 && strings.HasSuffix(original, "\n") {
				content += "\n"
			}
			return editResult{
				content: content, count: len(starts), lines: at, how: m.name,
				start: at[0], end: at[0] + len(newLines) - 1,
			}, nil
		}
	}
	return editResult{}, editNotFound(fileLines, oldLines)
}

// findAllBlocks 返回 expected 在 lines 里所有互不重叠的出现位置（0-based 起始下标）。
func findAllBlocks(lines, expected []string, eq func(a, b string) bool) []int {
	var starts []int
	for s := 0; s+len(expected) <= len(lines); {
		if blockAt(lines, expected, s, eq) {
			starts = append(starts, s)
			s += len(expected)
			continue
		}
		s++
	}
	return starts
}

// readLinePrefix 匹配 read 输出的行号前缀（"    12\t"）。
var readLinePrefix = regexp.MustCompile(`^\s*\d+\t`)

func editNotFound(fileLines, oldLines []string) error {
	var sb strings.Builder
	sb.WriteString("old_string 在文件里找不到。")
	numbered := 0
	for _, l := range oldLines {
		if readLinePrefix.MatchString(l) {
			numbered++
		}
	}
	if numbered > 0 && numbered == len(oldLines) {
		sb.WriteString("它每行开头都像 read 输出的行号，去掉行号和后面的 tab 再试。")
	}
	sb.WriteString("\n期望匹配的内容（前 5 行）：\n" + indentLines(firstN(oldLines, 5), "  | "))
	sb.WriteString("\n" + closestContextSnippet(fileLines, oldLines, "", 0))
	sb.WriteString("\n\n请对照实际内容重新给出 old_string，要一字不差（含缩进）。")
	return errors.New(sb.String())
}

// occurrenceLines 返回 sub 在 s 里每次（不重叠）出现的起始行号（1-based）。
func occurrenceLines(s, sub string) []int {
	var at []int
	line, pos := 1, 0
	for {
		i := strings.Index(s[pos:], sub)
		if i < 0 {
			return at
		}
		line += strings.Count(s[pos:pos+i], "\n")
		at = append(at, line)
		line += strings.Count(sub, "\n")
		pos += i + len(sub)
	}
}

// lineList 把行号列表写成"第 3、10、22 行"，过长时只列前 10 个。
func lineList(at []int) string {
	const maxShown = 10
	parts := make([]string, 0, min(len(at), maxShown))
	for i, n := range at {
		if i == maxShown {
			break
		}
		parts = append(parts, fmt.Sprint(n))
	}
	s := "第 " + strings.Join(parts, "、") + " 行"
	if len(at) > maxShown {
		s += fmt.Sprintf("等 %d 处", len(at))
	}
	return s
}

// editSnippet 回显新内容第 start..end 行（1-based，闭区间）及前后各 2 行，
// 省得模型为了核对缩进再 read 一次；改动很长时只留头尾。
func editSnippet(content string, start, end, maxLineChars int) string {
	const context, keep = 2, 6
	lines := splitKeepEnding(content)
	if len(lines) == 0 {
		return "（文件现在是空的）"
	}
	end = max(end, start)
	from := min(max(start-1-context, 0), len(lines)-1)
	to := min(end+context, len(lines))
	var sb strings.Builder
	fmt.Fprintf(&sb, "改动后第 %d-%d 行：", from+1, to)
	for i := from; i < to; i++ {
		if to-from > 2*keep+1 && i == from+keep {
			fmt.Fprintf(&sb, "\n   …（省略 %d 行）…", to-from-2*keep)
			i = to - keep - 1
			continue
		}
		ln := strings.TrimSuffix(lines[i], "\r")
		if maxLineChars > 0 && len(ln) > maxLineChars {
			ln = truncate(ln, maxLineChars)
		}
		fmt.Fprintf(&sb, "\n%6d\t%s", i+1, ln)
	}
	return sb.String()
}

func leadingWS(s string) string {
	return s[:len(s)-len(strings.TrimLeft(s, " \t"))]
}

func toCRLF(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}

func lineCount(s string) int {
	n := strings.Count(s, "\n")
	if s != "" && !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}
