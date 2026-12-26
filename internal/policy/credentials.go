package policy

import (
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/noir017/runabout/internal/globmatch"
)

// contentUse 说明一个命令会拿参数里的文件做什么，凭据规则按它决定拦不拦。
type contentUse int

const (
	useUnknown contentUse = iota // 不在表里：说不准，碰到凭据就要求确认
	useReads                     // 读出内容，或搬到别处之后就能读
	useWrites                    // 只写、只删，不输出内容：只受 deny_paths 约束
	useNone                      // 只看名字和属性，或者只是拿去用（ssh、git）：不管
)

// contentUses 列出知道底细的命令。名单是反过来的：没列到的命令碰到凭据路径也要确认，
// 所以这里漏写只会多问一句，不会漏拦。
var contentUses = func() map[string]contentUse {
	m := map[string]contentUse{}
	for use, names := range map[contentUse]string{
		useReads: `cat bat less more head tail nl tac rev base64 base32 xxd od hexdump strings openssl gpg
			cp scp rsync mv ln install tar bsdtar zip 7z 7za curl wget python python3 perl ruby node jq yq
			awk gawk mawk sed grep egrep fgrep zgrep rg ag ack sort uniq cut paste join comm diff cmp fold
			fmt column split dd vi vim nvim view nano emacs ed zcat bzcat xzcat`,
		useWrites: `rm unlink shred truncate tee touch`,
		useNone: `ls dir vdir tree stat test [ echo printf cd pushd popd dirname basename realpath readlink
			du df file wc which type command true false : pwd lsof fuser lsattr getfacl cksum sum
			md5sum sha1sum sha224sum sha256sum sha384sum sha512sum b2sum
			mkdir rmdir chmod chown chgrp chattr setfacl chcon restorecon mktemp
			ssh ssh-add ssh-keygen ssh-copy-id ssh-keyscan sftp mosh autossh sshfs
			git kubectl helm ansible ansible-playbook docker podman nerdctl docker-compose systemctl`,
	} {
		for _, n := range strings.Fields(names) {
			m[n] = use
		}
	}
	return m
}()

// useOption 认出值不会被读出来的长选项：把密钥、配置拿去用的（--private-key、--kubeconfig），
// 或只是文件名规则的（--exclude）。
var useOption = regexp.MustCompile(`(?i)key|identity|kubeconfig|cert|config|cred|netrc|^(exclude|include|filter|rsh)`)

// pathWord 是一个可能是路径的词。glob 表示里面有没加引号的通配符。
type pathWord struct {
	text string
	glob bool
}

// maxPathLen 之上的词不可能是路径（代码、长文本），不必去比。
const maxPathLen = 4096

// matchReadCredentials 是 read-credentials 规则：凭据文件的内容不能不经确认就进对话，
// deny_paths 里的文件不能碰。
func matchReadCredentials(c *Cmd, g *ShellGuard) (Action, string) {
	// 重定向读入与命令名无关，一律检查。
	for _, r := range c.Redirects {
		if r.Op != "<" && r.Op != "<>" {
			continue
		}
		if act, why := g.protected(c, pathWord{r.Target, r.Glob}); act != ActionAllow {
			return act, "重定向读取 " + why
		}
	}
	name := c.Name()
	if name == "ps" && psShowsEnviron(c.Args()) {
		return ActionConfirm, "ps 的 e 选项会显示进程的环境变量，里面常有令牌（要看全部进程用 ps -e 或 ps aux）"
	}
	use := contentUses[name]
	if name == "find" {
		use = findUse(c)
	}
	if use == useNone {
		return ActionAllow, ""
	}
	tree := readsTree(c, name)
	worst, detail := ActionAllow, ""
	words, dest := operandPaths(c, name)
	if tree && len(words) < 2 && in(name, "rg", "ag", "ack", "grep", "egrep", "fgrep", "zgrep") {
		words = append(words, pathWord{text: "."}) // 不写目录就是搜当前目录
	}
	for i, w := range words {
		// 复制、移动的最后一个操作数是目的地：目录本身不会被读出来。
		isDest := i == dest
		act, why := g.denied(c, w, tree && !isDest)
		if act == ActionDeny && use == useUnknown {
			act = ActionConfirm // 不认识的命令，说不准会不会读
		}
		writeOnly := use == useWrites || isDest && in(name, "mv", "ln", "install")
		if act == ActionAllow && !writeOnly {
			act, why = g.secret(c, w, tree && !isDest)
		}
		if act.severity() > worst.severity() {
			worst, detail = act, "涉及 "+why
		}
	}
	return worst, detail
}

