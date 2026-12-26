package policy

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"mvdan.cc/sh/v3/syntax"
)

// optSpec 描述一个命令自己的选项：哪些带值、哪些不带。剥前缀命令、找容器里的命令时
// 都靠它跳过选项连同选项的值，否则 sudo -u root rm 里的 root 会被当成命令名。
//
// 新增前缀命令只在 wrapperSpecs 里加一行；不在表里的选项一律算"不认识"，
// 由 wrapper-unknown-option 规则要求确认，所以宁可漏写也不要乱写。
type optSpec struct {
	flags    string          // 不带值的短选项
	values   string          // 带值的短选项，值紧贴（-uroot）或是下一个词
	attached string          // 值只能紧贴的短选项（xargs -i{}），不吃下一个词
	long     map[string]bool // 不带值，或值只能写成 --name=value 的长选项
	longVals map[string]bool // 带值的长选项，值用 = 连接或是下一个词
	digits   bool            // 认 -10、--5 这种数字写法（nice）
	dash     bool            // 单独的 - 也是选项（env）
	assigns  bool            // 命令之前可以有 NAME=值
	operands int             // 选项之后、命令之前的位置参数个数（timeout 的时长）
	script   string          // 值本身是一段命令行的选项（env -S）
	tail     bool            // 位置参数之后可以写 -c 脚本（flock 文件 -c 脚本）
	shell    bool            // 剩下的词拼起来交给 sh -c（watch）
}

// wrapperSpecs 是前缀命令：它们不改变"真正要执行什么"，判定风险时应剥掉。
var wrapperSpecs = map[string]optSpec{
	"sudo": {flags: "ABbEeHiKklnPSsVvN", values: "CDghpRrTtUuac", assigns: true,
		long: set(`askpass background bell edit help list login no-update non-interactive preserve-env
			preserve-groups remove-timestamp reset-timestamp set-home shell stdin validate version`),
		longVals: set(`auth-type chdir chroot close-from command-timeout group host login-class
			other-user prompt role type user`)},
	"doas":      {flags: "Lns", values: "aCu"},
	"nohup":     {long: set(`help version`)},
	"setsid":    {flags: "cfwhV", long: set(`ctty fork wait help version`)},
	"stdbuf":    {values: "ioe", long: set(`help version`), longVals: set(`input output error`)},
	"nice":      {values: "n", digits: true, long: set(`help version`), longVals: set(`adjustment`)},
	"ionice":    {flags: "thV", values: "cnpPu", long: set(`ignore help version`), longVals: set(`class classdata pid pgid uid`)},
	"time":      {flags: "apqvV", values: "fo", long: set(`append portability quiet verbose version help`), longVals: set(`format output`)},
	"timeout":   {flags: "fpv", values: "ks", operands: 1, long: set(`foreground preserve-status verbose help version`), longVals: set(`kill-after signal`)},
	"eatmydata": {},
	"command":   {flags: "pvV"},
	"builtin":   {},
	"exec":      {flags: "cl", values: "a"},
	"env": {flags: "i0v", values: "uCSa", dash: true, assigns: true, script: "S",
		long: set(`ignore-environment null debug list-signal-handling block-signal default-signal
			ignore-signal help version`),
		longVals: set(`unset chdir split-string argv0`)},
	"xargs": {flags: "0oprtx", values: "aEdILnPs", attached: "eil",
		long: set(`null open-tty interactive no-run-if-empty verbose exit show-limits
			eof replace max-lines help version`),
		longVals: set(`arg-file delimiter max-args max-procs max-chars process-slot-var`)},
	"flock": {flags: "sxenuoFhV", values: "wE", operands: 1, tail: true,
		long:     set(`shared exclusive nonblock nb unlock close no-fork verbose help version`),
		longVals: set(`timeout wait conflict-exit-code`)},
	"watch": {flags: "bcegprtwxhv", values: "nq", attached: "d", shell: true,
		long: set(`beep color no-color differences errexit chgexit precise no-rerun no-title no-wrap
			no-linewrap exec help version`),
		longVals: set(`interval equexit shotsdir`)},
	"busybox": {flags: "s", long: set(`help install list list-full`)},
	"toybox":  {long: set(`help version`)},
	// runuser -u 用户 [--] 命令；不带 -u 时用法同 su，-c 的内容由 suScript 取。
	"runuser": suSpec,
}

