package policy

import (
	"maps"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// varScope 记录一段脚本里能静态确定取值的变量，让 CFG=/srv/app/x.json 之后的
// cp "$CFG" "${CFG}.bak" 按真实路径判定，而不是一律当成"无法解析"去要求确认。
// 代入后照常走危险路径判断：D=/ 之后的 rm -rf "$D" 依旧拦。
//
// 只认最稳妥的情形，其余一律当作不可确定（退回原来的保守判定）：
//   - 赋值是顶层语句（或顶层 && 链里的一环），值只由字面量和已知变量组成；
//   - 同名变量在别处（函数体、循环、分支、子 shell、命令前缀、read/for/unset 等）
//     还有任何写入，就整体放弃这个变量；
//   - 只在赋值之后、作用域之内代入；&& 链中间的赋值只在链内有效；
//     函数体里的引用不代入（调用时的取值不确定）；
//   - 脚本里出现 eval / source / . 时整体放弃（它们能改任何变量）；
//   - 不加引号的引用，值里含空白（会被分词）或脚本改过 IFS 时不代入。
type varScope struct {
	home string
	// env 是从外面传进来的环境变量，脚本里没有改过的才用它。
	env      map[string]string
	disabled bool
	// ifs 为 true 表示脚本改过 IFS，不加引号的引用不再可预测。
	ifs      bool
	bindings map[string][]varBinding
	funcs    [][2]uint
}

// varBinding 是一次顶层赋值的生效区间 [from, to)。ok=false 表示值不可确定，
// 区间内的引用一律不代入（它挡住了更早那次赋值的值）。
type varBinding struct {
	from, to uint
	value    string
	ok       bool
}

type varEvent struct {
	name  string
	value *syntax.Word
	plain bool // 普通 NAME=值（不是数组、追加、下标赋值）
	pos   uint
	end   uint
}

// newVarScope 分析整段脚本里的变量写入，算出每个变量在哪些位置有确定取值。
func newVarScope(file *syntax.File, home string, env map[string]string) *varScope {
	s := &varScope{home: home, env: maps.Clone(env)}
	if file == nil {
		return s
	}
	fileEnd := file.End().Offset()

	var events []varEvent
	accepted := map[*syntax.Assign]bool{}
	var leaf func(st *syntax.Stmt, end uint)
	leaf = func(st *syntax.Stmt, end uint) {
		if st == nil || st.Background || st.Coprocess || st.Disown || st.Negated {
			return
		}
		var assigns []*syntax.Assign
		switch c := st.Cmd.(type) {
		case *syntax.CallExpr:
			if len(c.Args) > 0 {
				return // NAME=值 cmd 只影响 cmd 的环境，不改当前 shell
			}
			assigns = c.Assigns
		case *syntax.DeclClause:
			if !in(c.Variant.Value, "export", "readonly", "declare", "typeset") {
				return
			}
			for _, a := range c.Args {
				if a.Name == nil {
					return // 带 -n/-i/-u 之类选项，语义会变，不认
				}
			}
			for _, a := range c.Args {
				if a.Naked {
					accepted[a] = true // export X 不改值
				}
			}
			assigns = c.Args
		default:
			return
		}
		for _, a := range assigns {
			if a.Name == nil || a.Naked {
				continue
			}
			accepted[a] = true
			events = append(events, varEvent{
				name:  a.Name.Value,
				value: a.Value,
				plain: !a.Append && a.Index == nil && a.Array == nil,
				pos:   a.End().Offset(),
				end:   end,
			})
		}
	}
	// andChain 展开顶层的 a && b && c：最左一环总会执行，赋值一直有效到 end；
	// 其余各环只有前面都成功才执行，赋值只在整条链内有效。
	var andChain func(st *syntax.Stmt, end, chainEnd uint)
	andChain = func(st *syntax.Stmt, end, chainEnd uint) {
		if bc, ok := st.Cmd.(*syntax.BinaryCmd); ok && bc.Op == syntax.AndStmt &&
			!st.Background && !st.Coprocess && !st.Disown && !st.Negated {
			andChain(bc.X, end, chainEnd)
			andChain(bc.Y, chainEnd, chainEnd)
			return
		}
		leaf(st, end)
	}
	for _, st := range file.Stmts {
		andChain(st, fileEnd, st.End().Offset())
	}

	// 找出所有其他写入：有一处就放弃这个变量。
	dynamic := map[string]bool{}
	markWord := func(w *syntax.Word) {
		if w == nil {
			return
		}
		if lit := w.Lit(); lit != "" {
			name := lit
			if eq := strings.IndexByte(name, '='); eq > 0 {
				name = name[:eq]
			}
			dynamic[name] = true
		}
	}
	markArith := func(x syntax.ArithmExpr) {
		if w, ok := x.(*syntax.Word); ok {
			markWord(w)
		}
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Assign:
			if n.Name != nil && !accepted[n] {
				dynamic[n.Name.Value] = true
			}
		case *syntax.WordIter:
			if n.Name != nil {
				dynamic[n.Name.Value] = true
			}
		case *syntax.BinaryArithm:
			if n.Op >= syntax.Assgn && n.Op <= syntax.PowAssgn {
				markArith(n.X)
			}
		case *syntax.UnaryArithm:
			if n.Op == syntax.Inc || n.Op == syntax.Dec {
				markArith(n.X)
			}
		case *syntax.ParamExp:
			if n.Param != nil && n.Exp != nil &&
				(n.Exp.Op == syntax.AssignUnset || n.Exp.Op == syntax.AssignUnsetOrNull) {
				dynamic[n.Param.Value] = true
			}
		case *syntax.Redirect:
			// exec {fd}>file 会给 fd 赋值。
			if n.N != nil && strings.HasPrefix(n.N.Value, "{") {
				dynamic[strings.Trim(n.N.Value, "{}")] = true
			}
		case *syntax.FuncDecl:
			if n.Body != nil {
				s.funcs = append(s.funcs, [2]uint{n.Body.Pos().Offset(), n.Body.End().Offset()})
			}
		case *syntax.CallExpr:
			if len(n.Args) == 0 {
				break
			}
			first := n.Args[0].Lit()
			if in(first, "builtin", "command") && len(n.Args) > 1 {
				first = n.Args[1].Lit()
			}
			switch first {
			case "eval", "source", ".":
				s.disabled = true
			case "read", "mapfile", "readarray", "getopts", "printf", "unset", "wait",
				"export", "readonly", "declare", "typeset", "local", "let":
				// 这些内建命令能按参数名写变量；宁可多标也不漏标。
				for _, w := range n.Args[1:] {
					markWord(w)
				}
			}
		}
		return true
	})
	if s.disabled {
		return s
	}
	s.ifs = dynamic["IFS"]
	for _, e := range events {
		if e.name == "IFS" {
			s.ifs = true
		}
	}

	for name := range dynamic {
		delete(s.env, name)
	}
	for _, e := range events {
		delete(s.env, e.name)
	}

	// 按出现顺序算每次赋值的生效区间和取值；值里引用的变量只看更早的赋值。
	s.bindings = map[string][]varBinding{}
	for i, e := range events {
		if dynamic[e.name] {
			continue
		}
		to := e.end
		for _, next := range events[i+1:] {
			if next.name == e.name {
				to = min(to, next.pos)
				break
			}
		}
		b := varBinding{from: e.pos, to: to}
		if e.plain {
			if e.value == nil {
				b.ok = true
			} else {
				b.value, b.ok = wordLiteral(e.value, s)
			}
		}
		s.bindings[e.name] = append(s.bindings[e.name], b)
	}
	return s
}

