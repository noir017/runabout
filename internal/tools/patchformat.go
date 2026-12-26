package tools

import (
	"errors"
	"fmt"
	"slices"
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
	// blanks 是末尾完全空着（连前缀的空格都没有）的行数。多半是段落之间的空行，
	// 不是文件里的上下文；带着它对不上时就去掉再试。
	blanks int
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
			curHunk.trimBlanks()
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
				if curHunk.blanks++; line != "" {
					curHunk.blanks = 0
				}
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

// trimBlanks 在一块结束时处理末尾的空行：除了它们没有别的上下文，就直接去掉，
// 不然纯新增的块会被拿去匹配文件里随便哪个空行。
func (h *hunk) trimBlanks() {
	body := h.lines[:len(h.lines)-h.blanks]
	if !slices.ContainsFunc(body, func(l hunkLine) bool { return l.op != '+' }) {
		h.lines, h.blanks = body, 0
	}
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
		if op.kind == kindUpdate && len(op.hunks) == 0 && op.moveTo == "" {
			return nil, fmt.Errorf("%s 的 Update File 段落里没有 @@ 差异块。"+
				"只改名请写上 %q；要整份重写，先写一段 %q 再写 %q", op.path, markMoveTo, markDeleteFile, markCreateFile)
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
	from     int   // 在原文件里的大致搜索起点
	matches  []int // 能对上的有好几处时，各处在原文件里的行号；一处都对不上时为空
}

// fileLine 是文件里的一行。换行符单独放：CRLF 不影响匹配，没改到的行也能原样写回。
type fileLine struct {
	text string
	eol  string // "\n"、"\r\n"，文件末尾没有换行的那行为空
	num  int    // 在原文件里的行号，补丁新增的行为 0
}

func splitFileLines(s string) []fileLine {
	raw := splitKeepEnding(s)
	lines := make([]fileLine, len(raw))
	for i, l := range raw {
		lines[i] = fileLine{text: l, eol: "\n", num: i + 1}
		if i == len(raw)-1 && !strings.HasSuffix(s, "\n") {
			lines[i].eol = ""
		} else if t, ok := strings.CutSuffix(l, "\r"); ok {
			lines[i].text, lines[i].eol = t, "\r\n"
		}
	}
	return lines
}

// joinFileLines 拼回文件内容，末尾有没有换行跟 original 一致。
func joinFileLines(lines []fileLine, original string) string {
	eol := "\n" // 补给没有自己换行符的行：原先的末行，或加在它旁边的行
	if i := strings.IndexByte(original, '\n'); i > 0 && original[i-1] == '\r' {
		eol = "\r\n"
	}
	var sb strings.Builder
	for i, l := range lines {
		sb.WriteString(l.text)
		switch {
		case i == len(lines)-1 && !strings.HasSuffix(original, "\n"):
		case l.eol != "":
			sb.WriteString(l.eol)
		default:
			sb.WriteString(eol)
		}
	}
	return sb.String()
}

func lineTexts(lines []fileLine) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.text
	}
	return out
}

// lineSpan 是一块改动落在新内容里的行范围（1-based，闭区间）。只删不加时 deleted 为 true，
// start 是删除发生的位置。
type lineSpan struct {
	start, end int
	deleted    bool
}

func (s lineSpan) String() string {
	switch {
	case s.deleted:
		return fmt.Sprintf("第 %d 行处（只删除）", s.start)
	case s.start == s.end:
		return fmt.Sprintf("第 %d 行", s.start)
	}
	return fmt.Sprintf("第 %d-%d 行", s.start, s.end)
}

// maxHunkFailureDetails 是一次报错里最多展开的失败块数，其余只列序号。
const maxHunkFailureDetails = 8

