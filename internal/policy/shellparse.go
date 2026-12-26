package policy

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// Cmd 是从 shell AST 里还原出来的一条简单命令。
// Argv 只保留能静态确定的字面量；含变量或命令替换的词标记为 unresolved，
// 规则可以据此选择"证明不了安全就要求确认"。
type Cmd struct {
	Argv       []string
	Unresolved []bool
	Globs      []bool // 对应的词里有没加引号的通配符，实际参数要等 shell 展开
	Redirects  []Redir
	Text       string
	// Assigns 是命令前缀里的变量赋值（PATH=... ls 里的 PATH）。
	// 它们不在 Argv 里，但会改变被调命令的行为，只读判定必须能看到。
	Assigns []string
	// Depth 表示嵌套层级：0 为顶层，1 表示来自 bash -c "..." 之类的内层脚本。
	Depth int
	// Foreign 表示命令在容器或 chroot 里执行，参数里的路径不是这台机器上的。
	Foreign bool

	// 以下由 peel 算出：剥掉前缀命令后的 argv、前缀命令里不认识的选项、
	// 前缀命令自己带的脚本（env -S）。
	effArgv    []string
	effUnres   []bool
	effGlobs   []bool
	unknownOpt string
	scripts    []string
	// embeds 与 Argv 对应：这个词当脚本执行时的文本，看不出取值的部分写成变量引用。
	embeds []string
	// unknown 是 embeds 和 stdin 里那些看不出取值的变量名。
	unknown map[string]bool
	// stdin 是写死在命令里的标准输入（此处文档、此处字符串、前一段的 echo），没有就是空。
	stdin string
	// parts 是管道里的一段写成 ( … )、{ …; }、while 之类时，里面的各条命令。
	parts []*Cmd
	// downloaded 与 Argv 对应：这个词是 $(curl …)、<(curl …) 之类取回来的内容。
	downloaded []bool
	// source 是用管道给它喂文件名的 find；中间隔着 grep、head 之类时 sourceNarrowed 为 true。
	source         *Cmd
	sourceNarrowed bool
	// dynamic 表示它要执行的脚本里有一处连命令是什么都看不出来。
	dynamic bool
	// tooDeep 表示它里面还有脚本，但套得太深没有再看。
	tooDeep bool

	// dirs 是执行到这条命令时可能所在的目录，local 表示它确实在本机执行。
	dirs  []pathWord
	local bool
	env   map[string]string // 从外面传进来、取值已知的环境变量
}

// unknownOutput 代表脚本里命令替换之类没有名字的未知部分。
const unknownOutput = "COMMAND_OUTPUT"

// newCmd 补齐从 Argv 推出来的字段；Cmd 只能经它建出来。
func newCmd(c *Cmd) *Cmd {
	c.peel()
	return c
}

type Redir struct {
	Op         string
	Target     string
	Unresolved bool
	Glob       bool
}

// Pipeline 是一条管道里按顺序排列的命令。
type Pipeline struct {
	Cmds []*Cmd
}

// Script 是一次 shell 解析的结果。
type Script struct {
	Raw       string
	Cmds      []*Cmd
	Pipelines []*Pipeline
	// StdinScript 是会被当脚本执行的标准输入，没有就是空。
	StdinScript string
	// ParseErr 非空表示有一段（可能是内层脚本）语法没解析成功：出错之前的语句在 Cmds 里，
	// 之后的只能靠文本规则。
	ParseErr error
}

// maxNestedParse 是最多往里看几层脚本，再深的由 eval-dynamic 规则要求确认。
const maxNestedParse = 6

// ParseShell 解析一段 bash 脚本。解析失败时仍返回 Script（Cmds 只有出错之前的那些、
// ParseErr 非空），由调用方决定如何降级处理。home 用于展开 ~ 与 $HOME，
// 这两者直接影响"是不是在删整个家目录"的判定。
func ParseShell(src, home string) *Script {
	return parseScript(src, home, scope{})
}

func parseScript(src, home string, ctx scope) *Script {
	sc := &Script{Raw: src}
	parseInto(sc, src, home, ctx)
	return sc
}

