package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/policy"
)

type applyPatchTool struct{ d *Deps }

type applyPatchArgs struct {
	Target string `json:"target"`
	Patch  string `json:"patch"`
	DryRun bool   `json:"dry_run"`
}

func (t *applyPatchTool) Definition() mcp.ToolDef {
	return t.DefinitionFor(mcp.Principal{})
}

func (t *applyPatchTool) DefinitionFor(p mcp.Principal) mcp.ToolDef {
	targetDoc := ""
	if t.d.fleetEnabled() {
		targetDoc = "\n- 远端文件同样先全部取回、在本地算完补丁，全部通过后才逐个写回；" +
			"每个文件要么整份换成新内容，要么原样不动。"
	}
	return mcp.ToolDef{
		Name:  "apply_patch",
		Title: "按补丁修改文件",
		Description: `用补丁信封精确修改文件：一次改多处、改多个文件、新建、删除或重命名都用它，全部成功才落盘。只改一处时用 edit 更省事。

补丁格式（不带行号，靠上下文定位）：

*** Begin Patch
*** Update File: internal/app/server.go
@@ func (s *Server) Start(
 	s.log.Info("starting")
-	return http.ListenAndServe(addr, s.mux)
+	return s.srv.ListenAndServe()
*** Add File: docs/notes.md
+# 备注
+第二行
*** Delete File: legacy/old.go
*** End Patch

规则：
- 每行前缀：空格=上下文（保持不变）、"-"=删除、"+"=新增。上下文行必须与文件里现有内容一字不差（含缩进）。
- 新建较大文件可用 "*** Create File: 路径"（免每行 "+" 前缀，原样写入）；仅允许目标文件不存在时写入，避免误覆盖。
- @@ 后面可以跟一段就近的代码（如函数签名）帮助定位，也可以留空；留空而上下文能对上好几处时会报错并列出行号，不会猜。
- 一个 Update File 段落里可以有多个 @@ 块；一个补丁里可以同时改多个文件。
- 需要重命名：在 Update File 下一行写 *** Move to: 新路径，内容不变就不用写差异块；新路径已有文件时报错。
- 路径是软链时，删除和重命名只动链接本身，不动它指向的文件。
- 上下文行和 "-" 行只能照抄刚读到的原文，不要凭印象写。要改文件开头的 import，先读开头；可以用 read 的 files 和目标段一起读。
- dry_run=true 只校验补丁能不能套上，不实际写盘。
- 全部文件要么一起成功、要么一起不动：任何一个文件套不上，整个补丁都不会落盘。` + targetDoc,
		InputSchema: t.d.schemaWithTargetFor(p, map[string]any{
			"patch":   strProp("完整的补丁文本，包含 *** Begin Patch / *** End Patch"),
			"dry_run": boolProp("只校验不写入"),
		}, "patch"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: mcp.Ptr(true)},
	}
}

// patchFile 是补丁涉及的一个文件：磁盘上原来的样子，和补丁算到目前为止的样子。
// 同一个文件在补丁里出现几次都是同一个 patchFile，后一段接着前一段的结果算，最后只写一次。
type patchFile struct {
	path     string // 落盘用的路径，已有文件是解开软链之后的
	link     bool   // 这个名字本身是软链；内容在它指向的文件那个 patchFile 里
	info     fleet.FileInfo
	onDisk   bool   // 磁盘上原来就有
	loaded   bool   // original 已经读进来
	original []byte // 磁盘上的原内容，写之前拿它核对
	exists   bool   // 补丁算到目前为止，这个文件在不在
	content  string
	from     *patchFile // 由哪个文件改名而来
}

// patchPath 是补丁里写的一个路径。是软链时 name 是链接本身、file 是它指向的文件，否则两者相同。
// 改内容落在 file 上，删除和改名落在 name 上。
type patchPath struct {
	shown      string // 解析后的绝对路径，给人看
	name, file *patchFile
}

// target 返回现在写这个路径会写到哪：软链被前面的段落删掉或改名之后，剩下的就是这个名字本身。
func (p patchPath) target() *patchFile {
	if p.name.exists {
		return p.file
	}
	return p.name
}

// plannedOp 是补丁里的一段，连同它落在哪些文件上。
type plannedOp struct {
	op      patchOp
	src     patchPath
	dst     *patchPath // 改名的目标，不改名时为 nil
	result  *patchFile // 这一段改完之后内容所在的文件；删除时是被删的那个
	added   int
	removed int
	notes   []string
	spans   []lineSpan // 每个差异块改在新内容的哪几行
}

