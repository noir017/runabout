package fleet

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	// ErrConflict 表示写之前核对时发现，文件内容已经不是读到时的样子。
	ErrConflict = errors.New("文件在读取之后被别的程序改过，为免丢掉那次改动，没有动它")
	// ErrExist 表示要新建的路径上已经有东西。
	ErrExist = errors.New("已存在同名文件，没有盖掉它")
)

// UncertainError 表示途中断了，不知道最后有没有做成。
type UncertainError struct {
	Err  error
	Done string // 做成了是什么样
}

func (e *UncertainError) Error() string {
	return fmt.Sprintf("途中断了（%v）。文件要么还是原样，要么%s", e.Err, e.Done)
}

func (e *UncertainError) Unwrap() error { return e.Err }

// RefusedError 表示这个文件没法用"临时文件加改名"整份替换，文件没动。
type RefusedError struct{ Reason string }

func (e *RefusedError) Error() string { return e.Reason }

// FileInfo 是 Stat 的最小信息集，本机与远端保持一致。
type FileInfo struct {
	// RealPath 是解开软链后的路径，同一个文件的不同写法得到同一个值；
	// 远端没有 readlink、解不开软链时为空。远端的文件不存在时也给出它会落在哪。
	RealPath string
	Size     int64 // 软链按指向的文件算
	IsDir    bool
	// Special 在既不是普通文件也不是目录时说明它是什么，例如"命名管道"。
	Special string
	// Symlink 表示路径最后一级本身是软链。
	Symlink bool
}

// FS 是文件工具的操作面。远端实现经 Runner 执行 stat/cat 等命令。
type FS interface {
	// Stat 只在明确不存在时返回 os.ErrNotExist（远端此时仍填 RealPath）；没有权限看、连不上都是别的错误。
	// 悬空的软链算存在，见 Special。
	Stat(ctx context.Context, path string) (FileInfo, error)
	ReadFile(ctx context.Context, path string) ([]byte, error)
	// ReadHead 只读文件开头 n 字节，用来嗅探图片 magic，避免为判断类型
	// 把整个大文件拉回来。
	ReadHead(ctx context.Context, path string, n int) ([]byte, error)
	// ReadLines 从第 from 行（1 起）开始读最多 n 行，边读边找，不受文件总大小限制。
	// 累计超过 maxBytes 就停，最后一行可能不完整。
	ReadLines(ctx context.Context, path string, from, n, maxBytes int) ([]byte, error)

	// StatMany、ReadParts 是 Stat、ReadLines 的成批版本，远端各只用一条 ssh。结果与参数一一对应；
	// 返回 error 表示整批都没做成（多半是连不上），单个文件的问题记在各自的 Err 里。
	StatMany(ctx context.Context, paths []string) ([]StatResult, error)
	ReadParts(ctx context.Context, parts []Part) ([]PartData, error)

	// 下面三个写入都是"整份写成，或者原样不动"；说不准时返回 *UncertainError。
	// old 是先前读到的内容，动手前再核对一次，对不上返回 ErrConflict。

	// Replace 把已有文件的内容换成 data，权限不变。path 须是解开软链之后的路径。
	Replace(ctx context.Context, path string, old, data []byte) error
	// Create 新建文件；path 上已经有东西（包括悬空的软链）时返回 ErrExist。
	Create(ctx context.Context, path string, data []byte) error
	// Move 把 src 改名为 dst，同时把内容换成 data，权限跟着 src。dst 已有东西时返回 ErrExist。
	Move(ctx context.Context, src, dst string, old, data []byte) error

	// Remove 删除普通文件，动手前核对内容仍是 old。
	Remove(ctx context.Context, path string, old []byte) error
	// RemoveLink 删除软链本身，不碰它指向的文件；path 不是软链时返回 ErrConflict。
	RemoveLink(ctx context.Context, path string) error
	MkdirAll(ctx context.Context, path string) error
}