// scope 是一段（可能嵌套的）脚本所处的环境。
type scope struct {
	depth   int
	foreign bool
	local   bool       // 在本机执行，路径可以拿本机文件系统核对
	dirs    []pathWord // 开始执行时可能所在的目录
	env     map[string]string
}

// maxDirs 限制同时跟踪的目录个数。
const maxDirs = 16

// chdir 记下一次 cd。cd 可能在子 shell、分支里，也可能失败，所以旧目录仍然保留：
// 后面的相对路径对每个可能的目录都比一遍。
func (s *scope) chdir(c *Cmd) {
	if !in(c.Name(), "cd", "pushd") {
		return
	}
	to := pathWord{text: "~"}
	if argv, unres := c.Effective(); len(argv) > 1 {
		i := 1
		for i < len(argv)-1 && strings.HasPrefix(argv[i], "-") {
			i++
		}
		if unres[i] || argv[i] == "-" {
			return
		}
		to = pathWord{argv[i], c.effGlobs[i]}
	}
	dirs := []pathWord{to}
	if len(s.dirs) > 0 {
		dirs = nil
		for _, d := range slices.Backward(s.dirs) { // 最近的目录排在前面，超限时先丢旧的
			dirs = append(dirs, d.join(to))
		}
	}
	for _, d := range dirs {
		if len(s.dirs) < maxDirs && !slices.Contains(s.dirs, d) {
			s.dirs = append(s.dirs, d)
		}
	}
}

// addCmd 登记一条命令，并把它要执行的内层脚本、内层命令也过一遍规则，
// 否则一层引号（bash -c "..."、ssh host "..."）或一层容器就能绕过所有拦截。
func (sc *Script) addCmd(c *Cmd, home string) {
	sc.Cmds = append(sc.Cmds, c)
	if c.Depth >= maxNestedParse {
		c.tooDeep = len(nestedScripts(c)) > 0 || len(c.innerCmds()) > 0 || c.stdin != "" && runsStdinScript(c)
		return
	}
	from := len(sc.Cmds)
	for _, nested := range nestedScripts(c) {
		at := len(sc.Cmds)
		parseInto(sc, nested, home, c.innerScope())
		c.noteDynamic(sc.Cmds[at:], c.Depth+1)
	}
	for _, inner := range c.innerCmds() {
		sc.addCmd(inner, home)
	}
	if c.stdin != "" {
		sc.runStdin(append([]*Cmd{c}, sc.Cmds[from:]...), c.stdin, home, c)
	}
}

// runs 报告 c 自己、或它里面的脚本和内层命令，有没有用到 names 里的命令。
func (c *Cmd) runs(home string, names ...string) bool {
	sc := &Script{}
	sc.addCmd(c, home)
	return slices.ContainsFunc(sc.Cmds, func(k *Cmd) bool { return in(k.Name(), names...) })
}

// innerScope 是 c 所执行的内层脚本的环境：ssh 和容器里的不是这台机器。
func (c *Cmd) innerScope() scope {
	s := scope{depth: c.Depth + 1, foreign: c.Foreign}
	if c.Name() != "ssh" && !c.Foreign {
		s.local, s.dirs, s.env = c.local, slices.Clone(c.dirs), c.env
	}
	return s
}

// noteDynamic 检查 c 的内层脚本（inner 里深度为 depth 的那些命令）：有没有哪条连命令名都来自
// 外层先展开、又不知道取值的变量或命令替换（bash -c "$CMD"）。只是参数里有的不算，由各条规则
// 自己判断；单引号里的变量由内层取值，也不算。
func (c *Cmd) noteDynamic(inner []*Cmd, depth int) {
	for _, k := range inner {
		argv, unres := k.Effective()
		if k.Depth != depth || len(argv) == 0 || !unres[0] {
			continue
		}
		for name := range c.unknown {
			if strings.Contains(argv[0], "${"+name+"}") {
				c.dynamic = true
			}
		}
	}
}

