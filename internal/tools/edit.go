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
	if res := stoppedUntouched(cc, target); res != nil {
		return res, nil
	}
	if denied := checkRealPath(target, guard, st, true); denied != nil {
		t.d.Audit.PolicyTarget(cc.Principal, cc.SessionID, "edit", auditTarget(target), "denied", "path-deny", a.Path, "", denied.Error())
		return mcp.ToolError("%s", denied.Error()), nil
	}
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
	unlock, res := t.d.lockFiles(cc, target, st.RealPath)
	if res != nil {
		return res, nil
	}
	defer unlock()
	data, err := fsys.ReadFile(cc.Ctx, st.RealPath)
	if res := stoppedUntouched(cc, target); res != nil {
		return res, nil
	}
	if err != nil {
		if isConnectError(err) {
			return mcp.ToolError("%s", targetError(target.name, err)), nil
		}
		return mcp.ToolError("%s读取 %s 失败：%v", label(target), abs, err), nil
	}
	if isBinary(data) {
		return mcp.ToolError("%s%s 是二进制文件，无法按文本替换", label(target), abs), nil
	}

	edited, err := replaceText(string(data), a.OldString, a.NewString, a.ReplaceAll)
	if err != nil {
		return mcp.ToolError("%s%s：%s\n\n（文件没有被改动）", label(target), abs, err.Error()), nil
	}
	if err := encodingClash(string(data), edited.content); err != nil {
		return mcp.ToolError("%s%s %s\n\n（文件没有被改动）", label(target), abs, err.Error()), nil
	}
	if err := fsys.Replace(cc.Ctx, st.RealPath, data, []byte(edited.content)); err != nil {
		return mcp.ToolError("%s写入 %s 失败：%s", label(target), abs, writeFailure(err)), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s已修改 %s：替换 %d 处", label(target), abs, edited.count)
	if edited.count > 1 {
		fmt.Fprintf(&sb, "（原文件%s）", lineList(edited.lines))
	}
	if edited.how != "exact" {
		fmt.Fprintf(&sb, "\n提示：按%s匹配（文件里的空白与 old_string 不完全一致），new_string 原样写入，请核对下面的缩进", edited.how)
	}
	sb.WriteString("\n\n" + editSnippet(edited.content, edited.start, edited.end, t.d.Cfg.Tools.FS.MaxLineChars))

	meta := map[string]any{
		"path": abs, "replacements": edited.count, "match": edited.how,
		"start_line": edited.start, "end_line": edited.end,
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
	var half *halfMovedError
	switch {
	case errors.As(err, &half):
		return err.Error() + "\n请确认旧文件还在不在，不需要就用 shell 删掉。"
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
	// 模型给的文本总是 \n 换行。文件里两种换行混着时，匹配两种都试，写入跟着改动处那一行的。
	olds := []string{old}
	if strings.Contains(old, "\n") && !strings.Contains(old, "\r\n") && strings.Contains(original, "\r\n") {
		olds = append(olds, toCRLF(old))
	}
	keepEOL := strings.Contains(old, "\r\n") || strings.Contains(repl, "\r\n") // 明写了 CRLF 的原样用
	if hits := findOccurrences(original, olds); len(hits) > 0 {
		at := make([]int, len(hits))
		for i, h := range hits {
			at[i] = strings.Count(original[:h[0]], "\n") + 1
		}
		if len(hits) > 1 && !all {
			return editResult{}, fmt.Errorf("old_string 在文件里出现了 %d 次（%s）。"+
				"请多带几行上下文让它只出现一次，或设 replace_all=true 全部替换", len(hits), lineList(at))
		}
		var sb strings.Builder
		from := 0
		for _, h := range hits {
			sb.WriteString(original[from:h[0]])
			if !keepEOL && eolAt(original, h[0]) == "\r\n" {
				sb.WriteString(toCRLF(repl))
			} else {
				sb.WriteString(repl)
			}
			from = h[1]
		}
		sb.WriteString(original[from:])
		return editResult{
			content: sb.String(), count: len(hits), lines: at, how: "exact",
			start: at[0], end: at[0] + strings.Count(repl, "\n"),
		}, nil
	}

	fileLines := splitFileLines(original)
	texts := lineTexts(fileLines)
	oldLines := splitKeepEnding(strings.ReplaceAll(old, "\r\n", "\n"))
	if slices.ContainsFunc(oldLines, func(l string) bool { return strings.TrimSpace(l) != "" }) {
		for _, m := range lineMatchers { // 换行混着时，整行一字不差的也要到这里才对得上
			starts := findAllBlocks(texts, oldLines, m.eq)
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
			newLines := splitKeepEnding(strings.ReplaceAll(repl, "\r\n", "\n"))
			lines := slices.Clone(fileLines)
			for i := len(starts) - 1; i >= 0; i-- {
				s := starts[i]
				nl := make([]fileLine, len(newLines))
				for k, text := range newLines {
					nl[k] = fileLine{text: text, eol: fileLines[s].eol}
				}
				// old_string 常从缩进之后开始抄（精确匹配时缩进会原样留下）；整行替换时
				// 若新旧首行都没带缩进，就沿用文件那一行的缩进，别把它吃掉。
				if len(nl) > 0 && nl[0].text != "" && leadingWS(oldLines[0]) == "" && leadingWS(nl[0].text) == "" {
					nl[0].text = leadingWS(texts[s]) + nl[0].text
				}
				lines = slices.Replace(lines, s, s+len(oldLines), nl...)
			}
			return editResult{
				content: joinFileLines(lines, original), count: len(starts), lines: at, how: m.name,
				start: at[0], end: at[0] + len(newLines) - 1,
			}, nil
		}
	}
	return editResult{}, editNotFound(texts, oldLines)
}

// findOccurrences 返回 subs 里任意一个在 s 中的全部位置，从前到后、互不重叠。
func findOccurrences(s string, subs []string) [][2]int {
	var out [][2]int
	for from := 0; ; {
		best := [2]int{-1, 0}
		for _, sub := range subs {
			if i := strings.Index(s[from:], sub); i >= 0 && (best[0] < 0 || from+i < best[0]) {
				best = [2]int{from + i, from + i + len(sub)}
			}
		}
		if best[0] < 0 {
			return out
		}
		out = append(out, best)
		from = best[1]
	}
}

// eolAt 返回 s 里 pos 所在那一行的换行符；它是没有换行的末行时看上一行。
func eolAt(s string, pos int) string {
	i := strings.IndexByte(s[pos:], '\n') + pos
	if i < pos {
		i = strings.LastIndexByte(s[:pos], '\n')
	}
	if i > 0 && s[i-1] == '\r' {
		return "\r\n"
	}
	return "\n"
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
