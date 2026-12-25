package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	tmp, err := stage(filepath.Dir(path), data, st.Mode().Perm())
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := unchanged(path, old); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (LocalFS) Create(_ context.Context, path string, data []byte) error {
	tmp, err := stage(filepath.Dir(path), data, 0o644)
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
	tmp, err := stage(filepath.Dir(dst), data, st.Mode().Perm())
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

// stage 在 dir 里写好一份完整的临时文件，返回路径；失败时不留东西。
func stage(dir string, data []byte, mode os.FileMode) (name string, err error) {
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
	if err := tmp.Chmod(mode); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	return tmp.Name(), tmp.Close()
}

// unchanged 核对 path 的内容仍是先前读到的 old。
func unchanged(path string, old []byte) error {
	now, err := os.ReadFile(path)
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