// runStdin 在 cmds 里找第一个把标准输入当 shell 脚本执行的，用它的环境解析 stdin。
// owner 是写着这段标准输入的命令，不是写在命令里的（工具的 stdin 参数）为 nil。
func (sc *Script) runStdin(cmds []*Cmd, stdin, home string, owner *Cmd) bool {
	for _, c := range cmds {
		if !runsStdinScript(c) {
			continue
		}
		ctx := c.innerScope()
		ctx.depth = min(c.Depth, maxNestedParse-1) // 套得再深也要看一眼
		at := len(sc.Cmds)
		parseInto(sc, stdin, home, ctx)
		if owner != nil {
			owner.noteDynamic(sc.Cmds[at:], ctx.depth)
		}
		return true // 标准输入只有一份，先读到的那个命令拿走
	}
	return false
}

// addStdin 在脚本里有命令会把标准输入当 shell 脚本执行时，把标准输入也解析进来。
func (sc *Script) addStdin(stdin, home string) {
	if sc.runStdin(sc.Cmds, stdin, home, nil) {
		sc.StdinScript = stdin
	}
}

// parseInto 把一段脚本里的命令登记进 sc。语法不全也照样登记能解析的部分，并在 sc.ParseErr 记下原因。
func parseInto(sc *Script, src, home string, ctx scope) {
	file, src, err := parseBash(src)
	if err != nil && sc.ParseErr == nil {
		sc.ParseErr = err
	}
	// 每段脚本（含 bash -c 的内层）各有自己的变量作用域。
	vars := newVarScope(file, home, ctx.env)

	// 只从最外层的管道节点开始展开，避免嵌套管道被重复登记。
	innerPipes := map[*syntax.BinaryCmd]bool{}
	fed := map[*syntax.Stmt]pipeInput{}
	syntax.Walk(file, func(node syntax.Node) bool {
		if b, ok := node.(*syntax.BinaryCmd); ok && isPipe(b.Op) && !innerPipes[b] {
			stmts := flattenPipe(b, innerPipes)
			if len(stmts) > 1 {
				pl := &Pipeline{}
				var in pipeInput
				for _, st := range stmts {
					fed[st] = in
					k := buildCmd(st, src, ctx, vars)
					if _, simple := st.Cmd.(*syntax.CallExpr); !simple {
						syntax.Walk(st, func(node syntax.Node) bool {
							if part, ok := node.(*syntax.Stmt); ok && part != st {
								k.parts = append(k.parts, buildCmd(part, src, ctx, vars))
							}
							return true
						})
					}
					in = in.through(k)
					pl.Cmds = append(pl.Cmds, k)
				}
				sc.Pipelines = append(sc.Pipelines, pl)
			}
		}
		return true
	})

	syntax.Walk(file, func(node syntax.Node) bool {
		st, ok := node.(*syntax.Stmt)
		if !ok {
			return true
		}
		if _, ok := st.Cmd.(*syntax.CallExpr); ok {
			c := buildCmd(st, src, ctx, vars)
			if len(c.Argv) == 0 && len(c.Redirects) == 0 {
				return true
			}
			fed[st].into(c)
			sc.addCmd(c, home)
			ctx.chdir(c)
			return true
		}
		// 复合语句（如 while read ...; done < secret）或纯重定向语句同样可能带文件重定向。
		if len(st.Redirs) > 0 {
			c := buildCmd(st, src, ctx, vars)
			if len(c.Redirects) > 0 {
				sc.Cmds = append(sc.Cmds, c)
			}
		}
		return true
	})
}

// unclosedHeredoc 从解析器的报错里取出没写结束行的此处文档的分隔符。
var unclosedHeredoc = regexp.MustCompile("unclosed here-document [`\"](.+)[`\"]$")

// parseBash 解析一段脚本。bash 边读边执行，后面有语法错误时前面几行已经跑了，
// 所以出错时仍返回错误之前的那些语句。此处文档漏写结束行 bash 照样执行，这里补上再解析；
// text 是补过的脚本，语法树里的位置都对着它。
func parseBash(src string) (file *syntax.File, text string, err error) {
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err = parser.Parse(strings.NewReader(src), "cmd")
	if err == nil {
		return file, src, nil
	}
	if m := unclosedHeredoc.FindStringSubmatch(err.Error()); m != nil {
		closed := src + "\n" + m[1] + "\n"
		if file, closedErr := parser.Parse(strings.NewReader(closed), "cmd"); closedErr == nil {
			return file, closed, err
		}
	}
	file = &syntax.File{Name: "cmd"}
	// 用回调而不是 range：库报错之后还可能再交一次，range 里提前退出会 panic。
	parser.StmtsSeq(strings.NewReader(src))(func(st *syntax.Stmt, stErr error) bool {
		if stErr == nil && st != nil {
			file.Stmts = append(file.Stmts, st)
		}
		return stErr == nil
	})
	return file, src, err
}

