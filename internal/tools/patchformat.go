package tools

import (
	"fmt"
	"strings"
)

// 本文件实现 apply_patch 的补丁格式（业界称 V4A，codex / ChatGPT 最熟悉的那种）：
//
//	*** Begin Patch
//	*** Update File: path/to/file.go
//	@@ func Foo(
//	 保持不变的上下文行
//	-要删掉的行
//	+要加上的行
//	*** Add File: path/to/new.txt
//	+第一行
//	*** Delete File: path/to/old.txt
//	*** End Patch
//
// 与 unified diff 的关键区别是不带行号：定位完全靠上下文，所以模型不需要
// 先数行号，改动也不会因为行号偏移而失败。

const (
	markBeginPatch = "*** Begin Patch"
	markEndPatch   = "*** End Patch"
	markAddFile    = "*** Add File:"
	markCreateFile = "*** Create File:"
	markUpdateFile = "*** Update File:"
	markDeleteFile = "*** Delete File:"
	markMoveTo     = "*** Move to:"
	markEndOfFile  = "*** End of File"
)

type patchKind string

const (
	kindAdd    patchKind = "add"
	kindUpdate patchKind = "update"
	kindDelete patchKind = "delete"
)

type hunkLine struct {
	op   byte // ' ' 上下文, '-' 删除, '+' 新增
	text string
}

type hunk struct {
	header string // @@ 后面的内容，用作定位提示，可为空
	lines  []hunkLine
	atEOF  bool // 带 *** End of File 标记，锚定在文件末尾
}

type patchOp struct {
	kind    patchKind
	path    string
	moveTo  string
	content string // kind==add 时的完整文件内容
	rawAdd  bool   // Create File 模式：免 + 前缀，原样保留每行内容
	hunks   []hunk
}

// parsePatch 解析补丁信封。为了少给模型添麻烦，做了几处宽容处理：
// 缺少 Begin/End Patch 包裹也能解析，Add File 段落里没写 + 前缀也接受。
func parsePatch(src string) ([]patchOp, error) {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	lines := strings.Split(src, "\n")

	lines = stripOuterFence(lines)

	i := 0
	// 跳过 Begin Patch 之前的闲话。
	for i < len(lines) && strings.TrimSpace(lines[i]) != markBeginPatch {
		if isFileMarker(lines[i]) {
			break // 没写 Begin Patch，直接从第一个文件段开始
		}
		i++
	}
	if i < len(lines) && strings.TrimSpace(lines[i]) == markBeginPatch {
		i++
	}
	if i >= len(lines) {
		return nil, fmt.Errorf("补丁内容里找不到任何文件段落；格式应为 %q 后接 %q / %q / %q",
			markBeginPatch, markUpdateFile, markAddFile, markDeleteFile)
	}

	var ops []patchOp
	var cur *patchOp
	var curHunk *hunk

	flushHunk := func() {
		if cur != nil && curHunk != nil {
			cur.hunks = append(cur.hunks, *curHunk)
			curHunk = nil
		}
	}
	flushOp := func() {
		flushHunk()
		if cur != nil {
			ops = append(ops, *cur)
			cur = nil
		}
	}

	var addLines []string
	for ; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		switch {
		case trimmed == markEndPatch:
			if cur != nil && cur.kind == kindAdd {
				cur.content = joinAdd(addLines)
				addLines = nil
			}
			flushOp()
			return validateOps(ops)

		case strings.HasPrefix(trimmed, markUpdateFile):
			if cur != nil && cur.kind == kindAdd {
				cur.content = joinAdd(addLines)
				addLines = nil
			}
			flushOp()
			cur = &patchOp{kind: kindUpdate, path: markerValue(trimmed, markUpdateFile)}

		case strings.HasPrefix(trimmed, markAddFile):
			if cur != nil && cur.kind == kindAdd {
				cur.content = joinAdd(addLines)
			}
			flushOp()
			addLines = nil
			cur = &patchOp{kind: kindAdd, path: markerValue(trimmed, markAddFile)}

		case strings.HasPrefix(trimmed, markCreateFile):
			if cur != nil && cur.kind == kindAdd {
				cur.content = joinAdd(addLines)
			}
			flushOp()
			addLines = nil
			cur = &patchOp{kind: kindAdd, rawAdd: true, path: markerValue(trimmed, markCreateFile)}

		case strings.HasPrefix(trimmed, markDeleteFile):
			if cur != nil && cur.kind == kindAdd {
				cur.content = joinAdd(addLines)
				addLines = nil
			}
			flushOp()
			cur = &patchOp{kind: kindDelete, path: markerValue(trimmed, markDeleteFile)}
			flushOp()

		case strings.HasPrefix(trimmed, markMoveTo):
			if cur == nil || cur.kind != kindUpdate {
				return nil, fmt.Errorf("%q 只能紧跟在 %q 之后", markMoveTo, markUpdateFile)
			}
			cur.moveTo = markerValue(trimmed, markMoveTo)

		case trimmed == markEndOfFile:
			if curHunk != nil {
				curHunk.atEOF = true
			}

		case strings.HasPrefix(line, "@@"):
			if cur == nil || cur.kind != kindUpdate {
				return nil, fmt.Errorf("@@ 段落必须出现在 %q 之后（第 %d 行）", markUpdateFile, i+1)
			}
			flushHunk()
			curHunk = &hunk{header: strings.TrimSpace(strings.TrimPrefix(line, "@@"))}

		default:
			if cur == nil {
				continue // Begin Patch 之前/之后的杂项文本，忽略
			}
			switch cur.kind {
			case kindAdd:
				if cur.rawAdd {
					addLines = append(addLines, line)
				} else {
					addLines = append(addLines, strings.TrimPrefix(line, "+"))
				}
			case kindUpdate:
				if curHunk == nil {
					// 没写 @@ 就直接给差异行：补一个匿名 hunk。
					if strings.TrimSpace(line) == "" {
						continue
					}
					curHunk = &hunk{}
				}
				if strings.HasPrefix(line, `\ No newline`) {
					continue
				}
				curHunk.lines = append(curHunk.lines, parseHunkLine(line))
			}
		}
	}

	// 没有 End Patch 也收尾，不因为缺一行标记就整体失败。
	if cur != nil && cur.kind == kindAdd {
		cur.content = joinAdd(addLines)
	}
	flushOp()
	return validateOps(ops)
}

