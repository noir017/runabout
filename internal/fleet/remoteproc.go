package fleet

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// RemoteState 是本地 ssh 结束之后，远端命令的下落。
type RemoteState int

const (
	RemoteUntracked  RemoteState = iota // 本机命令，或远端命令正常结束，没什么可说的
	RemoteNotStarted                    // 没收到开始标记：没连上，或还卡在审批
	RemoteStopped                       // 另开 ssh 确认过：已经不在运行
	RemoteRunning                       // 另开 ssh 确认过：还在运行
	RemoteUnknown                       // 没能确认，可能还在运行
)

// Fate 是 RemoteState 加上向人交代所需的细节。
type Fate struct {
	State  RemoteState
	PID    int    // 远端登录 shell 的进程号，不知道时为 0
	Detail string // State 为 RemoteUnknown 时，没能确认的原因
	Lost   bool   // 不是我们断开的：ssh 自己以 255 结束，多半是连接中途断了
}

// MaybeRunning 报告远端命令是不是还在跑，或者说不准。
func (f Fate) MaybeRunning() bool { return f.State == RemoteRunning || f.State == RemoteUnknown }

// remoteStopTimeout 是另开一条 ssh 去查、去终止远端命令最多花多久，测试时会调小。
var remoteStopTimeout = 12 * time.Second

// startMark 拼出放在远端命令最前面的一段：把登录 shell 的进程号、进程组和启动时刻写到
// 标准错误，runabout 收到后去掉这一行。有了它才知道命令到底开始没有，断开以后也才找得到它。
//
// ask 为 true 时写完还要从标准输入等到一行回应才往下执行。只看标记不够：标记还在路上时
// 我们断开了，这边以为没开始，那边其实在跑，重试就执行两遍。有了这一问一答，没回应过就
// 一定没执行。read 一次只读一个字节，不会吃掉后面给命令的标准输入。
//
// 由子 shell 来写、用 $PPID 而不是 $$，这样不挑登录 shell 是哪一种。
func startMark(nonce string, ask bool) string {
	wait := ""
	if ask {
		wait = ` && read -r go`
	}
	return `sh -c '{ read -r s < /proc/$PPID/stat; } 2>/dev/null; set -- ${s##*) }; ` +
		`printf "\036runabout ` + nonce + ` %s %s %s\n" "$PPID" "${3:-0}" "${20:-0}" >&2` + wait + `' || exit 1` + "\n"
}

// remoteProc 跟踪一条经 ssh 执行的命令。
type remoteProc struct {
	ssh       *SSH
	host      string
	reconnect func(context.Context) bool // 现在能不能另开一条 ssh；nil 表示能

	mark  []byte // 开始标记的开头，见到它为止都要留意
	ask   bool   // 远端在等一行回应
	stdin string // 回应之后给命令的标准输入

	mu        sync.Mutex
	begun     bool          // 收到了标记，并且（ask 时）同意它执行
	refused   bool          // 还没开始就决定不执行了
	begin     chan struct{} // begun 变为 true 时关闭
	pid, pgrp string
	born      string // 启动时刻，进程号被别人用了时认得出来
	fate      Fate
}

func newRemoteProc(s *SSH, spec Spec) (*remoteProc, string) {
	var b [8]byte
	_, _ = rand.Read(b[:])
	nonce := hex.EncodeToString(b[:])
	ask := !spec.Repeatable && !nullStdin(s.prefix)
	return &remoteProc{
		ssh: s, host: spec.SSH, reconnect: spec.reconnect,
		mark: []byte("\x1erunabout " + nonce + " "), ask: ask, stdin: spec.Stdin, begin: make(chan struct{}),
	}, startMark(nonce, ask)
}

// nullStdin 报告 ssh_command 是否写明了不接标准输入（-n），那样远端等不到回应。
func nullStdin(prefix []string) bool {
	return slices.ContainsFunc(prefix[1:], func(a string) bool {
		flags, isFlags := strings.CutPrefix(a, "-")
		return isFlags && strings.Contains(flags, "n") && strings.Trim(flags, "46AaCfGgKkMNnqsTtVvXxYy") == "" ||
			strings.Contains(strings.ToLower(a), "stdinnull")
	})
}

// feed 把标准输入交给命令。它在等回应的话，等它开始后先回应；一直没开始就只关掉。
func (r *remoteProc) feed(w *os.File, exited <-chan struct{}) {
	defer w.Close()
	if r.ask {
		select {
		case <-r.begin:
		case <-exited:
			return
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return
		}
	}
	_, _ = io.WriteString(w, r.stdin)
}

