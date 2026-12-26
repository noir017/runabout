package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/globmatch"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/policy"
)

type globTool struct{ d *Deps }

type globArgs struct {
	Target      string `json:"target"`
	Pattern     string `json:"pattern"`
	Path        string `json:"path"`
	SortBy      string `json:"sort_by"`
	MaxResults  int    `json:"max_results"`
	Hidden      bool   `json:"hidden"`
	IncludeDirs bool   `json:"include_dirs"`
}

func (t *globTool) Definition() mcp.ToolDef {
	return t.DefinitionFor(mcp.Principal{})
}

func (t *globTool) DefinitionFor(p mcp.Principal) mcp.ToolDef {
	remoteDoc := ""
	if t.d.fleetEnabled() {
		remoteDoc = "\n- 远端机器有 rg 就用 rg，没有就退回 find，并在结果里注明。"
	}
	return mcp.ToolDef{
		Name:  "glob",
		Title: "按文件名模式查找",
		Description: fmt.Sprintf(`按通配模式查找文件路径，默认按修改时间从新到旧排列（先看到最近改过的文件）。

- pattern 支持 * ? [] {a,b}，以及跨层级的 **，例如 "**/*.go"、"src/**/*.{ts,tsx}"、"Dockerfile*"。
- 模式不含 / 时会自动按任意层级匹配文件名（"*.go" 等价于 "**/*.go"）。
- path 指定搜索起点，默认当前工作目录。
- 默认最多返回 %d 条，跳过 .git、node_modules 等目录。
- 找内容用 search，找文件名用 glob。%s`, t.d.Cfg.Tools.Search.MaxGlobResult, remoteDoc),
		InputSchema: t.d.schemaWithTargetFor(p, map[string]any{
			"pattern":      strProp("文件名通配模式，如 **/*.go"),
			"path":         strProp("搜索起点目录"),
			"sort_by":      enumProp("排序方式，默认 mtime", "mtime", "path", "size"),
			"max_results":  intProp("最多返回多少条", 1, 5000),
			"hidden":       boolProp("包含隐藏文件与常被忽略的目录"),
			"include_dirs": boolProp("结果中也包含目录"),
		}, "pattern"),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    mcp.Ptr(true),
			IdempotentHint:  mcp.Ptr(true),
			DestructiveHint: mcp.Ptr(false),
		},
	}
}

type globHit struct {
	Path  string
	Size  int64
	Mtime time.Time
	IsDir bool
}

func (t *globTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var a globArgs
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
		max = cfg.MaxGlobResult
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
		return t.globRemote(cc.Ctx, target, guard, a, abs, max)
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return mcp.ToolError("%s 不是可访问的目录", abs), nil
	}

	// 绝对路径模式（/etc/*.conf）直接以模式自身为准，不再拼接 root。
	pattern := a.Pattern
	absolute := strings.HasPrefix(pattern, "/")

	ctx, cancel := context.WithTimeout(cc.Ctx, cfg.Timeout)
	defer cancel()

	ignore := ignoreDirSet(cfg.IgnoreDirs)

	// 遍历完再排序取前几个：先到上限就停的话，拿到的只是目录顺序靠前的，不是最近改过的。
	hits := topHits{max: max, less: hitOrder(a.SortBy)}
	var bad searchErrors
	timedOut := false
	err = filepath.WalkDir(abs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == abs {
				return err
			}
			bad.paths = append(bad.paths, path)
			return nil
		}
		if ctx.Err() != nil {
			timedOut = true
			return filepath.SkipAll
		}
		name := d.Name()
		if d.IsDir() {
			if path != abs && !a.Hidden && (ignore[name] || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			if !a.IncludeDirs {
				return nil
			}
		} else if !a.Hidden && strings.HasPrefix(name, ".") {
			return nil
		}
		if path == abs {
			return nil
		}
		if guard.IsReadDenied(path) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		subject := path
		if !absolute {
			rel, relErr := filepath.Rel(abs, path)
			if relErr != nil {
				return nil
			}
			subject = rel
		}
		if !globMatchLoose(pattern, subject, name) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		hits.add(globHit{Path: path, Size: info.Size(), Mtime: info.ModTime(), IsDir: d.IsDir()})
		return nil
	})
	if err != nil {
		return mcp.ToolError("遍历 %s 失败: %v", abs, err), nil
	}
	note := bad.note(guard.IsReadDenied)
	if timedOut {
		note += incompleteNote(fmt.Sprintf("查找超时（%s），还有目录没走到", cfg.Timeout))
	}
	return t.formatHits(target, a, abs, "", hits.sorted(), hits.total > max, timedOut, note), nil
}

