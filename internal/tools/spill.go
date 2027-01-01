package tools

import (
	"fmt"
	"os"
	"strings"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
)

// spillConfig 是一次执行的落盘设置。落盘文件在本机，p 用不了本机时读不到它，就不落盘。
func (d *Deps) spillConfig(p mcp.Principal, prefix string) fleet.SpillConfig {
	if !d.localUsableFor(p) {
		return fleet.SpillConfig{}
	}
	return fleet.SpillConfig{
		Dir:      d.SpillDir,
		Prefix:   prefix,
		MaxBytes: d.Cfg.Tools.Shell.MaxSpillBytes,
	}
}

// previewBytes 返回 shell 输出超限后返回给调用方的字节数，默认就是 max_output_bytes，
// preview_bytes 配小了才缩。调用方读不到本机的落盘文件时，省掉的内容找不回来，不缩。
func (d *Deps) previewBytes(p mcp.Principal, remote bool) int {
	cfg := d.Cfg.Tools.Shell
	if cfg.PreviewBytes <= 0 || (remote && !d.localUsableFor(p)) {
		return cfg.MaxOutputBytes
	}
	return min(cfg.PreviewBytes, cfg.MaxOutputBytes)
}

// spillNotice 拼出超限落盘提示。没有落盘文件、或 p 读不到时返回空串，由调用方退回纯截断提示
// （后台任务可能是别的凭据起的，它读得到不等于 p 也读得到）。remote 表示命令在远端执行，
// 要提醒文件在本机。
func (d *Deps) spillNotice(p mcp.Principal, stream string, info fleet.SpillInfo, remote, running bool) string {
	where := d.spillWhere(p, info, remote, running)
	if where == "" {
		return ""
	}
	if stream != "" {
		stream += " "
	}
	return "⚠️ " + stream + "输出过长，已省略中间部分；" + where
}

// spillWhere 说明落盘文件在哪、怎么查，条件和参数同 spillNotice。
func (d *Deps) spillWhere(p mcp.Principal, info fleet.SpillInfo, remote, running bool) string {
	if info.Path == "" || !d.localUsableFor(p) {
		return ""
	}
	localTarget := ""
	if remote && d.fleetEnabled() {
		localTarget = d.fleetOrLocal().LocalName()
	}
	if _, err := os.Stat(info.Path); err != nil {
		return "落盘的完整输出已经被清理，找不回来了。"
	}
	var sb strings.Builder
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