// refuse 在命令还没开始时决定不执行它，返回 true；已经开始了返回 false。
func (r *remoteProc) refuse() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refused = !r.begun
	return r.refused
}

func (r *remoteProc) started() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.begun
}

// saw 记下收到的开始标记。
func (r *remoteProc) saw(fields []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(fields) != 3 || r.refused || r.begun {
		return
	}
	r.begun, r.pid, r.pgrp, r.born = true, fields[0], fields[1], fields[2]
	close(r.begin)
}

// maxMarkLine 是开始标记一行的长度上限，超过就不是它。
const maxMarkLine = 160

// markFilter 从一个输出流里认出并去掉开始标记，其余原样交给 next。标记写在标准错误，
// 但 ssh_command 带 -t 时两个流并成一个，所以两边都要看。
type markFilter struct {
	r    *remoteProc
	next io.Writer
	held []byte // 可能是标记的一部分，等后面的字节来了再定
	seen bool
}

func (m *markFilter) Write(p []byte) (int, error) {
	if m.seen {
		return m.next.Write(p)
	}
	buf := append(m.held, p...)
	at := bytes.Index(buf, m.r.mark)
	if at < 0 {
		// 末尾若恰好是标记的前半截，留到下一次。
		at = len(buf) - overlap(buf, m.r.mark)
	} else if line, rest, ok := bytes.Cut(buf[at:], []byte{'\n'}); ok {
		m.seen = true
		m.r.saw(strings.Fields(string(line[len(m.r.mark):])))
		buf = append(buf[:at:at], rest...)
		at = len(buf)
	} else if len(buf)-at > maxMarkLine {
		at = len(buf)
	}
	m.held = bytes.Clone(buf[at:])
	if at > 0 {
		if _, err := m.next.Write(buf[:at]); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// flush 交出还留着的字节，这个流读完后调用。
func (m *markFilter) flush() {
	if len(m.held) > 0 {
		_, _ = m.next.Write(m.held)
		m.held = nil
	}
}

// overlap 返回 buf 的末尾与 want 的开头最长重合多少字节。
func overlap(buf, want []byte) int {
	for n := min(len(buf), len(want)-1); n > 0; n-- {
		if bytes.Equal(buf[len(buf)-n:], want[:n]) {
			return n
		}
	}
	return 0
}

func (r *remoteProc) setFate(f Fate) Fate {
	r.mu.Lock()
	defer r.mu.Unlock()
	f.PID, _ = strconv.Atoi(r.pid)
	r.fate = f
	return f
}

func (r *remoteProc) getFate() Fate {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fate
}

// controlScript 查看、终止开始标记所指的那条命令。
//
//	$1 登录 shell 的进程号  $2 它的进程组  $3 它的启动时刻（没有 /proc 时 $2 $3 为 0）
//	$4 query 只看还在不在；stop 先 TERM，还在就 KILL；其它是要发的信号名
//	$5 发 TERM 之后最多等几个 0.2 秒
//
// 最后一行输出 gone、alive、sent（发了信号，没等结果）或 unsure。
//
// OpenSSH 给每条命令单独的会话，登录 shell 就是进程组长，对整组发信号即可。dropbear 不这样，
// 命令和整条连接在同一组，按组杀会误伤同一连接上的其它命令，只能顺着父子关系找。
// kill 的负进程号前面不能加 --：dash 和 busybox ash 不认。
const controlScript = `p=$1 g=$2 born=$3 mode=$4 grace=$5 list=
# load 读 $1 的状态。第二个字段是带括号的命令名，可能有空格，从最后一个 ") " 之后算起：
# 1 状态，2 父进程，3 进程组，20 启动时刻。
load() { st=; { read -r st < "/proc/$1/stat"; } 2>/dev/null; st=${st##*) }; }
# scan 把还活着的进程放进 list。
scan() {
	if [ "$born" = 0 ]; then
		t=$p; [ "$g" != "$p" ] || t=-$p
		list=$t; e=$(LC_ALL=C kill -0 "$t" 2>&1) || case $e in *ermitted*) ;; *) list= ;; esac
	elif [ "$g" = "$p" ]; then
		list=
		for d in /proc/[0-9]*; do
			load "${d#/proc/}"; set -- $st
			[ "$3" != "$p" ] || [ "$1" = Z ] || list="$list ${d#/proc/}"
		done
		if [ -z "$list" ]; then # 别的用户的进程可能看不见（hidepid）
			e=$(LC_ALL=C kill -0 "-$p" 2>&1) || case $e in *ermitted*) list=$p ;; esac
		fi
	else
		seen= more=1
		for c in ${list:-$p}; do
			load "$c"; set -- $st
			[ -z "$1" ] || [ "$1" = Z ] || seen="$seen $c"
		done
		while [ -n "$more" ]; do
			more=
			for d in /proc/[0-9]*; do
				c=${d#/proc/}
				case "$seen " in *" $c "*) continue ;; esac
				load "$c"; set -- $st
				[ "$1" != Z ] || continue
				case "$seen " in *" ${2:-none} "*) seen="$seen $c" more=1 ;; esac
			done
		done
		list=$seen
	fi
}
send() { if [ "$g" = "$p" ]; then kill "-$1" "-$p"; else kill "-$1" $list; fi 2>/dev/null; }
settle() { # 最多等 $1 个 0.2 秒
	n=$1; scan
	while [ -n "$list" ] && [ "$n" -gt 0 ]; do
		if sleep 0.2 2>/dev/null; then n=$((n - 1)); else sleep 1; n=$((n - 5)); fi
		scan
	done
}
if [ "$born" = 0 ]; then
	g=$(ps -o pgid= -p "$p" 2>/dev/null | tr -d ' ')
else
	load "$p"; set -- $st
	if [ -n "$1" ] && [ "${20}" != "$born" ]; then echo gone; exit; fi
fi
scan
if [ -z "$list" ]; then
	# 顺着父子关系找的话，登录 shell 不在了，它留下的子进程也就认不出来了。
	if [ "$g" = "$p" ] || [ "$mode" = query ]; then echo gone; else echo unsure; fi
	exit
fi
case $mode in
query) ;;
stop) send TERM; settle "$grace"; [ -z "$list" ] || { send KILL; settle 10; } ;;
TERM | KILL | INT | QUIT) send "$mode"; settle "$grace" ;;
*) send "$mode"; echo sent; exit ;;
esac
if [ -n "$list" ]; then echo alive; else echo gone; fi`

// control 另开一条 ssh 对远端命令执行 mode（见 controlScript），记下并返回它的下落。
// 发了信号而没等结果时 sent 为 true，下落不变。
func (r *remoteProc) control(mode string) (f Fate, sent bool) {
	r.mu.Lock()
	begun := r.begun
	args := []string{r.pid, r.pgrp, r.born, mode, strconv.Itoa(int(killGrace / (200 * time.Millisecond)))}
	r.mu.Unlock()
	if !begun {
		return r.setFate(Fate{State: RemoteUnknown, Detail: "不知道它在远端的进程号"}), false
	}
	ctx, cancel := context.WithTimeout(context.Background(), remoteStopTimeout)
	defer cancel()
	if r.reconnect != nil && !r.reconnect(ctx) {
		return r.setFate(Fate{State: RemoteUnknown, Detail: "这台机器要审批，没有自动重连去查"}), false
	}
	for i := range args {
		args[i] = Quote(args[i])
	}
	spec := Spec{SSH: r.host, MaxOutputBytes: 8 << 10}
	res, err := runProcess(ctx, spec, r.ssh.command(r.host, shScript(controlScript, args...)), newOutputs(spec, false), nil)
	lines := strings.Fields(res.Stdout)
	word := ""
	if len(lines) > 0 {
		word = lines[len(lines)-1]
	}
	switch {
	case word == "gone":
		return r.setFate(Fate{State: RemoteStopped}), false
	case word == "alive":
		return r.setFate(Fate{State: RemoteRunning}), false
	case word == "sent":
		return r.getFate(), true
	case word == "unsure":
		return r.setFate(Fate{State: RemoteUnknown, Detail: "命令本身已经结束，它留下的子进程认不出来"}), false
	}
	detail := strings.TrimSpace(res.Stderr)
	switch {
	case err != nil:
		detail = err.Error()
	case res.TimedOut:
		detail = fmt.Sprintf("重新连接超过 %s 没有结果", remoteStopTimeout)
	case detail == "":
		detail = fmt.Sprintf("重新连接失败，退出码 %d", res.ExitCode)
	}
	return r.setFate(Fate{State: RemoteUnknown, Detail: detail}), false
}

// signalNames 是 controlScript 认的信号名。
var signalNames = map[syscall.Signal]string{
	syscall.SIGTERM: "TERM", syscall.SIGKILL: "KILL", syscall.SIGINT: "INT", syscall.SIGQUIT: "QUIT",
	syscall.SIGHUP: "HUP", syscall.SIGUSR1: "USR1", syscall.SIGUSR2: "USR2",
}
