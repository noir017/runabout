package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/globmatch"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/policy"
)

type searchTool struct{ d *Deps }

type searchArgs struct {
	Target          string `json:"target"`
	Pattern         string `json:"pattern"`
	Path            string `json:"path"`
	Glob            string `json:"glob"`
	Literal         bool   `json:"literal"`
	CaseInsensitive bool   `json:"case_insensitive"`
	ContextLines    int    `json:"context_lines"`
	FilesOnly       bool   `json:"files_only"`
	MaxResults      int    `json:"max_results"`
	Hidden          bool   `json:"hidden"`
}

func (t *searchTool) Definition() mcp.ToolDef {
	return t.DefinitionFor(mcp.Principal{})
}

func (t *searchTool) DefinitionFor(p mcp.Principal) mcp.ToolDef {
	engineDoc := "" // 纯远端时本机不可用，不提本机引擎
	if t.d.localUsableFor(p) {
		engineDoc = "（本机引擎：内置 Go 实现）"
		if t.ripgrep() != "" {
			engineDoc = "（本机引擎：ripgrep，尊重 .gitignore）"
		}
	}
	remoteDoc := ""
	if t.d.fleetEnabled() {
		remoteDoc = "\n- 远端机器有 rg 就用 rg，没有就退回 grep -rnE，并在结果里注明。"
	}
	return mcp.ToolDef{
		Name:  "search",
		Title: "按内容搜索",
		Description: fmt.Sprintf(`在文件内容里搜索正则%s，输出 路径:行号:内容。

- pattern 默认按正则解释；要搜字面量（含 . ( ) 等符号）请设 literal=true。
- path 可以是目录或单个文件，默认当前工作目录。
- glob 用来限定文件范围，例如 "*.go"、"**/*.{ts,tsx}"、"!vendor/**"。
- files_only=true 只列出命中的文件名，适合先摸清范围。
- context_lines 输出命中行前后各 N 行上下文。
- 默认最多返回 %d 条，超出会提示收窄条件；很长的行只给命中附近的一段。
- 默认跳过 .git、node_modules、vendor 等目录；hidden=true 时也搜隐藏文件。%s`,
			engineDoc, t.d.Cfg.Tools.Search.MaxResults, remoteDoc),
		InputSchema: t.d.schemaWithTargetFor(p, map[string]any{
			"pattern":          strProp("正则表达式（或 literal=true 时的字面量）"),
			"path":             strProp("搜索起点，目录或文件"),
			"glob":             strProp("文件名过滤，如 *.go；! 开头表示排除"),
			"literal":          boolProp("把 pattern 当字面量而非正则"),
			"case_insensitive": boolProp("忽略大小写"),
			"context_lines":    intProp("命中行前后各输出多少行上下文", 0, 20),
			"files_only":       boolProp("只输出命中的文件路径"),
			"max_results":      intProp("最多返回多少条", 1, 5000),
			"hidden":           boolProp("包含隐藏文件与被忽略的目录"),
		}, "pattern"),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    mcp.Ptr(true),
			IdempotentHint:  mcp.Ptr(true),
			DestructiveHint: mcp.Ptr(false),
		},
	}
}

func (t *searchTool) ripgrep() string {
	cfg := t.d.Cfg.Tools.Search
	if !cfg.UseRipgrep {
		return ""
	}
	if p := cfg.RipgrepPath; p != "" {
		if abs, err := filepath.Abs(p); err == nil && strings.Contains(p, "/") {
			return abs // rg 在搜索起点里运行，相对路径会找错地方
		}
		return p
	}
	if p, err := exec.LookPath("rg"); err == nil {
		return p
	}
	return ""
}