// suSpec 是 su 的选项。su 本身不是前缀命令，要执行的内容在 -c 里。
var suSpec = optSpec{flags: "flmpPhV", values: "cgGsuw", dash: true,
	long: set(`fast login preserve-environment pty help version`),
	longVals: set(`command session-command group supp-group shell user
		whitelist-environment`)}

// sshSpec 是 ssh 的选项，1 和 2 是早年的协议版本。
var sshSpec = optSpec{flags: "1246AaCfGgKkMNnqsTtVvXxYy", values: "BbcDEeFIiJLlmOoPpQRSWw"}

var sshpassSpec = optSpec{flags: "evVh", values: "fdpP"}

// 容器和 chroot 里的命令：先跳过这些选项，才轮到容器名（新根目录）和真正的命令。
var (
	chrootSpec = optSpec{operands: 1, long: set(`skip-chdir help version`), longVals: set(`userspec groups`)}
	dockerSpec = optSpec{flags: "Dv", values: "cHl", long: set(`debug tls tlsverify version help`),
		longVals: set(`config context host log-level tlscacert tlscert tlskey`)}
	composeSpec = optSpec{values: "fp", long: set(`all-resources compatibility dry-run help version verbose`),
		longVals: set(`ansi env-file file parallel profile progress project-directory project-name`)}
	containerExecSpec = optSpec{flags: "ditTl", values: "euw", operands: 1,
		long:     set(`detach interactive latest no-TTY no-tty privileged tty help`),
		longVals: set(`detach-keys env env-file index preserve-fds user workdir`)}
	// docker / podman run、create：两家的选项都收，漏写的会要求确认。
	containerRunSpec = optSpec{flags: "ditPqT", values: "aceghlmnpuvw", operands: 1,
		long: set(`detach disable-content-trust env-host help http-proxy init interactive no-healthcheck
			no-hostname no-hosts no-TTY no-tty oom-kill-disable passwd privileged publish-all quiet
			read-only read-only-tmpfs replace rm rmi rootfs sig-proxy tls-verify tty unsetenv-all
			use-api-socket
			build no-deps quiet-build quiet-pull remove-orphans service-ports use-aliases`),
		longVals: set(`add-host annotation arch attach authfile blkio-weight blkio-weight-device cap-add
			cap-drop cgroup-conf cgroup-parent cgroupns cgroups chrootdirs cidfile conmon-pidfile
			cpu-count cpu-percent cpu-period cpu-quota cpu-rt-period cpu-rt-runtime cpu-shares cpus
			cpuset-cpus cpuset-mems creds decryption-key detach-keys device device-cgroup-rule
			device-read-bps device-read-iops device-write-bps device-write-iops dns dns-opt dns-option
			dns-search domainname entrypoint env env-file env-from-file expose gidmap gpus group-add
			group-entry health-cmd health-interval health-on-failure health-retries
			health-start-interval health-start-period health-timeout hostname hostuser image-volume
			init-ctr init-path io-maxbandwidth io-maxiops ip ip6 ipc isolation kernel-memory label
			label-file link link-local-ip log-driver log-opt mac-address memory memory-reservation
			memory-swap memory-swappiness mount name net net-alias network network-alias
			oom-score-adj os passwd-entry personality pid pidfile pids-limit platform pod pod-id-file
			preserve-fd preserve-fds publish pull requires restart retry retry-delay runtime sdnotify
			seccomp-policy secret security-opt shm-size shm-size-systemd stop-signal stop-timeout
			storage-opt subgidname subuidname sysctl systemd timeout tmpfs tz uidmap ulimit umask
			unsetenv user userns uts variant volume volume-driver volumes-from workdir`)}
)

var numericOpt = regexp.MustCompile(`^-[-+]?[0-9]+$`)

// skipped 是跳过一个命令自己的选项之后的结果。
type skipped struct {
	next    int    // 第一个不属于它自己的词的下标
	unknown string // 遇到的第一个不认识的选项
	script  int    // script 选项的值（env -S）是第几个词，0 表示没有
	inline  string // 值紧贴着选项写（-S脚本、--split-string=脚本）时，选项本身占的前缀
	entry   int    // --entrypoint 的值是第几个词，0 表示没有
	entryAt string // --entrypoint=值 写法里值之前的部分
}