func parseHunkLine(line string) hunkLine {
	if line == "" {
		return hunkLine{op: ' ', text: ""}
	}
	switch line[0] {
	case '+', '-', ' ':
		return hunkLine{op: line[0], text: line[1:]}
	default:
		// 少了前导空格的上下文行，按上下文处理。
		return hunkLine{op: ' ', text: line}
	}
}

func joinAdd(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func markerValue(line, marker string) string {
	return strings.TrimSpace(strings.TrimPrefix(line, marker))
}

func isFileMarker(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, markAddFile) || strings.HasPrefix(t, markCreateFile) ||
		strings.HasPrefix(t, markUpdateFile) ||
		strings.HasPrefix(t, markDeleteFile)
}

// stripOuterFence 去掉包在整份补丁外面的那对 ``` 围栏，里面的一律是文件内容，不能动。
// 第一个标记之前、End Patch 之后的行本来就会被忽略，所以要处理的只有一种：开头有围栏，
// 又没写 End Patch，收尾的围栏会被当成最后一个文件的内容。
func stripOuterFence(lines []string) []string {
	opened := false
	for _, l := range lines {
		if strings.TrimSpace(l) == markBeginPatch || isFileMarker(l) {
			break
		}
		opened = opened || strings.HasPrefix(strings.TrimSpace(l), "```")
	}
	last := len(lines) - 1
	for last >= 0 && strings.TrimSpace(lines[last]) == "" {
		last--
	}
	if !opened || last < 0 {
		return lines
	}
	if t := strings.TrimSpace(lines[last]); len(t) >= 3 && strings.Trim(t, "`") == "" {
		return lines[:last]
	}
	return lines
}

func validateOps(ops []patchOp) ([]patchOp, error) {
	if len(ops) == 0 {
		return nil, fmt.Errorf("补丁里没有任何文件改动")
	}
	for i, op := range ops {
		if op.path == "" {
			return nil, fmt.Errorf("第 %d 个文件段落缺少路径", i+1)
		}
		if op.kind == kindUpdate && len(op.hunks) == 0 {
			return nil, fmt.Errorf("%s 的 Update File 段落里没有 @@ 差异块；"+
				"如果是要整体替换文件，请用 write 工具", op.path)
		}
		if op.kind == kindUpdate {
			for j, h := range op.hunks {
				if len(h.lines) == 0 {
					return nil, fmt.Errorf("%s 的第 %d 个 @@ 块是空的", op.path, j+1)
				}
			}
		}
	}
	return ops, nil
}

// hunkFailure 是一个没能在文件里定位的 @@ 块。
type hunkFailure struct {
	index    int // 1-based 序号
	expected []string
	header   string
	from     int // 在原文件里的大致搜索起点
}

// maxHunkFailureDetails 是一次报错里最多展开的失败块数，其余只列序号。
const maxHunkFailureDetails = 8