// defaultMaxRead 是没有指定 MaxBytes 时的单次读取上限。
const defaultMaxRead = 4 << 20

// LocalFS 直接操作本机文件。
type LocalFS struct {
	// MaxBytes 是单次读取上限，超过直接报错而不是截断；0 表示 defaultMaxRead。
	MaxBytes    int
	NewFileMode os.FileMode // 新建文件的权限，0 表示 0644
}

func (LocalFS) Stat(_ context.Context, path string) (FileInfo, error) {
	lst, err := os.Lstat(path)
	if errors.Is(err, syscall.ENOTDIR) { // 上级其实是个文件，也是不存在
		return FileInfo{}, &os.PathError{Op: "stat", Path: path, Err: os.ErrNotExist}
	}
	if err != nil {
		return FileInfo{}, err
	}
	info := FileInfo{Symlink: lst.Mode()&os.ModeSymlink != 0}
	st, err := os.Stat(path)
	if info.Symlink && errors.Is(err, os.ErrNotExist) {
		info.Special = specialNames["dangling"]
		return info, nil
	}
	if err != nil {
		return FileInfo{}, err
	}
	if info.RealPath, err = filepath.EvalSymlinks(path); err != nil {
		return FileInfo{}, err
	}
	info.Size = st.Size()
	switch m := st.Mode(); {
	case m.IsRegular():
	case m.IsDir():
		info.IsDir = true
	case m&os.ModeNamedPipe != 0:
		info.Special = specialNames["fifo"]
	case m&os.ModeSocket != 0:
		info.Special = specialNames["socket"]
	case m&os.ModeDevice != 0:
		info.Special = specialNames["device"]
	default:
		info.Special = specialNames["other"]
	}
	return info, nil
}

// specialNames 是 FileInfo.Special 的取值，键是 statScript 输出的种类。
var specialNames = map[string]string{
	"dangling": "指向不存在位置的软链",
	"fifo":     "命名管道",
	"socket":   "socket",
	"device":   "设备文件",
	"other":    "特殊文件",
}

func (l LocalFS) ReadFile(_ context.Context, path string) ([]byte, error) {
	limit := l.MaxBytes
	if limit <= 0 {
		limit = defaultMaxRead
	}
	// 不能只看文件大小：/proc 里的文件显示为 0 字节，读的时候也可能还在变长。
	data, err := readRegular(path, limit+1)
	if err == nil && len(data) > limit {
		return nil, fmt.Errorf("文件超过 %d 字节", limit)
	}
	return data, err
}

func (LocalFS) ReadHead(_ context.Context, path string, n int) ([]byte, error) {
	if n <= 0 {
		return nil, nil
	}
	return readRegular(path, n)
}

func (LocalFS) ReadLines(ctx context.Context, path string, from, n, maxBytes int) ([]byte, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	var out []byte
	for line := 1; line < from+n && len(out) < maxBytes; {
		chunk, err := r.ReadSlice('\n') // 行再长也只占一个缓冲区
		if line >= from {
			out = append(out, chunk...)
		}
		if err == nil {
			line++
		} else if errors.Is(err, io.EOF) {
			break
		} else if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return out[:min(len(out), maxBytes)], nil
}

// readRegular 读普通文件的开头最多 n 字节。
func readRegular(path string, n int) ([]byte, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, int64(n)))
}

// openRegular 打开普通文件。打开之后再确认一次类型：看状态之后它可能被换成了
// 管道，而管道在 open 时就会卡住，所以用非阻塞方式打开（对普通文件没有影响）。
func openRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fmt.Errorf("%s 不是普通文件", path)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (LocalFS) MkdirAll(_ context.Context, path string) error { return os.MkdirAll(path, 0o755) }