// protected 判断单个文件 w 是不是受保护的：deny_paths 拒绝，凭据要求确认。
func (g *ShellGuard) protected(c *Cmd, w pathWord) (Action, string) {
	if act, why := g.denied(c, w, false); act != ActionAllow {
		return act, why
	}
	return g.secret(c, w, false)
}

// denied 判断 w 会不会碰到 deny_paths：碰到就拒绝，说不准的要求确认。
// tree 表示命令会把目录整个读一遍，此时目录参数也算。
func (g *ShellGuard) denied(c *Cmd, w pathWord, tree bool) (Action, string) {
	sure, why := g.touches(c, w, tree, g.denyPaths, g.denyDirs)
	switch {
	case sure:
		return ActionDeny, why
	case why != "":
		return ActionConfirm, why
	}
	return ActionAllow, ""
}

// secret 判断 w 会不会碰到凭据文件（read_deny_paths），会或可能会都要求确认。
func (g *ShellGuard) secret(c *Cmd, w pathWord, tree bool) (Action, string) {
	if _, why := g.touches(c, w, tree, g.secretPaths, g.secretDirs); why != "" {
		return ActionConfirm, why
	}
	return ActionAllow, ""
}

// touches 拿 w 可能指向的各个路径去比一组规则。why 为空表示没碰到；
// sure 为 false 表示通配或目录展开后才知道有没有真的碰到。
func (g *ShellGuard) touches(c *Cmd, w pathWord, tree bool, pats, dirs []string) (sure bool, why string) {
	if len(pats) == 0 || w.text == "" || len(w.text) > maxPathLen || strings.Contains(w.text, "\n") {
		return false, ""
	}
	for _, p := range g.candidates(c, w) {
		clean := cleanTarget(p.text, g.home)
		for _, pat := range pats {
			whole, isWhole := strings.CutSuffix(pat, "/**")
			// 公钥本来就是给人看的；整个目录都受保护的不在此列。
			if !isWhole && strings.HasSuffix(clean, ".pub") {
				continue
			}
			if globmatch.Match(pat, clean) || globmatch.Match(pat, p.text) ||
				tree && isWhole && globmatch.Match(whole, clean) {
				return true, w.text + "（命中 " + pat + "）"
			}
			if why == "" && p.glob && globmatch.Overlaps(pat, clean) {
				why = w.text + "（通配展开后可能命中 " + pat + "）"
			}
		}
		if !tree || why != "" {
			continue
		}
		for _, dir := range dirs {
			if globmatch.Match(dir, clean) || p.glob && globmatch.Overlaps(dir, clean) {
				why = w.text + "（会读整个 " + dir + "，里面可能有凭据）"
				break
			}
		}
	}
	return false, why
}

// candidates 列出一个词实际可能指向的路径：原文、接上工作目录和脚本里 cd 过的目录、
// 以及本机执行时软链接的真实位置。
func (g *ShellGuard) candidates(c *Cmd, w pathWord) []pathWord {
	out := []pathWord{w}
	if !strings.HasPrefix(w.text, "/") && !strings.HasPrefix(w.text, "~") {
		for _, d := range c.dirs {
			out = append(out, d.join(w))
		}
	}
	// scp / rsync 的 主机:路径：路径部分是远端的，不必接本机的工作目录。
	if in(c.Name(), "scp", "rsync") {
		if host, p, ok := strings.Cut(w.text, ":"); ok && host != "" && !strings.Contains(host, "/") {
			out = append(out, pathWord{strings.TrimPrefix(p, ":"), w.glob})
		}
	}
	if !c.local {
		return out
	}
	for _, p := range out {
		abs := ExpandHome(p.text, g.home)
		if p.glob || !filepath.IsAbs(abs) {
			continue
		}
		if real := resolveSymlinks(abs); real != filepath.Clean(abs) {
			out = append(out, pathWord{text: real})
		}
	}
	return out
}

// join 把相对路径接到目录 d 下。
func (d pathWord) join(rel pathWord) pathWord {
	if d.text == "" || strings.HasPrefix(rel.text, "/") || strings.HasPrefix(rel.text, "~") {
		return rel
	}
	return pathWord{text: path.Join(d.text, rel.text), glob: d.glob || rel.glob}
}

