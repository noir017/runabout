package policy

import (
	"regexp"
	"slices"
	"strings"
)

// pipeInterpreters 是"标准输入里来的内容可能被当成代码执行"的解释器。
var pipeInterpreters = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ash": true,
	"python": true, "python3": true, "perl": true, "ruby": true, "node": true, "php": true,
}

// readsCodeFromStdin 判断管道里的这个解释器会不会把标准输入当代码执行。
//
// curl … | python3 -c "…" 这类写法里，代码在参数里，管道进来的只是数据，不该拦；
// curl … | bash、| python3 -、| node 才是真正的"下载即执行"。代码参数或脚本路径
// 含变量/命令替换（如 python3 -c "$(cat)"）、经 xargs 转手、带交互模式时，
// 一律按"会执行"处理。代码虽在参数里、却把标准输入拿去执行的（exec(sys.stdin.read())
// 之类），见 argsRunStdin。
func readsCodeFromStdin(c *Cmd) bool {
	argv, unres := c.Effective()
	if len(argv) == 0 {
		return false
	}
	// xargs 会把标准输入拼进参数（-I{} 甚至能拼进代码位置），参数判断不可信。
	for _, a := range c.Argv[:len(c.Argv)-len(argv)] {
		if baseName(a) == "xargs" {
			return true
		}
	}
	args, aunres := argv[1:], unres[1:]
	name := baseName(argv[0])
	var reads, loop bool
	switch name {
	case "sh", "bash", "zsh", "dash", "ksh", "ash":
		reads = shellReadsStdin(args, aunres)
	case "python", "python3":
		reads = pythonReadsStdin(args, aunres)
	case "node":
		reads = nodeReadsStdin(args, aunres)
	case "perl", "ruby":
		reads, loop = perlRubyReadsStdin(name, args, aunres)
	case "php":
		reads = phpReadsStdin(args, aunres)
	default:
		return false
	}
	return reads || argsRunStdin(name, args, loop)
}

// fetchers 是从网上取内容的命令。
var fetchers = []string{"curl", "wget", "fetch", "aria2c", "http", "httpie"}

// runsPipedCode 报告管道里的 c 会不会把标准输入当代码执行，包括隔着 ssh、docker exec
// 或 ( … ) 才轮到的解释器。
func (c *Cmd) runsPipedCode(home string) bool {
	if pipeInterpreters[c.Name()] && readsCodeFromStdin(c) || runsStdinScript(c) {
		return true
	}
	if slices.ContainsFunc(c.parts, func(k *Cmd) bool { return k.runsPipedCode(home) }) {
		return true
	}
	sc := &Script{}
	sc.addCmd(c, home)
	return slices.ContainsFunc(sc.Cmds[1:], func(k *Cmd) bool {
		// 内层的 bash -c 已经另外展开，这里只看真的去读标准输入的。
		return runsStdinScript(k) || k.Name() != "" && !isShell(k.Name()) && readsCodeFromStdin(k)
	})
}

func isShell(name string) bool { return in(name, "sh", "bash", "zsh", "dash", "ksh", "ash") }

// codeFlags 是各解释器后面跟代码的短选项。
var codeFlags = map[string]string{"python": "c", "python3": "c", "node": "ep", "perl": "eE", "ruby": "e", "php": "r"}

// codeArg 返回解释器要执行的代码（-c / -e 的值，或脚本文件）是第几个词，没有就是 0。
func codeArg(argv []string) int {
	name := baseName(argv[0])
	if isShell(name) {
		if at := shellScriptAt(argv); at > 0 {
			return at
		}
	}
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "-" || !strings.HasPrefix(a, "-") {
			return i
		}
		short := !strings.HasPrefix(a, "--") && strings.ContainsAny(a[len(a)-1:], codeFlags[name])
		if (short || in(a, "--eval", "--print", "--run")) && i+1 < len(argv) {
			return i + 1
		}
	}
	return 0
}

// runsDownload 报告解释器要执行的代码是不是直接取自网上：bash <(curl …)、python3 -c "$(curl …)"。
func (c *Cmd) runsDownload() bool {
	if len(c.effArgv) < 2 || !pipeInterpreters[c.Name()] {
		return false
	}
	at := codeArg(c.effArgv)
	own := len(c.Argv) - len(c.effArgv)
	return at > 0 && own+at < len(c.downloaded) && c.downloaded[own+at]
}

