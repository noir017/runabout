package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"syscall"
	"time"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
)

// ---------- shell_list ----------

type shellListTool struct{ d *Deps }

func (t *shellListTool) Definition() mcp.ToolDef {
	return mcp.ToolDef{
		Name:        "shell_list",
		Title:       "列出后台任务",
		Description: "列出由 shell(run_in_background=true) 启动的后台进程及其状态。",
		InputSchema: schema(map[string]any{}),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: mcp.Ptr(true)},
	}
}

func (t *shellListTool) Call(cc *mcp.CallContext, _ json.RawMessage) (*mcp.CallToolResult, error) {
	procs := t.d.Procs.ListFor(cc.Principal)
	if len(procs) == 0 {
		return mcp.Text("当前没有后台任务。"), nil
	}
	var sb strings.Builder
	items := make([]map[string]any, 0, len(procs))
	fmt.Fprintf(&sb, "共 %d 个后台任务：\n", len(procs))
	for _, p := range procs {
		running, code, runErr, ended := p.Status()
		state, fate := "running", p.Fate()
		switch {
		case p.Connecting():
			state = "connecting"
		case !running && fate.State == fleet.RemoteNotStarted:
			state = "not_started"
		case !running && fate.MaybeRunning():
			state = "disconnected" // 连接没了，远端也许还在跑
		case !running:
			state = fmt.Sprintf("exited(%d)", code)
		}
		elapsed := time.Since(p.Started)
		if !running && !ended.IsZero() {
			elapsed = ended.Sub(p.Started)
		}
		label := p.Label
		if label != "" {
			label = " [" + label + "]"
		}
		targetPrefix := ""
		if t.d.fleetEnabled() {
			targetPrefix = "[" + p.Target + "] "
		}
		fmt.Fprintf(&sb, "\n· %s%s  %s%s  %s  已捕获 %d 字节\n  cwd=%s\n  cmd=%s",
			p.ID, label, targetPrefix, state, elapsed.Round(time.Second), p.out.Total(), p.Workdir, truncate(p.Command, 200))
		item := map[string]any{
			"process_id": p.ID, "label": p.Label, "state": state, "running": running,
			"command": p.Command, "workdir": p.Workdir,
			"started_at": p.Started.Format(time.RFC3339), "output_bytes": p.out.Total(),
		}
		if t.d.fleetEnabled() {
			item["target"] = p.Target
		}
		fateMeta(item, fate)
		if !running {
			item["exit_code"] = code
			if runErr != nil {
				item["error"] = runErr.Error()
			}
		}
		items = append(items, item)
	}
	return mcp.Text(sb.String()).WithStructured(map[string]any{"processes": items}), nil
}

// ---------- shell_output ----------

type shellOutputTool struct{ d *Deps }

// webCallLimit 是网页端一次调用大约能挂多久，超过就会被客户端或链路断开。
const webCallLimit = 5 * time.Minute

type shellOutputArgs struct {
	ProcessID string `json:"process_id"`
	OnlyNew   bool   `json:"only_new"`
	TailLines int    `json:"tail_lines"`
	WaitMS    int    `json:"wait_ms"`
}

func (t *shellOutputTool) Definition() mcp.ToolDef {
	// 和前台命令一样，max_timeout 管的是一次调用最多挂多久。
	maxWait := t.d.Cfg.Tools.Shell.MaxTimeout
	webDoc := ""
	if maxWait > webCallLimit {
		webDoc = "\n- 网页端一次调用约 5 分钟就会被客户端或链路断开，wait_ms 别超过 240000。"
	}
	return mcp.ToolDef{
		Name:  "shell_output",
		Title: "读取后台任务输出",
		Description: fmt.Sprintf(`读取后台进程（shell 的 run_in_background）已捕获的 stdout+stderr。

- only_new=true 只返回上一次带 only_new 的读取之后新增的部分，适合轮询长任务。
- tail_lines 只看最后 N 行。
- wait_ms 可以先等一会儿再读（最长 %d 毫秒，即 %s），等长任务时一次设大些，不要反复短等。进程结束会提前返回；
  only_new=true 时有了新输出（约 1 秒内不再增加）也会提前返回。
- 等待中连接断开或调用被取消，进程照常运行，还没给出的输出留到下次读。%s`, maxWait.Milliseconds(), maxWait, webDoc),
		InputSchema: schema(map[string]any{
			"process_id": strProp("shell 返回的后台进程 id（8 位十六进制，写唯一前缀也行）"),
			"only_new":   boolProp("只返回自上一次带 only_new 的读取以来的新增输出"),
			"tail_lines": intProp("只返回最后 N 行", 1, 10000),
			"wait_ms":    intProp("读取前先等待的毫秒数（进程结束、或 only_new 时有了新输出会提前返回）", 0, int(maxWait.Milliseconds())),
		}, "process_id"),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: mcp.Ptr(true)},
	}
}

