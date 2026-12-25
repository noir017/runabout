package policy

import (
	"math"
	"regexp"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// 花括号展开的上限：{1..1000000000} 这种写法不能真的展开。
const (
	maxBraceWords = 256
	maxBraceBytes = 1 << 20
)

// expandBraces 按 bash 的规则展开一个词里的花括号。ok 为 false 表示结果太多、或写法看不准，没有展开。
// 不改动传入的词：它还挂在 AST 上，库的 Walk 不认识展开用的节点。
func expandBraces(w *syntax.Word) (words []*syntax.Word, ok bool) {
	cp := &syntax.Word{Parts: make([]syntax.WordPart, len(w.Parts))}
	for i, p := range w.Parts {
		if lit, isLit := p.(*syntax.Lit); isLit {
			masked := *lit
			masked.Value = maskDots(maskEscapedBraces(lit.Value))
			p = &masked
		}
		cp.Parts[i] = p
	}
	if !syntax.SplitBraces(cp) {
		return []*syntax.Word{w}, true
	}
	n := braceCount(cp)
	size := int(w.End().Offset()) - int(w.Pos().Offset())
	if n > maxBraceWords || n*size > maxBraceBytes {
		return nil, false
	}
	words = expand.Braces(cp)
	for _, w := range words {
		// {a},/etc} 这种不配对的写法 bash 也会展开，库会原样留下。
		if oddBraces.MatchString(unquotedText(w)) {
			return nil, false
		}
	}
	return words, true
}

var oddBraces = regexp.MustCompile(`(?s)\{.*,.*\}`)

// unquotedText 拼出一个词里没加引号的字面部分。
func unquotedText(w *syntax.Word) string {
	var sb strings.Builder
	for _, p := range w.Parts {
		if lit, ok := p.(*syntax.Lit); ok {
			sb.WriteString(lit.Value)
		}
	}
	return sb.String()
}

// unquotedWord 报告一个词是否完全没有加引号；展开后是空串的话，bash 会直接丢掉它。
func unquotedWord(w *syntax.Word) bool {
	for _, p := range w.Parts {
		switch p.(type) {
		case *syntax.SglQuoted, *syntax.DblQuoted:
			return false
		}
	}
	return true
}

// hasGlob 报告一个词里有没有没加引号的通配符；lit 是它还原后的字面值，
// 用来看不加引号的变量代入之后带不带通配符。
func hasGlob(w *syntax.Word, lit string) bool {
	if !strings.ContainsAny(lit, "*?[") {
		return false
	}
	for _, p := range w.Parts {
		switch p := p.(type) {
		case *syntax.Lit:
			for i := 0; i < len(p.Value); i++ {
				switch p.Value[i] {
				case '\\':
					i++
				case '*', '?', '[':
					return true
				}
			}
		case *syntax.ParamExp:
			return true
		}
	}
	return false
}

// braceCount 算一个词会展开成多少个词，超过上限就不再细算。
func braceCount(w *syntax.Word) int {
	total := 1
	for _, p := range w.Parts {
		br, ok := p.(*syntax.BraceExp)
		if !ok {
			continue
		}
		n := 0
		if br.Sequence {
			n = sequenceLen(br)
		} else {
			for _, e := range br.Elems {
				n = min(n+braceCount(e), maxBraceWords+1)
			}
		}
		total = min(total*max(n, 1), maxBraceWords+1)
	}
	return total
}

// sequenceLen 算 {a..b[..步长]} 有多少项。数字大到会让库里的整数加法溢出的，一律按超限算。
func sequenceLen(br *syntax.BraceExp) int {
	var v [3]float64
	for i, e := range br.Elems[:min(len(br.Elems), 3)] {
		n, err := strconv.Atoi(e.Lit())
		if err != nil {
			return maxBraceWords // 单个字母的序列，最多几十项
		}
		v[i] = float64(n)
		if math.Abs(v[i]) > 1e15 {
			return maxBraceWords + 1
		}
	}
	// 步长方向不对时库按 1 走，这里照最多的算。
	step := 1.0
	if (v[2] > 0) == (v[0] <= v[1]) && v[2] != 0 {
		step = math.Abs(v[2])
	}
	return int(min(math.Abs(v[1]-v[0])/step+1, maxBraceWords+1))
}

// 转义过的 { } , 是普通字符；库还会把 {/etc,../x} 里的 .. 当成序列，整个词就不展开了。
// 这两种在展开前先换成私有区字符，还原转义时再换回来。
var (
	braceMask   = map[byte]string{'{': "\uE000", '}': "\uE001", ',': "\uE002"}
	dotMask     = "\uE003"
	braceUnmask = strings.NewReplacer("\uE000", "{", "\uE001", "}", "\uE002", ",", dotMask, ".")
	// sequenceRe 是真正的序列写法 {1..9}、{a..z}、{1..9..2}。
	sequenceRe = regexp.MustCompile(`\{(?:[-+]?[0-9]+|[A-Za-z])\.\.(?:[-+]?[0-9]+|[A-Za-z])(?:\.\.[-+]?[0-9]+)?\}`)
)

// maskDots 把不属于序列写法的 .. 换掉。
func maskDots(s string) string {
	if !strings.Contains(s, "..") {
		return s
	}
	var sb strings.Builder
	last := 0
	for _, loc := range append(sequenceRe.FindAllStringIndex(s, -1), []int{len(s), len(s)}) {
		sb.WriteString(strings.ReplaceAll(s[last:loc[0]], "..", dotMask+dotMask))
		sb.WriteString(s[loc[0]:loc[1]])
		last = loc[1]
	}
	return sb.String()
}

func maskEscapedBraces(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		sb.WriteByte(s[i])
		if s[i] != '\\' || i+1 >= len(s) {
			continue
		}
		i++
		if m, ok := braceMask[s[i]]; ok {
			sb.WriteString(m)
		} else {
			sb.WriteByte(s[i])
		}
	}
	return sb.String()
}

// unescape 还原未加引号部分的反斜杠：\x 就是 x，反斜杠加换行是续行。
// 展开花括号时换掉的字符也在这里换回来。
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return braceUnmask.Replace(s)
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			if s[i] == '\n' {
				continue
			}
		}
		sb.WriteByte(s[i])
	}
	return braceUnmask.Replace(sb.String())
}

// unescapeQuoted 还原双引号里的反斜杠：只有 $ ` " \ 和换行前面的才算转义。
func unescapeQuoted(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("$`\"\\\n", s[i+1]) >= 0 {
			i++
			if s[i] == '\n' {
				continue
			}
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}
