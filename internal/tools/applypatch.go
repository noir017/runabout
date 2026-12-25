package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
			"写回是原地覆盖，inode 不变。"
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
- @@ 后面可以跟一段就近的代码（如函数签名）帮助定位，也可以留空。
- 一个 Update File 段落里可以有多个 @@ 块；一个补丁里可以同时改多个文件。
- 需要重命名：在 Update File 下一行写 *** Move to: 新路径。
- 改动前建议先 read 目标区域，确保上下文抄得准确。
- dry_run=true 只校验补丁能不能套上，不实际写盘。
- 全部文件要么一起成功、要么一起不动：任何一个文件套不上，整个补丁都不会落盘。` + targetDoc,
		InputSchema: t.d.schemaWithTargetFor(p, map[string]any{
			"patch":   strProp("完整的补丁文本，包含 *** Begin Patch / *** End Patch"),
			"dry_run": boolProp("只校验不写入"),
		}, "patch"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: mcp.Ptr(true)},
	}
}

// plannedWrite 是一次待落盘的改动。
type plannedWrite struct {
	op       patchOp
	absPath  string
	absMove  string
	info     fleet.FileInfo // 已有文件的状态
	original []byte         // 已有文件的原内容，写之前拿它核对
	content  string
	mode     os.FileMode
	added    int
	removed  int
	notes    []string
	existing bool
}

// lockPath 是这次改动排队用的路径。
func (p *plannedWrite) lockPath() string {
	if p.info.RealPath != "" {
		return p.info.RealPath
	}
	return p.absPath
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
	plans := make([]plannedWrite, 0, len(ops))
	var failures []string
	each := func(todo []plannedWrite, step func(*plannedWrite) error) (done []plannedWrite, connErr error) {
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
		plans = append(plans, plannedWrite{op: op})
	}
	plans, err = each(plans, func(p *plannedWrite) error { return t.locate(cc, target, fsys, guard, p) })
	if err != nil {
		return mcp.ToolError("%s", targetError(target.name, err)), nil
	}
	var paths []string
	for _, p := range plans {
		paths = append(paths, p.lockPath())
		if p.absMove != "" {
			paths = append(paths, p.absMove)
		}
	}
	unlock, err := t.d.files.lock(cc.Ctx, target.name, paths...)
	if err != nil {
		return mcp.ToolError("%s等待这些文件的其它改动时调用已结束，没有任何文件被改动", label(target)), nil
	}
	defer unlock()
	plans, err = each(plans, func(p *plannedWrite) error { return t.compute(cc.Ctx, fsys, p) })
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
	written := make([]string, 0, len(plans))
	for i, p := range plans {
		if err := t.commit(cc.Ctx, fsys, p); err != nil {
			failed := p.absPath
			if p.absMove != "" {
				failed = p.absMove
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "%s写入失败（可能已部分写入）：%s\n原因：%v\n", label(target), failed, err)
			if errors.Is(err, fleet.ErrConflict) {
				sb.WriteString(rereadHint + "\n")
			}
			if isConnectError(err) {
				sb.WriteString("\n" + connectHint() + "\n")
			}
			if len(written) > 0 {
				sb.WriteString("\n已写入：\n")
				for _, w := range written {
					sb.WriteString("· " + w + "\n")
				}
			}
			sb.WriteString("\n未写入：\n")
			for _, rest := range plans[i+1:] {
				sb.WriteString("· " + rest.absPath + "\n")
			}
			sb.WriteString("\n写回无法回滚；请用 read 或 git diff 确认当前状态")
			return mcp.ToolError("%s", strings.TrimRight(sb.String(), "\n")), nil
		}
		if p.absMove != "" {
			written = append(written, p.absMove)
		} else {
			written = append(written, p.absPath)
		}
	}
	t.d.Log.Info("apply_patch 完成", "target", target.name, "files", len(plans), "user", cc.Principal.Subject)
	return mcp.Text(label(target) + summarize(plans)).WithStructured(structuredPlans(auditTarget(target), plans, false)), nil
}

// locate 解析一段改动涉及的路径，并看清文件现在的状态。
func (t *applyPatchTool) locate(cc *mcp.CallContext, target targetInfo, fsys fleet.FS, guard *policy.PathGuard, p *plannedWrite) error {
	abs, err := resolveWritePath(t.d, target, guard, p.op.path)
	if err != nil {
		t.d.Audit.PolicyTarget(cc.Principal, cc.SessionID, "apply_patch", auditTarget(target), "denied", "path-deny", p.op.path, "", err.Error())
		return err
	}
	p.absPath, p.mode = abs, 0o644
	if p.op.moveTo != "" {
		if p.absMove, err = resolveWritePath(t.d, target, guard, p.op.moveTo); err != nil {
			return err
		}
	}

	st, statErr := fsys.Stat(cc.Ctx, abs)
	switch {
	case statErr == nil:
		p.existing = true
	case isConnectError(statErr):
		return statErr
	case target.remote:
		// 远端 stat 的退出码分不清"不存在"和"没权限"，按不存在处理；
		// 后续读或写会给出真实错误。
	case errors.Is(statErr, os.ErrNotExist):
	default:
		return statErr
	}
	if p.existing {
		if st.IsDir {
			return fmt.Errorf("%s 是目录", abs)
		}
		p.info, p.mode = st, st.Mode
	}
	return nil
}

// compute 读出现有内容，算出这段改动之后的样子，不写盘。
func (t *applyPatchTool) compute(ctx context.Context, fsys fleet.FS, p *plannedWrite) error {
	abs, limit := p.absPath, int64(t.d.Cfg.Tools.FS.MaxReadBytes)
	switch p.op.kind {
	case kindAdd:
		if p.existing {
			return fmt.Errorf("%s 已存在。要改动现有文件请用 Update File 段落；"+
				"确实要整体覆盖就用 write 工具", abs)
		}
		p.content = p.op.content
		p.added = strings.Count(p.op.content, "\n")

	case kindDelete:
		if !p.existing {
			return fmt.Errorf("%s 不存在，无法删除", abs)
		}
		// 远端 ReadFile 的上限可能是 max_image_source_bytes；删除只需要行数，
		// 不要为一个非图片大文件把整个内容拉回来。
		if p.info.Size > limit {
			return fmt.Errorf("%s 有 %s，超过 apply_patch 能处理的上限 %s；请改用 shell 删除",
				abs, humanBytes(p.info.Size), humanBytes(limit))
		}
		data, err := fsys.ReadFile(ctx, p.info.RealPath)
		if err != nil {
			return err
		}
		p.removed = strings.Count(string(data), "\n")

	case kindUpdate:
		if !p.existing {
			return fmt.Errorf("%s 不存在。新建文件请用 Add File 段落", abs)
		}
		if p.info.Size > limit {
			return fmt.Errorf("%s 有 %s，超过 apply_patch 能处理的上限 %s",
				abs, humanBytes(p.info.Size), humanBytes(limit))
		}
		data, err := fsys.ReadFile(ctx, p.info.RealPath)
		if err != nil {
			return err
		}
		p.original = data
		original := string(data)
		if isBinary(data) {
			return fmt.Errorf("%s 是二进制文件，无法用文本补丁修改", abs)
		}
		updated, notes, err := applyHunks(original, p.op.hunks)
		if err != nil {
			return err
		}
		// 保持原文件"末尾有没有换行"这一特征。
		if strings.HasSuffix(original, "\n") && updated != "" && !strings.HasSuffix(updated, "\n") {
			updated += "\n"
		}
		if updated == original && p.absMove == "" {
			notes = append(notes, "套用后内容与原文件完全相同（补丁可能已经生效过一次）")
		}
		p.content = updated
		p.notes = notes
		p.added, p.removed = countChanges(p.op.hunks)
	}
	return nil
}

func (t *applyPatchTool) commit(ctx context.Context, fsys fleet.FS, p plannedWrite) error {
	switch p.op.kind {
	case kindDelete:
		return fsys.Remove(ctx, p.absPath)
	case kindAdd:
		if err := fsys.MkdirAll(ctx, filepath.Dir(p.absPath)); err != nil {
			return err
		}
		return fsys.WriteFile(ctx, p.absPath, []byte(p.content), p.mode)
	case kindUpdate:
		if p.absMove == "" || p.absMove == p.absPath {
			return fsys.Replace(ctx, p.info.RealPath, p.original, []byte(p.content))
		}
		if err := fsys.MkdirAll(ctx, filepath.Dir(p.absMove)); err != nil {
			return err
		}
		if err := fsys.WriteFile(ctx, p.absMove, []byte(p.content), p.mode); err != nil {
			return err
		}
		return fsys.Remove(ctx, p.absPath)
	}
	return nil
}

func summarize(plans []plannedWrite) string {
	var sb strings.Builder
	totalAdd, totalDel := 0, 0
	fmt.Fprintf(&sb, "补丁涉及 %d 个文件：\n", len(plans))
	for _, p := range plans {
		totalAdd += p.added
		totalDel += p.removed
		switch p.op.kind {
		case kindAdd:
			fmt.Fprintf(&sb, "\n· 新建 %s（%d 行）", p.absPath, p.added)
		case kindDelete:
			fmt.Fprintf(&sb, "\n· 删除 %s（原 %d 行）", p.absPath, p.removed)
		case kindUpdate:
			fmt.Fprintf(&sb, "\n· 修改 %s（+%d/-%d，%d 个差异块）",
				p.absPath, p.added, p.removed, len(p.op.hunks))
			if p.absMove != "" {
				fmt.Fprintf(&sb, "\n  重命名为 %s", p.absMove)
			}
		}
		for _, n := range p.notes {
			fmt.Fprintf(&sb, "\n  提示：%s", n)
		}
	}
	fmt.Fprintf(&sb, "\n\n合计 +%d/-%d 行。", totalAdd, totalDel)
	return sb.String()
}

func structuredPlans(target string, plans []plannedWrite, dryRun bool) map[string]any {
	items := make([]map[string]any, 0, len(plans))
	for _, p := range plans {
		item := map[string]any{
			"path": p.absPath, "action": string(p.op.kind),
			"lines_added": p.added, "lines_removed": p.removed,
		}
		if p.absMove != "" {
			item["moved_to"] = p.absMove
		}
		if len(p.notes) > 0 {
			item["notes"] = p.notes
		}
		items = append(items, item)
	}
	meta := map[string]any{"dry_run": dryRun, "files": items}
	if target != "" {
		meta["target"] = target
	}
	return meta
}