// waitFor 是 wait_ms 实际等多久，超过上限的按上限算。
func (t *shellOutputTool) waitFor(ms int) time.Duration {
	return time.Duration(min(int64(ms), t.d.Cfg.Tools.Shell.MaxTimeout.Milliseconds())) * time.Millisecond
}

func (t *shellOutputTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var a shellOutputArgs
	if err := decodeArgs(raw, &a); err != nil {
		return nil, mcp.Errorf(mcp.CodeInvalidParams, "%s", err.Error())
	}
	p, err := t.d.Procs.Find(cc.Principal, a.ProcessID)
	if err != nil {
		return mcp.ToolError("%s", err.Error()), nil
	}
	if wait := t.waitFor(a.WaitMS); wait > 0 {
		if a.OnlyNew {
			p.WaitNew(cc.Ctx, wait)
		} else {
			p.Wait(cc.Ctx, wait)
		}
	}
	// 连接断过的远端命令要连回去看一眼，可能花上几秒，得在取输出之前做完。
	wasLost := !p.Running() && p.Fate().MaybeRunning()
	if wasLost {
		p.Recheck()
	}
	// 调用被叫停时不读输出：only_new 一读就推进游标，这段就没人收得到了。
	if cause := mcp.StopCause(cc.Ctx); cause != nil {
		return nil, cause
	}

	remote := t.d.fleetEnabled() && p.Target != t.d.fleetOrLocal().LocalName()
	preview := t.d.previewBytes(cc.Principal, remote)
	var out string
	complete := false // 这次要的内容全给了，不必再提示去查落盘文件
	switch {
	case a.TailLines > 0 && a.OnlyNew:
		out = tailLines(p.TakeNew(), a.TailLines)
	case a.TailLines > 0:
		out = tailLines(p.Output(), a.TailLines)
	case a.OnlyNew:
		var skipped int
		out, skipped = p.TakeNewPreview(preview)
		complete = skipped == 0
	default:
		out = p.OutputPreview(preview)
	}

	running, code, runErr, _ := p.Status()
	targetPrefix := ""
	if t.d.fleetEnabled() {
		targetPrefix = "[" + p.Target + "] "
	}
	fate := p.Fate()
	var sb strings.Builder
	switch {
	case p.Connecting():
		fmt.Fprintf(&sb, "%s进程 %s 还没有在远端开始执行（没连上，或在等审批），已等 %s\n", targetPrefix, p.ID, time.Since(p.Started).Round(time.Second))
	case running:
		fmt.Fprintf(&sb, "%s进程 %s 仍在运行（已 %s）\n", targetPrefix, p.ID, time.Since(p.Started).Round(time.Second))
		if code, ok := p.Lingering(); ok {
			fmt.Fprintf(&sb, "命令本身已经结束（exit_code=%d），还在运行的是它用 & 留下的后台子进程\n", code)
		}
	case fate.State == fleet.RemoteNotStarted:
		fmt.Fprintf(&sb, "%s进程 %s 没有在远端开始执行，ssh 已经退出\n", targetPrefix, p.ID)
	case fate.MaybeRunning():
		fmt.Fprintf(&sb, "%s进程 %s 的连接已经断开，之后的输出收不到了。%s\n", targetPrefix, p.ID, stillRunning(p.Target, fate))
	case wasLost:
		fmt.Fprintf(&sb, "%s进程 %s 的连接早先断开了，命令现在已经不在远端运行；断开之后的输出和真正的退出码不得而知\n", targetPrefix, p.ID)
	default:
		fmt.Fprintf(&sb, "%s进程 %s 已结束，exit_code=%d\n", targetPrefix, p.ID, code)
		if s := lostNote(p.Target, fate); s != "" {
			fmt.Fprintf(&sb, "⚠️ %s\n", s)
		}
		if runErr != nil {
			fmt.Fprintf(&sb, "错误: %v\n", runErr)
		}
	}
	var spill fleet.SpillInfo
	if t.d.localUsableFor(cc.Principal) {
		spill = p.out.SpillInfo()
	}
	if n := t.d.spillNotice(cc.Principal, "", spill, remote, running); n != "" && !complete {
		sb.WriteString(n + "\n")
	}
	sb.WriteString("\n")
	sb.WriteString(section("output", out))
	if !running {
		sb.WriteString(exitHint(code))
	}

	meta := map[string]any{
		"process_id": p.ID, "running": running, "exit_code": code,
		"total_bytes": p.out.Total(),
	}
	if spill.Path != "" {
		meta["spill_path"] = spill.Path
		meta["spill_bytes"] = spill.Bytes
		if spill.Capped {
			meta["spill_capped"] = true
		}
	}
	if t.d.fleetEnabled() {
		meta["target"] = p.Target
	}
	fateMeta(meta, fate)
	return mcp.Text(sb.String()).WithStructured(meta), nil
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return s
	}
	return fmt.Sprintf("…（省略前 %d 行）…\n%s", len(lines)-n, strings.Join(lines[len(lines)-n:], "\n"))
}

