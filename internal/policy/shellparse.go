package policy

import (
	"path/filepath"
	"slices"
	"strings"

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

	// dirs 是执行到这条命令时可能所在的目录，local 表示它确实在本机执行。
	dirs  []pathWord
	local bool
}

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
	// ParseErr 非空表示语法没解析成功，此时只能退化到文本规则。
	ParseErr error
}

const maxNestedParse = 3

// ParseShell 解析一段 bash 脚本。解析失败时仍返回 Script（Cmds 为空、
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
		return
	}
	inner := scope{depth: c.Depth + 1, foreign: c.Foreign}
	if c.Name() != "ssh" && !c.Foreign {
		inner.local, inner.dirs = c.local, slices.Clone(c.dirs)
	}
	for _, nested := range nestedScripts(c) {
		parseInto(sc, nested, home, inner)
	}
	if inner := c.innerCmd(); inner != nil {
		sc.addCmd(inner, home)
	}
}

// addStdin 在脚本里有命令会把标准输入当 shell 脚本执行时，把标准输入也解析进来。
func (sc *Script) addStdin(stdin, home string) {
	for _, c := range sc.Cmds {
		if !runsStdinScript(c) {
			continue
		}
		sc.StdinScript = stdin
		ctx := scope{depth: c.Depth, foreign: c.Foreign}
		if c.Name() != "ssh" && !c.Foreign {
			ctx.local, ctx.dirs = c.local, slices.Clone(c.dirs)
		}
		ctx.depth = min(ctx.depth, maxNestedParse-1) // 套得再深也要看一眼
		if err := parseInto(sc, stdin, home, ctx); err != nil && sc.ParseErr == nil {
			sc.ParseErr = err // bash 边读边执行，语法不全也会先跑前面几行
		}
		return // 标准输入只有一份，先读到的那个命令拿走
	}
}

func parseInto(sc *Script, src, home string, ctx scope) error {
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(src), "cmd")
	if err != nil {
		if ctx.depth == 0 {
			sc.ParseErr = err
		}
		return err
	}
	// 每段脚本（含 bash -c 的内层）各有自己的变量作用域。
	vars := newVarScope(file, home)

	// 只从最外层的管道节点开始展开，避免嵌套管道被重复登记。
	innerPipes := map[*syntax.BinaryCmd]bool{}
	syntax.Walk(file, func(node syntax.Node) bool {
		if b, ok := node.(*syntax.BinaryCmd); ok && isPipe(b.Op) && !innerPipes[b] {
			stmts := flattenPipe(b, innerPipes)
			if len(stmts) > 1 {
				pl := &Pipeline{}
				for _, st := range stmts {
					pl.Cmds = append(pl.Cmds, buildCmd(st, src, ctx, vars))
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
	return nil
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
		local: ctx.local, dirs: slices.Clone(ctx.dirs)}
	if ce, ok := st.Cmd.(*syntax.CallExpr); ok {
		for _, a := range ce.Assigns {
			if a.Name != nil {
				c.Assigns = append(c.Assigns, a.Name.Value)
			}
		}
		for _, w := range ce.Args {
			words, ok := expandBraces(w)
			if !ok {
				// 展开结果太多或看不准，按"整个词都看不出来"处理。
				c.Argv = append(c.Argv, "${"+nodeText(w, src)+"}")
				c.Unresolved = append(c.Unresolved, true)
				c.Globs = append(c.Globs, false)
				continue
			}
			for _, w := range words {
				lit, ok := wordLiteral(w, vars)
				if lit == "" && ok && unquotedWord(w) {
					continue // {,rm} -rf 里的空词会被 bash 丢掉，不能占住命令名的位置
				}
				c.Argv = append(c.Argv, lit)
				c.Unresolved = append(c.Unresolved, !ok)
				c.Globs = append(c.Globs, hasGlob(w, lit))
			}
		}
	}
	for _, r := range st.Redirs {
		if r.Word == nil {
			continue
		}
		lit, ok := wordLiteral(r.Word, vars)
		c.Redirects = append(c.Redirects, Redir{Op: r.Op.String(), Target: lit, Unresolved: !ok, Glob: hasGlob(r.Word, lit)})
	}
	return newCmd(c)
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
	var sb strings.Builder
	resolved := true
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			sb.WriteString(unescape(p.Value))
		case *syntax.SglQuoted:
			sb.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, ip := range p.Parts {
				switch q := ip.(type) {
				case *syntax.Lit:
					sb.WriteString(unescapeQuoted(q.Value))
				case *syntax.ParamExp:
					if v, ok := vars.param(q, true); ok {
						sb.WriteString(v)
					} else {
						resolved = false
						sb.WriteString("${" + paramName(q) + "}")
					}
				default:
					resolved = false
				}
			}
		case *syntax.ParamExp:
			if v, ok := vars.param(p, false); ok {
				sb.WriteString(v)
			} else {
				resolved = false
				sb.WriteString("${" + paramName(p) + "}")
			}
		default:
			// 命令替换、进程替换、算术展开等一律视作不可确定。
			resolved = false
		}
	}
	s := sb.String()
	if vars != nil && vars.home != "" {
		s = ExpandHome(s, vars.home)
	}
	return s, resolved
}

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
			for _, l := range long {
				if name == l {
					return true
				}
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
	argv, unres := c.Effective()
	if len(c.scripts) > 0 {
		return c.scripts
	}
	// runuser 会被当前缀命令剥掉，-c 要从原始 argv 里找。
	for i, a := range c.Argv {
		if in(baseName(a), "su", "runuser") && i <= len(c.Argv)-len(argv) {
			if script, ok := suScript(c.Argv[i:]); ok {
				return []string{script}
			}
		}
	}
	if len(argv) < 2 {
		return nil
	}
	name := baseName(argv[0])
	switch name {
	case "bash", "sh", "zsh", "dash", "ksh", "ash":
		for i := 1; i < len(argv); i++ {
			a := argv[i]
			// -c / -lc / -xc 等组合写法都算。
			if strings.HasPrefix(a, "-") && strings.Contains(a, "c") && !strings.HasPrefix(a, "--") {
				if i+1 < len(argv) && !unres[i+1] {
					return []string{argv[i+1]}
				}
				return nil
			}
		}
	case "ssh":
		// ssh [选项] host 命令...：把尾部命令也过一遍规则，免得一条 ssh 就把
		// 远端机器清空。选项的参数无法精确区分，这里按"跳过 - 开头及其值"处理。
		i := 1
		for i < len(argv) && strings.HasPrefix(argv[i], "-") {
			if len(argv[i]) == 2 && strings.ContainsAny(argv[i][1:], "bcDeFiJLlmOopQRSWw") {
				i++
			}
			i++
		}
		i++ // host
		if i < len(argv) {
			return []string{strings.Join(argv[i:], " ")}
		}
	}
	return nil
}