// incompleteNote 说明结果不全。
func incompleteNote(why string) string {
	return "\n\n⚠️ 结果不完整：" + why + "；请缩小 path 或收窄 pattern"
}

// hitOrder 返回 sort_by 对应的先后次序，默认最近改过的在前。
func hitOrder(sortBy string) func(a, b globHit) int {
	byPath := func(a, b globHit) int { return strings.Compare(a.Path, b.Path) }
	switch sortBy {
	case "path":
		return byPath
	case "size":
		return func(a, b globHit) int { return cmp.Or(cmp.Compare(b.Size, a.Size), byPath(a, b)) }
	default:
		return func(a, b globHit) int { return cmp.Or(b.Mtime.Compare(a.Mtime), byPath(a, b)) }
	}
}

// topHits 只留次序最靠前的 max 个，匹配再多也不占内存。
type topHits struct {
	max   int
	less  func(a, b globHit) int
	kept  []globHit
	total int
}

func (h *topHits) add(hit globHit) {
	h.total++
	h.kept = append(h.kept, hit)
	if len(h.kept) >= 2*h.max+1000 {
		h.sorted()
	}
}

func (h *topHits) sorted() []globHit {
	slices.SortFunc(h.kept, h.less)
	h.kept = h.kept[:min(len(h.kept), h.max)]
	return h.kept
}

// formatHits 拼 glob 的结果。engine 只有远端才写；incomplete 表示没能看全。
func (t *globTool) formatHits(target targetInfo, a globArgs, root, engine string, hits []globHit, truncated, incomplete bool, note string) *mcp.CallToolResult {
	meta := map[string]any{"files": []any{}, "count": len(hits)}
	if engine != "" {
		meta["engine"] = engine
		engine = "（" + engine + "）"
	}
	if target.labeled {
		meta["target"] = target.name
	}
	if incomplete {
		meta["incomplete"] = true
	}
	if len(hits) == 0 {
		return mcp.Textf("%s在 %s 下没有匹配 %q 的路径%s。\n\n"+
			"提示：跨层级要用 **（如 **/*.go）；目标可能是隐藏文件或在 .gitignore 里，可试 hidden=true。%s",
			label(target), root, a.Pattern, engine, note).WithStructured(meta)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s在 %s 下匹配 %q 的 %d 个路径%s", label(target), root, a.Pattern, len(hits), engine)
	if strings.Contains(engine, "回退") {
		sb.WriteString("；回退模式下部分参数可能不生效")
	}
	if truncated {
		fmt.Fprintf(&sb, "（已截断到 %d 条）", len(hits))
	}
	sb.WriteString("：\n")
	items := make([]map[string]any, 0, len(hits))
	for _, h := range hits {
		mark := ""
		if h.IsDir {
			mark = "/"
		}
		fmt.Fprintf(&sb, "\n%s%s\t%s\t%s", h.Path, mark, humanBytes(h.Size), h.Mtime.Format("2006-01-02 15:04"))
		items = append(items, map[string]any{
			"path": h.Path, "size": h.Size, "is_dir": h.IsDir, "mtime": h.Mtime.Format(time.RFC3339),
		})
	}
	sb.WriteString(note)
	meta["files"], meta["truncated"], meta["root"] = items, truncated, root
	return mcp.Text(sb.String()).WithStructured(meta)
}

// globMatchLoose 在标准匹配之外补两条便利规则：模式不含 / 时按任意层级匹配
// 文件名；以 / 结尾的模式当作目录前缀。
func globMatchLoose(pattern, rel, name string) bool {
	if globmatch.Match(pattern, rel) {
		return true
	}
	if !strings.Contains(pattern, "/") {
		return globmatch.Match(pattern, name)
	}
	return false
}

func (t *globTool) globRemote(ctx context.Context, target targetInfo, guard *policy.PathGuard, a globArgs, root string, max int) (*mcp.CallToolResult, error) {
	timeout := t.d.Cfg.Tools.Search.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	script := t.remoteGlobScript(a, root, max)
	res, err := t.d.fleetOrLocal().Run(ctx, fleet.Spec{
		Target: target.name, Command: script, MaxOutputBytes: 4 << 20, Repeatable: true,
	})
	if err != nil {
		return mcp.ToolError("%s", targetError(target.name, err)), nil
	}
	if res.TimedOut {
		return mcp.ToolError("%s查找超时（%s），请缩小 path 或收窄条件", label(target), timeout), nil
	}

	m := parseRemoteMarkers(res.Stderr)
	engine, isRG := "find（远端回退）", m.engine == "rg"
	if isRG {
		engine = "rg --files（远端）"
	}
	expandedRoot, listExit := m.root, m.listExit
	if m.rootError {
		return mcp.ToolError("%s目录不可用：%s", label(target), root), nil
	}
	if res.ExitCode != 0 {
		return mcp.ToolError("%s查找失败：%s", label(target), remoteStderrDetail(res.Stderr)), nil
	}
	if expandedRoot == "" {
		expandedRoot = root
	}
	bad := parseSearchErrors(res.Stderr, expandedRoot, ".")
	// rg --files 用 1 表示没有匹配。只是有些目录读不了的话，找到的照样算数。
	if listExit != 0 && !(isRG && listExit == 1) && res.Stdout == "" && (bad.fatal != "" || len(bad.paths) == 0) {
		return mcp.ToolError("%s查找失败（exit=%d）：%s", label(target), listExit, remoteStderrDetail(res.Stderr)), nil
	}

	ignore := ignoreDirSet(t.d.Cfg.Tools.Search.IgnoreDirs)
	hits := topHits{max: max, less: hitOrder(a.SortBy)}
	listed := 0
	for _, line := range strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n") {
		if line == "" {
			continue
		}
		listed++
		parts := strings.SplitN(line, "|", 4)
		if len(parts) != 4 {
			continue
		}
		size, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			continue
		}
		mt, _ := strconv.ParseInt(parts[1], 10, 64)
		raw, err := strconv.ParseUint(parts[2], 16, 32)
		if err != nil {
			continue
		}
		p := parts[3]
		if rest, ok := strings.CutPrefix(p, "./"); ok { // find 从 . 找起
			p = path.Join(expandedRoot, rest)
		}
		if guard.IsReadDeniedLiteral(p) {
			continue
		}
		rel, relErr := filepath.Rel(expandedRoot, p)
		if relErr != nil || hiddenOrIgnored(rel, a.Hidden, ignore) {
			continue // rg 的 --glob 命中隐藏文件时会照样列出来
		}
		if !isRG {
			subject := rel
			if strings.HasPrefix(a.Pattern, "/") {
				subject = p
			}
			if !globMatchLoose(a.Pattern, subject, path.Base(p)) {
				continue
			}
		}
		hits.add(globHit{
			Path: p, Size: size, Mtime: time.Unix(mt, 0),
			IsDir: raw&0o170000 == 0o040000,
		})
	}

	note := bad.note(guard.IsReadDeniedLiteral)
	// 远端按次序只送回前面一批，再在这边筛。筛完不够数、那批又是满的，后面可能还有。
	cut := listed >= remoteGlobLimit(max, isRG) || res.Truncated
	if cut && hits.total <= max {
		note += incompleteNote(fmt.Sprintf("文件太多，只看了排在前面的 %d 个", listed))
	}
	return t.formatHits(target, a, expandedRoot, engine, hits.sorted(), hits.total > max || cut, cut && hits.total <= max, note), nil
}