// pipeInput 是管道里前一段送来的东西里，不用执行就看得出来的部分。
type pipeInput struct {
	text     string          // 写死的输出：echo、printf、cat <<EOF
	unknown  map[string]bool // text 里那些看不出取值的变量名
	files    *Cmd            // 列出文件名的 find
	narrowed bool            // files 之后又被 grep、head 之类筛过
}

// through 返回经过 c 这一段之后还看得出来的部分。
func (in pipeInput) through(c *Cmd) pipeInput {
	in.into(c)
	own := pipeInput{text: c.stdin, unknown: c.unknown}
	switch c.Name() {
	case "echo", "printf":
		own.text = c.printed()
	case "cat":
		if len(c.Args()) > 0 {
			return pipeInput{}
		}
	case "tee", "sort", "uniq":
		own.files, own.narrowed = c.source, c.sourceNarrowed
	case "grep", "egrep", "fgrep", "rg", "sed", "awk", "head", "tail", "cut":
		return pipeInput{files: c.source, narrowed: true}
	case "find":
		return pipeInput{files: c}
	default:
		return pipeInput{}
	}
	return own
}

// into 把送来的东西记到读它的命令上；命令自己写了标准输入的，以自己的为准。
func (in pipeInput) into(c *Cmd) {
	if c.stdin != "" {
		return
	}
	c.stdin, c.source, c.sourceNarrowed = in.text, in.files, in.narrowed
	for name := range in.unknown {
		c.unknown[name] = true
	}
}

// printed 是 echo、printf 会输出的文本，看不出取值的部分写成变量引用。
func (c *Cmd) printed() string {
	args := c.effEmbeds()[1:]
	escapes := c.Name() == "printf"
	if escapes && len(args) > 0 {
		args = []string{fillFormat(args[0], args[1:])}
	}
	for !escapes && len(args) > 0 && in(args[0], "-e", "-n", "-ne", "-en", "-E") {
		if args = args[1:]; strings.Contains(c.effEmbeds()[1], "e") {
			escapes = true
		}
	}
	text := strings.Join(args, " ")
	if escapes {
		return decodeEscapes(text)
	}
	return text
}

// fillFormat 把 args 依次填进 printf 格式里的 %s；参数比占位多时整个格式再来一遍。
func fillFormat(format string, args []string) string {
	pieces := strings.Split(format, "%s")
	if len(pieces) == 1 {
		return format
	}
	var sb strings.Builder
	for first := true; first || len(args) > 0 && sb.Len() < maxBraceBytes; first = false {
		for i, p := range pieces {
			sb.WriteString(p)
			if i < len(pieces)-1 && len(args) > 0 {
				sb.WriteString(args[0])
				args = args[1:]
			}
		}
	}
	return sb.String()
}

func isPipe(op syntax.BinCmdOperator) bool {
	return op == syntax.Pipe || op == syntax.PipeAll
}

func flattenPipe(b *syntax.BinaryCmd, inner map[*syntax.BinaryCmd]bool) []*syntax.Stmt {
	var out []*syntax.Stmt
	var walkSide func(st *syntax.Stmt)
	walkSide = func(st *syntax.Stmt) {
		if st == nil || st.Cmd == nil {
			return
		}
		if cmd, ok := st.Cmd.(*syntax.BinaryCmd); ok && isPipe(cmd.Op) {
			inner[cmd] = true
			walkSide(cmd.X)
			walkSide(cmd.Y)
			return
		}
		// 非管道节点（含子 shell、复合命令）作为管道的一段整体登记；
		// 其内部命令另由 Stmt 遍历单独覆盖。
		out = append(out, st)
	}
	inner[b] = true
	walkSide(b.X)
	walkSide(b.Y)
	return out
}

