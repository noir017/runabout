package tools

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// 本文件是 search 和 glob 共用的小工具。

// searchErrors 整理搜索命令的报错。rg、grep、find 碰到一个读不了的目录就以非零退出，
// 哪怕别处已经有命中，所以要分清是"个别文件读不了"还是"命令本身错了"。
type searchErrors struct {
	paths []string // 读不了的文件或目录
	fatal string   // 不是针对某个文件的报错；起点本身读不了也算
	root  string   // 起点本身读不了的报错
}

// rgHintRE 匹配 rg 一个文件都没搜时附带的提示，不是错误。
var rgHintRE = regexp.MustCompile(`No files were searched|Running with --debug`)

// parseSearchErrors 按"报错里有没有起点下面的路径"来分，不看具体措辞：各家工具的格式不同，
// 还会随语言变。roots 是起点的几种写法（find 从 . 找起，报错里是 ./xxx）。
func parseSearchErrors(stderr string, roots ...string) searchErrors {
	var e searchErrors
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || isRemoteMarker(line) || rgHintRE.MatchString(line) {
			continue
		}
		if p := pathInError(line, roots); p != "" {
			e.paths = append(e.paths, p)
			continue
		}
		if e.fatal == "" {
			e.fatal = line
		}
		if e.root == "" && slices.ContainsFunc(roots, func(r string) bool { return strings.Contains(line, r+": ") }) {
			e.root = line
		}
	}
	return e
}

func pathInError(line string, roots []string) string {
	for _, root := range roots {
		prefix := strings.TrimSuffix(root, "/") + "/"
		if i := strings.Index(line, prefix); i >= 0 {
			p := line[i:]
			if j := strings.LastIndex(p, ": "); j > 0 {
				p = p[:j]
			}
			return strings.TrimRight(p, `'"’`+"`")
		}
	}
	return ""
}

// note 附在结果末尾，说明有哪些地方没搜到；没有就返回空串。hide 挡住不该露出的路径。
func (e searchErrors) note(hide func(string) bool) string {
	if len(e.paths) == 0 {
		return ""
	}
	var shown []string
	for _, p := range e.paths {
		if len(shown) < 3 && !hide(p) {
			shown = append(shown, p)
		}
	}
	msg := fmt.Sprintf("\n\n⚠️ 有 %d 处无法读取，没有搜到", len(e.paths))
	if len(shown) > 0 {
		msg += "：" + strings.Join(shown, "、")
		if len(shown) < len(e.paths) {
			msg += " 等"
		}
	}
	return msg
}

// clipAround 把超过 limit 字节的一行截短，留下第一处命中前后各一段。body 是行里正文的起点，
// 之前的路径和行号总是保留。re 为 nil 或没命中（引擎的正则方言不同）时留开头。
func clipAround(line string, body, limit int, re *regexp.Regexp) string {
	if limit <= 0 || len(line)-body <= limit {
		return line
	}
	head, text := line[:body], line[body:]
	at := []int{0, 0}
	if re != nil {
		if m := re.FindStringIndex(text); m != nil {
			at = m
		}
	}
	start := max(0, at[0]-max(limit-(at[1]-at[0]), 0)/2)
	end := min(len(text), start+limit)
	start = max(0, end-limit)
	for start > 0 && start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	for end > start && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	var sb strings.Builder
	sb.WriteString(head)
	if start > 0 {
		fmt.Fprintf(&sb, "…（省略 %d 字节）…", start)
	}
	sb.WriteString(text[start:end])
	if end < len(text) {
		fmt.Fprintf(&sb, "…（省略 %d 字节，本行共 %d 字节）…", len(text)-end, len(text))
	}
	return sb.String()
}

// goRegexp 按 search 的参数编译一份 Go 正则，用来在长行里定位命中；编译不了返回 nil。
func (a searchArgs) goRegexp() (*regexp.Regexp, error) {
	expr := a.Pattern
	if a.Literal {
		expr = regexp.QuoteMeta(expr)
	}
	if a.CaseInsensitive {
		expr = "(?i)" + expr
	}
	return regexp.Compile(expr)
}