func (t *searchTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var a searchArgs
	if err := decodeArgs(raw, &a); err != nil {
		return nil, mcp.Errorf(mcp.CodeInvalidParams, "%s", err.Error())
	}
	if strings.TrimSpace(a.Pattern) == "" {
		return mcp.ToolError("pattern 不能为空"), nil
	}
	target, err := t.d.resolveTargetFor(cc.Principal, a.Target)
	if err != nil {
		return mcp.ToolError("%s", err.Error()), nil
	}
	cfg := t.d.Cfg.Tools.Search
	max := a.MaxResults
	if max <= 0 {
		max = cfg.MaxResults
	}

	root := a.Path
	if strings.TrimSpace(root) == "" {
		if target.remote {
			root = t.d.remoteWorkdir(target)
		} else {
			root = t.d.Cfg.Tools.Shell.DefaultWorkdir
		}
	}
	_, guard := t.d.fsFor(target)
	abs, err := resolveReadPath(t.d, target, guard, root)
	if err != nil {
		return mcp.ToolError("%s", err.Error()), nil
	}
	if target.remote {
		return t.searchRemote(cc.Ctx, target, guard, a, abs, max)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return mcp.ToolError("搜索起点 %s 不可用: %v", abs, err), nil
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real // rg 按真实路径匹配 glob
	}

	ctx, cancel := context.WithTimeout(cc.Ctx, cfg.Timeout)
	defer cancel()

	if rg := t.ripgrep(); rg != "" {
		dir := abs
		if !st.IsDir() {
			dir = filepath.Dir(abs)
		}
		res, err := t.searchWithRipgrep(ctx, target, guard, rg, a, abs, dir, max)
		if err == nil {
			return res, nil
		}
		// rg 失败（未安装、参数不兼容）时静默回退，不让用户感知实现细节。
		t.d.Log.Warn("ripgrep 调用失败，回退内置搜索", "err", err)
	}
	return t.searchNative(ctx, target, guard, a, abs, max)
}

// rgSearchArgs 拼出 rg 的参数，以 "-- pattern" 结尾，调用方再补上搜索起点。
func rgSearchArgs(a searchArgs, ignoreDirs []string, max int) []string {
	args := []string{"--line-number", "--no-heading", "--color", "never", "--with-filename"}
	if a.Literal {
		args = append(args, "--fixed-strings")
	}
	if a.CaseInsensitive {
		args = append(args, "--ignore-case")
	}
	if a.Hidden {
		args = append(args, "--hidden", "--no-ignore")
	}
	if a.Glob != "" {
		args = append(args, "--glob", a.Glob)
	}
	if !a.Hidden {
		// 忽略目录放在用户 glob 之后：rg 的 --glob 是后者覆盖前者。
		for _, d := range ignoreDirs {
			args = append(args, "--glob", "!"+d+"/**", "--glob", "!**/"+d+"/**")
		}
	}
	if a.ContextLines > 0 {
		args = append(args, "--context", strconv.Itoa(a.ContextLines))
	}
	if a.FilesOnly {
		args = append(args, "--files-with-matches")
	}
	// --max-count 是单个文件的上限，只防一个文件刷屏；总条数靠调用方读够即停。
	return append(args, "--max-count", strconv.Itoa(max+1), "--", a.Pattern)
}

// rgOutputBudget 是读 rg 输出的字节上限，防超长行（压缩过的 js 之类）撑爆内存。
const rgOutputBudget = 4 << 20