// RemoteFS 通过 Runner 操作远端文件。
type RemoteFS struct {
	Runner Runner
	Target string
	// MaxBytes 是单次读取上限，超过直接报错而不是截断。
	MaxBytes int
	// Timeout 是每一步（一条 ssh）最多花多久，0 表示 defaultStepTimeout。没有它的话，机器卡死时
	// 调用会一直挂着，还占着文件锁，后面改同一个文件的调用也跟着挂住。
	Timeout time.Duration
}

const defaultStepTimeout = 2 * time.Minute

// TimeoutError 表示远端的一步操作开始了，但到点还没做完。
type TimeoutError struct{ After time.Duration }

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("超过 %s 没有做完（网络或磁盘卡住了），已中断", e.After)
}

func (r *RemoteFS) run(ctx context.Context, command string, stdin string, maxOut int) (Result, error) {
	return r.runMode(ctx, command, stdin, maxOut, false)
}

// runBinary 收集原始字节，不做 UTF-8 对齐；读文件内容必须走这里。
func (r *RemoteFS) runBinary(ctx context.Context, command string, stdin string, maxOut int) (Result, error) {
	return r.runMode(ctx, command, stdin, maxOut, true)
}

func (r *RemoteFS) runMode(ctx context.Context, command string, stdin string, maxOut int, binary bool) (Result, error) {
	limit := r.Timeout
	if limit <= 0 {
		limit = defaultStepTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	res, err := r.Runner.Run(ctx, Spec{
		Target:         r.Target,
		Command:        command,
		Stdin:          stdin,
		MaxOutputBytes: maxOut,
		Binary:         binary,
		Repeatable:     true, // 写的脚本动手前都会核对
	})
	switch {
	case err != nil:
	case res.TimedOut:
		err = &TimeoutError{After: limit}
	case res.Canceled:
		err = errors.New("调用已被取消")
	}
	return res, err
}

// statScript 输出 $1 的种类、是不是软链、大小，第二行是解开软链后的路径。
// 只用 [ 和 ls：OpenWrt 的 busybox 默认不带 stat。退出码 90 表示明确不存在，此时只输出一行：
// 把已有的上级目录解开软链之后，这个路径会落在哪。
const statScript = `p=$1
if [ ! -e "$p" ] && [ ! -L "$p" ]; then
	up=$p
	while [ ! -e "$up" ]; do
		case $up in
		*/*) up=${up%/*}; [ -n "$up" ] || up=/ ;;
		*) up=. ;;
		esac
	done
	if [ -d "$up" ] && [ ! -x "$up" ]; then echo "没有进入目录 $up 的权限" >&2; exit 93; fi
	real=$(cd -P -- "$up" 2>/dev/null && pwd -P) && printf '%s/%s\n' "$real" "${p#"$up"}"
	exit 90
fi
link=-; [ ! -L "$p" ] || link=link
size=0
if [ -f "$p" ]; then
	kind=file
	size=$(ls -ldnL -- "$p" | { read -r mode links uid gid size rest; echo "$size"; })
elif [ -d "$p" ]; then kind=dir
elif [ -p "$p" ]; then kind=fifo
elif [ -S "$p" ]; then kind=socket
elif [ -b "$p" ] || [ -c "$p" ]; then kind=device
elif [ ! -e "$p" ]; then kind=dangling
else kind=other
fi
real=$(readlink -f -- "$p" 2>/dev/null)
if [ -z "$real" ] && [ "$link" = - ]; then real=$(cd -P -- "${p%/*}/" && pwd -P)/${p##*/}; fi
printf '%s %s %s\n%s\n' "$kind" "$link" "$size" "$real"`

func (r *RemoteFS) Stat(ctx context.Context, path string) (FileInfo, error) {
	res, err := r.runBinary(ctx, shScript(statScript, QuotePath(path)), "", 64<<10)
	if err != nil {
		return FileInfo{}, err
	}
	return parseStat(path, res)
}

// parseStat 解读 statScript 的输出和退出码。
func parseStat(path string, res Result) (FileInfo, error) {
	switch res.ExitCode {
	case 0:
	case 90:
		var info FileInfo
		if real := strings.TrimSuffix(res.Stdout, "\n"); real != "" {
			info.RealPath = filepath.Clean(real)
		}
		return info, &os.PathError{Op: "stat", Path: path, Err: os.ErrNotExist}
	default:
		return FileInfo{}, commandError(res)
	}
	line, real, _ := strings.Cut(res.Stdout, "\n")
	f := strings.Fields(line)
	if len(f) != 3 {
		return FileInfo{}, fmt.Errorf("看不懂远端返回的文件状态: %q", line)
	}
	size, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil {
		return FileInfo{}, fmt.Errorf("看不懂远端返回的文件大小: %q", line)
	}
	info := FileInfo{Size: size, IsDir: f[0] == "dir", Special: specialNames[f[0]], Symlink: f[1] == "link"}
	if real = strings.TrimSuffix(real, "\n"); real != "" && f[0] != "dangling" {
		info.RealPath = filepath.Clean(real)
	}
	return info, nil
}

func (r *RemoteFS) ReadFile(ctx context.Context, path string) ([]byte, error) {
	limit := r.MaxBytes
	if limit <= 0 {
		limit = defaultMaxRead
	}
	res, err := r.runBinary(ctx, "cat -- "+QuotePath(path), "", limit+1)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, commandError(res)
	}
	if res.Truncated || len(res.Stdout) > limit {
		return nil, fmt.Errorf("文件超过 %d 字节", limit)
	}
	return []byte(res.Stdout), nil
}

