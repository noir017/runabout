//go:build !linux

package fleet

// copyXattrs 只在 Linux 上实现。
func copyXattrs(from, to string) error { return nil }