// searchWithRipgrep 在 dir（起点所在目录）里运行 rg：它的 --glob 相对自己的当前目录匹配，
// 不是相对传入的起点。在别处运行的话，src/**/*.ts 什么都匹配不到，从 node_modules 里面
// 起搜时排除规则还会把整个起点排掉。
func (t *searchTool) searchWithRipgrep(ctx context.Context, target targetInfo, guard *policy.PathGuard, rg string, a searchArgs, root, dir string, max int) (*mcp.CallToolResult, error) {
	args := append(rgSearchArgs(a, t.d.Cfg.Tools.Search.IgnoreDirs, max), root)

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	cmd := exec.CommandContext(runCtx, rg, args...)
	cmd.Dir = dir
	errOut := newCapWriter(64 << 10)
	cmd.Stderr = errOut
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// 多要一条用于判断"是否还有更多结果"；拿够就结束 rg，不让它把整棵树搜完。
	lines, full := collectLines(stdout, max+1, rgOutputBudget, func(line string) bool {
		return !searchLineDenied(line, a, guard.IsReadDenied)
	})
	if full {
		stop()
	}
	err = cmd.Wait()
	timedOut := !full && ctx.Err() != nil
	bad := parseSearchErrors(errOut.String(), root)

	var ee *exec.ExitError
	switch {
	case full || err == nil:
	case timedOut:
		if len(lines) == 0 {
			return mcp.ToolError("搜索超时，没有拿到结果；请缩小 path 范围或加上 glob 过滤"), nil
		}
	case errors.As(err, &ee) && ee.ExitCode() == 1:
		// rg 用退出码 1 表示"没有匹配"。
		return t.emptyResult(target, a, root, "ripgrep"), nil
	case len(lines) > 0 || bad.fatal == "" && len(bad.paths) > 0:
		// 只是有些地方读不了，搜到的照样算数。
	default:
		return nil, fmt.Errorf("%v: %s", err, truncate(errOut.String(), 300))
	}
	if len(lines) == 0 {
		return withNote(t.emptyResult(target, a, root, "ripgrep"), bad.note(guard.IsReadDenied)), nil
	}
	res := withNote(t.formatMatches(target, a, root, lines, max, full, "ripgrep"), bad.note(guard.IsReadDenied))
	if timedOut {
		res.Content = append(res.Content, mcp.TextContent("\n⚠️ 搜索超时，结果可能不完整；请缩小 path 范围或加上 glob 过滤"))
	}
	return res, nil
}

// collectLines 逐行读 r，跳过空行和 keep 拒绝的行。攒够 limit 行或读满 budget 字节
// 就提前返回 full=true，调用方据此结束还在输出的进程。
func collectLines(r io.Reader, limit, budget int, keep func(string) bool) (lines []string, full bool) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, min(64<<10, budget)), budget)
	total := 0
	for sc.Scan() {
		line := sc.Text()
		total += len(line) + 1
		if strings.TrimSpace(line) != "" && (keep == nil || keep(line)) {
			lines = append(lines, line)
		}
		if len(lines) >= limit || total >= budget {
			return lines, true
		}
	}
	// 单行超过 budget 也算读满。
	return lines, errors.Is(sc.Err(), bufio.ErrTooLong)
}

func (t *searchTool) searchNative(ctx context.Context, target targetInfo, guard *policy.PathGuard, a searchArgs, root string, max int) (*mcp.CallToolResult, error) {
	re, err := a.goRegexp()
	if err != nil {
		return mcp.ToolError("正则 %q 无法编译: %v（如果本来就是要搜字面量，请设 literal=true）",
			a.Pattern, err), nil
	}
	cfg := t.d.Cfg.Tools.Search
	ignore := ignoreDirSet(cfg.IgnoreDirs)

	var lines []string
	var bad searchErrors
	stopped := false

	walkFn := func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			bad.paths = append(bad.paths, path) // 权限不足之类，跳过它接着搜
			return nil
		}
		if ctx.Err() != nil {
			stopped = true
			return filepath.SkipAll
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (ignore[name] && !a.Hidden || (!a.Hidden && strings.HasPrefix(name, "."))) {
				return filepath.SkipDir
			}
			if path != root && guard.IsReadDenied(path) {
				return filepath.SkipDir
			}
			return nil
		}
		if !a.Hidden && strings.HasPrefix(name, ".") {
			return nil
		}
		if guard.IsReadDenied(path) {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if a.Glob != "" && !matchGlobFilter(a.Glob, rel, name) {
			return nil
		}
		if info, err := d.Info(); err == nil && cfg.MaxFileBytes > 0 && info.Size() > cfg.MaxFileBytes {
			return nil
		}
		// 多要一条，才知道后面还有没有；够了就不再往下找。
		hits, err := grepFile(path, re, a.ContextLines, max+1-len(lines))
		if err != nil && len(hits) == 0 {
			bad.paths = append(bad.paths, path)
			return nil
		}
		if a.FilesOnly && len(hits) > 0 {
			hits = []string{path}
		}
		lines = append(lines, hits...)
		if len(lines) > max {
			stopped = true
			return filepath.SkipAll
		}
		return nil
	}

	st, _ := os.Stat(root)
	if st != nil && !st.IsDir() {
		hits, err := grepFile(root, re, a.ContextLines, max+1)
		if err != nil {
			return mcp.ToolError("读取 %s 失败: %v", root, err), nil
		}
		lines = hits
	} else if err := filepath.WalkDir(root, walkFn); err != nil && !errors.Is(err, filepath.SkipAll) {
		return mcp.ToolError("遍历 %s 失败: %v", root, err), nil
	}

	var res *mcp.CallToolResult
	if len(lines) == 0 {
		res = t.emptyResult(target, a, root, "内置引擎")
	} else {
		res = t.formatMatches(target, a, root, lines, max, false, "内置引擎")
	}
	res = withNote(res, bad.note(guard.IsReadDenied))
	if stopped && ctx.Err() != nil {
		res.Content = append(res.Content, mcp.TextContent("\n⚠️ 搜索超时，结果可能不完整；请缩小 path 范围或加上 glob 过滤"))
	}
	return res, nil
}