// ---------- shell_kill ----------

type shellKillTool struct{ d *Deps }

type shellKillArgs struct {
	ProcessID string `json:"process_id"`
	Signal    string `json:"signal"`
}

func (t *shellKillTool) Definition() mcp.ToolDef {
	return mcp.ToolDef{
		Name:  "shell_kill",
		Title: "结束后台任务",
		Description: "给后台进程发信号并结束它。默认 TERM（留机会清理），必要时用 KILL 强杀。" +
			"信号发给整个进程组，子进程一起结束；远端机器上的也一样，没能送到时会说明。",
		InputSchema: schema(map[string]any{
			"process_id": strProp("shell 返回的后台进程 id（8 位十六进制，写唯一前缀也行）"),
			"signal":     enumProp("信号，默认 TERM", "TERM", "KILL", "INT", "HUP", "QUIT", "USR1", "USR2"),
		}, "process_id"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: mcp.Ptr(true)},
	}
}

var signalNames = map[string]syscall.Signal{
	"TERM": syscall.SIGTERM, "KILL": syscall.SIGKILL, "INT": syscall.SIGINT,
	"HUP": syscall.SIGHUP, "QUIT": syscall.SIGQUIT,
	"USR1": syscall.SIGUSR1, "USR2": syscall.SIGUSR2,
}

func (t *shellKillTool) Call(cc *mcp.CallContext, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var a shellKillArgs
	if err := decodeArgs(raw, &a); err != nil {
		return nil, mcp.Errorf(mcp.CodeInvalidParams, "%s", err.Error())
	}
	p, err := t.d.Procs.Find(cc.Principal, a.ProcessID)
	if err != nil {
		return mcp.ToolError("%s", err.Error()), nil
	}
	name := strings.ToUpper(strings.TrimPrefix(strings.TrimSpace(a.Signal), "SIG"))
	if name == "" {
		name = "TERM"
	}
	sig, ok := signalNames[name]
	if !ok {
		return mcp.ToolError("不支持的信号 %q", a.Signal), nil
	}
	lost := !p.Running() && p.Fate().MaybeRunning()
	if !p.Running() && !lost {
		_, code, _, _ := p.Status()
		return mcp.Textf("进程 %s 已经结束了（exit_code=%d），无需再发信号。", p.ID, code), nil
	}
	if err := p.Signal(sig); err != nil {
		if fate := p.Fate(); lost && fate.MaybeRunning() {
			return mcp.ToolError("发送信号失败: %v\n%s", err, stillRunning(p.Target, fate)), nil
		}
		return mcp.ToolError("发送信号失败: %v", err), nil
	}
	stopped := p.Wait(cc.Ctx, 3*time.Second)
	target := ""
	if t.d.fleetEnabled() {
		target = p.Target
	}
	t.d.Audit.PolicyTarget(cc.Principal, cc.SessionID, "shell_kill", target, "signal", "",
		p.Command, p.Workdir, "SIG"+name)

	msg := fmt.Sprintf("已向进程 %s 发送 SIG%s。", p.ID, name)
	fate := p.Fate()
	switch {
	case fate.State == fleet.RemoteNotStarted:
		msg = fmt.Sprintf("进程 %s 还没有在远端开始执行，已取消，命令没有执行。", p.ID)
	case fate.State == fleet.RemoteUnknown:
		return mcp.ToolError("没能确认进程 %s 停了没有，已断开它的连接。%s", p.ID, stillRunning(p.Target, fate)), nil
	case stopped && !lost:
		_, code, _, _ := p.Status()
		msg += fmt.Sprintf("进程已退出，exit_code=%d。", code)
	case fate.State == fleet.RemoteStopped:
		msg += "远端进程已经停止。"
	default:
		msg += "进程 3 秒内未退出；如需强制结束可再用 signal=KILL。"
	}
	return mcp.Textf("%s", msg), nil
}