// applyHunks 把若干 hunk 依次套到文件内容上，返回新内容。
// 定位策略：先精确匹配，失败后依次放宽到"忽略行尾空白"和"忽略首尾空白"。
//
// 某块定位失败时不立即返回，而是跳过它继续检查后面的块，最后把所有失败块
// 一次报出来，省得模型改一块、交一次、再撞下一块。有失败就不返回新内容，
// 调用方据此保证整个补丁不落盘。
func applyHunks(original string, hunks []hunk) (string, []string, error) {
	origLines := splitKeepEnding(original)
	lines := append([]string(nil), origLines...)
	var notes []string
	var failed []hunkFailure
	pos := 0

	for hi, h := range hunks {
		expected := make([]string, 0, len(h.lines))
		for _, hl := range h.lines {
			if hl.op == ' ' || hl.op == '-' {
				expected = append(expected, hl.text)
			}
		}
		replacement := make([]string, 0, len(h.lines))
		for _, hl := range h.lines {
			if hl.op == ' ' || hl.op == '+' {
				replacement = append(replacement, hl.text)
			}
		}

		searchFrom := pos
		if h.header != "" {
			if idx := findHeader(lines, h.header, pos); idx >= 0 {
				searchFrom = idx
			} else {
				notes = append(notes, fmt.Sprintf("第 %d 块的 @@ 提示 %q 没在文件里找到，已忽略该提示、仅按上下文定位",
					hi+1, truncate(h.header, 60)))
			}
		}

		if len(expected) == 0 {
			// 纯新增：有 @@ 提示就插在提示行之后，否则追加到文件末尾。
			at := len(lines)
			if h.header != "" && searchFrom < len(lines) {
				at = searchFrom + 1
			}
			lines = insertAt(lines, at, replacement)
			pos = at + len(replacement)
			continue
		}

		start, how := findBlock(lines, expected, searchFrom, h.atEOF)
		if start < 0 {
			// 前面已套上的块会让行号偏移；换算回原文件，报出的行号才能直接拿去 read。
			from := min(max(searchFrom-(len(lines)-len(origLines)), 0), len(origLines))
			failed = append(failed, hunkFailure{index: hi + 1, expected: expected, header: h.header, from: from})
			continue
		}
		if how != "exact" {
			notes = append(notes, fmt.Sprintf("第 %d 块以%s方式匹配（文件里的空白与补丁不完全一致）", hi+1, how))
		}
		lines = append(lines[:start], append(replacement, lines[start+len(expected):]...)...)
		pos = start + len(replacement)
	}
	if len(failed) > 0 {
		return "", notes, hunkFailuresError(origLines, failed, len(hunks))
	}
	return strings.Join(lines, "\n"), notes, nil
}

// hunkFailuresError 把所有定位失败的块汇总成一条错误：每块给出序号、期望内容的
// 前几行，以及原文件里最接近的实际片段（带行号）。
func hunkFailuresError(origLines []string, failed []hunkFailure, total int) error {
	detail := func(f hunkFailure) string {
		snippet := closestContextSnippet(origLines, f.expected, f.header, f.from)
		if snippet != "" {
			snippet = "\n" + snippet + "\n"
		}
		return fmt.Sprintf("期望匹配的内容（前 5 行）：\n%s\n%s",
			indentLines(firstN(f.expected, 5), "  | "), snippet)
	}
	const tail = "注意上下文行要一字不差（含缩进）"
	if len(failed) == 1 {
		f := failed[0]
		return fmt.Errorf("第 %d 个 @@ 块的上下文在文件里找不到。\n%s"+
			"请先用 read 看一眼这段的当前内容，再按实际文本重新生成补丁；"+tail, f.index, detail(f))
	}

	idx := make([]string, len(failed))
	for i, f := range failed {
		idx[i] = fmt.Sprint(f.index)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "共 %d 个 @@ 块，其中 %d 个的上下文在文件里找不到（第 %s 块），其余块都能定位。\n",
		total, len(failed), strings.Join(idx, "、"))
	for i, f := range failed {
		if i == maxHunkFailureDetails {
			fmt.Fprintf(&sb, "\n其余 %d 个失败块（第 %s 块）不再逐个展开。\n",
				len(failed)-i, strings.Join(idx[i:], "、"))
			break
		}
		fmt.Fprintf(&sb, "\n【第 %d 块】%s", f.index, detail(f))
	}
	sb.WriteString("\n请对照上面的实际内容把这些块一次改好，再重新提交整个补丁；" + tail)
	return fmt.Errorf("%s", sb.String())
}

// splitKeepEnding 按行切分；末尾换行不产出空行元素，拼回去时再补。
func splitKeepEnding(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		return lines[:n-1]
	}
	return lines
}

func findHeader(lines []string, header string, from int) int {
	for i := from; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == strings.TrimSpace(header) ||
			strings.Contains(lines[i], header) {
			return i
		}
	}
	// 提示行可能在 pos 之前（模型给的顺序不一定单调），再从头找一遍。
	for i := 0; i < from && i < len(lines); i++ {
		if strings.Contains(lines[i], header) {
			return i
		}
	}
	return -1
}

