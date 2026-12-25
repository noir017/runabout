package fleet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrConflict 表示写之前核对时发现，文件内容已经不是读到时的样子。
	ErrConflict = errors.New("文件在读取之后被别的程序改过，为免盖掉那次改动，没有写入")
	// ErrExist 表示要新建的路径上已经有东西。
	ErrExist = errors.New("已存在同名文件，没有盖掉它")
)

// UncertainError 表示写的途中断了，不知道最后有没有写成。
type UncertainError struct{ Err error }

func (e *UncertainError) Error() string {
	return fmt.Sprintf("写的途中断了（%v）。文件要么还是原样，要么已经整份写成，不会只写一半", e.Err)
}

func (e *UncertainError) Unwrap() error { return e.Err }

// RefusedError 表示这个文件没法用"临时文件加改名"整份替换，文件没动。
type RefusedError struct{ Reason string }

func (e *RefusedError) Error() string { return e.Reason }

// FileInfo 是 Stat 的最小信息集，本机与远端保持一致。
type FileInfo struct {
	// RealPath 是解开软链后的路径，同一个文件的不同写法得到同一个值。
	RealPath string
	Size     int64
	Mode     os.FileMode
	ModTime  time.Time
	IsDir    bool
}

// FS 是文件工具的操作面。远端实现经 Runner 执行 stat/cat 等命令。
type FS interface {
	Stat(ctx context.Context, path string) (FileInfo, error)
	ReadFile(ctx context.Context, path string) ([]byte, error)
	// ReadHead 只读文件开头 n 字节，用来嗅探图片 magic，避免为判断类型
	// 把整个大文件拉回来。
	ReadHead(ctx context.Context, path string, n int) ([]byte, error)

	// 下面三个写入都是"整份写成，或者原样不动"；说不准时返回 *UncertainError。
	// old 是先前读到的内容，动手前再核对一次，对不上返回 ErrConflict。

	// Replace 把已有文件的内容换成 data，权限不变。path 须是解开软链之后的路径。
	Replace(ctx context.Context, path string, old, data []byte) error
	// Create 新建文件；path 上已经有东西（包括悬空的软链）时返回 ErrExist。
	Create(ctx context.Context, path string, data []byte) error
	// Move 把 src 改名为 dst，同时把内容换成 data，权限跟着 src。dst 已有东西时返回 ErrExist。
	Move(ctx context.Context, src, dst string, old, data []byte) error

	Remove(ctx context.Context, path string) error
	MkdirAll(ctx context.Context, path string) error
}

// LocalFS 直接操作本机文件。
type LocalFS struct{}

func (LocalFS) Stat(_ context.Context, path string) (FileInfo, error) {
	st, err := os.Stat(path)
	if err != nil {
		return FileInfo{}, err
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return FileInfo{}, err
	}
	return FileInfo{RealPath: real, Size: st.Size(), Mode: st.Mode().Perm(), ModTime: st.ModTime(), IsDir: st.IsDir()}, nil
}

func (LocalFS) ReadFile(_ context.Context, path string) ([]byte, error) {
	return os.ReadFile(path)
}

func (LocalFS) ReadHead(_ context.Context, path string, n int) ([]byte, error) {
	if n <= 0 {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	return buf[:read], nil
}

func (LocalFS) Remove(_ context.Context, path string) error { return os.Remove(path) }

func (LocalFS) MkdirAll(_ context.Context, path string) error { return os.MkdirAll(path, 0o755) }

// RemoteFS 通过 Runner 操作远端文件。
type RemoteFS struct {
	Runner Runner
	Target string
	// MaxBytes 是单次读取上限，超过直接报错而不是截断。
	MaxBytes int
}

func (r *RemoteFS) run(ctx context.Context, command string, stdin string, maxOut int) (Result, error) {
	return r.runMode(ctx, command, stdin, maxOut, false)
}

// runBinary 收集原始字节，不做 UTF-8 对齐；读文件内容必须走这里。
func (r *RemoteFS) runBinary(ctx context.Context, command string, stdin string, maxOut int) (Result, error) {
	return r.runMode(ctx, command, stdin, maxOut, true)
}

func (r *RemoteFS) runMode(ctx context.Context, command string, stdin string, maxOut int, binary bool) (Result, error) {
	return r.Runner.Run(ctx, Spec{
		Target:         r.Target,
		Command:        command,
		Stdin:          stdin,
		MaxOutputBytes: maxOut,
		Binary:         binary,
	})
}

func (r *RemoteFS) Stat(ctx context.Context, path string) (FileInfo, error) {
	// %f 是原始 mode（十六进制），不带本地化文本，busybox 与 GNU stat 都支持。
	res, err := r.run(ctx, "stat -L -c '%s|%f|%Y' -- "+QuotePath(path)+" && readlink -f -- "+QuotePath(path), "", 64<<10)
	if err != nil {
		return FileInfo{}, err
	}
	if res.ExitCode != 0 {
		return FileInfo{}, commandError(res)
	}
	line, real, _ := strings.Cut(res.Stdout, "\n")
	parts := strings.SplitN(strings.TrimSpace(line), "|", 3)
	if len(parts) != 3 {
		return FileInfo{}, fmt.Errorf("无法解析 stat 输出: %q", strings.TrimSpace(res.Stdout))
	}
	size, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return FileInfo{}, fmt.Errorf("无法解析文件大小 %q", parts[0])
	}
	raw, err := strconv.ParseUint(parts[1], 16, 32)
	if err != nil {
		return FileInfo{}, fmt.Errorf("无法解析文件权限 %q", parts[1])
	}
	mtime, _ := strconv.ParseInt(parts[2], 10, 64)
	return FileInfo{
		RealPath: strings.TrimSuffix(real, "\n"),
		Size:     size,
		Mode:     os.FileMode(raw & 0o777),
		ModTime:  time.Unix(mtime, 0),
		IsDir:    raw&0o170000 == 0o040000,
	}, nil
}

func (r *RemoteFS) ReadFile(ctx context.Context, path string) ([]byte, error) {
	limit := r.MaxBytes
	if limit <= 0 {
		limit = 4 << 20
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

func (r *RemoteFS) Replace(ctx context.Context, path string, old, data []byte) error {
	return r.put(ctx, path, path, old, data)
}

func (r *RemoteFS) Create(ctx context.Context, path string, data []byte) error {
	return r.put(ctx, path, "", nil, data)
}

func (r *RemoteFS) Move(ctx context.Context, src, dst string, old, data []byte) error {
	return r.put(ctx, dst, src, old, data)
}

func (r *RemoteFS) Remove(ctx context.Context, path string) error {
	res, err := r.run(ctx, "rm -f -- "+QuotePath(path), "", 64<<10)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return commandError(res)
	}
	return nil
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