func (r *RemoteFS) ReadHead(ctx context.Context, path string, n int) ([]byte, error) {
	if n <= 0 {
		return nil, nil
	}
	res, err := r.runBinary(ctx, fmt.Sprintf("head -c %d -- %s", n, QuotePath(path)), "", n)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, commandError(res)
	}
	return []byte(res.Stdout), nil
}

// linesScript 输出文件 $1 从第 $2 行起的最多 $3 行，不超过 $4 字节。
const linesScript = `exec < "$1" || exit 1; tail -n "+$2" | head -n "$3" | head -c "$4"`

func (r *RemoteFS) ReadLines(ctx context.Context, path string, from, n, maxBytes int) ([]byte, error) {
	res, err := r.runBinary(ctx, shScript(linesScript, QuotePath(path),
		strconv.Itoa(from), strconv.Itoa(n), strconv.Itoa(maxBytes)), "", maxBytes)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, commandError(res)
	}
	return []byte(res.Stdout), nil
}

func (r *RemoteFS) Replace(ctx context.Context, path string, old, data []byte) error {
	return r.put(ctx, path, path, old, data)
}

func (r *RemoteFS) Create(ctx context.Context, path string, data []byte) error {
	return r.put(ctx, path, "", nil, data)
}

func (r *RemoteFS) Move(ctx context.Context, src, dst string, old, data []byte) error {
	return r.put(ctx, dst, src, old, data)
}

func (r *RemoteFS) Remove(ctx context.Context, path string, old []byte) error {
	sha, md5 := sums(old)
	return r.change(ctx, shScript(removeScript, QuotePath(path), sha, md5), nil, "已经删掉")
}

func (r *RemoteFS) RemoveLink(ctx context.Context, path string) error {
	return r.change(ctx, shScript(removeLinkScript, QuotePath(path)), nil, "已经删掉")
}

func (r *RemoteFS) MkdirAll(ctx context.Context, path string) error {
	res, err := r.run(ctx, "mkdir -p -- "+QuotePath(path), "", 64<<10)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return commandError(res)
	}
	return nil
}

// CommandError 是远端命令以非零退出码结束时的错误。
type CommandError struct {
	Code   int
	Stderr string
}

func (e *CommandError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = fmt.Sprintf("退出码 %d", e.Code)
	}
	return msg
}

func commandError(res Result) error {
	return &CommandError{Code: res.ExitCode, Stderr: res.Stderr}
}