// skip 跳过 argv[0] 自己的选项、赋值和位置参数。
func (s optSpec) skip(argv []string) skipped {
	var r skipped
	i := 1
	// value 处理一个带值的选项：attached 是紧贴的值，没有就吃掉下一个词。
	value := func(name, attached string, has bool) {
		at, prefix := i, strings.TrimSuffix(argv[i], attached)
		if !has {
			if i+1 >= len(argv) {
				return
			}
			i++
			at, prefix = i, ""
		}
		switch {
		case s.script != "" && (name == s.script || name == "split-string"):
			r.script, r.inline = at, prefix
		case name == "entrypoint":
			r.entry, r.entryAt = at, prefix
		}
	}
	unknown := func(a string) {
		if r.unknown == "" {
			r.unknown = a
		}
	}
	end := false
	for ; i < len(argv); i++ {
		a := argv[i]
		if s.assigns && !strings.HasPrefix(a, "-") && strings.IndexByte(a, '=') > 0 {
			continue
		}
		if end || !strings.HasPrefix(a, "-") || (a == "-" && !s.dash) {
			break
		}
		switch {
		case a == "-":
		case a == "--":
			end = true
		case s.digits && numericOpt.MatchString(a):
		case strings.HasPrefix(a, "--"):
			name, val, has := strings.Cut(a[2:], "=")
			if s.longVals[name] {
				value(name, val, has)
			} else if !s.long[name] {
				unknown(a)
			}
		default:
		cluster:
			for j := 1; j < len(a); j++ {
				ch := a[j : j+1]
				switch {
				case strings.Contains(s.values, ch):
					value(ch, a[j+1:], j+1 < len(a))
					break cluster
				case strings.Contains(s.attached, ch):
					break cluster
				case !strings.Contains(s.flags, ch):
					unknown(a)
					break cluster
				}
			}
		}
	}
	r.next = min(i+s.operands, len(argv))
	return r
}

// peel 剥掉命令前面的 sudo/nice/env 之类，算出实际执行的 argv（总是原 argv 的后缀）。
// 每剥一层至少少一个词，套多少层都会停。
func (c *Cmd) peel() {
	at := 0 // 已经剥掉几个词
	for len(c.Argv)-at > 1 {
		argv, embeds := c.Argv[at:], c.embeds[at:]
		name := baseName(argv[0])
		spec, ok := wrapperSpecs[name]
		if !ok {
			break
		}
		r := spec.skip(argv)
		if r.unknown != "" && c.unknownOpt == "" {
			c.unknownOpt = name + " " + r.unknown
		}
		if spec.shell {
			if r.next < len(argv) {
				c.scripts = append(c.scripts, strings.Join(embeds[r.next:], " "))
			}
			break
		}
		at += r.next
		if r.script > 0 {
			// env -S 把值拆成词，后面再接上剩余的参数。
			c.scripts = append(c.scripts, strings.TrimPrefix(embeds[r.script], r.inline)+" "+quoteArgs(c.Argv[at:]))
		}
		if spec.tail && len(c.Argv)-at > 1 && in(c.Argv[at], "-c", "--command") {
			c.scripts = append(c.scripts, c.embeds[at+1])
			at = len(c.Argv)
		}
	}
	c.effArgv, c.effUnres, c.effGlobs = c.Argv[at:], c.Unresolved[at:], c.Globs[at:]
}

// innerCmds 取出 c 直接拉起的内层命令：find -exec 后面的、sshpass 后面的、容器和 chroot 里的，
// 以及 xargs 接上看得出来的参数之后的样子。
func (c *Cmd) innerCmds() []*Cmd {
	argv, _ := c.Effective()
	out := c.xargsCmds()
	switch c.Name() {
	case "find":
		for i := 1; i < len(argv); i++ {
			if !isFindExec(argv[i]) {
				continue
			}
			from := i + 1
			for i = from; i < len(argv) && argv[i] != ";" && (argv[i] != "+" || argv[i-1] != "{}"); i++ {
			}
			if from < i {
				out = append(out, c.sub(from, i))
			}
		}
	case "sshpass":
		if r := sshpassSpec.skip(argv); r.next < len(argv) {
			out = append(out, c.sub(r.next, len(argv)))
		}
	default:
		if inner := c.containerCmd(); inner != nil {
			out = append(out, inner)
		}
	}
	return out
}

