package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// 本机写文件和远端的 putScript 是同一套规矩：先在同目录写好一份完整的临时文件，
// 核对原文件没被别人动过，再用一次改名换上去。

func (LocalFS) Replace(_ context.Context, path string, old, data []byte) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return ErrConflict
	}
	// 改名只看目录的权限，只读文件也换得掉；没有权限写它的人不该借此改动它。
	const writable = 2 // W_OK
	if err := syscall.Access(path, writable); errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS) {
		return fmt.Errorf("没有写 %s 的权限: %w", path, err)
	}
	if err := refuseHardLinked(path, st); err != nil {
		return err
	}
	if at := mountedAlone(path); at != "" {
		return &RefusedError{Reason: fmt.Sprintf("%s 被单独挂载到了 %s（多半是容器），改名替换后那边看到的仍是旧内容", path, at)}
	}
	tmp, err := stageLike(filepath.Dir(path), data, path, st)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := unchanged(path, old); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (l LocalFS) Create(_ context.Context, path string, data []byte) error {
	mode := l.NewFileMode
	if mode == 0 {
		mode = 0o644
	}
	tmp, err := stage(filepath.Dir(path), data, func(f *os.File) error { return f.Chmod(mode) })
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	return publish(tmp, path)
}

func (LocalFS) Move(_ context.Context, src, dst string, old, data []byte) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	// src 是软链时只移走链接本身，它指向的文件不动，有几个硬链接都不要紧。
	if lst, err := os.Lstat(src); err != nil {
		return err
	} else if err := refuseHardLinked(src, lst); err != nil {
		return err
	}
	tmp, err := stageLike(filepath.Dir(dst), data, src, st)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := unchanged(src, old); err != nil {
		return err
	}
	if err := publish(tmp, dst); err != nil {
		return err
	}
	if err := os.Remove(src); err != nil {
		os.Remove(dst)
		return fmt.Errorf("旧文件删不掉，改名已撤回: %w", err)
	}
	return nil
}

// refuseHardLinked 在文件还有别的名字时返回错误：整份替换只换得了这一个名字。
func refuseHardLinked(path string, st os.FileInfo) error {
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && st.Mode().IsRegular() && sys.Nlink > 1 {
		return &RefusedError{Reason: fmt.Sprintf("%s 有 %d 个硬链接，整份替换会让其它名字下仍是旧内容", path, sys.Nlink)}
	}
	return nil
}

// stageLike 写好临时文件，并照着原文件 from（状态是 like）设好属主、属组、ACL 和权限；设不成就拒绝。
func stageLike(dir string, data []byte, from string, like os.FileInfo) (string, error) {
	return stage(dir, data, func(f *os.File) error {
		st, err := f.Stat()
		if err != nil {
			return err
		}
		want, ok1 := like.Sys().(*syscall.Stat_t)
		have, ok2 := st.Sys().(*syscall.Stat_t)
		if ok1 && ok2 && (want.Uid != have.Uid || want.Gid != have.Gid) {
			if err := f.Chown(int(want.Uid), int(want.Gid)); err != nil {
				return &RefusedError{Reason: fmt.Sprintf("整份替换保不住原来的属主（%d:%d 会变成 %d:%d）",
					want.Uid, want.Gid, have.Uid, have.Gid)}
			}
		}
		if err := copyXattrs(from, f.Name()); err != nil {
			return err
		}
		// 放在最后：chown 会清掉 setuid / setgid，去掉 ACL 会改动属组的权限位。
		return f.Chmod(like.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky))
	})
}

func (LocalFS) Remove(_ context.Context, path string, old []byte) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return ErrConflict
	}
	if err := unchanged(path, old); err != nil {
		return err
	}
	return os.Remove(path)
}

func (LocalFS) RemoveLink(_ context.Context, path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink == 0 {
		return ErrConflict
	}
	return os.Remove(path)
}

// stage 在 dir 里写好一份完整的临时文件，返回路径；失败时不留东西。attrs 给它设权限等属性。
func stage(dir string, data []byte, attrs func(*os.File) error) (name string, err error) {
	tmp, err := os.OpenFile(filepath.Join(dir, tempName()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS) {
		return "", &RefusedError{Reason: fmt.Sprintf("目录 %s 不可写，没法在里面先写临时文件再改名", dir)}
	}
	if err != nil {
		return "", fmt.Errorf("目录 %s 里建不了临时文件，没法整份替换: %w", dir, err)
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return "", err
	}
	if err := attrs(tmp); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	return tmp.Name(), tmp.Close()
}

// unchanged 核对 path 的内容仍是先前读到的 old。
func unchanged(path string, old []byte) error {
	now, err := readRegular(path, len(old)+1)
	if err != nil {
		return err
	}
	if !bytes.Equal(now, old) {
		return ErrConflict
	}
	return nil
}

// publish 让写好的 tmp 以 path 这个名字出现；那里已经有东西时返回 ErrExist，绝不盖掉。
func publish(tmp, path string) error {
	err := os.Link(tmp, path)
	if errors.Is(err, os.ErrExist) {
		return ErrExist
	}
	if err == nil {
		return nil
	}
	// 文件系统不支持硬链接：先独占地建一个空文件占住名字，再改名盖上去。
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return ErrExist
	}
	if err != nil {
		return err
	}
	f.Close()
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

// mountedAlone 报告 path 这个文件有没有被单独挂载到别处（典型的是 docker -v 文件:文件），
// 返回挂载点。这种挂载认的是 inode，换上新文件之后那边看到的一直是旧内容。
// 靠读各进程的 mountinfo，看不到的（非 Linux、/proc 开了 hidepid）当作没有。
// 远端的同一段逻辑在 putScript 里。
func mountedAlone(path string) string {
	self, err := os.ReadFile(filepath.Join(procDir, "self", "mountinfo"))
	if err != nil {
		return ""
	}
	// 先看 path 在哪个挂载里，算出它在那个文件系统内部的路径。
	var at, dev, root string
	eachMount(self, func(d, r, point string) bool {
		if (point == "/" || path == point || strings.HasPrefix(path, point+"/")) && len(point) >= len(at) {
			at, dev, root = point, d, r
		}
		return true
	})
	if at == "" {
		return ""
	}
	inner := strings.TrimSuffix(root, "/") + strings.TrimPrefix(path, strings.TrimSuffix(at, "/"))
	tables, _ := filepath.Glob(filepath.Join(procDir, "[0-9]*", "mountinfo"))
	for _, table := range tables {
		data, err := os.ReadFile(table)
		if err != nil {
			continue
		}
		found := ""
		eachMount(data, func(d, r, point string) bool {
			if d == dev && r == inner {
				found = point
			}
			return found == ""
		})
		if found != "" {
			return found
		}
	}
	return ""
}

// eachMount 遍历一份 mountinfo，fn 收到设备号、挂载的是文件系统里的哪个路径、挂载点；返回 false 就停。
func eachMount(table []byte, fn func(dev, root, point string) bool) {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for line := range strings.Lines(string(table)) {
		f := strings.Fields(line)
		if len(f) >= 5 && !fn(f[2], unescape.Replace(f[3]), unescape.Replace(f[4])) {
			return
		}
	}
}