func buildCmd(st *syntax.Stmt, src string, ctx scope, vars *varScope) *Cmd {
	c := &Cmd{Depth: ctx.depth, Foreign: ctx.foreign, Text: nodeText(st, src),
		local: ctx.local, dirs: slices.Clone(ctx.dirs), env: ctx.env, unknown: map[string]bool{}}
	if ce, ok := st.Cmd.(*syntax.CallExpr); ok {
		for _, a := range ce.Assigns {
			if a.Name != nil {
				c.Assigns = append(c.Assigns, a.Name.Value)
			}
		}
		for _, w := range ce.Args {
			fetched := downloads(w)
			words, ok := expandBraces(w)
			if !ok {
				// 展开结果太多或看不准，按"整个词都看不出来"处理。
				c.Argv = append(c.Argv, "${"+nodeText(w, src)+"}")
				c.embeds = append(c.embeds, c.unknownRef(""))
				c.Unresolved = append(c.Unresolved, true)
				c.Globs = append(c.Globs, false)
				c.downloaded = append(c.downloaded, fetched)
				continue
			}
			for _, w := range words {
				lit, ok := wordLiteral(w, vars)
				if lit == "" && ok && unquotedWord(w) {
					continue // {,rm} -rf 里的空词会被 bash 丢掉，不能占住命令名的位置
				}
				c.Argv = append(c.Argv, lit)
				if ok {
					c.embeds = append(c.embeds, lit)
				} else {
					c.embeds = append(c.embeds, c.scriptText(w.Parts, vars, unescape))
				}
				c.Unresolved = append(c.Unresolved, !ok)
				c.Globs = append(c.Globs, hasGlob(w, lit))
				c.downloaded = append(c.downloaded, fetched)
			}
		}
	}
	for _, r := range st.Redirs {
		if r.Word == nil {
			continue
		}
		lit, ok := wordLiteral(r.Word, vars)
		switch r.Op {
		case syntax.Hdoc, syntax.DashHdoc:
			c.stdin = c.heredocText(r, vars)
		case syntax.WordHdoc:
			c.stdin = c.scriptText(r.Word.Parts, vars, unescape)
		}
		c.Redirects = append(c.Redirects, Redir{Op: r.Op.String(), Target: lit, Unresolved: !ok, Glob: hasGlob(r.Word, lit)})
	}
	return newCmd(c)
}

// downloads 报告一个词里有没有 $(curl …)、<(wget …) 这样从网上取内容的替换。
func downloads(w *syntax.Word) bool {
	found := false
	syntax.Walk(w, func(node syntax.Node) bool {
		if ce, ok := node.(*syntax.CallExpr); ok {
			found = found || slices.ContainsFunc(ce.Args, func(a *syntax.Word) bool {
				return in(baseName(a.Lit()), fetchers...)
			})
		}
		return true
	})
	return found
}

func nodeText(n syntax.Node, src string) string {
	start, end := int(n.Pos().Offset()), int(n.End().Offset())
	if start < 0 || end > len(src) || start > end {
		return ""
	}
	return strings.TrimSpace(src[start:end])
}

// wordLiteral 尽力把一个词还原成字面字符串。返回的第二个值为 false 表示
// 词里含变量、命令替换或算术展开，静态无法确定。变量只解析 $HOME 和
// vars 里能证明取值的那些（见 varScope）。
func wordLiteral(w *syntax.Word, vars *varScope) (string, bool) {
	if w == nil {
		return "", false
	}
	resolved := true
	s := render(w.Parts, vars, unescape, func(name string) string {
		resolved = false
		if name == "" {
			return "" // 命令替换、进程替换、算术展开等，没有名字可写
		}
		return "${" + name + "}"
	})
	if vars != nil && vars.home != "" {
		s = ExpandHome(s, vars.home)
	}
	return s, resolved
}

