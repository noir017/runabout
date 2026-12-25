package fleet

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrConflict 表示写之前核对时发现，文件内容已经不是读到时的样子。
var ErrConflict = errors.New("文件在读取之后被别的程序改过，为免盖掉那次改动，没有写入")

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
	// WriteFile 覆盖写入。远端必须原地覆盖（cat > 文件），保住 inode；
	// mode 只在新建文件时对本地实现有意义。
	WriteFile(ctx context.Context, path string, data []byte, mode os.FileMode) error
	// Replace 把已有文件的内容换成 data。old 是先前读到的内容，写之前再核对一次，
	// 对不上就返回 ErrConflict，不动文件。
	Replace(ctx context.Context, path string, old, data []byte) error
	Remove(ctx context.Context, path string) error
	MkdirAll(ctx context.Context, path string) error
}

// LocalFS 直接操作本机文件，写入保持"临时文件 + rename"。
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

func (LocalFS) WriteFile(_ context.Context, path string, data []byte, mode os.FileMode) error {
	// 没指定权限时保持已有文件的权限；新文件用 0644。
	if mode == 0 {
		mode = 0o644
		if st, err := os.Stat(path); err == nil {
			mode = st.Mode().Perm()
		}
	}
	return atomicWrite(path, data, mode, nil)
}

func (LocalFS) Replace(_ context.Context, path string, old, data []byte) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	return atomicWrite(path, data, st.Mode().Perm(), func() error {
		now, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Equal(now, old) {
			return ErrConflict
		}
		return nil
	})
}

func (LocalFS) Remove(_ context.Context, path string) error { return os.Remove(path) }

func (LocalFS) MkdirAll(_ context.Context, path string) error { return os.MkdirAll(path, 0o755) }

// atomicWrite 先写同目录临时文件再改名。check 非 nil 时在改名前一刻执行，报错就放弃。
func atomicWrite(path string, data []byte, mode os.FileMode, check func() error) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return err
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	return os.Rename(tmpName, path)
}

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

func (r *RemoteFS) WriteFile(ctx context.Context, path string, data []byte, _ os.FileMode) error {
	// 必须是 cat > 文件：临时文件加 rename 会换 inode，单文件 bind mount 会失效。
	res, err := r.run(ctx, "cat > "+QuotePath(path), string(data), 64<<10)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return commandError(res)
	}
	return nil
}

// replaceScript 核对 $1 的内容摘要（$2 是 sha256，$3 是 md5，用机器上有的那个），
// 一致才把标准输入写进去。
const replaceScript = `if command -v sha256sum >/dev/null 2>&1; then got=$(sha256sum < "$1") want=$2
elif command -v md5sum >/dev/null 2>&1; then got=$(md5sum < "$1") want=$3
else echo '这台机器没有 sha256sum 或 md5sum，无法核对文件有没有被别人改过，没有写入' >&2; exit 93
fi
[ "${got%% *}" = "$want" ] || exit 91
cat > "$1"`

func (r *RemoteFS) Replace(ctx context.Context, path string, old, data []byte) error {
	sha, md := sha256.Sum256(old), md5.Sum(old)
	res, err := r.run(ctx, shScript(replaceScript, QuotePath(path), hex.EncodeToString(sha[:]), hex.EncodeToString(md[:])),
		string(data), 64<<10)
	if err != nil {
		return err
	}
	switch res.ExitCode {
	case 0:
		return nil
	case 91:
		return ErrConflict
	}
	return commandError(res)
}

// shScript 拼出用 POSIX sh 执行 script 的命令，不受登录 shell 是哪种的影响。
// args 依次是脚本里的 $1、$2……，须已按需加好引号，由登录 shell 展开。
func shScript(script string, args ...string) string {
	return "sh -c " + Quote(script) + " sh " + strings.Join(args, " ")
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