// lineMatcher 是一级逐行比对规则。
type lineMatcher struct {
	name string
	eq   func(a, b string) bool
}

// lineMatchers 由严到宽排列，apply_patch 与 edit 共用。
var lineMatchers = []lineMatcher{
	{"exact", func(a, b string) bool { return a == b }},
	{"忽略行尾空白", func(a, b string) bool {
		return strings.TrimRight(a, " \t") == strings.TrimRight(b, " \t")
	}},
	{"忽略首尾空白", func(a, b string) bool {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}},
}

// blockAt 判断 lines 从 start 起的若干行是否逐行等于 expected。
func blockAt(lines, expected []string, start int, eq func(a, b string) bool) bool {
	if start < 0 || start+len(expected) > len(lines) {
		return false
	}
	for k, want := range expected {
		if !eq(lines[start+k], want) {
			return false
		}
	}
	return true
}

// findBlock 在 lines 里定位 expected，返回起始下标与匹配严格程度。
func findBlock(lines, expected []string, from int, atEOF bool) (int, string) {
	if len(expected) == 0 || len(expected) > len(lines) {
		return -1, ""
	}
	tryAt := func(start int, eq func(a, b string) bool) bool {
		return blockAt(lines, expected, start, eq)
	}
	for _, m := range lineMatchers {
		if atEOF {
			if start := len(lines) - len(expected); start >= 0 && tryAt(start, m.eq) {
				return start, m.name
			}
		}
		for start := max(0, from); start+len(expected) <= len(lines); start++ {
			if tryAt(start, m.eq) {
				return start, m.name
			}
		}
		// from 之后找不到时，允许回头再全文找一次。
		for start := 0; start < from && start+len(expected) <= len(lines); start++ {
			if tryAt(start, m.eq) {
				return start, m.name
			}
		}
	}
	return -1, ""
}

func insertAt(lines []string, at int, add []string) []string {
	if at > len(lines) {
		at = len(lines)
	}
	out := make([]string, 0, len(lines)+len(add))
	out = append(out, lines[:at]...)
	out = append(out, add...)
	return append(out, lines[at:]...)
}

func firstN(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func indentLines(lines []string, prefix string) string {
	var sb strings.Builder
	for i, l := range lines {
		if i > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(prefix)
		sb.WriteString(l)
	}
	return sb.String()
}

// closestContextSnippet 在匹配失败时定位文件里最接近的锚点行，回显实际 5–10 行上下文（带 1-based 行号），
// 减少模型为了核对上下文而额外调用一次 read 的轮次。
func closestContextSnippet(lines, expected []string, header string, searchFrom int) string {
	if len(lines) == 0 {
		return "文件当前为空。"
	}
	anchor := -1
	bestScore := 0

	// 收集 expected 里的非空特征行，对每个可能起点打分。
	var probes []struct {
		offset int
		trim   string
	}
	for k, e := range expected {
		if t := strings.TrimSpace(e); t != "" {
			probes = append(probes, struct {
				offset int
				trim   string
			}{offset: k, trim: t})
		}
	}
	if len(probes) > 0 {
		for i := 0; i < len(lines); i++ {
			score := 0
			for _, pr := range probes {
				idx := i + pr.offset
				if idx >= len(lines) {
					break
				}
				lt := strings.TrimSpace(lines[idx])
				if lt == pr.trim {
					score += 4
				} else if len(pr.trim) >= 4 && (strings.Contains(lt, pr.trim) || strings.Contains(pr.trim, lt)) {
					score += 1
				}
			}
			if score > bestScore {
				bestScore = score
				anchor = i
			}
		}
	}

	if anchor < 0 && header != "" {
		if idx := findHeader(lines, header, searchFrom); idx >= 0 {
			anchor = idx
		}
	}
	if anchor < 0 {
		if searchFrom >= 0 && searchFrom < len(lines) {
			anchor = searchFrom
		} else {
			anchor = 0
		}
	}

	from := anchor - 2
	if from < 0 {
		from = 0
	}
	to := from + 10
	if to > len(lines) {
		to = len(lines)
		if to-8 > 0 && to-from < 8 {
			from = to - 8
		}
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "文件最接近位置的实际内容（第 %d-%d 行）：", from+1, to)
	for i := from; i < to; i++ {
		fmt.Fprintf(&sb, "\n%4d\t%s", i+1, lines[i])
	}
	return sb.String()
}

// countChanges 统计一组 hunk 的增删行数。
func countChanges(hunks []hunk) (added, removed int) {
	for _, h := range hunks {
		for _, l := range h.lines {
			switch l.op {
			case '+':
				added++
			case '-':
				removed++
			}
		}
	}
	return added, removed
}
