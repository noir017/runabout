package policy

import "strings"

// pipeInterpreters 是"标准输入里来的内容可能被当成代码执行"的解释器。
var pipeInterpreters = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true,
	"python": true, "python3": true, "perl": true, "ruby": true, "node": true, "php": true,
}

// readsCodeFromStdin 判断管道里的这个解释器会不会把标准输入当代码执行。
//
// curl … | python3 -c "…" 这类写法里，代码在参数里，管道进来的只是数据，不该拦；
// curl … | bash、| python3 -、| node 才是真正的"下载即执行"。代码参数或脚本路径
// 含变量/命令替换（如 python3 -c "$(cat)"）、经 xargs 转手、带交互模式时，
// 一律按"会执行"处理。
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
	switch name := baseName(argv[0]); name {
	case "sh", "bash", "zsh", "dash", "ksh":
		return shellReadsStdin(args, aunres)
	case "python", "python3":
		return pythonReadsStdin(args, aunres)
	case "node":
		return nodeReadsStdin(args, aunres)
	case "perl", "ruby":
		return perlRubyReadsStdin(name, args, aunres)
	case "php":
		return phpReadsStdin(args, aunres)
	}
	return false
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
// 无参数、- 或 -x（从输入里找脚本）时读。
func perlRubyReadsStdin(name string, args []string, unres []bool) bool {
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
			return true
		}
		switch {
		case a == "-":
			return true
		case a == "--":
			if code {
				return false
			}
			return scriptOperand(args, unres, i+1)
		case strings.HasPrefix(a, "--"):
		case strings.HasPrefix(a, "-"):
		flags:
			for j := 1; j < len(a); j++ {
				ch := a[j]
				switch {
				case ch == 'e' || (name == "perl" && ch == 'E'):
					if j+1 == len(a) {
						if i+1 >= len(args) || unres[i+1] {
							return true
						}
						i++
					}
					code = true
					break flags
				case ch == 'x':
					return true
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
				return false
			}
			return stdinLikePath(a)
		}
	}
	return !code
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
