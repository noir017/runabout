package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/policy"
)

// ---------- read ----------

type readTool struct {
	d   *Deps
	sem chan struct{}
}

type readArgs struct {
	Target string `json:"target"`
	Path   string `json:"path"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
	Raw    bool   `json:"raw"`
	// Files 是一次读多段，每项是一个 readItem；逐项解析，写错一项不影响其他项。
	Files []json.RawMessage `json:"files"`
	// ImageURL 仅在服务端启用 tools.fs.image_url 时出现在 schema 里。
	ImageURL bool `json:"image_url"`
}

func (t *readTool) Definition() mcp.ToolDef {
	return t.DefinitionFor(mcp.Principal{})
}

func (t *readTool) DefinitionFor(p mcp.Principal) mcp.ToolDef {
	fs := t.d.Cfg.Tools.FS
	remoteDoc := ""
	if t.d.fleetEnabled() {
		remoteDoc = "\n- 远端图片同样直接返回图像；读不到时先用 shell 确认路径和权限。"
	}
	props := map[string]any{
		"path":   strProp("文件路径，绝对或相对（相对于默认工作目录）；只读一段时用它，和 files 二选一"),
		"offset": intProp("起始行号，从 1 开始", 1, 0),
		"limit":  intProp("最多读取多少行", 1, 0),
		"raw":    boolProp("不输出行号"),
		"files": arrProp(fmt.Sprintf("一次读多段，最多 %d 段；给了它就不要再给外层的 path、offset、limit", maxReadParts), schema(map[string]any{
			"path":   strProp("文件路径，同一个文件可以出现多次"),
			"offset": intProp("起始行号，从 1 开始", 1, 0),
			"limit":  intProp("最多读取多少行", 1, 0),
		}, "path")),
	}
	urlDoc := ""
	if t.d.Media != nil {
		ttl, kind := humanTTL(t.d.Media.TTL()), linkKind(t.d.Cfg.Server.BaseURL)
		urlDoc = fmt.Sprintf("\n- 若当前客户端无法直接展示 MCP 图片块（看不到图片画面），可传 image_url=true："+
			"改为返回 %s内有效的 %s 临时下载链接（不再返回图像块），把它下载到本地后用本地看图能力查看。", ttl, kind)
		props["image_url"] = boolProp(fmt.Sprintf("仅对图片生效，默认 false（直接返回图像块）。"+
			"若当前客户端无法直接展示 MCP 图片块，传 true 改为返回 %s内有效的 %s 临时下载链接，"+
			"下载到本地后用本地文件/图片查看工具打开。", ttl, kind))
	}
	return mcp.ToolDef{
		Name:  "read",
		Title: "读取文件",
		Description: fmt.Sprintf(`读取文件内容，默认带行号输出（形如 "  12\t代码"），便于随后用 edit / apply_patch 精确改动（抄原文时去掉行号）。

- 要看几个文件、或同一个文件的几段时，用 files 一次读完，不要一段一段地调用，例如
  files=[{"path":"a.go","offset":10,"limit":80},{"path":"a.go","offset":300,"limit":40},{"path":"b.go"}]。
  各段互不影响，读不了的那段会单独说明；合计同样受下面的字节上限约束，没给全的会列出接着读的参数；图片要用 path 单独读。
- 默认从第 1 行起最多 %d 行，单次最多返回约 %d 字节（按整行截断）；大文件请用 offset/limit 分段读。
- 单行超过 %d 字符会被截断。
- raw=true 时不加行号，适合需要原样内容的场景。
- 图片（png/jpg/gif/webp/bmp）会以图像形式返回；长边超过 %d 像素或处理后超过 %s 时自动缩小并转成 JPEG。%s%s
- 服务端启用视觉描述时，图片后还会附一段文字说明。
- 其他二进制文件会被拒绝，请改用 shell 里的 file、od -c；管道、设备等特殊文件不读。
- 目录读不了：看里面有什么用 shell 的 ls，按文件名找用 glob。
- 少数凭据类文件（私钥、云凭据等）被策略禁止读取，会返回明确错误。`,
			fs.DefaultLines, fs.MaxOutputBytes, fs.MaxLineChars, fs.ImageMaxEdge, humanBytes(int64(fs.MaxImageBytes)), remoteDoc, urlDoc),
		InputSchema: t.d.schemaWithTargetFor(p, props),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    mcp.Ptr(true),
			IdempotentHint:  mcp.Ptr(true),
			DestructiveHint: mcp.Ptr(false),
		},
	}
}

func (t *readTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var a readArgs
	if err := decodeArgs(raw, &a); err != nil {
		return nil, mcp.Errorf(mcp.CodeInvalidParams, "%s", err.Error())
	}
	if a.ImageURL && t.d.Media == nil {
		return mcp.ToolError("服务端未启用临时图片链接（tools.fs.image_url.enabled），不支持 image_url=true；" +
			"去掉该参数即可按原生图像块读取图片"), nil
	}
	target, err := t.d.resolveTargetFor(cc.Principal, a.Target)
	if err != nil {
		return mcp.ToolError("%s", err.Error()), nil
	}
	if len(a.Files) > 0 {
		return t.readFiles(cc, target, a), nil
	}
	if a.Path == "" {
		return mcp.ToolError("没有说要读什么：读一段给 path，读多段给 files"), nil
	}
	fsys, guard := t.d.fsFor(target)
	abs, problem := t.resolvePath(cc, target, guard, a.Path)
	if problem != "" {
		return mcp.ToolError("%s", problem), nil
	}
	st, err := fsys.Stat(cc.Ctx, abs)
	if problem := t.statProblem(cc, target, guard, a.Path, abs, st, err, true); problem != "" {
		return mcp.ToolError("%s", problem), nil
	}
	fs := t.d.Cfg.Tools.FS
	head, headErr := fsys.ReadHead(cc.Ctx, abs, 512)
	mime, isImg := sniffImageMime(head)
	if headErr != nil {
		if isConnectError(headErr) {
			return mcp.ToolError("%s", targetError(target.name, headErr)), nil
		}
		isImg = false
	}
	if isImg {
		// 图片走单独的原始大小上限：几 MB 的截图要先能读进来，才有机会压缩。
		if st.Size > int64(fs.MaxImageSourceBytes) {
			return mcp.ToolError("%s图片 %s 有 %s，超过原始大小上限 %s；请先用 shell 里的图像工具缩小后再读",
				label(target), abs, humanBytes(st.Size), humanBytes(int64(fs.MaxImageSourceBytes))), nil
		}
	} else if st.Size > int64(fs.MaxReadBytes) && (a.Offset > 0 || a.Limit > 0) {
		return t.readPart(cc, target, fsys, abs, st.Size, a), nil
	} else if st.Size > int64(fs.MaxReadBytes) {
		return mcp.ToolError("%s文件 %s 有 %s，超过单次读取上限 %s；请用 offset/limit 分段读，"+
			"或用 shell 里的 sed -n / rg 定位后再读",
			label(target), abs, humanBytes(st.Size), humanBytes(int64(fs.MaxReadBytes))), nil
	}

	data, err := fsys.ReadFile(cc.Ctx, abs)
	if err != nil {
		if isConnectError(err) {
			return mcp.ToolError("%s", targetError(target.name, err)), nil
		}
		return mcp.ToolError("%s读取 %s 失败：%v", label(target), abs, err), nil
	}

	if isImg {
		return t.readImage(cc, label(target), abs, mime, data, auditTarget(target), a.ImageURL), nil
	}
	if isBinary(data) {
		return mcp.ToolError("%s", binaryNote(target, abs, st.Size, data)), nil
	}

	offset := a.Offset
	if offset <= 0 {
		offset = 1
	}
	limit := a.Limit
	if limit <= 0 {
		limit = fs.DefaultLines
	}

	text, meta := formatLines(string(data), 0, offset, limit, fs.MaxLineChars, fs.MaxOutputBytes, a.Raw)
	meta["path"] = abs
	meta["size_bytes"] = st.Size
	if target.labeled {
		meta["target"] = target.name
	}

	var header strings.Builder
	fmt.Fprintf(&header, "%s%s（%s，共 %d 行）", label(target), abs, humanBytes(st.Size), meta["total_lines"])
	if meta["truncated_lines"] == true {
		why := ""
		if meta["byte_limited"] == true {
			why = fmt.Sprintf("（单次最多返回约 %d 字节）", fs.MaxOutputBytes)
		}
		fmt.Fprintf(&header, "\n显示第 %v-%v 行%s；还有内容未显示，可继续用 offset=%v 读取",
			meta["start_line"], meta["end_line"], why, meta["next_offset"])
	}
	if a.ImageURL {
		header.WriteString("\n注意：image_url 只对图片生效，本次已忽略")
	}
	return mcp.Text(header.String() + "\n\n" + text).WithStructured(meta), nil
}

// resolvePath 解析路径并按写法查黑名单（本机会先解开软链）。不让读时记一条审计，返回原因。
func (t *readTool) resolvePath(cc *mcp.CallContext, target targetInfo, guard *policy.PathGuard, p string) (abs, problem string) {
	abs, err := resolveReadPath(t.d, target, guard, p)
	if err != nil {
		return "", t.denied(cc, target, p, err)
	}
	return abs, ""
}

// statProblem 看过状态之后说明这个文件为什么不能读，能读返回空；st、err 是 Stat 的结果。
// 远端到这一步才知道软链指向哪，所以黑名单要再查一次。hint 表示找不到时去找名字相近的。
func (t *readTool) statProblem(cc *mcp.CallContext, target targetInfo, guard *policy.PathGuard, given, abs string, st fleet.FileInfo, err error, hint bool) string {
	if denied := checkRealPath(target, guard, st, false); denied != nil {
		return t.denied(cc, target, given, denied)
	}
	switch {
	case err != nil && isConnectError(err):
		return targetError(target.name, err)
	case err != nil:
		msg := fmt.Sprintf("%s无法访问 %s：%v", label(target), abs, err)
		if hint {
			if h := missingFileHint(cc.Ctx, t.d, target, guard, abs, err); h != "" {
				msg += "\n" + h
			}
		}
		return msg
	case st.IsDir:
		return fmt.Sprintf("%s%s 是目录，read 读不了；看里面有什么用 shell 的 ls，按文件名找用 glob", label(target), abs)
	case st.Special != "":
		return fmt.Sprintf("%s%s 是%s，不是普通文件，没有内容可读", label(target), abs, st.Special)
	}
	return ""
}

// denied 给被黑名单拦下的路径记一条审计，返回拒绝的原因。
func (t *readTool) denied(cc *mcp.CallContext, target targetInfo, given string, err error) string {
	t.d.Audit.PolicyTarget(cc.Principal, cc.SessionID, "read", auditTarget(target), "denied", "path-deny", given, "", err.Error())
	return err.Error()
}

// readPart 分段读超过 max_read_bytes 的文件：只取要的那几行，不把整个文件读进来。
func (t *readTool) readPart(cc *mcp.CallContext, target targetInfo, fsys fleet.FS, abs string, size int64, a readArgs) *mcp.CallToolResult {
	fs := t.d.Cfg.Tools.FS
	offset, limit := max(a.Offset, 1), a.Limit
	if limit <= 0 {
		limit = fs.DefaultLines
	}
	// 多要一行，用来判断后面还有没有。
	data, err := fsys.ReadLines(cc.Ctx, abs, offset, limit+1, fs.MaxReadBytes)
	switch {
	case isConnectError(err):
		return mcp.ToolError("%s", targetError(target.name, err))
	case err != nil:
		return mcp.ToolError("%s读取 %s 失败：%v", label(target), abs, err)
	case len(data) == 0:
		return mcp.ToolError("%s%s（%s）没有第 %d 行，文件没有这么长", label(target), abs, humanBytes(size), offset)
	case isBinary(data):
		return mcp.ToolError("%s", binaryNote(target, abs, size, data))
	}
	capped := len(data) >= fs.MaxReadBytes
	if i := bytes.LastIndexByte(data, '\n'); capped && i >= 0 {
		data = data[:i+1] // 最后一行没取全，留给下一段
	}
	text, meta := formatLines(string(data), offset-1, 1, limit, fs.MaxLineChars, fs.MaxOutputBytes, a.Raw)
	more := meta["truncated_lines"] == true || capped
	meta["truncated_lines"] = more
	meta["path"], meta["size_bytes"] = abs, size
	if target.labeled {
		meta["target"] = target.name
	}
	header := fmt.Sprintf("%s%s（%s）\n显示第 %v-%v 行", label(target), abs, humanBytes(size), meta["start_line"], meta["end_line"])
	if more {
		delete(meta, "total_lines") // 没读到末尾，不知道一共多少行
		if meta["byte_limited"] == true {
			header += fmt.Sprintf("（单次最多返回约 %d 字节）", fs.MaxOutputBytes)
		}
		header += fmt.Sprintf("；还有内容未显示，可继续用 offset=%v 读取", meta["next_offset"])
	} else {
		header += "，已到文件末尾"
	}
	return mcp.Text(header + "\n\n" + text).WithStructured(meta)
}

// formatLines 按行切片并可选加行号。content 前面还有 skipped 行没包含在内，行号从那之后算起；
// offset 是相对 content 的。累计超过 maxBytes（<= 0 不限）就停在上一个整行，
// 至少返回一行，保证按 next_offset 续读总能往前走。
func formatLines(content string, skipped, offset, limit, maxLineChars, maxBytes int, raw bool) (string, map[string]any) {
	lines := strings.Split(content, "\n")
	// 末尾换行会产生一个空元素，不算作一行。
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	total := len(lines)
	start := offset - 1
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	selected := lines[start:end]

	var sb strings.Builder
	byteLimited := false
	for i, ln := range selected {
		if maxLineChars > 0 && len(ln) > maxLineChars {
			ln = truncate(ln, maxLineChars) + fmt.Sprintf("[本行共 %d 字符，已截断]", len(ln))
		}
		if !raw {
			ln = fmt.Sprintf("%6d\t%s", skipped+start+i+1, ln)
		}
		if maxBytes > 0 && i > 0 && sb.Len()+len(ln)+1 > maxBytes {
			end = start + i
			byteLimited = true
			break
		}
		sb.WriteString(ln)
		sb.WriteString("\n")
	}
	meta := map[string]any{
		"total_lines":     skipped + total,
		"start_line":      skipped + start + 1,
		"end_line":        skipped + end,
		"truncated_lines": end < total,
		"next_offset":     skipped + end + 1,
	}
	if byteLimited {
		meta["byte_limited"] = true
	}
	if total == 0 {
		return "(空文件)", meta
	}
	return strings.TrimRight(sb.String(), "\n"), meta
}

// binaryNote 说明为什么不能按文本显示，以及改用什么看。
func binaryNote(target targetInfo, abs string, size int64, data []byte) string {
	if looksLikeGBK(data) {
		return fmt.Sprintf("%s%s（%s）不是 UTF-8 文本，像是 GBK 编码。请用 shell 转码后查看：iconv -f GB18030 -t UTF-8 -- %s",
			label(target), abs, humanBytes(size), fleet.QuotePath(abs))
	}
	return fmt.Sprintf("%s%s 看起来是二进制文件（%s）。如需查看请用 shell：file %s；od -c %s | head",
		label(target), abs, humanBytes(size), fleet.QuotePath(abs), fleet.QuotePath(abs))
}

// looksLikeGBK 报告 data 的开头是不是全由 ASCII 文本和 GBK 双字节组成。
func looksLikeGBK(data []byte) bool {
	data = data[:min(len(data), 8192)]
	pairs := 0
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case c == '\t' || c == '\n' || c == '\r' || c >= 0x20 && c < 0x7F:
		case c < 0x81 || c == 0xFF:
			return false
		case i+1 == len(data): // 正好截在一个字中间
		default:
			i++
			if d := data[i]; d < 0x40 || d == 0x7F || d == 0xFF {
				return false
			}
			pairs++
		}
	}
	return pairs > 0
}

// encodingClash 在文件不是 UTF-8、改动又写进了新的非 ASCII 字符时返回错误：调用方给的文本总是 UTF-8，
// 混进 GBK 之类的文件里，结果哪种编码都解不开。只夹着个别坏字节的 UTF-8 文件不算。
func encodingClash(before, after string) error {
	chars, broken := nonASCII(before)
	if broken <= chars {
		return nil
	}
	if now, _ := nonASCII(after); now <= chars {
		return nil
	}
	enc := ""
	if looksLikeGBK([]byte(before)) {
		enc = "（像是 GBK）"
	}
	return fmt.Errorf("不是 UTF-8 编码%s，写进去的中文等字符会和原来的编码混在一起，变成乱码。"+
		"请用 shell 转码后再改，例如 iconv -f GB18030 -t UTF-8；只改 ASCII 部分不受影响", enc)
}

// nonASCII 数出 s 里 UTF-8 编码的非 ASCII 字符，和不成 UTF-8 的字节。
func nonASCII(s string) (chars, broken int) {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size <= 1 {
			broken++
		} else if size > 1 {
			chars++
		}
		i += size
	}
	return chars, broken
}

// isBinary 用"含 NUL 字节或大量非法 UTF-8"来判断二进制。
func isBinary(data []byte) bool {
	probe := data
	if len(probe) > 8192 {
		probe = probe[:8192]
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return true
	}
	invalid := 0
	for i := 0; i < len(probe); {
		r, size := utf8.DecodeRune(probe[i:])
		if r == utf8.RuneError && size <= 1 {
			invalid++
		}
		i += size
	}
	return len(probe) > 0 && invalid*100/len(probe) > 5
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	v := float64(n)
	for _, u := range units {
		v /= unit
		if v < unit {
			return fmt.Sprintf("%.1f %s", v, u)
		}
	}
	return fmt.Sprintf("%.1f PB", v/unit)
}

// ---------- write ----------

type writeTool struct{ d *Deps }

type writeArgs struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	Append     bool   `json:"append"`
	CreateDirs *bool  `json:"create_dirs"`
	Mode       string `json:"mode"`
}

func (t *writeTool) Definition() mcp.ToolDef {
	return mcp.ToolDef{
		Name:  "write",
		Title: "写入文件",
		Description: `把内容整体写入文件（不存在则创建，存在则覆盖）。

- 改动已有文件请优先用 edit 或 apply_patch：只动该动的地方，不会把没读过的内容覆盖掉。
- write 适合新建文件、或明确要整体替换的场景。
- append=true 追加而不是覆盖。
- 写入采用"临时文件 + 原子替换"，中途失败不会留下半个文件。`,
		InputSchema: schema(map[string]any{
			"path":        strProp("目标文件路径"),
			"content":     strProp("要写入的完整内容"),
			"append":      boolProp("追加到文件末尾而不是覆盖"),
			"create_dirs": boolProp("父目录不存在时自动创建，默认 true"),
			"mode":        strProp("文件权限，八进制字符串如 \"0644\"；仅新建文件时生效"),
		}, "path", "content"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: mcp.Ptr(true)},
	}
}

func (t *writeTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var a writeArgs
	if err := decodeArgs(raw, &a); err != nil {
		return nil, mcp.Errorf(mcp.CodeInvalidParams, "%s", err.Error())
	}
	abs, err := t.d.Paths.CheckWrite(a.Path)
	if err != nil {
		t.d.Audit.PolicyTarget(cc.Principal, cc.SessionID, "write", "", "denied", "path-deny", a.Path, "", err.Error())
		return mcp.ToolError("%s", err.Error()), nil
	}
	if max := t.d.Cfg.Tools.FS.MaxWriteBytes; max > 0 && len(a.Content) > max {
		return mcp.ToolError("内容有 %s，超过单次写入上限 %s；请分批写或改用 shell",
			humanBytes(int64(len(a.Content))), humanBytes(int64(max))), nil
	}

	mode := os.FileMode(0o644)
	if a.Mode != "" {
		parsed, err := strconv.ParseUint(strings.TrimPrefix(a.Mode, "0o"), 8, 32)
		if err != nil {
			return mcp.ToolError("mode %q 不是合法的八进制权限，例如 \"0644\"", a.Mode), nil
		}
		mode = os.FileMode(parsed)
	}

	createDirs := a.CreateDirs == nil || *a.CreateDirs
	if createDirs {
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return mcp.ToolError("创建父目录失败: %v", err), nil
		}
	}

	unlock, res := t.d.lockFiles(cc, targetInfo{name: t.d.fleetOrLocal().LocalName()}, abs)
	if res != nil {
		return res, nil
	}
	defer unlock()
	fsys := fleet.LocalFS{NewFileMode: mode, MaxBytes: max(t.d.Cfg.Tools.FS.MaxReadBytes, t.d.Cfg.Tools.FS.MaxWriteBytes)}
	old, err := fsys.ReadFile(cc.Ctx, abs)
	existed, oldSize := err == nil, int64(len(old))
	switch content := []byte(a.Content); {
	case existed && a.Append:
		err = fsys.Replace(cc.Ctx, abs, old, append(slices.Clone(old), content...))
	case existed:
		err = fsys.Replace(cc.Ctx, abs, old, content)
	case errors.Is(err, os.ErrNotExist):
		err = fsys.Create(cc.Ctx, abs, content)
	}
	if err != nil {
		return mcp.ToolError("写入 %s 失败：%s", abs, writeFailure(err)), nil
	}

	action := "创建"
	if existed {
		action = "覆盖"
		if a.Append {
			action = "追加"
		}
	}
	lines := strings.Count(a.Content, "\n")
	if len(a.Content) > 0 && !strings.HasSuffix(a.Content, "\n") {
		lines++
	}
	msg := fmt.Sprintf("已%s %s（%s，%d 行）", action, abs, humanBytes(int64(len(a.Content))), lines)
	if existed && !a.Append {
		msg += fmt.Sprintf("；原文件 %s 已被替换", humanBytes(oldSize))
	}
	return mcp.Text(msg).WithStructured(map[string]any{
		"path": abs, "bytes": len(a.Content), "lines": lines,
		"existed": existed, "old_size": oldSize, "append": a.Append,
	}), nil
}