// operandPaths 取出命令参数里可能是文件的词：操作对象，以及紧贴在选项后面的值。
// dest 是目的地操作数在结果里的下标，没有就是 -1。
func operandPaths(c *Cmd, name string) (words []pathWord, dest int) {
	argv, _ := c.Effective()
	dest = -1
	operands, end := 0, false
	skipNext := false
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if skipNext {
			skipNext = false
			continue
		}
		w := pathWord{a, c.effGlobs[i]}
		if name == "dd" {
			if v, ok := strings.CutPrefix(a, "if="); ok {
				words = append(words, pathWord{v, w.glob})
			}
			continue
		}
		if end || a == "-" || !strings.HasPrefix(a, "-") {
			words = append(words, w)
			dest = len(words) - 1
			operands++
			continue
		}
		if a == "--" {
			end = true
			continue
		}
		if opt, isLong := strings.CutPrefix(a, "--"); isLong {
			opt, val, attached := strings.Cut(opt, "=")
			if useOption.MatchString(opt) {
				skipNext = !attached
			} else if attached {
				words = append(words, pathWord{val, w.glob})
			}
			continue
		}
		if name == "scp" && in(a, "-i", "-F") || name == "rsync" && strings.HasSuffix(a, "e") {
			skipNext = true // 用哪把密钥、哪份 ssh 配置；rsync -ave "ssh -i 密钥"
			continue
		}
		// 短选项紧贴的值只认看得出是路径的：-f/etc/shadow。
		if at := strings.IndexAny(a, "/~"); at > 1 {
			words = append(words, pathWord{a[at:], w.glob})
		}
	}
	if operands < 2 || !in(name, "cp", "scp", "rsync", "mv", "ln", "install") ||
		c.HasFlag('t', "target-directory") && name != "rsync" {
		dest = -1
	}
	return words, dest
}

// readsTree 报告命令会不会把目录参数里的文件整个读（搬、删）一遍。
func readsTree(c *Cmd, name string) bool {
	switch name {
	case "rg", "ag", "ack", "mv", "ln", "7z", "7za", "find":
		return true // find 走到这里说明带了会读内容的 -exec
	case "grep", "egrep", "fgrep", "zgrep":
		return c.HasFlag('r', "recursive") || c.HasFlag('R', "dereference-recursive")
	case "cp", "scp", "rsync", "rm":
		return c.HasFlag('r', "recursive") || c.HasFlag('R') || c.HasFlag('a', "archive")
	case "zip", "diff":
		return c.HasFlag('r', "recurse-paths", "recursive")
	case "tar", "bsdtar":
		// 只有打包才读；解包、列表时目录参数是目的地。
		args := c.Args()
		return c.HasFlag('c', "create") || c.HasFlag('r', "append") || c.HasFlag('u', "update") ||
			len(args) > 0 && !strings.HasPrefix(args[0], "-") && strings.ContainsAny(args[0], "cru")
	}
	return false
}

// psShowsEnviron 报告 ps 有没有带 BSD 写法（不带横线）的 e。-u deploy 里的 deploy 是值，不是选项。
func psShowsEnviron(args []string) bool {
	for i, a := range args {
		first := i == 0 && psFlags.MatchString(a)
		alone := in(a, "e", "ew", "eww", "ewww") && !(i > 0 && in(args[i-1], "-u", "-U", "-C", "-g", "-G", "-t", "-o"))
		if first && strings.Contains(a, "e") || alone {
			return true
		}
	}
	return false
}

// psFlags 是 ps 连写的 BSD 选项。
var psFlags = regexp.MustCompile(`^[aAcefghjlLmnNorStTuvwxXZ]+$`)

// findUse 看 find 有没有带会读内容的 -exec；没带就只是列文件名。
func findUse(c *Cmd) contentUse {
	args := c.Args()
	for i, a := range args {
		if !isFindExec(a) || i+1 >= len(args) {
			continue
		}
		if use := contentUses[baseName(args[i+1])]; use == useReads || use == useUnknown {
			return useReads
		}
	}
	return useNone
}

// protectedDirs 从规则推出专门放受保护文件的目录：**/.ssh/id_* 是 **/.ssh，
// /srv/keys/** 是 /srv/keys。/etc、家目录这种只夹着个别凭据的大目录不算，
// 否则 grep -r xxx /etc 也要确认。
func protectedDirs(pats []string, home string) []string {
	var out []string
	for _, p := range pats {
		dir, whole := strings.CutSuffix(p, "/**")
		if !whole {
			dir = path.Dir(p)
		}
		if in(dir, "", ".", "/", "**", "~", "/etc", home) || slices.Contains(out, dir) {
			continue
		}
		out = append(out, dir)
	}
	return out
}
