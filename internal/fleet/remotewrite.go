package fleet

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strconv"
	"strings"
)

// scriptLib 是几个脚本共用的函数。same 核对 $1 的内容摘要：$sha 是 sha256，$md5 是 md5，
// 用机器上有的那个。
const scriptLib = `die() { code=$1; shift; [ $# -eq 0 ] || printf '%s\n' "$*" >&2; exit "$code"; }
same() {
	if command -v sha256sum >/dev/null 2>&1; then sum=$(sha256sum < "$1") want=$sha
	elif command -v md5sum >/dev/null 2>&1; then sum=$(md5sum < "$1") want=$md5
	else die 93 '没有 sha256sum 或 md5sum，无法核对文件有没有被别人改过'
	fi
	[ "${sum%% *}" = "$want" ] || die 91
}
`

// removeScript 核对内容（$2 $3 是 sha256 和 md5）后删除普通文件 $1；removeLinkScript 只删软链本身。
const (
	removeScript = scriptLib + `sha=$2 md5=$3
{ [ -f "$1" ] && [ ! -L "$1" ]; } || die 91
same "$1"
rm -f -- "$1" || die 93`
	removeLinkScript = scriptLib + `[ -L "$1" ] || die 91
rm -f -- "$1" || die 93`
)

// putScript 把标准输入整份写成 $1。先收进同目录的临时文件，核对字节数，再核对原文件没被
// 别人动过，最后用一次改名换上去：断线、磁盘满都只会坏在临时文件上，原文件一个字节不变。
// 做不到整份替换的情况一律报错，不退回原地覆盖。
//
//	$1 目标            $2 临时文件（与目标同目录）   $3 应收到的字节数
//	$4 原文件：空＝新建，等于 $1＝改它，其它＝从那里改名过来（是软链时只移走链接本身）
//	$5 $6 原内容的 sha256 和 md5，用机器上有的那个
//	$7 /proc 的位置（测试时替换）
//
// 只用 POSIX sh 和 busybox 都有的命令。退出码见 putExit*；此外的退出码都表示没走到头。
const putScript = scriptLib + `dst=$1 tmp=$2 size=$3 src=$4 sha=$5 md5=$6 proc=$7
attrs() { ls -ldnL -- "$1" | { read -r mode links uid gid rest; echo "$mode $links $uid $gid"; }; }
trap 'rm -f -- "$tmp"' EXIT
trap 'exit 95' HUP INT TERM PIPE

dir=${dst%/*}/
[ -d "$dir" ] || die 93 "目录 $dir 不存在"
{ [ -w "$dir" ] && [ -x "$dir" ]; } || die 94 "目录 $dir 不可写，没法在里面先写临时文件再改名"
if [ -n "$src" ]; then
	[ -f "$src" ] || die 91
	[ "$src" != "$dst" ] || [ ! -L "$dst" ] || die 91
	[ -w "$src" ] || die 93 "没有写 $src 的权限"
	set -- $(attrs "$src")
	keep="$1 $3 $4"
	[ -n "$2" ] || die 93 "看不到 $src 的权限和属主"
	[ "$2" = 1 ] || [ -L "$src" ] || die 94 "$src 有 $2 个硬链接，整份替换会让其它名字下仍是旧内容"
	cp -p -- "$src" "$tmp" || die 93 "临时文件没写成"
fi
cat > "$tmp" || die 93 "临时文件没写成"
got=$(($(wc -c < "$tmp")))
[ "$got" = "$size" ] || die 93 "只收到 $got 字节（应为 $size），传到一半断了"

if [ -n "$src" ]; then
	set -- $(attrs "$tmp")
	[ "$keep" = "$1 $3 $4" ] || die 94 "整份替换保不住原来的权限和属主（$keep 会变成 $1 $3 $4）"
fi
if [ "$src" = "$dst" ] && [ -r "$proc/self/mountinfo" ] && command -v awk >/dev/null 2>&1; then
	# 单独挂进容器的文件，容器认的是 inode：换上新文件，容器里看到的一直是旧内容。
	at=$({ cat "$proc/self/mountinfo"; echo; cat "$proc"/[0-9]*/mountinfo; } 2>/dev/null | f=$dst awk '
		BEGIN { f = ENVIRON["f"]; gsub(/\\/, "\\134", f); gsub(/ /, "\\040", f) }
		NF == 0 { others = 1; want = (root == "/" ? "" : root) substr(f, at == "/" ? 1 : length(at) + 1); next }
		!others { if (($5 == "/" || $5 == f || index(f, $5 "/") == 1) && length($5) >= length(at)) { at = $5; dev = $3; root = $4 }; next }
		$3 == dev && $4 == want { print $5; exit }')
	[ -z "$at" ] || die 94 "$dst 被单独挂载到了 $at（多半是容器），改名替换后那边看到的仍是旧内容"
fi
[ -z "$src" ] || same "$src"

if [ "$src" = "$dst" ]; then
	mv -f -- "$tmp" "$dst" || die 93 "改名失败"
	exit 0
fi
if [ -e "$dst" ] || [ -L "$dst" ]; then die 92; fi
if ! ln -- "$tmp" "$dst" 2>/dev/null; then
	# 没有 ln 或文件系统不支持硬链接：先独占地建一个空文件占住名字，再改名盖上去。
	if ! (set -C; : > "$dst") 2>/dev/null; then
		if [ -e "$dst" ] || [ -L "$dst" ]; then die 92; fi
		die 93 "建不了 $dst"
	fi
	mv -f -- "$tmp" "$dst" || { rm -f -- "$dst"; die 93 "改名失败"; }
fi
if [ -n "$src" ]; then
	rm -f -- "$src" || { rm -f -- "$dst"; die 93 "旧文件 $src 删不掉，改名已撤回"; }
fi`