// remoteGlobLimit 是远端最多送回多少个文件。rg 已经按 glob 筛过，多留一些给黑名单去掉；
// find 只按文件名筛，带目录的 glob 要送回来再筛，得多送一些。
func remoteGlobLimit(max int, isRG bool) int {
	if isRG {
		return max + 200
	}
	return max + 20_000
}

// statFiles 从标准输入读以 NUL 分隔的文件名，逐个输出 大小|修改时间|十六进制的类型和权限|路径。
// 没有 stat 或它不认 -c 时（OpenWrt 的 busybox、BSD）用 ls 和 date 拼出来，只区分目录和文件。
// 文件名里的换行先换成 \001：这种名字没法按行传，查不到就跳过。
const statFiles = `tr '\n' '\001' | if stat -c %s / >/dev/null 2>&1; then
	xargs -0 stat -c '%s|%Y|%f|%n' 2>/dev/null
else
	xargs -0 sh -c 'for f do
		set -- $(ls -ldn -- "$f" 2>/dev/null); [ $# -ge 5 ] || continue
		case $1 in d*) kind=4000 ;; *) kind=8000 ;; esac
		printf "%s|%s|%s|%s\n" "$5" "$(date -r "$f" +%s)" "$kind" "$f"
	done' sh
fi`

// remoteGlobScript 有 rg 用 rg --files，否则用 find。先进到起点里：rg 的 --glob 相对它的当前
// 目录匹配；起点换成真实路径，~ 和软链都能对上。列出来的先按次序排好再截断，
// 不然截掉的可能正是刚改过的。list-exit 标记是列表命令自己的退出码。
func (t *globTool) remoteGlobScript(a globArgs, root string, max int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "cd -- %s 2>/dev/null && root=$(pwd -P) || { printf '__RB_ROOT_ERROR__\\n' >&2; exit 1; }\n", fleet.QuotePath(root))
	b.WriteString("printf 'root=%s\\n' \"$root\" >&2\n")

	order := "-k2,2nr"
	switch a.SortBy {
	case "path":
		order = "-k4"
	case "size":
		order = "-k1,1nr"
	}
	list := func(engine string, argv []string, tail string) {
		fmt.Fprintf(&b, "printf 'engine=%s\\n' >&2\n{ %s%s; printf 'list-exit=%%d\\n' \"$?\" >&2; } | %s | sort -t'|' %s | head -n %d\n",
			engine, shellCommandLine(argv), tail, statFiles, order, remoteGlobLimit(max, engine == "rg"))
	}

	ignoreDirs := t.d.Cfg.Tools.Search.IgnoreDirs
	useRG := !a.IncludeDirs && !strings.HasPrefix(a.Pattern, "/")
	if useRG {
		argv := []string{"rg", "--files", "--null"}
		if a.Hidden {
			argv = append(argv, "--hidden", "--no-ignore")
		}
		argv = append(argv, "--glob", a.Pattern)
		if !a.Hidden {
			for _, d := range ignoreDirs {
				argv = append(argv, "--glob", "!"+d+"/**", "--glob", "!**/"+d+"/**")
			}
		}
		b.WriteString("if command -v rg >/dev/null 2>&1; then\n")
		list("rg", append(argv, "--"), ` "$root"`)
		b.WriteString("else\n")
	}

	argv := []string{"find", "."}
	if !a.Hidden {
		// 隐藏目录和忽略的目录整个跳过，不进去找。
		argv = append(argv, "-type", "d", "!", "-name", ".", "(", "-name", ".*")
		for _, d := range ignoreDirs {
			argv = append(argv, "-o", "-name", d)
		}
		argv = append(argv, ")", "-prune", "-o")
	}
	if a.IncludeDirs {
		argv = append(argv, "(", "-type", "f", "-o", "-type", "d", ")", "!", "-name", ".")
	} else {
		argv = append(argv, "-type", "f")
	}
	if !a.Hidden {
		argv = append(argv, "!", "-name", ".*")
	}
	base := path.Base(a.Pattern)
	if base != "" && base != "." && base != "/" && base != "**" && !strings.ContainsAny(base, "{}") {
		argv = append(argv, "-name", base)
	}
	list("find", append(argv, "-print0"), "")
	if useRG {
		b.WriteString("fi")
	}
	return b.String()
}