// xargsCmds 把 xargs 的标准输入接到它要执行的命令上：写死的输入直接当参数，
// 前面是 find 的，等于 find -exec。看不出输入是什么时返回空。
func (c *Cmd) xargsCmds() []*Cmd {
	own := c.Argv[:len(c.Argv)-len(c.effArgv)]
	at := slices.IndexFunc(own, func(a string) bool { return baseName(a) == "xargs" })
	if at < 0 || len(c.effArgv) == 0 {
		return nil
	}
	repl := xargsReplace(own[at+1:])
	var words []string
	switch {
	case c.source != nil:
		words = []string{"{}"}
	case repl != "": // -I 一行算一个
		words = strings.FieldsFunc(c.stdin, func(r rune) bool { return r == '\n' || r == 0 })
	default:
		words = strings.FieldsFunc(c.stdin, func(r rune) bool { return unicode.IsSpace(r) || r == 0 })
	}
	if len(words) == 0 {
		return nil
	}
	words = words[:min(len(words), maxBraceWords)]
	k := c.sub(0, 0)
	add := func(text string, unres, glob bool) {
		k.Argv, k.embeds = append(k.Argv, text), append(k.embeds, text)
		k.Unresolved, k.Globs = append(k.Unresolved, unres), append(k.Globs, glob)
	}
	addWord := func(pattern, w string) {
		w = strings.ReplaceAll(pattern, cmp.Or(repl, pattern), strings.Trim(strings.TrimSpace(w), `"'`))
		unres := false
		for name := range c.unknown {
			unres = unres || strings.Contains(w, "${"+name+"}")
		}
		add(w, unres, strings.ContainsAny(w, "*?["))
	}
	if c.source != nil {
		for i, a := range c.source.effArgv {
			add(a, c.source.effUnres[i], c.source.effGlobs[i])
		}
		add("-exec", false, false)
		k.sourceNarrowed = c.sourceNarrowed
	}
	for i, a := range c.effArgv {
		if repl == "" || !strings.Contains(a, repl) {
			add(a, c.effUnres[i], c.effGlobs[i])
			k.embeds[len(k.embeds)-1] = c.effEmbeds()[i]
			continue
		}
		for _, w := range words {
			addWord(a, w)
		}
	}
	if repl == "" {
		for _, w := range words {
			addWord("{}", w)
		}
	}
	if c.source != nil {
		add(";", false, false)
	}
	k.Text = strings.Join(k.Argv, " ")
	return []*Cmd{newCmd(k)}
}

// xargsReplace 从 xargs 自己的选项里找出 -I / -i / --replace 指定的占位符，没有就是空串。
func xargsReplace(opts []string) string {
	for i, a := range opts {
		if long, val, _ := strings.Cut(a, "="); long == "--replace" {
			return cmp.Or(val, "{}")
		}
		if strings.HasPrefix(a, "--") || !strings.HasPrefix(a, "-") {
			continue
		}
		if at := strings.IndexAny(a, "Ii"); at > 0 {
			switch rest := a[at+1:]; {
			case rest != "":
				return rest
			case a[at] == 'i':
				return "{}"
			case i+1 < len(opts):
				return opts[i+1]
			}
		}
	}
	return ""
}

func isFindExec(a string) bool { return in(a, "-exec", "-execdir", "-ok", "-okdir") }

// sub 用 c 剥掉前缀命令之后的第 from 到 to 个词（不含 to）建一条内层命令，在同一台机器上执行。
func (c *Cmd) sub(from, to int) *Cmd {
	k := &Cmd{
		Argv:       slices.Clone(c.effArgv[from:to]),
		Unresolved: slices.Clone(c.effUnres[from:to]),
		Globs:      slices.Clone(c.effGlobs[from:to]),
		embeds:     slices.Clone(c.effEmbeds()[from:to]),
		unknown:    c.unknown, Depth: c.Depth + 1, Foreign: c.Foreign, local: c.local, dirs: c.dirs, env: c.env,
	}
	k.Text = strings.Join(k.Argv, " ")
	return newCmd(k)
}