// 几个脚本共用的退出码。
const (
	putExitConflict = 91 // 原文件不在了，或内容不是读到时的样子
	putExitExists   = 92 // 要新建的路径上已经有东西
	putExitFailed   = 93 // 没写成，标准错误里是原因；文件没动
	putExitRefused  = 94 // 这个文件没法整份替换，标准错误里是原因；文件没动
)

// procDir 是 /proc 的位置，测试时替换。
var procDir = "/proc"

// put 执行 putScript。src 为空表示新建，等于 dst 表示改它，否则表示从 src 改名过来。
func (r *RemoteFS) put(ctx context.Context, dst, src string, old, data []byte) error {
	tmp := path.Join(path.Dir(dst), tempName())
	srcArg := "''"
	if src != "" {
		srcArg = QuotePath(src)
	}
	sha, md5 := sums(old)
	return r.change(ctx, shScript(putScript, QuotePath(dst), QuotePath(tmp), strconv.Itoa(len(data)), srcArg, sha, md5, Quote(procDir)),
		data, "已经整份写成，不会只写一半")
}

// change 执行一个会改动文件的脚本，把退出码翻译成错误。done 说明做成了是什么样，
// 途中断掉时用来如实描述文件的状态。
func (r *RemoteFS) change(ctx context.Context, command string, stdin []byte, done string) error {
	res, err := r.run(ctx, command, string(stdin), 64<<10)
	if err != nil {
		return &UncertainError{Err: err, Done: done}
	}
	switch res.ExitCode {
	case 0:
		return nil
	case putExitConflict:
		return ErrConflict
	case putExitExists:
		return ErrExist
	case putExitRefused:
		return &RefusedError{Reason: strings.TrimSpace(res.Stderr)}
	case putExitFailed, 126, 127: // 126/127 是连 sh 都没跑起来
		return commandError(res)
	}
	return &UncertainError{Err: commandError(res), Done: done}
}

// sums 返回内容的 sha256 和 md5，供脚本核对。
func sums(data []byte) (sha, md string) {
	a, b := sha256.Sum256(data), md5.Sum(data)
	return hex.EncodeToString(a[:]), hex.EncodeToString(b[:])
}

// tempName 是临时文件名。随机部分让别人猜不到，也不会和同时在写的另一份撞上。
func tempName() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return ".runabout-" + hex.EncodeToString(b[:]) + ".tmp"
}

// shScript 拼出用 POSIX sh 执行 script 的命令，不受登录 shell 是哪种的影响。
// args 依次是脚本里的 $1、$2……，须已按需加好引号，由登录 shell 展开。
func shScript(script string, args ...string) string {
	return "sh -c " + Quote(script) + " sh " + strings.Join(args, " ")
}