// 代码参数里的保守启发式。curl … | python3 -c "exec(sys.stdin.read())"、
// | node -e "eval(require('fs').readFileSync(0,'utf8'))"、| perl -e 'eval join "", <STDIN>'
// 代码虽在参数里，却把标准输入当代码执行，本质仍是 curl | bash。
var (
	// codeEvalRe：把字符串当代码执行的构造。re.compile、/x/.exec 这类成员调用不算。
	codeEvalRe = regexp.MustCompile(`\beval\b|\b(instance|class|module)_(eval|exec)\b|\b_compile\b|(^|[^.\w$])(exec|execfile|compile)\s*\(|` +
		`\b(Function|create_function)\s*\(|\brunIn(This|New)?Context\b|\bcompileFunction\b|\brunpy\b`)
	// codeSpawnRe：起子进程的构造。子进程默认继承标准输入，
	// curl … | python3 -c "import os; os.system('sh')" 里 sh 读到的就是下载内容，
	// 所以不必再出现"读标准输入"也按会执行处理。
	codeSpawnRe = regexp.MustCompile(`\b(subprocess|child_process|Open3|pcntl_exec|proc_open|shell_exec|passthru)\b|` +
		`\.\s*(system|popen\w*|spawn\w*|execSync|execFile\w*|exec[lv]p?e?|posix_spawnp?)\s*\(|` +
		`(^|[\s;({=&|!,])(system|popen|spawn)\s*[("']`)
	// scriptSpawnRe：perl/ruby/php 里 exec 是换成别的程序，反引号、qx、%x 是跑 shell 命令。
	scriptSpawnRe = regexp.MustCompile("(^|[\\s;({=&|!,])exec\\s*[(\"']|`|\\bqx\\s*[^\\w\\s]|%x[^\\w\\s]")
	// codeStdinRe：读标准输入的构造。
	codeStdinRe = regexp.MustCompile(`(?i:\bstdin\b)|/dev/fd/0\b|/proc/self/fd/0\b|` +
		`\b(readFileSync|readSync|openSync|fdopen|open|read)\s*\(\s*0\s*[,)]|\bfd\s*:\s*0\b|` +
		`<<>>|<>|\bARGF\b|\$argn\b|\bfileinput\b|(^|[^.\w$])(raw_)?input\s*\(|(^|[\s;({=&|!,])(gets|readlines)\b`)
	// codeLoadStdinRe：直接把标准输入当脚本文件加载。
	codeLoadStdinRe = regexp.MustCompile(`\b(require|require_once|include|include_once|load|do|import|run_path|execfile|source)\b` +
		`\s*\(?\s*['"](/dev/stdin|/dev/fd/0|/proc/self/fd/0|php://stdin)['"]`)
)

// argsRunStdin 报告解释器参数里的代码会不会把标准输入拿去执行：
// 执行类构造与读标准输入同时出现、直接加载 /dev/stdin，或起了子进程。
// loop 表示 perl/ruby 的 -n/-p，每行输入已隐式读进 $_。
func argsRunStdin(name string, args []string, loop bool) bool {
	code := strings.Join(args, "\n")
	if codeLoadStdinRe.MatchString(code) || codeSpawnRe.MatchString(code) {
		return true
	}
	if (name == "perl" || name == "ruby" || name == "php") && scriptSpawnRe.MatchString(code) {
		return true
	}
	return codeEvalRe.MatchString(code) && (loop || codeStdinRe.MatchString(code))
}

// stdinLikePath 报告脚本路径是否其实指向标准输入。
func stdinLikePath(p string) bool {
	return p == "-" || p == "/dev/stdin" || strings.HasPrefix(p, "/dev/fd/") ||
		(strings.HasPrefix(p, "/proc/") && strings.Contains(p, "/fd/"))
}

// scriptOperand 判断第一个非选项参数作为脚本路径时是否安全：
// 必须能静态确定，且不是 /dev/stdin 之类。
func scriptOperand(args []string, unres []bool, i int) bool {
	if i >= len(args) || unres[i] {
		return true
	}
	return stdinLikePath(args[i])
}