// fileChange 是一次落盘动作：写一个文件、删一个文件，或者改名（写新的、删旧的）。
type fileChange struct{ write, remove *patchFile }

func (c fileChange) path() string {
	if c.write != nil {
		return c.write.path
	}
	return c.remove.path
}

func (t *applyPatchTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var a applyPatchArgs
	if err := decodeArgs(raw, &a); err != nil {
		return nil, mcp.Errorf(mcp.CodeInvalidParams, "%s", err.Error())
	}
	if strings.TrimSpace(a.Patch) == "" {
		return mcp.ToolError("patch 不能为空"), nil
	}
	target, err := t.d.resolveTargetFor(cc.Principal, a.Target)
	if err != nil {
		return mcp.ToolError("%s", err.Error()), nil
	}
	fsys, guard := t.d.fsFor(target)
	ops, err := parsePatch(a.Patch)
	if err != nil {
		return mcp.ToolError("补丁格式有问题: %s", err.Error()), nil
	}

	// 第一阶段：全部算清楚，一个都不写。某个文件出错也继续检查其余文件，
	// 一次把所有问题报全，省得模型反复重交整份补丁。
	// 先弄清每段落在哪个文件上并一起锁住，再读内容：从读到写回都不让别的调用插进来。
	plans := make([]plannedOp, 0, len(ops))
	files := map[string]*patchFile{}
	var failures []string
	each := func(todo []plannedOp, step func(*plannedOp) error) (done []plannedOp, connErr error) {
		for _, p := range todo {
			if err := step(&p); isConnectError(err) {
				return nil, err
			} else if err != nil {
				failures = append(failures, fmt.Sprintf("处理 %s 时失败：%s", p.op.path, err.Error()))
				continue
			}
			done = append(done, p)
		}
		return done, nil
	}
	for _, op := range ops {
		plans = append(plans, plannedOp{op: op})
	}
	plans, err = each(plans, func(p *plannedOp) error { return t.locate(cc, target, fsys, guard, files, p) })
	if res := stoppedUntouched(cc, target); res != nil {
		return res, nil
	}
	if err != nil {
		return mcp.ToolError("%s", targetError(target.name, err)), nil
	}
	unlock, res := t.d.lockFiles(cc, target, slices.Collect(maps.Keys(files))...)
	if res != nil {
		return res, nil
	}
	defer unlock()
	plans, err = each(plans, func(p *plannedOp) error { return t.compute(cc.Ctx, fsys, p) })
	if res := stoppedUntouched(cc, target); res != nil {
		return res, nil
	}
	if err != nil {
		return mcp.ToolError("%s", targetError(target.name, err)), nil
	}
	if len(failures) > 0 {
		return mcp.ToolError("%s%s\n\n（本次没有任何文件被改动）",
			label(target), strings.Join(failures, "\n\n")), nil
	}

	if a.DryRun {
		return mcp.Text(label(target) + "dry_run：补丁可以正常套用，未写入任何文件。\n\n" + summarize(plans)).
			WithStructured(structuredPlans(auditTarget(target), plans, true)), nil
	}

	// 第二阶段：落盘。远端多文件写到一半断线无法回滚，失败时列出已写入和未写入的文件。
	changes := fileChanges(plans)
	written := make([]string, 0, len(changes))
	for i, c := range changes {
		if err := t.commit(cc.Ctx, fsys, c); err != nil {
			var half *halfMovedError
			if errors.As(err, &half) {
				written = append(written, c.path())
			}
			var sb strings.Builder
			what := "写入失败"
			if len(written) > 0 {
				what = "写入失败（可能已部分写入）" // 说的是整份补丁；单个文件不会只写一半
			}
			fmt.Fprintf(&sb, "%s%s：%s\n原因：%s\n", label(target), what, c.path(), writeFailure(err))
			if len(written) > 0 {
				sb.WriteString("\n已写入：\n")
				for _, w := range written {
					sb.WriteString("· " + w + "\n")
				}
			}
			if rest := changes[i+1:]; len(rest) > 0 {
				sb.WriteString("\n未写入：\n")
				for _, r := range rest {
					sb.WriteString("· " + r.path() + "\n")
				}
			} else {
				sb.WriteString("\n未写入：没有别的了\n")
			}
			if len(written) > 0 {
				sb.WriteString("\n写回无法回滚；请用 read 或 git diff 确认当前状态")
			}
			return mcp.ToolError("%s", strings.TrimRight(sb.String(), "\n")), nil
		}
		written = append(written, c.path())
	}
	t.d.Log.Info("apply_patch 完成", "target", target.name, "files", len(changes), "user", cc.Principal.Subject)
	return mcp.Text(label(target) + summarize(plans)).WithStructured(structuredPlans(auditTarget(target), plans, false)), nil
}