// grepFile 在单个文件里找匹配行，返回 "path:line:content" 形式。
func grepFile(path string, re *regexp.Regexp, contextLines, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// 先探一下是不是二进制，免得把乱码塞给模型。
	probe := make([]byte, 1024)
	n, _ := f.Read(probe)
	if isBinary(probe[:n]) {
		return nil, nil
	}
	if _, err := f.Seek(0, 0); err != nil {
		return nil, err
	}

	var out []string
	var ring []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	pendingAfter := 0
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		switch {
		case re.MatchString(line):
			if contextLines > 0 {
				for i, c := range ring {
					out = append(out, fmt.Sprintf("%s-%d-%s", path, lineNo-len(ring)+i, c))
				}
				ring = ring[:0]
			}
			out = append(out, fmt.Sprintf("%s:%d:%s", path, lineNo, line))
			pendingAfter = contextLines
		case pendingAfter > 0:
			out = append(out, fmt.Sprintf("%s-%d-%s", path, lineNo, line))
			pendingAfter--
		case contextLines > 0:
			ring = append(ring, line)
			if len(ring) > contextLines {
				ring = ring[1:]
			}
		}
		if len(out) >= limit {
			break
		}
	}
	return out, sc.Err()
}

// matchGlobFilter 支持 "!" 前缀表示排除，并且同时按相对路径和文件名匹配。
func matchGlobFilter(pattern, rel, name string) bool {
	negate := strings.HasPrefix(pattern, "!")
	pattern = strings.TrimPrefix(pattern, "!")
	hit := globmatch.Match(pattern, rel) || globmatch.Match(pattern, name)
	if !hit && !strings.Contains(pattern, "/") {
		hit = globmatch.Match("**/"+pattern, rel)
	}
	if negate {
		return !hit
	}
	return hit
}

func (t *searchTool) emptyResult(target targetInfo, a searchArgs, root, engine string) *mcp.CallToolResult {
	meta := map[string]any{"matches": []any{}, "count": 0, "engine": engine}
	if target.labeled {
		meta["target"] = target.name
	}
	return mcp.Textf("%s在 %s 下没有匹配 %q 的内容（%s）。\n\n"+
		"若结果意外为空，可以试试：literal=true（pattern 含正则符号时）、"+
		"case_insensitive=true、hidden=true（目标在 .gitignore 里或是隐藏文件）、放宽 glob。",
		label(target), root, a.Pattern, engine).WithStructured(meta)
}