// containerCmd 取出 docker exec、docker run、chroot 之类要执行的内层命令，没有就返回 nil。
func (c *Cmd) containerCmd() *Cmd {
	argv, unres := c.Effective()
	if len(argv) < 2 {
		return nil
	}
	var r skipped
	entry, entryAt := 0, "" // --entrypoint 指定的程序，镜像名后面的词都是它的参数
	switch name := baseName(argv[0]); name {
	case "chroot":
		r = chrootSpec.skip(argv)
	case "docker", "podman", "nerdctl", "docker-compose":
		at := 0
		// step 把 at 移到下一个子命令；子命令之前有不认识的选项时，后面又出现 exec 就算看不准。
		step := func(s optSpec) string {
			g := s.skip(argv[at:])
			at += g.next
			if g.unknown != "" && r.unknown == "" {
				r.unknown = g.unknown
			}
			if at < len(argv) {
				return argv[at]
			}
			return ""
		}
		verb := ""
		if name == "docker-compose" {
			verb = step(composeSpec)
		} else if verb = step(dockerSpec); verb == "compose" {
			verb = step(composeSpec)
		} else if verb == "container" {
			verb = step(optSpec{})
		}
		var e skipped
		switch verb {
		case "exec":
			e = containerExecSpec.skip(argv[at:])
		case "run", "create":
			e = containerRunSpec.skip(argv[at:])
			if e.entry > 0 {
				entry = at + e.entry
				entryAt = e.entryAt
			}
		default:
			if r.unknown != "" && (in("exec", argv[at:]...) || in("run", argv[at:]...)) && c.unknownOpt == "" {
				c.unknownOpt = name + " " + r.unknown
			}
			return nil
		}
		r.next = at + e.next
		if r.unknown == "" {
			r.unknown = e.unknown
		}
	default:
		return nil
	}
	if r.unknown != "" && c.unknownOpt == "" {
		c.unknownOpt = baseName(argv[0]) + " " + r.unknown
	}
	inner := &Cmd{Depth: c.Depth + 1, Foreign: true, unknown: c.unknown}
	take := func(i int, prefix string) {
		inner.Argv = append(inner.Argv, strings.TrimPrefix(argv[i], prefix))
		inner.embeds = append(inner.embeds, strings.TrimPrefix(c.effEmbeds()[i], prefix))
		inner.Unresolved = append(inner.Unresolved, unres[i])
		inner.Globs = append(inner.Globs, c.effGlobs[i])
	}
	if entry > 0 {
		take(entry, entryAt)
	}
	for i := r.next; i < len(argv); i++ {
		take(i, "")
	}
	if len(inner.Argv) == 0 {
		return nil
	}
	inner.Text = strings.Join(inner.Argv, " ")
	return newCmd(inner)
}

// suScript 取出 su / runuser 的 -c 内容。su 的选项可以写在用户名后面，所以逐个词找。
func suScript(argv []string) (string, bool) {
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		next := func(attached string, has bool) (string, bool) {
			if has {
				return attached, true
			}
			if i+1 < len(argv) {
				return argv[i+1], true
			}
			return "", false
		}
		if strings.HasPrefix(a, "--") {
			name, val, has := strings.Cut(a[2:], "=")
			if in(name, "command", "session-command") {
				return next(val, has)
			}
			if suSpec.longVals[name] && !has {
				i++
			}
			continue
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		for j := 1; j < len(a); j++ {
			if a[j] == 'c' {
				return next(a[j+1:], j+1 < len(a))
			}
			if strings.IndexByte(suSpec.values, a[j]) >= 0 {
				if j+1 == len(a) {
					i++
				}
				break
			}
		}
	}
	return "", false
}

// quoteArgs 把 argv 拼回一段 shell 文本，每个词都加引号保持原样。
func quoteArgs(argv []string) string {
	out := make([]string, 0, len(argv))
	for _, a := range argv {
		q, err := syntax.Quote(a, syntax.LangBash)
		if err != nil {
			q = "''" // 含 NUL 的词进不了真正的 argv
		}
		out = append(out, q)
	}
	return strings.Join(out, " ")
}