// locate 解析一段改动涉及的路径，看清文件现在的状态，登记进 files。
func (t *applyPatchTool) locate(cc *mcp.CallContext, target targetInfo, fsys fleet.FS, guard *policy.PathGuard, files map[string]*patchFile, p *plannedOp) error {
	open := func(path string, dropsName bool) (patchPath, error) {
		abs, err := resolveWritePath(t.d, target, guard, path)
		if err != nil {
			return patchPath{}, err
		}
		entry, err := resolveEntryPath(target, guard, path, abs)
		if err != nil {
			if dropsName {
				return patchPath{}, err
			}
			entry = abs // 只改内容，动的是软链指向的文件，那个已经查过
		}
		st, err := fsys.Stat(cc.Ctx, entry)
		if denied := checkRealPath(target, guard, st, true); denied != nil {
			return patchPath{}, denied
		}
		return openPatchPath(files, entry, st, err)
	}
	audit := func(path string, err error) {
		var denied *policy.DeniedError
		if errors.As(err, &denied) {
			t.d.Audit.PolicyTarget(cc.Principal, cc.SessionID, "apply_patch", auditTarget(target), "denied", "path-deny", path, "", err.Error())
		}
	}
	var err error
	if p.src, err = open(p.op.path, p.op.kind == kindDelete || p.op.moveTo != ""); err != nil {
		audit(p.op.path, err)
		return err
	}
	if p.op.moveTo == "" {
		return nil
	}
	dst, err := open(p.op.moveTo, false)
	if err != nil {
		audit(p.op.moveTo, err)
		return err
	}
	if dst.name != p.src.name {
		p.dst = &dst
	}
	return nil
}

// openPatchPath 按 path 现在的状态（st、err 是 Stat 的结果）登记它；补丁里前面已经出现过的文件，返回同一个 patchFile。
func openPatchPath(files map[string]*patchFile, path string, st fleet.FileInfo, err error) (patchPath, error) {
	get := func(f patchFile) *patchFile {
		if known := files[f.path]; known != nil {
			return known
		}
		files[f.path] = &f
		return &f
	}
	if errors.Is(err, os.ErrNotExist) {
		f := get(patchFile{path: path})
		return patchPath{path, f, f}, nil
	}
	if err != nil {
		return patchPath{}, err
	}
	real := st.RealPath
	if real == "" {
		real = path + " 指向的位置" // 悬空，或查不出指向哪；不会真的去写，见 editable
	}
	file := get(patchFile{path: real, info: st, onDisk: true, exists: true})
	if !st.Symlink {
		return patchPath{path, file, file}, nil
	}
	return patchPath{path, get(patchFile{path: path, link: true, onDisk: true, exists: true}), file}, nil
}

// load 读入磁盘上的原内容；补丁前面的段落已经改过的不会再读。
func (f *patchFile) load(ctx context.Context, fsys fleet.FS) error {
	if f.loaded || !f.onDisk {
		return nil
	}
	data, err := fsys.ReadFile(ctx, f.path)
	if err != nil {
		return err
	}
	f.original, f.content, f.loaded = data, string(data), true
	return nil
}