// shellReadsStdin：sh/bash 只有"第一个操作数是脚本文件"时才不读标准输入。
// -c 虽然代码在参数里，但内层脚本可以再起一个读标准输入的解释器，保守起见照旧拦。
func shellReadsStdin(args []string, unres []bool) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if unres[i] {
			return true
		}
		switch {
		case a == "-":
			return true
		case a == "--":
			return scriptOperand(args, unres, i+1)
		case a == "--rcfile" || a == "--init-file":
			i++
		case strings.HasPrefix(a, "--"):
		case len(a) > 1 && (a[0] == '-' || a[0] == '+'):
			if strings.ContainsAny(a[1:], "sci") {
				return true
			}
			if strings.ContainsAny(a[1:], "oO") {
				i++ // -o 选项名 / -O shopt 名
			}
		default:
			return stdinLikePath(a)
		}
	}
	return true
}

// pythonReadsStdin：-c 代码、-m 模块或脚本文件时不读标准输入；无参数、- 或 -i 交互时读。
func pythonReadsStdin(args []string, unres []bool) bool {
	interactive := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if unres[i] {
			return true
		}
		switch {
		case a == "-":
			return true
		case a == "--":
			return interactive || scriptOperand(args, unres, i+1)
		case a == "--check-hash-based-pycs":
			i++
		case strings.HasPrefix(a, "--"):
		case strings.HasPrefix(a, "-"):
			for j := 1; j < len(a); j++ {
				switch a[j] {
				case 'i':
					interactive = true
				case 'c', 'm':
					// -c/-m 之后的内容（本参数剩余部分或下一个参数）是代码或模块名，
					// 再往后的参数都交给代码本身，不再是解释器选项。
					if j+1 == len(a) && (i+1 >= len(args) || unres[i+1]) {
						return true
					}
					return interactive
				case 'W', 'X':
					if j+1 == len(a) {
						i++
					}
					j = len(a)
				}
			}
		default:
			return interactive || stdinLikePath(a)
		}
	}
	return true
}

// nodeValueOpts 是 node 里以独立参数接值的常见选项；--opt=value 写法不需要列。
var nodeValueOpts = map[string]bool{
	"-r": true, "--require": true, "--import": true, "--loader": true, "--experimental-loader": true,
	"-C": true, "--conditions": true, "--input-type": true, "--env-file": true, "--title": true,
	"--inspect-port": true, "--watch-path": true, "--disable-warning": true, "--test-reporter": true,
	"--test-reporter-destination": true, "--redirect-warnings": true, "--icu-data-dir": true,
	"--openssl-config": true,
}

// nodeReadsStdin：-e/-p 代码或脚本文件时不读标准输入；无参数、- 或 -i 交互时读。
func nodeReadsStdin(args []string, unres []bool) bool {
	interactive, code := false, false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if unres[i] {
			return true
		}
		switch {
		case a == "-":
			return true
		case a == "--":
			if code {
				return interactive
			}
			return interactive || scriptOperand(args, unres, i+1)
		case a == "-e" || a == "--eval" || a == "-p" || a == "--print" || a == "-pe":
			if i+1 >= len(args) || unres[i+1] {
				return true
			}
			code = true
			i++
		case strings.HasPrefix(a, "--eval=") || strings.HasPrefix(a, "--print="):
			code = true
		case a == "-i" || a == "--interactive":
			interactive = true
		case strings.HasPrefix(a, "-"):
			if nodeValueOpts[a] {
				i++
			}
		default:
			// 有 -e/-p 时后面的位置参数只是 process.argv。
			if code {
				return interactive
			}
			return interactive || stdinLikePath(a)
		}
	}
	return interactive || !code
}

