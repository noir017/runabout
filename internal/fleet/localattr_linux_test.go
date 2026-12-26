package fleet

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// aclXattr 拼出 user::rw-,user:12345:rw-,group::---,mask::rw-,other::--- 的扩展属性原文。
func aclXattr() []byte {
	out := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range [][3]uint32{{1, 6, ^uint32(0)}, {2, 6, 12345}, {4, 0, ^uint32(0)}, {16, 6, ^uint32(0)}, {32, 0, ^uint32(0)}} {
		out = binary.LittleEndian.AppendUint16(out, uint16(e[0]))
		out = binary.LittleEndian.AppendUint16(out, uint16(e[1]))
		out = binary.LittleEndian.AppendUint32(out, e[2])
	}
	return out
}

func getXattr(t *testing.T, path, name string) string {
	t.Helper()
	buf := make([]byte, 4096)
	n, err := syscall.Getxattr(path, name, buf)
	if errors.Is(err, syscall.ENODATA) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(buf[:n])
}

// 整份替换时 ACL 和扩展属性跟着原文件走。ACL 丢了不只是少一条授权：
// 有 ACL 时权限位里的"组"其实是掩码，单独留下来就成了给属组的权限。
func TestLocalReplaceKeepsACL(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(f, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setxattr(f, "system.posix_acl_access", aclXattr(), 0); err != nil {
		t.Skipf("文件系统不支持 ACL: %v", err)
	}
	_ = syscall.Setxattr(f, "user.note", []byte("keep"), 0)
	note := getXattr(t, f, "user.note")
	if err := (LocalFS{}).Replace(context.Background(), f, []byte("old\n"), []byte("new\n")); err != nil {
		t.Fatal(err)
	}
	if getXattr(t, f, "system.posix_acl_access") != string(aclXattr()) {
		t.Error("ACL 丢了")
	}
	if got := getXattr(t, f, "user.note"); got != note {
		t.Errorf("扩展属性变成了 %q", got)
	}
	if st, _ := os.Stat(f); st.Mode().Perm() != 0o660 {
		t.Errorf("权限变成了 %v", st.Mode())
	}

	// 改名也一样。
	g := filepath.Join(dir, "b.txt")
	if err := (LocalFS{}).Move(context.Background(), f, g, []byte("new\n"), []byte("new\n")); err != nil {
		t.Fatal(err)
	}
	if getXattr(t, g, "system.posix_acl_access") != string(aclXattr()) {
		t.Error("改名后 ACL 丢了")
	}
}

// 目录带默认 ACL 时，临时文件会继承它；原文件没有的授权不能就这么多出来。
func TestLocalReplaceDoesNotInheritDefaultACL(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(f, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f, 0o660); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setxattr(dir, "system.posix_acl_default", aclXattr(), 0); err != nil {
		t.Skipf("文件系统不支持 ACL: %v", err)
	}
	if err := (LocalFS{}).Replace(context.Background(), f, []byte("old\n"), []byte("new\n")); err != nil {
		t.Fatal(err)
	}
	if getXattr(t, f, "system.posix_acl_access") != "" {
		t.Error("多出了目录默认的 ACL")
	}
	if st, _ := os.Stat(f); st.Mode().Perm() != 0o660 {
		t.Errorf("权限变成了 %v", st.Mode())
	}
}

// 没有写权限的文件不能靠"临时文件加改名"绕过去，和远端一致。
func TestLocalReplaceRespectsReadOnlyFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不受权限位约束")
	}
	f := filepath.Join(t.TempDir(), "ro.txt")
	if err := os.WriteFile(f, []byte("old\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	err := (LocalFS{}).Replace(context.Background(), f, []byte("old\n"), []byte("new\n"))
	if !errors.Is(err, os.ErrPermission) {
		t.Errorf("只读文件应报没有权限，实际 %v", err)
	}
	if data, _ := os.ReadFile(f); string(data) != "old\n" {
		t.Errorf("只读文件被改成了 %q", data)
	}
}