// render 把一个词的各部分拼成文本。看不出取值的部分由 unknown 给出写法，参数是变量名，
// 命令替换之类没有名字的是空串。lit 处理没加引号的字面部分里的反斜杠。
func render(parts []syntax.WordPart, vars *varScope, lit, unknown func(string) string) string {
	var sb strings.Builder
	param := func(p *syntax.ParamExp, quoted bool) {
		if v, ok := vars.param(p, quoted); ok {
			sb.WriteString(v)
		} else {
			sb.WriteString(unknown(paramName(p)))
		}
	}
	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit:
			sb.WriteString(lit(p.Value))
		case *syntax.SglQuoted:
			sb.WriteString(singleQuoted(p))
		case *syntax.DblQuoted:
			for _, ip := range p.Parts {
				switch q := ip.(type) {
				case *syntax.Lit:
					sb.WriteString(unescapeQuoted(q.Value))
				case *syntax.ParamExp:
					param(q, true)
				default:
					sb.WriteString(unknown(""))
				}
			}
		case *syntax.ParamExp:
			param(p, false)
		default:
			sb.WriteString(unknown(""))
		}
	}
	return sb.String()
}

// singleQuoted 返回单引号里的内容；$'…' 里的 \n、\x41 之类由 bash 先解码。
func singleQuoted(q *syntax.SglQuoted) string {
	if !q.Dollar {
		return q.Value
	}
	s, _, _ := strings.Cut(decodeEscapes(q.Value), "\x00") // bash 遇到 NUL 就截断
	return s
}

// decodeEscapes 还原 \n、\t、\x41、\101 这些写法。
func decodeEscapes(s string) string {
	if out, _, err := expand.Format(nil, s, nil); err == nil {
		return out
	}
	return s
}

// scriptText 把一个词还原成交给内层 shell 的脚本文本。未知的部分写成变量引用，脚本照样
// 能解析，并记进 c.unknown。
func (c *Cmd) scriptText(parts []syntax.WordPart, vars *varScope, lit func(string) string) string {
	return render(parts, vars, lit, c.unknownRef)
}

func (c *Cmd) unknownRef(name string) string {
	if name == "" {
		name = unknownOutput
	}
	c.unknown[name] = true
	return "${" + name + "}"
}

// heredocText 返回此处文档的内容。分隔符没加引号时，里面的变量由外层先展开。
func (c *Cmd) heredocText(r *syntax.Redirect, vars *varScope) string {
	if r.Hdoc == nil {
		return ""
	}
	if d := r.Word.Lit(); d == "" || strings.Contains(d, "\\") {
		return c.scriptText(r.Hdoc.Parts, vars, func(s string) string { return s })
	}
	return c.scriptText(r.Hdoc.Parts, vars, heredocEscapes.Replace)
}

// heredocEscapes 是此处文档里仍有转义作用的几种反斜杠写法。
var heredocEscapes = strings.NewReplacer("\\\\", "\\", "\\$", "$", "\\`", "`", "\\\n", "")

func paramName(p *syntax.ParamExp) string {
	if p.Param != nil {
		return p.Param.Value
	}
	return "?"
}

// Effective 返回剥掉 sudo/nohup/env 之类包装后的实际 argv 与对齐的 unresolved 标记。
func (c *Cmd) Effective() ([]string, []bool) { return c.effArgv, c.effUnres }

// Name 返回剥掉包装后的命令名（不含目录）。
func (c *Cmd) Name() string {
	argv, _ := c.Effective()
	if len(argv) == 0 {
		return ""
	}
	return baseName(argv[0])
}

// Args 返回剥掉包装后的参数（不含命令名）。
func (c *Cmd) Args() []string {
	argv, _ := c.Effective()
	if len(argv) <= 1 {
		return nil
	}
	return argv[1:]
}

// Targets 返回参数里的非选项项（操作对象），并给出各项是否可静态确定。
func (c *Cmd) Targets() (vals []string, unresolved []bool) {
	argv, unres := c.Effective()
	endOfOpts := false
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if !endOfOpts && a == "--" {
			endOfOpts = true
			continue
		}
		if !endOfOpts && strings.HasPrefix(a, "-") && a != "-" {
			continue
		}
		vals = append(vals, a)
		unresolved = append(unresolved, unres[i])
	}
	return vals, unresolved
}