// perlRubyReadsStdin：-e 代码（可与 -n/-l/-a 等合写）或脚本文件时不读标准输入；
// 无参数、- 或 -x（从输入里找脚本）时读。loop 报告有没有 -n/-p（逐行读输入）。
func perlRubyReadsStdin(name string, args []string, unres []bool) (reads, loop bool) {
	// 这些单字母选项把本参数剩余部分当值；为空时下一个参数是值。
	valueNext := "MmI"
	// 这些选项把本参数剩余部分当（可选的）值，不吃下一个参数。
	valueRest := "iCdDFV"
	if name == "ruby" {
		valueNext = "rICEF"
		valueRest = "WTK"
	}
	code := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if unres[i] {
			return true, loop
		}
		switch {
		case a == "-":
			return true, loop
		case a == "--":
			if code {
				return false, loop
			}
			return scriptOperand(args, unres, i+1), loop
		case strings.HasPrefix(a, "--"):
		case strings.HasPrefix(a, "-"):
		flags:
			for j := 1; j < len(a); j++ {
				ch := a[j]
				switch {
				case ch == 'e' || (name == "perl" && ch == 'E'):
					if j+1 == len(a) {
						if i+1 >= len(args) || unres[i+1] {
							return true, loop
						}
						i++
					}
					code = true
					break flags
				case ch == 'x':
					return true, loop
				case ch == 'n' || ch == 'p':
					loop = true
				case ch == 'l' || ch == '0':
					// 可选的八进制/十六进制数字紧跟其后，之后还可以接别的开关。
					for j+1 < len(a) && strings.ContainsRune("0123456789abcdefABCDEFxX", rune(a[j+1])) {
						j++
					}
				case strings.IndexByte(valueNext, ch) >= 0:
					if j+1 == len(a) {
						i++
					}
					break flags
				case strings.IndexByte(valueRest, ch) >= 0:
					break flags
				}
			}
		default:
			if code {
				return false, loop
			}
			return stdinLikePath(a), loop
		}
	}
	return !code, loop
}

// phpReadsStdin：-r 代码、-R/-F 逐行处理或脚本文件时不读标准输入；无参数、- 或 -a 交互时读。
func phpReadsStdin(args []string, unres []bool) bool {
	code := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if unres[i] {
			return true
		}
		switch {
		case a == "-" || a == "-a" || a == "--interactive":
			return true
		case a == "--":
			if code {
				return false
			}
			return scriptOperand(args, unres, i+1)
		case a == "-r" || a == "-R" || a == "--run":
			if i+1 >= len(args) || unres[i+1] {
				return true
			}
			code = true
			i++
		case a == "-f" || a == "-F" || a == "--file":
			if scriptOperand(args, unres, i+1) {
				return true
			}
			code = true
			i++
		case in(a, "-B", "-E", "-c", "-d", "-z", "-t", "-S", "--rf", "--rc", "--re", "--rz", "--ri"):
			i++
		case strings.HasPrefix(a, "-"):
		default:
			if code {
				return false
			}
			return stdinLikePath(a)
		}
	}
	return !code
}

// runsStdinScript 报告命令会不会把标准输入当 shell 脚本执行：不带脚本文件的 sh / bash、
// 不带 -c 的 su、不带命令的 sudo -s / sudo -i、不带远端命令的 ssh，以及 source /dev/stdin。
// 与 shellReadsStdin 不同：-c 的代码在参数里，标准输入只是数据，这里不算。
func runsStdinScript(c *Cmd) bool {
	argv, unres := c.Effective()
	if len(argv) == 0 {
		return c.opensShell()
	}
	args := argv[1:]
	switch baseName(argv[0]) {
	case "sh", "bash", "zsh", "dash", "ksh", "ash":
	case "source", ".":
		return len(args) > 0 && stdinLikePath(args[0])
	case "su", "ssh":
		return len(nestedScripts(c)) == 0
	default:
		return false
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case unres[i+1]:
			return false // bash "$SCRIPT"：带了脚本文件
		case a == "-":
			return true
		case a == "--":
			return i+1 >= len(args) || stdinLikePath(args[i+1])
		case a == "--rcfile" || a == "--init-file":
			i++
		case strings.HasPrefix(a, "--"):
		case len(a) > 1 && (a[0] == '-' || a[0] == '+'):
			if strings.Contains(a, "c") {
				return false
			}
			if strings.Contains(a, "s") {
				return true
			}
			if strings.ContainsAny(a, "oO") {
				i++ // -o 选项名 / -O shopt 名
			}
		default:
			return stdinLikePath(a)
		}
	}
	return true
}

// opensShell 报告只有前缀命令、没有写要执行什么时，它是不是开了一个 shell：sudo -s、sudo -i、doas -s。
func (c *Cmd) opensShell() bool {
	elevated := false
	for _, a := range c.Argv {
		switch {
		case in(baseName(a), "sudo", "doas"):
			elevated = true
		case !elevated:
		case in(a, "--shell", "--login"):
			return true
		case len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsAny(a, "si"):
			return true
		}
	}
	return false
}