// compute 在 patchFile 上算出这段改动之后的样子，不写盘。
func (t *applyPatchTool) compute(ctx context.Context, fsys fleet.FS, p *plannedOp) error {
	abs, limit := p.src.shown, int64(t.d.Cfg.Tools.FS.MaxReadBytes)
	f := p.src.target()
	p.result = f
	switch p.op.kind {
	case kindAdd:
		if f.exists {
			return fmt.Errorf("%s 已存在。要改动现有文件请用 Update File 段落；"+
				"确实要整份重写，先写一段 Delete File 删掉它", abs)
		}
		f.exists, f.content, f.from = true, p.op.content, nil
		p.added = strings.Count(p.op.content, "\n")

	case kindDelete:
		if !f.exists {
			return fmt.Errorf("%s 不存在，无法删除", abs)
		}
		if name := p.src.name; name.link {
			name.exists, p.result = false, name
			p.notes = append(p.notes, "它是软链，只删了链接本身，指向的文件没有动")
			return nil
		}
		if f.info.IsDir {
			return fmt.Errorf("%s 是目录", abs)
		}
		if f.info.Special != "" {
			return fmt.Errorf("%s 是%s，不是普通文件；要删除请用 shell", abs, f.info.Special)
		}
		// 远端 ReadFile 的上限可能是 max_image_source_bytes；删除只需要行数，
		// 不要为一个非图片大文件把整个内容拉回来。
		if f.info.Size > limit {
			return fmt.Errorf("%s 有 %s，超过 apply_patch 能处理的上限 %s；请改用 shell 删除",
				abs, humanBytes(f.info.Size), humanBytes(limit))
		}
		if err := f.load(ctx, fsys); err != nil {
			return err
		}
		p.removed = strings.Count(f.content, "\n")
		f.exists, f.content = false, ""

	case kindUpdate:
		if !f.exists {
			return fmt.Errorf("%s 不存在。新建文件请用 Add File 段落", abs)
		}
		if f.info.IsDir {
			return fmt.Errorf("%s 是目录", abs)
		}
		if f.onDisk {
			if err := editable(f.info); err != nil {
				return fmt.Errorf("%s %w", abs, err)
			}
		}
		if f.info.Size > limit {
			return fmt.Errorf("%s 有 %s，超过 apply_patch 能处理的上限 %s",
				abs, humanBytes(f.info.Size), humanBytes(limit))
		}
		if p.dst != nil && p.dst.target().exists {
			return fmt.Errorf("改名的目标 %s 已存在。确实要替换它，请先在补丁里用 Delete File 删掉", p.dst.shown)
		}
		if err := f.load(ctx, fsys); err != nil {
			return err
		}
		if len(p.op.hunks) > 0 && isBinary([]byte(f.content)) {
			return fmt.Errorf("%s 是二进制文件，无法用文本补丁修改", abs)
		}
		updated, spans, notes, err := applyHunks(f.content, p.op.hunks)
		if err != nil {
			return err
		}
		if err := encodingClash(f.content, updated); err != nil {
			return fmt.Errorf("%s %w", abs, err)
		}
		if updated == f.content && p.dst == nil {
			notes = append(notes, "套用后内容与原文件完全相同（补丁可能已经生效过一次）")
		}
		p.notes, p.spans = notes, spans
		p.added, p.removed = countChanges(p.op.hunks)
		if p.dst == nil {
			f.content = updated
			return nil
		}
		name, to := p.src.name, p.dst.target()
		p.result = to
		to.exists, to.content, to.from = true, updated, name
		if !name.onDisk && name.from != nil {
			to.from = name.from // 连着改名几次，算作从最初那个文件改来的
		}
		if name.link {
			name.original = f.original
			p.notes = append(p.notes, "原路径是软链，只移走了链接本身，它指向的文件没有动")
		}
		name.exists, name.content = false, ""
	}
	return nil
}

// fileChanges 把算完的结果变成落盘清单，顺序跟着补丁走：每个文件只在最后一次改到它时写一次。
// 改名的旧文件和新文件放在同一个动作里：新的写成了才删旧的。
func fileChanges(plans []plannedOp) []fileChange {
	last := map[*patchFile]int{}
	for i := range plans {
		last[plans[i].result] = i
	}
	var out []fileChange
	remove := func(f *patchFile) {
		if f.onDisk && !f.exists {
			f.onDisk = false
			out = append(out, fileChange{remove: f})
		}
	}
	for i := range plans {
		f := plans[i].result
		if last[f] != i {
			continue
		}
		if !f.exists {
			if plans[i].op.kind == kindDelete {
				remove(f)
			}
			continue // 否则是后面的段落把它改名走了
		}
		if f.link { // 软链删掉后又在原处新建：先删链接，再按新建写
			f.exists = false
			remove(f)
			f.exists = true
		}
		c := fileChange{write: f}
		if src := f.from; src != nil && src.onDisk && !(f.onDisk && src.exists) {
			c.remove = src
			src.onDisk = false // 改名之后原处就没有文件了；补丁又在原处新建的话，按新建写
		}
		out = append(out, c)
	}
	// 改名之后又删掉的，旧文件还在原处。
	for i := range plans {
		remove(plans[i].src.name)
	}
	return out
}