// applyHunks 把若干 hunk 依次套到文件内容上，返回新内容和每块改在第几行。
// 定位策略：先精确匹配，失败后依次放宽到"忽略行尾空白"和"忽略首尾空白"。
// 上下文行一律保留文件里的原文，只有增删的行会变。
//
// 某块定位失败时不立即返回，而是跳过它继续检查后面的块，最后把所有失败块
// 一次报出来，省得模型改一块、交一次、再撞下一块。有失败就不返回新内容，
// 调用方据此保证整个补丁不落盘。
func applyHunks(original string, hunks []hunk) (string, []lineSpan, []string, error) {
	if len(hunks) == 0 {
		return original, nil, nil, nil
	}
	// 文件开头的 BOM 看不见，补丁里不会写；拿掉再对，最后补回去。
	original, hasBOM := strings.CutPrefix(original, utf8BOM)
	lines := splitFileLines(original)
	origTexts := lineTexts(lines)
	var notes []string
	var failed []hunkFailure
	var spans []lineSpan
	pos := 0

	for hi, h := range hunks {
		if hasBOM {
			h.lines = slices.Clone(h.lines)
			for i := range h.lines {
				h.lines[i].text = strings.TrimPrefix(h.lines[i].text, utf8BOM)
			}
		}
		texts := lineTexts(lines)
		expected := h.expected()

		searchFrom, anchored := pos, false
		if h.header != "" {
			if idx := findHeader(texts, h.header, pos); idx >= 0 {
				searchFrom, anchored = idx, true
			} else {
				notes = append(notes, fmt.Sprintf("第 %d 块的 @@ 提示 %q 没在文件里找到，已忽略该提示、仅按上下文定位",
					hi+1, truncate(h.header, 60)))
			}
		}
		fail := func(matches []int) {
			// 前面已套上的块会让行号偏移；换算回原文件，报出的行号才能直接拿去 read。
			from := min(max(searchFrom-(len(lines)-len(origTexts)), 0), len(origTexts))
			failed = append(failed, hunkFailure{index: hi + 1, expected: expected, header: h.header, from: from, matches: matches})
		}

		start, how := len(lines), "exact"
		if len(expected) == 0 {
			// 纯新增：有 @@ 提示就插在提示行之后，没写提示则追加到文件末尾。
			if anchored {
				start = min(searchFrom+1, len(lines))
			} else if h.header != "" && len(lines) > 0 {
				fail(nil) // 写了提示却找不到，不知道该插在哪
				continue
			}
		} else {
			var matches []int
			matches, how = findBlock(texts, expected, searchFrom, h.atEOF)
			if len(matches) == 0 && h.blanks > 0 {
				h.lines = h.lines[:len(h.lines)-h.blanks]
				expected = h.expected()
				matches, how = findBlock(texts, expected, searchFrom, h.atEOF)
			}
			if len(matches) != 1 && !(anchored && len(matches) > 1) {
				fail(origLineNumbers(lines, matches, len(expected)))
				continue
			}
			start = matches[0]
		}
		if how != "exact" {
			notes = append(notes, fmt.Sprintf("第 %d 块以%s方式匹配（文件里的空白与补丁不完全一致）；上下文保留文件原样，新增行跟着文件的缩进", hi+1, how))
		}

		block, span := mergeHunk(lines, start, h.lines, expected)
		for i := range spans {
			if spans[i].start > start+len(expected) { // 改在前面几块的上方，把它们的行号推下去
				spans[i].start += len(block) - len(expected)
				spans[i].end += len(block) - len(expected)
			}
		}
		spans = append(spans, span)
		lines = slices.Replace(lines, start, start+len(expected), block...)
		pos = start + len(block)
	}
	if len(failed) > 0 {
		return "", nil, notes, hunkFailuresError(origTexts, failed, len(hunks))
	}
	content := joinFileLines(lines, original)
	if hasBOM {
		content = utf8BOM + content
	}
	return content, spans, notes, nil
}

const utf8BOM = "\uFEFF"

// expected 是这一块在文件里应有的原文：上下文行和要删的行。
func (h hunk) expected() []string {
	var out []string
	for _, l := range h.lines {
		if l.op != '+' {
			out = append(out, l.text)
		}
	}
	return out
}

// mergeHunk 算出一块改动之后的那几行：上下文行用文件里的原文，新增行沿用旁边那行的换行符，
// 缩进按"补丁里的写法 → 文件里的写法"平移。expected 已经在 lines 的 start 处对上了。
func mergeHunk(lines []fileLine, start int, hunkLines []hunkLine, expected []string) ([]fileLine, lineSpan) {
	matched := lines[start : start+len(expected)]
	var out []fileLine
	k, first, last := 0, -1, -1 // k 是下一个要对的原文行；first/last 是新增行的范围
	touch := -1                 // 第一处增删发生的位置
	for _, hl := range hunkLines {
		if hl.op != '+' {
			if hl.op == ' ' {
				out = append(out, matched[k])
			} else if touch < 0 {
				touch = len(out)
			}
			k++
			continue
		}
		var near fileLine // 旁边那行：优先上一行，其次下一行
		if i := start + k - 1; i >= 0 && i < len(lines) {
			near = lines[i]
		} else if start+k < len(lines) {
			near = lines[start+k]
		}
		if first < 0 {
			first = len(out)
		}
		if touch < 0 {
			touch = len(out)
		}
		last = len(out)
		out = append(out, fileLine{text: reindent(hl.text, expected, matched, k), eol: near.eol})
	}
	if first < 0 {
		return out, lineSpan{start: start + max(touch, 0) + 1, end: start + max(touch, 0) + 1, deleted: true}
	}
	return out, lineSpan{start: start + min(first, touch) + 1, end: start + last + 1}
}