// formatMatches 拼结果；more 表示上游还有没读完的输出（行数没超 max 也算截断）。
func (t *searchTool) formatMatches(target targetInfo, a searchArgs, root string, lines []string, max int, more bool, engine string) *mcp.CallToolResult {
	truncated := more || len(lines) > max
	lines = lines[:min(len(lines), max)]
	// 压缩过的 js、单行 JSON 一行就能上百万字节：长行只留命中附近，整次再按字节封顶。
	fsCfg := t.d.Cfg.Tools.FS
	re, _ := a.goRegexp()
	where, size, byteLimited := make([]string, 0, len(lines)), 0, false
	for i, line := range lines {
		at, body := line, 0
		if ps := linePaths(line, a); len(ps) > 0 && !a.FilesOnly {
			body = ps[0][1]
			at = line[:body-1]
		}
		line = clipAround(line, body, fsCfg.MaxLineChars, re)
		if size += len(line) + 1; i > 0 && fsCfg.MaxOutputBytes > 0 && size > fsCfg.MaxOutputBytes {
			lines, truncated, byteLimited = lines[:i], true, true
			break
		}
		lines[i] = line
		if at != "--" {
			where = append(where, at)
		}
	}
	var sb strings.Builder
	labelText := "条匹配"
	if a.FilesOnly {
		labelText = "个文件命中"
	}
	fmt.Fprintf(&sb, "%s在 %s 下找到 %d %s（%s）", label(target), root, len(lines), labelText, engine)
	if strings.Contains(engine, "回退") {
		sb.WriteString("；回退模式下 glob、context_lines 等参数可能不生效")
	}
	if byteLimited {
		fmt.Fprintf(&sb, "，结果太长，已截断到约 %d 字节；请收窄 pattern / glob / path，或先用 files_only=true 看有哪些文件", fsCfg.MaxOutputBytes)
	} else if truncated {
		fmt.Fprintf(&sb, "，已截断到前 %d 条；请收窄 pattern / glob / path 再搜", max)
	}
	sb.WriteString("\n\n")
	sb.WriteString(strings.Join(lines, "\n"))

	meta := map[string]any{
		// 只给位置（路径:行号），正文在上面，不再重复一份。
		"matches": where, "count": len(lines),
		"truncated": truncated, "root": root, "engine": engine,
	}
	if target.labeled {
		meta["target"] = target.name
	}
	return mcp.Text(sb.String()).WithStructured(meta)
}

func (t *searchTool) searchRemote(ctx context.Context, target targetInfo, guard *policy.PathGuard, a searchArgs, root string, max int) (*mcp.CallToolResult, error) {
	timeout := t.d.Cfg.Tools.Search.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	script := t.remoteSearchScript(a, root, max)
	res, err := t.d.fleetOrLocal().Run(ctx, fleet.Spec{
		Target: target.name, Command: script, MaxOutputBytes: 4 << 20, Repeatable: true,
	})
	if err != nil {
		return mcp.ToolError("%s", targetError(target.name, err)), nil
	}
	if res.TimedOut {
		return mcp.ToolError("%s搜索超时（%s），请缩小 path 或收窄条件", label(target), timeout), nil
	}
	m := parseRemoteMarkers(res.Stderr)
	if m.root != "" {
		root = m.root
	}
	bad := parseSearchErrors(res.Stderr, root)
	engine := "grep -rnE（远端回退）"
	if m.engine == "rg" {
		engine = "ripgrep（远端）"
	}
	// 结果经 head 截断，脚本自身的退出码是 head 的；搜索命令的退出码在 list-exit 标记里。
	code := res.ExitCode
	if code == 0 && m.hasExit {
		code = m.listExit
	}
	switch {
	case code == 0, code == 141: // 141：head 收够行数后 grep 吃到 SIGPIPE（rg 这种情况自己退 0）
	case code == 1 && bad.root == "": // 老 grep 读不了起点也只退 1
		return withNote(t.emptyResult(target, a, root, engine), bad.note(guard.IsReadDeniedLiteral)), nil
	case res.Stdout != "", bad.fatal == "" && len(bad.paths) > 0:
		// 只是有些地方读不了，搜到的照样算数。
	default:
		why := bad.root
		if why == "" {
			why = bad.fatal
		}
		if why == "" {
			why = remoteStderrDetail(res.Stderr)
		}
		return mcp.ToolError("%s搜索失败（exit=%d）：%s", label(target), code, why), nil
	}

	drop := guard.IsReadDeniedLiteral
	if m.engine != "rg" {
		// grep 不认 glob 语法，老 grep 连目录排除都没有：在这里按 rg 的口径补过滤。
		ignore := ignoreDirSet(t.d.Cfg.Tools.Search.IgnoreDirs)
		drop = func(p string) bool {
			if guard.IsReadDeniedLiteral(p) {
				return true
			}
			rel, err := filepath.Rel(root, p)
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
				return false // 起点就是这个文件，或者换算不出相对路径：不额外过滤
			}
			return hiddenOrIgnored(rel, a.Hidden, ignore) ||
				a.Glob != "" && !matchGlobFilter(a.Glob, rel, path.Base(p))
		}
	}
	stdout := res.Stdout
	if res.Truncated {
		// 太多了，中间被省略：省略处前后的行都不完整，认不出是哪个文件的，只用前面完整的部分。
		stdout, _, _ = strings.Cut(stdout, "\n…（中间省略 ")
		stdout = stdout[:strings.LastIndexByte(stdout, '\n')+1]
	}
	var lines []string
	for _, line := range splitNonEmpty(stdout) {
		if !searchLineDenied(line, a, drop) {
			lines = append(lines, line)
		}
	}
	note := bad.note(guard.IsReadDeniedLiteral)
	if len(lines) == 0 && !res.Truncated {
		return withNote(t.emptyResult(target, a, root, engine), note), nil
	}
	return withNote(t.formatMatches(target, a, root, lines, max, res.Truncated, engine), note), nil
}

