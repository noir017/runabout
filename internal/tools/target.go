package tools

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/policy"
)

// targetInfo 是一次调用解析后的机器。
type targetInfo struct {
	name    string
	host    fleet.Host
	remote  bool
	labeled bool // 单机模式不加 [local] 前缀，保持原有输出
}

// fleetOrLocal 在测试或单机装配下给一个只有 local 的机群。
func (d *Deps) fleetOrLocal() *fleet.Fleet {
	if d.Fleet != nil {
		return d.Fleet
	}
	d.localOnce.Do(func() {
		d.localFleet = fleet.New(config.Fleet{}, d.Cfg.Tools.Shell)
	})
	return d.localFleet
}

func (d *Deps) fleetEnabled() bool { return d.fleetOrLocal().Enabled() }

// allowedHosts 返回指定身份允许访问的机群主机列表。
func (d *Deps) allowedHosts(p mcp.Principal) []fleet.Host {
	hosts := d.fleetOrLocal().Hosts()
	if len(p.AllowedTargets) == 0 {
		return hosts
	}
	out := make([]fleet.Host, 0, len(hosts))
	for _, h := range hosts {
		if p.AllowsTarget(h.Name) {
			out = append(out, h)
		}
	}
	return out
}

// targetNames 是 target 的 enum，本机永远在第一位。
func (d *Deps) targetNames() []string {
	return d.allowedTargetNames(mcp.Principal{})
}

func (d *Deps) allowedTargetNames(p mcp.Principal) []string {
	hosts := d.allowedHosts(p)
	names := make([]string, 0, len(hosts))
	for _, h := range hosts {
		names = append(names, h.Name)
	}
	return names
}

// targetProp 生成精简版 target 参数（保留 enum，机器用途统一指向 servers，节省每轮 schema token）。
// 单机模式返回 nil，schema 里就不会出现它。
func (d *Deps) targetProp() map[string]any {
	return d.targetPropFor(mcp.Principal{})
}

func (d *Deps) targetPropFor(p mcp.Principal) map[string]any {
	if !d.fleetEnabled() {
		return nil
	}
	desc := "目标机器（必填）；各机器用途与状态见 servers"
	if def := d.defaultTargetFor(p); def != "" {
		desc = fmt.Sprintf("目标机器，默认 %s；各机器用途与状态见 servers", def)
	}
	return map[string]any{
		"type":        "string",
		"enum":        d.allowedTargetNames(p),
		"description": desc,
	}
}

// defaultTargetFor 返回指定身份省略 target 时生效的默认机器；为空表示必须显式指定。
func (d *Deps) defaultTargetFor(p mcp.Principal) string {
	def := d.fleetOrLocal().DefaultTarget()
	if def == "" || !p.AllowsTarget(def) {
		return ""
	}
	return def
}

// localUsableFor 报告指定身份能否把本机当目标：本机已暴露且在该身份的白名单内。
func (d *Deps) localUsableFor(p mcp.Principal) bool {
	f := d.fleetOrLocal()
	return f.ExposeLocal() && p.AllowsTarget(f.LocalName())
}

// workdirDocFor 描述省略 workdir 时的默认工作目录，只提该身份实际能用到的那部分：
// 本机是 tools.shell.default_workdir，远端是机器配置的 workdir（没配就是登录用户的家目录）。
func (d *Deps) workdirDocFor(p mcp.Principal) string {
	local := d.Cfg.Tools.Shell.DefaultWorkdir
	if !d.fleetEnabled() {
		return local
	}
	const remote = "远端为机器配置的 workdir（没配就是登录用户的家目录）"
	if !d.localUsableFor(p) {
		return remote
	}
	return "本机 " + local + "，" + remote
}

// targetRequiredFor 报告指定身份调用带 target 的工具时是否必须显式传入 target。
func (d *Deps) targetRequiredFor(p mcp.Principal) bool {
	return d.fleetEnabled() && d.defaultTargetFor(p) == ""
}

// schemaWithTargetFor 组装带 target 的工具参数表；当没有可用默认目标时自动把 target 标为必填。
func (d *Deps) schemaWithTargetFor(p mcp.Principal, props map[string]any, required ...string) map[string]any {
	d.withTargetFor(p, props)
	if d.targetRequiredFor(p) {
		req := make([]string, 0, len(required)+1)
		req = append(req, "target")
		req = append(req, required...)
		return schema(props, req...)
	}
	return schema(props, required...)
}

// serversTargetPropFor 生成 servers 工具专用的完整 target 参数，保留所有允许机器的用途说明。
func (d *Deps) serversTargetPropFor(p mcp.Principal) map[string]any {
	if !d.fleetEnabled() {
		return nil
	}
	var lines []string
	for _, h := range d.allowedHosts(p) {
		lines = append(lines, h.Name+"："+h.Desc)
	}
	return map[string]any{
		"type":        "string",
		"enum":        d.allowedTargetNames(p),
		"description": strings.Join(lines, "\n"),
	}
}