// HasFlag 判断命令是否带某个短选项（支持 -rf 合并写法）或长选项。
func (c *Cmd) HasFlag(short rune, long ...string) bool {
	argv, _ := c.Effective()
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			return false
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		if strings.HasPrefix(a, "--") {
			name := strings.TrimPrefix(a, "--")
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
			}
			// GNU 的长选项可以只写开头几个字母：--recurs 就是 --recursive。
			if name != "" && slices.ContainsFunc(long, func(l string) bool { return strings.HasPrefix(l, name) }) {
				return true
			}
			continue
		}
		if short != 0 && strings.ContainsRune(a[1:], short) {
			return true
		}
	}
	return false
}

// HasArg 判断参数里是否出现过某个字面量（用于 -delete、-exec 之类）。
func (c *Cmd) HasArg(want string) bool {
	for _, a := range c.Args() {
		if a == want {
			return true
		}
	}
	return false
}

func baseName(cmd string) string {
	if cmd == "" {
		return ""
	}
	return filepath.Base(cmd)
}

// nestedScripts 提取需要递归解析的内层脚本文本。
func nestedScripts(c *Cmd) []string {
	argv, _ := c.Effective()
	if len(c.scripts) > 0 {
		return c.scripts
	}
	// runuser 会被当前缀命令剥掉，-c 要从原始 argv 里找。
	for i, a := range c.Argv {
		if in(baseName(a), "su", "runuser") && i <= len(c.Argv)-len(argv) {
			if script, ok := suScript(c.embeds[i:]); ok {
				return []string{script}
			}
		}
	}
	if len(argv) < 2 {
		return nil
	}
	embeds := c.effEmbeds()
	name := baseName(argv[0])
	switch name {
	case "bash", "sh", "zsh", "dash", "ksh", "ash":
		if i := shellScriptAt(argv); i > 0 {
			return []string{embeds[i]}
		}
	case "eval":
		if argv[1] == "--" {
			embeds = embeds[1:]
		}
		return []string{strings.Join(embeds[1:], " ")}
	case "alias":
		// 别名展开时就是一段脚本：dash、ash 总会展开，bash 打开 expand_aliases 后也会。
		var out []string
		for _, a := range embeds[1:] {
			if _, body, ok := strings.Cut(a, "="); ok {
				out = append(out, body)
			}
		}
		return out
	case "ssh":
		at, unknown := sshCommandAt(argv)
		if at >= len(argv) {
			return nil
		}
		if unknown != "" && c.unknownOpt == "" {
			c.unknownOpt = "ssh " + unknown
		}
		return []string{strings.Join(embeds[at:], " ")}
	}
	return nil
}

// sshCommandAt 返回 ssh 的远端命令从第几个词开始（没有就是 len(argv)），以及遇到的不认识的选项。
// 主机名后面还可以接着写选项：ssh web1 -t top。
func sshCommandAt(argv []string) (at int, unknown string) {
	before := sshSpec.skip(argv)
	if before.next >= len(argv) {
		return len(argv), before.unknown
	}
	after := sshSpec.skip(argv[before.next:])
	if unknown = before.unknown; unknown == "" {
		unknown = after.unknown
	}
	return before.next + after.next, unknown
}

// shellScriptAt 返回 sh / bash 的 -c 脚本是第几个词，没有就是 0。-c 之后还可以有别的选项，
// 脚本是选项之后的第一个词：bash -c -e '…'、bash -c -- '…'。
func shellScriptAt(argv []string) int {
	inline := false
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "-" || a == "--":
			if inline && i+1 < len(argv) {
				return i + 1
			}
			return 0
		case a == "--rcfile" || a == "--init-file":
			i++
		case strings.HasPrefix(a, "--"):
		case len(a) > 1 && (a[0] == '-' || a[0] == '+'):
			inline = inline || a[0] == '-' && strings.Contains(a, "c")
			if strings.ContainsAny(a, "oO") {
				i++ // -o 选项名 / -O shopt 名
			}
		case inline:
			return i
		default:
			return 0
		}
	}
	return 0
}

// effEmbeds 是剥掉前缀命令之后的 embeds，与 Effective 的 argv 对齐。
func (c *Cmd) effEmbeds() []string { return c.embeds[len(c.embeds)-len(c.effArgv):] }
