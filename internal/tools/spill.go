package tools

import (
	"fmt"
	"strings"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
)

func (d *Deps) spillConfig(prefix string) fleet.SpillConfig {
	return fleet.SpillConfig{
		Dir:      d.SpillDir,
		Prefix:   prefix,
		MaxBytes: d.Cfg.Tools.Shell.MaxSpillBytes,
	}
}

// spillReadTarget 返回供模型用 read/search 查阅落盘文件的本机 target 名。
// 仅当命令在远端执行且本机对当前调用方可用时返回非空串，提示模型落盘文件在本机。
func (d *Deps) spillReadTarget(p mcp.Principal, target targetInfo) string {
	if target.remote && d.fleetEnabled() && d.localUsableFor(p) {
		return d.fleetOrLocal().LocalName()
	}
	return ""
}

// previewBytes 返回 shell 输出超限后返回给调用方的字节数。没配预览，或调用方读不到本机
// 的落盘文件时，省掉的内容找不回来，照 max_output_bytes 给足。
func (d *Deps) previewBytes(p mcp.Principal, remote bool) int {
	cfg := d.Cfg.Tools.Shell
	if cfg.PreviewBytes <= 0 || (remote && !d.localUsableFor(p)) {
		return cfg.MaxOutputBytes
	}
	return min(cfg.PreviewBytes, cfg.MaxOutputBytes)
}

// spillNotice 拼出超限落盘提示。info.Path 为空时返回空串，由调用方退回纯截断提示。
func (d *Deps) spillNotice(stream string, info fleet.SpillInfo, localTarget string, running bool) string {
	if info.Path == "" {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("⚠️ ")
	if stream != "" {
		sb.WriteString(stream)
		sb.WriteByte(' ')
	}
	sb.WriteString("输出过长，已省略中间部分；")
	loc := info.Path
	if localTarget != "" {
		loc = fmt.Sprintf("本机（target=%s） %s", localTarget, info.Path)
	}
	switch {
	case info.Capped:
		fmt.Fprintf(&sb, "输出已落盘至 %s（总输出 %d 字节 / %d 行，仅保存前 %s，后续输出已丢弃）。",
			loc, info.TotalBytes, info.Lines, formatHumanBytes(info.MaxBytes))
	case running:
		fmt.Fprintf(&sb, "完整输出正在持续落盘至 %s（目前已写 %d 字节，%d 行）。",
			loc, info.Bytes, info.Lines)
	default:
		fmt.Fprintf(&sb, "完整输出已落盘至 %s（共 %d 字节，%d 行）。",
			loc, info.TotalBytes, info.Lines)
	}
	if localTarget != "" {
		fmt.Fprintf(&sb, "可用 read（target=%q，配合 offset/limit）或 search 查阅。", localTarget)
	} else {
		sb.WriteString("可用 read（配合 offset/limit）或 search 查阅。")
	}
	// 压成一行的 JSON 之类，read 按 max_line_chars 截行，照上面的提示去读只会白跑一趟。
	if limit := int64(d.Cfg.Tools.FS.MaxLineChars); limit > 0 && info.Lines > 0 && info.TotalBytes/info.Lines > limit {
		sb.WriteString("单行很长，read 会截断，请改用 shell（jq、cut -c 等）从文件里取需要的部分。")
	}
	return sb.String()
}

func formatHumanBytes(n int64) string {
	const (
		kib = 1 << 10
		mib = 1 << 20
	)
	switch {
	case n >= mib:
		if n%mib == 0 {
			return fmt.Sprintf("%d MiB", n/mib)
		}
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(mib))
	case n >= kib:
		if n%kib == 0 {
			return fmt.Sprintf("%d KiB", n/kib)
		}
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%d 字节", n)
	}
}