// lookup 返回变量 name 在脚本偏移 off 处的确定取值。
func (s *varScope) lookup(name string, off uint) (string, bool) {
	if s == nil || s.disabled {
		return "", false
	}
	for _, f := range s.funcs {
		if off >= f[0] && off < f[1] {
			return "", false
		}
	}
	for _, b := range s.bindings[name] {
		if off >= b.from && off < b.to {
			return b.value, b.ok
		}
	}
	return "", false
}

// param 尝试静态解析一个参数展开。quoted 表示它在双引号里（不分词）。
func (s *varScope) param(p *syntax.ParamExp, quoted bool) (string, bool) {
	if s == nil || p.Param == nil || p.Excl || p.Length || p.Width || p.IsSet || p.Flags != nil ||
		p.NestedParam != nil || p.Index != nil || len(p.Modifiers) > 0 ||
		p.Slice != nil || p.Repl != nil || p.Names != 0 || p.Exp != nil {
		return "", false
	}
	name := p.Param.Value
	v, ok := s.lookup(name, p.Pos().Offset())
	if !ok {
		v, ok = s.env[name]
	}
	if ok {
		if !quoted && (s.ifs || strings.ContainsAny(v, " \t\n")) {
			return "", false
		}
		return v, true
	}
	// HOME 沿用原来的处理：没有确定的赋值时按本机家目录算，直接关系到"是不是在删家目录"。
	if name == "HOME" && s.home != "" {
		return s.home, true
	}
	return "", false
}