// reindent 把新增行的缩进换算成文件里的写法。参照是同一块里对上的行，离得近的优先（k 是新增行
// 所在的位置）：有缩进相同的就照它在文件里的缩进；没有就按最近那行的差整体平移。
func reindent(text string, expected []string, matched []fileLine, k int) string {
	lead := leadingWS(text)
	if lead == text {
		return text // 空行
	}
	refs := make([]int, 0, len(expected))
	for d := range len(expected) + 1 {
		for _, i := range []int{k - 1 - d, k + d} {
			if i >= 0 && i < len(expected) && strings.TrimSpace(expected[i]) != "" {
				refs = append(refs, i)
			}
		}
	}
	for _, i := range refs {
		if leadingWS(expected[i]) == lead {
			return leadingWS(matched[i].text) + text[len(lead):]
		}
	}
	if len(refs) == 0 {
		return text
	}
	inPatch, inFile := leadingWS(expected[refs[0]]), leadingWS(matched[refs[0]].text)
	if more, ok := strings.CutSuffix(inFile, inPatch); ok {
		return more + text
	}
	if less, ok := strings.CutSuffix(inPatch, inFile); ok {
		if rest, ok := strings.CutPrefix(text, less); ok {
			return rest
		}
		return text[len(lead):]
	}
	if rest, ok := strings.CutPrefix(text, inPatch); ok {
		return inFile + rest
	}
	return text
}

// origLineNumbers 把匹配位置换算成原文件的行号。
func origLineNumbers(lines []fileLine, starts []int, size int) []int {
	var out []int
	for _, s := range starts {
		for _, l := range lines[s : s+size] {
			if l.num > 0 { // 跳过前面的块刚加进来的行
				out = append(out, l.num)
				break
			}
		}
	}
	return out
}

// hunkFailuresError 把所有定位失败的块汇总成一条错误：每块给出序号、期望内容的
// 前几行，以及原文件里最接近的实际片段（带行号）。
func hunkFailuresError(origLines []string, failed []hunkFailure, total int) error {
	missing := make([]hunkFailure, 0, len(failed))
	var parts []string
	for _, f := range failed {
		if len(f.matches) == 0 {
			missing = append(missing, f)
			continue
		}
		parts = append(parts, fmt.Sprintf("第 %d 个 @@ 块的上下文能对上 %d 处（%s），不知道该改哪一处。"+
			"请多带几行上下文让它只对上一处，或在 @@ 后面写上那处上方的函数签名之类的提示。",
			f.index, len(f.matches), lineList(f.matches)))
	}
	if len(missing) > 0 {
		parts = append([]string{missingHunksError(origLines, missing, total)}, parts...)
	}
	return errors.New(strings.Join(parts, "\n\n"))
}

// missingHunksError 汇总在文件里找不到的块。
func missingHunksError(origLines []string, failed []hunkFailure, total int) string {
	detail := func(f hunkFailure) string {
		if len(f.expected) == 0 {
			return fmt.Sprintf("这一块只有新增行，要靠 @@ 后面的提示 %q 定位，而文件里没有这一行。\n", truncate(f.header, 60))
		}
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
		return fmt.Sprintf("第 %d 个 @@ 块的上下文在文件里找不到。\n%s"+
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
	return sb.String()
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

// findBlock 在 lines 里找 expected 的全部位置，返回起始下标与匹配严格程度。
// 按由严到宽的规则逐级找，某一级找到了就不再放宽。from 之后有就只要 from 之后的：
// 补丁里的块按从上到下的顺序写，之前的不算；from 之后没有才回头。
func findBlock(lines, expected []string, from int, atEOF bool) ([]int, string) {
	for _, m := range lineMatchers {
		if tail := len(lines) - len(expected); atEOF && blockAt(lines, expected, tail, m.eq) {
			return []int{tail}, m.name
		}
		var before, after []int
		for start := 0; start+len(expected) <= len(lines); start++ {
			if !blockAt(lines, expected, start, m.eq) {
				continue
			}
			if start < from {
				before = append(before, start)
			} else {
				after = append(after, start)
			}
		}
		if len(after) > 0 {
			return after, m.name
		}
		if len(before) > 0 {
			return before, m.name
		}
	}
	return nil, ""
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
