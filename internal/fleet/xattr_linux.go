package fleet

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"syscall"
)

const aclXattrName = "system.posix_acl_access"

// copyXattrs 让 to 的扩展属性和 from 一样：ACL 就存在里面。多出来的 ACL（继承自目录的默认 ACL）去掉，
// 免得多出原来没有的授权；security.* 要特权才能写，写不进的不管。
func copyXattrs(from, to string) error {
	names, err := listXattrs(from)
	if err != nil {
		return nil // 文件系统不支持
	}
	have, _ := listXattrs(to)
	if slices.Contains(have, aclXattrName) && !slices.Contains(names, aclXattrName) {
		if err := syscall.Removexattr(to, aclXattrName); err != nil {
			return &RefusedError{Reason: fmt.Sprintf("整份替换会带上目录默认的 ACL，去不掉（%v）", err)}
		}
	}
	for _, name := range names {
		want, err := readXattr(from, name)
		if err != nil {
			continue // 刚被删掉，或者没有权限看
		}
		if now, err := readXattr(to, name); err == nil && bytes.Equal(now, want) {
			continue
		}
		if err := syscall.Setxattr(to, name, want, 0); err != nil && !strings.HasPrefix(name, "security.") {
			return &RefusedError{Reason: fmt.Sprintf("整份替换保不住原来的扩展属性 %s（%v）", name, err)}
		}
	}
	return nil
}

func listXattrs(path string) ([]string, error) {
	buf, err := growXattr(func(b []byte) (int, error) { return syscall.Listxattr(path, b) })
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(string(buf), func(r rune) bool { return r == 0 }), nil
}

func readXattr(path, name string) ([]byte, error) {
	return growXattr(func(b []byte) (int, error) { return syscall.Getxattr(path, name, b) })
}

// growXattr 调用 read，缓冲区不够就加大再来。内核规定单个属性、全部名字都不超过 64 KB。
func growXattr(read func([]byte) (int, error)) ([]byte, error) {
	buf := make([]byte, 1024)
	n, err := read(buf)
	if err == syscall.ERANGE {
		buf = make([]byte, 64<<10)
		n, err = read(buf)
	}
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}