// withTarget 在配置了机群时把 target 加进参数表。
func (d *Deps) withTarget(props map[string]any) map[string]any {
	return d.withTargetFor(mcp.Principal{}, props)
}

func (d *Deps) withTargetFor(p mcp.Principal, props map[string]any) map[string]any {
	if tp := d.targetPropFor(p); tp != nil {
		props["target"] = tp
	}
	return props
}

func (d *Deps) withServersTargetFor(p mcp.Principal, props map[string]any) map[string]any {
	if tp := d.serversTargetPropFor(p); tp != nil {
		props["target"] = tp
	}
	return props
}

func (d *Deps) resolveTarget(name string) (targetInfo, error) {
	return d.resolveTargetFor(mcp.Principal{}, name)
}

func (d *Deps) resolveTargetFor(p mcp.Principal, name string) (targetInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		def := d.fleetOrLocal().DefaultTarget()
		if def == "" {
			allowed := d.allowedTargetNames(p)
			if len(allowed) == 0 {
				return targetInfo{}, fmt.Errorf("未指定 target（当前凭据未分配可用机器）")
			}
			return targetInfo{}, fmt.Errorf("未指定 target；可选：%s", strings.Join(allowed, "、"))
		}
		name = def
	}
	h, ok := d.fleetOrLocal().Lookup(name)
	if !ok {
		return targetInfo{}, fmt.Errorf("未知的 target %q；可选：%s", name, strings.Join(d.allowedTargetNames(p), "、"))
	}
	if !p.AllowsTarget(h.Name) {
		allowed := d.allowedTargetNames(p)
		if len(allowed) == 0 {
			return targetInfo{}, fmt.Errorf("当前凭据无权访问 target %q（未分配可用机器）", h.Name)
		}
		return targetInfo{}, fmt.Errorf("当前凭据无权访问 target %q；允许的 target：%s", h.Name, strings.Join(allowed, "、"))
	}
	return targetInfo{name: h.Name, host: h, remote: !h.Local, labeled: d.fleetEnabled()}, nil
}

// fsFor 返回目标机器上的文件操作层与路径守卫。
func (d *Deps) fsFor(t targetInfo) (fleet.FS, *policy.PathGuard) {
	guard := d.Paths.ForTarget(t.name)
	limit := max(d.Cfg.Tools.FS.MaxReadBytes, d.Cfg.Tools.FS.MaxImageBytes, d.Cfg.Tools.FS.MaxImageSourceBytes)
	if !t.remote {
		return fleet.LocalFS{MaxBytes: limit}, guard
	}
	return &fleet.RemoteFS{Runner: d.fleetOrLocal(), Target: t.name, MaxBytes: limit, Timeout: d.Cfg.Tools.Shell.DefaultTimeout}, guard
}

// remoteJoin 把相对路径接到 base 下。~ 开头的路径把 ~ 后面的部分锚定到根，
// 避免 ~/.. 一路穿越到黑名单之外；~ 本身保留给远端 shell 展开。
func remoteJoin(base, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	switch {
	case p == "~":
		return "~"
	case strings.HasPrefix(p, "~/"):
		return anchorHome(p[1:])
	case path.IsAbs(p):
		return path.Clean(p)
	}
	base = strings.TrimSpace(base)
	if base == "" {
		base = "~"
	}
	if base == "~" || strings.HasPrefix(base, "~/") {
		return anchorHome(strings.TrimPrefix(base, "~") + "/" + p)
	}
	return path.Join(base, p)
}

// anchorHome 把 rest 锚定在 ~ 下再 Clean：~/../../etc/shadow 变成 ~/etc/shadow。
func anchorHome(rest string) string {
	cleaned := path.Clean("/" + rest)
	if cleaned == "/" {
		return "~"
	}
	return "~" + cleaned
}