// withNote 把 note 接在正文后面。
func withNote(res *mcp.CallToolResult, note string) *mcp.CallToolResult {
	if note != "" {
		res.Content[0].Text += note
	}
	return res
}

var (
	hitLineRE     = regexp.MustCompile(`^(.+?):\d+:`)
	contextLineRE = regexp.MustCompile(`^(.+?)-\d+-`)
)

// linePaths 从一行结果里取文件路径，返回每种可能的读法里路径和行号各到哪里为止。
// 命中行是 路径:行号:正文；要了上下文时还有 路径-行号-正文，两种写法光看一行分不清，都给出来。
func linePaths(line string, a searchArgs) (out [][2]int) {
	if a.FilesOnly {
		return [][2]int{{len(line), len(line)}}
	}
	res := []*regexp.Regexp{hitLineRE}
	if a.ContextLines > 0 {
		res = []*regexp.Regexp{contextLineRE, hitLineRE}
	}
	for _, re := range res {
		if m := re.FindStringSubmatchIndex(line); m != nil {
			out = append(out, [2]int{m[3], m[1]})
		}
	}
	return out
}

// searchLineDenied 判断一行搜索输出该不该剔除：从行里取出文件路径交给 denied，
// 用来挡掉黑名单文件，避免从父目录搜索时绕过敏感路径限制。有一种读法不该露出就剔除。
func searchLineDenied(line string, a searchArgs, denied func(string) bool) bool {
	if denied == nil || line == "--" {
		return false
	}
	for _, p := range linePaths(line, a) {
		if denied(line[:p[0]]) {
			return true
		}
	}
	return false
}

// remoteSearchScript 优先 rg，其次支持 --exclude-dir 等参数的 GNU/BSD grep，最后是
// 老 grep（如 BusyBox）。输出经 head 截到 max+1 行，免得命中多时把整棵树搜完；
// 只有需要在本地补过滤的情况不截，否则会把该留的结果截掉。
// 实际用的引擎、展开后的起点和搜索命令的退出码都以标记写在 stderr 上。
func (t *searchTool) remoteSearchScript(a searchArgs, root string, max int) string {
	rootArg := fleet.QuotePath(root)
	ignoreDirs := t.d.Cfg.Tools.Search.IgnoreDirs
	run := func(engine string, argv []string, capped bool) string {
		var b strings.Builder
		fmt.Fprintf(&b, "printf 'engine=%s\\n' >&2\n{", engine)
		for _, arg := range argv {
			b.WriteString(" ")
			b.WriteString(fleet.Quote(arg))
		}
		b.WriteString(` "$root"; printf 'list-exit=%d\n' "$?" >&2; }`)
		if capped {
			fmt.Fprintf(&b, " | head -n %d", max+1)
		}
		return b.String()
	}

	var b strings.Builder
	// 先进到起点所在的目录，并把起点换成真实路径：rg 的 --glob 相对它的当前目录匹配。
	// 进不去的不管，后面的命令自己会报错。
	fmt.Fprintf(&b, "root=%s\n", rootArg)
	b.WriteString(`if [ -d "$root" ]; then cd -- "$root" && root=$(pwd -P)
elif [ -e "$root" ]; then dir=${root%/*}; cd -- "${dir:-/}" && dir=$(pwd -P) && root=${dir%/}/${root##*/}
	[ ! -L "$root" ] || root=$(readlink -f -- "$root" 2>/dev/null || printf %s "$root")
fi
`)
	b.WriteString("printf 'root=%s\\n' \"$root\" >&2\n")
	b.WriteString("if command -v rg >/dev/null 2>&1; then\n")
	b.WriteString(run("rg", append([]string{"rg"}, rgSearchArgs(a, ignoreDirs, max)...), true))
	// 拿 /dev/null 试一下参数认不认：0/1 是正常的有无匹配，2 是参数不支持。
	b.WriteString("\nelif grep -r -I --exclude-dir=x --exclude=x --include=x -e x /dev/null >/dev/null 2>&1 || [ $? -eq 1 ]; then\n")
	argv, capped := grepSearchArgs(a, root, ignoreDirs, true)
	b.WriteString(run("grep", argv, capped))
	b.WriteString("\nelse\n")
	argv, capped = grepSearchArgs(a, root, ignoreDirs, false)
	b.WriteString(run("grep-basic", argv, capped))
	b.WriteString("\nfi")
	return b.String()
}

