// Package globmatch 实现支持 ** 的路径通配匹配，语义与 gitignore / ripgrep 的
// --glob 大体一致：* 与 ? 不跨越路径分隔符，** 可以跨越任意层级。
package globmatch

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// Match 判断 name（斜杠分隔的路径）是否匹配 pattern。
//
//   - 匹配单层内任意字符
//     ?      匹配单层内一个字符
//     [a-z]  字符类，语义同 path.Match
//     **     匹配任意层级（含零层）
//     {a,b}  分支，任一命中即匹配
func Match(pattern, name string) bool {
	pattern = filepath.ToSlash(pattern)
	name = filepath.ToSlash(name)
	for _, p := range expandBraces(pattern) {
		if matchSegments(strings.Split(p, "/"), strings.Split(name, "/")) {
			return true
		}
	}
	return false
}

// MatchAny 判断 name 是否匹配任一 pattern，并返回命中的 pattern。
func MatchAny(patterns []string, name string) (string, bool) {
	for _, p := range patterns {
		if Match(p, name) {
			return p, true
		}
	}
	return "", false
}

// Validate 检查通配写法是否完整。Match 遇到写坏的通配只当作不匹配，用在黑名单上
// 就等于没写，所以配置加载时要先查一遍。
func Validate(pattern string) error {
	for _, p := range expandBraces(filepath.ToSlash(pattern)) {
		for _, seg := range strings.Split(p, "/") {
			if _, err := path.Match(seg, ""); err != nil {
				return fmt.Errorf("方括号没闭合、为空，或末尾多了反斜杠")
			}
			// 成对的花括号已经展开掉了，还剩下的就是没配上对的。
			if hasBareBrace(seg) {
				return fmt.Errorf("花括号没有成对")
			}
		}
	}
	return nil
}

// hasBareBrace 报告段里有没有转义与字符类之外的花括号。seg 须已通过 path.Match 的语法检查。
func hasBareBrace(seg string) bool {
	inClass := false
	for i := 0; i < len(seg); i++ {
		switch c := seg[i]; {
		case c == '\\':
			i++
		case c == '[':
			inClass = true
		case c == ']':
			inClass = false
		case !inClass && (c == '{' || c == '}'):
			return true
		}
	}
	return false
}

func matchSegments(pat, seg []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// 尾部的 ** 吃掉剩余全部层级，但要求至少还剩一层：
			// 语义与 gitignore 一致，"/proc/**" 匹配 /proc 里的东西而不是 /proc 本身。
			if len(pat) == 1 {
				return len(seg) > 0
			}
			for i := 0; i <= len(seg); i++ {
				if matchSegments(pat[1:], seg[i:]) {
					return true
				}
			}
			return false
		}
		if len(seg) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], seg[0])
		if err != nil || !ok {
			return false
		}
		pat, seg = pat[1:], seg[1:]
	}
	return len(seg) == 0
}

// expandBraces 把 a{b,c}d 展开为 [abd acd]；不含花括号时返回原串。
func expandBraces(pattern string) []string {
	open := strings.IndexByte(pattern, '{')
	if open < 0 {
		return []string{pattern}
	}
	depth, close := 0, -1
	for i := open; i < len(pattern); i++ {
		switch pattern[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				close = i
			}
		}
		if close >= 0 {
			break
		}
	}
	if close < 0 {
		return []string{pattern}
	}
	prefix, suffix := pattern[:open], pattern[close+1:]
	var out []string
	for _, alt := range splitTopLevel(pattern[open+1 : close]) {
		out = append(out, expandBraces(prefix+alt+suffix)...)
	}
	return out
}

func splitTopLevel(s string) []string {
	var out []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

// Overlaps 判断一个带 shell 通配的路径（* ? [..]，不跨层级）展开后，
// 有没有可能命中 pattern。只看写法，不碰文件系统；说不准时返回 true。
func Overlaps(pattern, shellGlob string) bool {
	for _, p := range expandBraces(filepath.ToSlash(pattern)) {
		if overlapPath(strings.Split(p, "/"), strings.Split(shellGlob, "/")) {
			return true
		}
	}
	return false
}

func overlapPath(pat, seg []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			if len(pat) == 1 {
				return len(seg) > 0
			}
			for i := 0; i <= len(seg); i++ {
				if overlapPath(pat[1:], seg[i:]) {
					return true
				}
			}
			return false
		}
		if len(seg) == 0 || !overlapSegment(pat[0], seg[0]) {
			return false
		}
		pat, seg = pat[1:], seg[1:]
	}
	return len(seg) == 0
}

// overlapSegment 判断有没有同一个文件名能同时匹配两个单层通配。
func overlapSegment(pat, sh string) bool {
	if pat == "" || sh == "" {
		return pat == sh
	}
	// shell 的通配默认不匹配以点开头的名字。
	if pat[0] == '.' && strings.IndexByte("*?[", sh[0]) >= 0 {
		return false
	}
	a, b := globTokens(pat), globTokens(sh)
	// next[j] 表示 a[i+1:] 与 b[j:] 能对上同一个串，cur 是 a[i:] 的。
	next := make([]bool, len(b)+1)
	next[len(b)] = true
	for j := len(b) - 1; j >= 0 && b[j] == tokStar; j-- {
		next[j] = true
	}
	for i := len(a) - 1; i >= 0; i-- {
		cur := make([]bool, len(b)+1)
		cur[len(b)] = a[i] == tokStar && next[len(b)]
		for j := len(b) - 1; j >= 0; j-- {
			switch {
			case a[i] == tokStar:
				cur[j] = next[j] || cur[j+1]
			case b[j] == tokStar:
				cur[j] = cur[j+1] || next[j]
			default:
				cur[j] = next[j+1] && (a[i] == b[j] || a[i] == tokAny || b[j] == tokAny)
			}
		}
		next = cur
	}
	return next[0]
}

const (
	tokStar rune = -1 // 任意多个字符
	tokAny  rune = -2 // 任意一个字符；字符类也按它算
)

func globTokens(s string) []rune {
	var out []rune
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '*':
			out = append(out, tokStar)
		case '?':
			out = append(out, tokAny)
		case '[':
			end := -1
			for j := i + 2; j < len(rs); j++ {
				if rs[j] == ']' {
					end = j
					break
				}
			}
			if end < 0 {
				out = append(out, '[')
				continue
			}
			out = append(out, tokAny)
			i = end
		case '\\':
			if i+1 < len(rs) {
				i++
			}
			out = append(out, rs[i])
		default:
			out = append(out, rs[i])
		}
	}
	return out
}