func hasDotDot(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// targetError 给连接失败补上下一步该做什么；其余错误原样返回。
func targetError(target string, err error) string {
	var ce *fleet.ConnectError
	if errors.As(err, &ce) {
		return fmt.Sprintf("[%s] 连不上：%s\n\n%s", target, ce.Detail, connectHint())
	}
	return fmt.Sprintf("[%s] %v", target, err)
}

// remoteStateNames 是下落在 structuredContent 里的写法。
var remoteStateNames = map[fleet.RemoteState]string{
	fleet.RemoteNotStarted: "not_started", fleet.RemoteStopped: "stopped",
	fleet.RemoteRunning: "running", fleet.RemoteUnknown: "unknown",
}

// fateMeta 把远端命令的下落写进 structuredContent，没什么可说的就不写。
func fateMeta(meta map[string]any, f fleet.Fate) {
	if name := remoteStateNames[f.State]; name != "" {
		meta["remote_state"] = name
		if f.PID > 0 {
			meta["remote_pid"] = f.PID
		}
	}
}

// stillRunning 说明远端命令还在跑或可能还在跑，以及重试之前怎么确认。
func stillRunning(target string, f fleet.Fate) string {
	pid := ""
	if f.PID > 0 {
		pid = fmt.Sprintf("（远端进程号 %d）", f.PID)
	}
	msg := fmt.Sprintf("命令还在 [%s] 上运行%s", target, pid)
	if f.State != fleet.RemoteRunning {
		msg = fmt.Sprintf("命令可能还在 [%s] 上运行%s，没能确认：%s", target, pid, f.Detail)
	}
	msg += "。别急着重跑，那样可能执行两遍；先在那台机器上确认"
	if f.PID > 0 {
		msg += fmt.Sprintf("，例如 ps -p %d", f.PID)
	}
	return msg + "。"
}

func connectHint() string {
	return "先用 servers 看它在不在线。"
}

// isConnectError 报告是不是机器连不上或没有响应，这时换个文件再试也没用。
func isConnectError(err error) bool {
	var ce *fleet.ConnectError
	var te *fleet.TimeoutError
	return errors.As(err, &ce) || errors.As(err, &te)
}

func resultHeader(target string, exit int, dur string, workdir string) string {
	if workdir == "" {
		workdir = "-"
	}
	return fmt.Sprintf("[%s] exit=%d · %s · %s", target, exit, dur, workdir)
}

func label(t targetInfo) string {
	if !t.labeled {
		return ""
	}
	return "[" + t.name + "] "
}

// auditTarget 在单机模式下不写 target，保持与 main 的审计格式一致。
func auditTarget(t targetInfo) string {
	if !t.labeled {
		return ""
	}
	return t.name
}

// remoteWorkdir 是远端 shell 和文件工具共用的默认工作目录。
// ~/... 形式也走 anchorHome，保证 cd 和文件工具的基准一致。
func (d *Deps) remoteWorkdir(t targetInfo) string {
	wd := t.host.Workdir
	if wd == "" || wd == "~" {
		return "~"
	}
	if strings.HasPrefix(wd, "~/") {
		return anchorHome(strings.TrimPrefix(wd, "~"))
	}
	return wd
}

// resolveReadPath / resolveWritePath 统一本机与远端的路径解析：
// 本机照旧解析软链接，远端先做字面清理与黑名单匹配，看过状态后再由 checkRealPath 按真实位置查。
func resolveReadPath(d *Deps, t targetInfo, guard *policy.PathGuard, p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("路径不能为空")
	}
	if t.remote {
		return resolveRemotePath(d, t, guard, p, false)
	}
	return guard.CheckRead(p)
}

func resolveWritePath(d *Deps, t targetInfo, guard *policy.PathGuard, p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("路径不能为空")
	}
	if t.remote {
		return resolveRemotePath(d, t, guard, p, true)
	}
	return guard.CheckWrite(p)
}

// checkRealPath 拿 Stat 查到的真实位置再比一次黑名单。远端的软链、~ 和相对路径只有到了那边才知道
// 落在哪，只看写法挡不住 notes.txt -> ~/.ssh/id_rsa。本机在 resolve*Path 里已经解开过。
func checkRealPath(t targetInfo, guard *policy.PathGuard, st fleet.FileInfo, write bool) error {
	if !t.remote || st.RealPath == "" {
		return nil
	}
	check := guard.CheckReadLiteral
	if write {
		check = guard.CheckWriteLiteral
	}
	_, err := check(st.RealPath)
	return err
}

// resolveEntryPath 返回 p 这个名字本身的路径：上级目录解开软链，最后一级保留原样。
// 删除和改名动的是名字，p 是软链时不能落到它指向的文件上。abs 是 resolveWritePath 的结果，
// 那里已经按解开后的路径查过黑名单，这里再查一遍名字本身的。
func resolveEntryPath(t targetInfo, guard *policy.PathGuard, p, abs string) (string, error) {
	if t.remote {
		return abs, nil // 远端路径本来就没解开过
	}
	p = strings.TrimRight(p, "/")
	dir, base := ".", p
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		dir, base = p[:i+1], p[i+1:]
	}
	if base == "" || base == "." || base == ".." || p == "~" {
		return abs, nil
	}
	dir, err := guard.Resolve(dir)
	if err != nil {
		return "", err
	}
	return guard.CheckWriteLiteral(path.Join(dir, base))
}

func resolveRemotePath(d *Deps, t targetInfo, guard *policy.PathGuard, p string, write bool) (string, error) {
	joined := remoteJoin(d.remoteWorkdir(t), p)
	var resolved string
	var err error
	if write {
		resolved, err = guard.CheckWriteLiteral(joined)
	} else {
		resolved, err = guard.CheckReadLiteral(joined)
	}
	if err != nil {
		return "", err
	}
	// 原始路径带 .. 时，Clean 之后再匹配一次，防止折叠后绕过黑名单。
	if hasDotDot(p) {
		if write {
			_, err = guard.CheckWriteLiteral(path.Clean(resolved))
		} else {
			_, err = guard.CheckReadLiteral(path.Clean(resolved))
		}
		if err != nil {
			return "", err
		}
	}
	return resolved, nil
}