// remoteMarkers 是远端 search / glob 脚本写在 stderr 上的标记。
type remoteMarkers struct {
	engine    string // engine=：实际用的命令（rg、find、grep ...）
	root      string // root=：展开 ~ 之后的起点
	listExit  int    // list-exit=：列表或搜索命令自己的退出码
	hasExit   bool
	rootError bool // __RB_ROOT_ERROR__：起点目录进不去
}

func parseRemoteMarkers(stderr string) remoteMarkers {
	var m remoteMarkers
	for _, line := range strings.Split(stderr, "\n") {
		switch {
		case strings.HasPrefix(line, "root="):
			m.root = strings.TrimPrefix(line, "root=")
		case strings.HasPrefix(line, "engine="):
			m.engine = strings.TrimPrefix(line, "engine=")
		case line == "__RB_ROOT_ERROR__":
			m.rootError = true
		case strings.HasPrefix(line, "list-exit="):
			m.listExit, _ = strconv.Atoi(strings.TrimPrefix(line, "list-exit="))
			m.hasExit = true
		}
	}
	return m
}

// isRemoteMarker 报告 stderr 的一行是不是脚本自己写的标记。
func isRemoteMarker(line string) bool {
	return strings.HasPrefix(line, "engine=") || strings.HasPrefix(line, "root=") ||
		strings.HasPrefix(line, "list-exit=") || line == "__RB_ROOT_ERROR__"
}

func remoteStderrDetail(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" && !isRemoteMarker(line) {
			return line
		}
	}
	return "未知错误"
}

func hiddenOrIgnored(rel string, hidden bool, ignore map[string]bool) bool {
	if hidden {
		return false
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.HasPrefix(seg, ".") || ignore[seg] {
			return true
		}
	}
	return false
}