// halfMovedError 表示改名盖掉已有文件时，新内容已经写成，旧文件却没删掉。
type halfMovedError struct {
	old string
	err error
}

func (e *halfMovedError) Error() string {
	return fmt.Sprintf("新内容已写成，但旧文件 %s 没删掉：%v", e.old, e.err)
}

func (e *halfMovedError) Unwrap() error { return e.err }

func (t *applyPatchTool) commit(ctx context.Context, fsys fleet.FS, c fileChange) error {
	w, r := c.write, c.remove
	if w == nil {
		if r.link {
			return fsys.RemoveLink(ctx, r.path)
		}
		return fsys.Remove(ctx, r.path, r.original)
	}
	if w.onDisk {
		if err := fsys.Replace(ctx, w.path, w.original, []byte(w.content)); err != nil || r == nil {
			return err
		}
		if err := t.commit(ctx, fsys, fileChange{remove: r}); err != nil {
			return &halfMovedError{old: r.path, err: err}
		}
		return nil
	}
	if err := fsys.MkdirAll(ctx, filepath.Dir(w.path)); err != nil {
		return err
	}
	if r != nil {
		return fsys.Move(ctx, r.path, w.path, r.original, []byte(w.content))
	}
	return fsys.Create(ctx, w.path, []byte(w.content))
}

func summarize(plans []plannedOp) string {
	var sb strings.Builder
	totalAdd, totalDel := 0, 0
	files := map[*patchFile]bool{}
	for i := range plans {
		files[plans[i].result] = true
	}
	fmt.Fprintf(&sb, "补丁涉及 %d 个文件：\n", len(files))
	for _, p := range plans {
		totalAdd += p.added
		totalDel += p.removed
		switch p.op.kind {
		case kindAdd:
			fmt.Fprintf(&sb, "\n· 新建 %s（%d 行）", p.src.shown, p.added)
		case kindDelete:
			fmt.Fprintf(&sb, "\n· 删除 %s（原 %d 行）", p.src.shown, p.removed)
		case kindUpdate:
			fmt.Fprintf(&sb, "\n· 修改 %s（+%d/-%d，%d 个差异块）",
				p.src.shown, p.added, p.removed, len(p.op.hunks))
			sb.WriteString("\n  改在" + spanList(p.spans))
			if p.dst != nil {
				fmt.Fprintf(&sb, "\n  重命名为 %s", p.dst.shown)
			}
		}
		for _, n := range p.notes {
			fmt.Fprintf(&sb, "\n  提示：%s", n)
		}
	}
	fmt.Fprintf(&sb, "\n\n合计 +%d/-%d 行。", totalAdd, totalDel)
	return sb.String()
}

// spanList 列出各块改动的行号，过多时只列前 20 块。
func spanList(spans []lineSpan) string {
	const maxShown = 20
	parts := make([]string, 0, min(len(spans), maxShown))
	for _, s := range spans[:min(len(spans), maxShown)] {
		parts = append(parts, s.String())
	}
	out := strings.Join(parts, "、")
	if len(spans) > maxShown {
		out += fmt.Sprintf("……共 %d 块", len(spans))
	}
	return out
}

func structuredPlans(target string, plans []plannedOp, dryRun bool) map[string]any {
	items := make([]map[string]any, 0, len(plans))
	for _, p := range plans {
		item := map[string]any{
			"path": p.src.shown, "action": string(p.op.kind),
			"lines_added": p.added, "lines_removed": p.removed,
		}
		if p.dst != nil {
			item["moved_to"] = p.dst.shown
		}
		if len(p.notes) > 0 {
			item["notes"] = p.notes
		}
		if len(p.spans) > 0 {
			ranges := make([][2]int, len(p.spans))
			for i, s := range p.spans {
				ranges[i] = [2]int{s.start, s.end}
			}
			item["changed_lines"] = ranges
		}
		items = append(items, item)
	}
	meta := map[string]any{"dry_run": dryRun, "files": items}
	if target != "" {
		meta["target"] = target
	}
	return meta
}
