package mcp

import (
	"fmt"
	"unicode/utf8"
)

// Truncate 把 s 截到最多 n 字节并加省略号，不会把多字节字符切成两半。
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func sprintf(format string, args ...any) string {
	if len(args) == 0 {
		return format
	}
	return fmt.Sprintf(format, args...)
}