// grepSearchArgs 拼远端回退用的 grep 参数（以 "-e pattern" 结尾）。extended 表示 grep
// 认 -I、--exclude-dir、--include。capped 表示过滤全在 grep 里做完了，可以用 head 截断。
func grepSearchArgs(a searchArgs, root string, ignoreDirs []string, extended bool) (argv []string, capped bool) {
	argv = []string{"grep", "-r"}
	if a.FilesOnly {
		argv = append(argv, "-l")
	} else {
		argv = append(argv, "-n", "-H") // -H：起点是单个文件时也带上路径
	}
	if a.Literal {
		argv = append(argv, "-F")
	} else {
		argv = append(argv, "-E")
	}
	if a.CaseInsensitive {
		argv = append(argv, "-i")
	}
	if a.ContextLines > 0 {
		argv = append(argv, "-C", strconv.Itoa(a.ContextLines))
	}
	if !extended {
		return append(argv, "-e", a.Pattern), a.Hidden && a.Glob == ""
	}

	argv = append(argv, "-I")
	if !a.Hidden {
		// grep 的排除规则也作用于命令行上给的起点本身，起点名字撞上的规则要去掉，
		// 否则搜 ~/.config 或 x/node_modules 会一个文件都不搜。
		base := path.Base(strings.TrimSuffix(root, "/"))
		if !strings.HasPrefix(base, ".") {
			argv = append(argv, "--exclude-dir=.*", "--exclude=.*")
		}
		for _, d := range ignoreDirs {
			if d != base {
				argv = append(argv, "--exclude-dir="+d)
			}
		}
	}
	capped = true
	if a.Glob != "" {
		if g, negate, ok := basenameGlob(a.Glob); !ok {
			capped = false // 表达不了的 glob 留给本地过滤
		} else if negate {
			argv = append(argv, "--exclude="+g)
		} else {
			argv = append(argv, "--include="+g)
		}
	}
	return append(argv, "-e", a.Pattern), capped
}

// basenameGlob 把只看文件名的 glob（*.go、**/*.go、!*.md）换成 grep --include/--exclude
// 能用的形式；带目录层级或 {a,b} 的返回 ok=false。
func basenameGlob(glob string) (g string, negate, ok bool) {
	negate = strings.HasPrefix(glob, "!")
	g = strings.TrimPrefix(strings.TrimPrefix(glob, "!"), "**/")
	if g == "" || strings.ContainsAny(g, "/{}") || strings.Contains(g, "**") {
		return "", false, false
	}
	return g, negate, true
}

func ignoreDirSet(dirs []string) map[string]bool {
	m := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		m[d] = true
	}
	return m
}

func splitNonEmpty(s string) []string {
	raw := strings.Split(strings.TrimRight(s, "\n"), "\n")
	out := make([]string, 0, len(raw))
	for _, l := range raw {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}
