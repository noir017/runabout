package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Warnings 返回加载时发现的、不至于拒绝启动的问题，由启动流程打进日志。
func (c *Config) Warnings() []string { return c.warnings }

// configFilePatterns 返回保护配置文件本身的黑名单：文件、它的备份，以及同目录的 .env*。
// 这些文件里有静态令牌明文与密码哈希，被读出等于把别的凭据的权限也交出去，被改掉则
// 下次重启策略就变了。经软链加载时，链接与真实位置都要挡。
func configFilePatterns(file string) []string {
	dir, base := filepath.Split(file)
	var pats []string
	for _, p := range uniq(file, filepath.Join(realPath(dir), base), realPath(file)) {
		g := escapeGlob(p)
		pats = append(pats, g, g+".*", g+"~", escapeGlob(filepath.Dir(p))+"/.env*")
	}
	return uniq(pats...)
}

// loosePermission 报告配置文件是否能被不相干的用户读到。属组可读只在服务自己就是属主时
// 才算多余：root 属主、服务用户靠属组读取（640）是正常的部署方式。
func loosePermission(file string) string {
	fi, err := os.Stat(file)
	if err != nil {
		return ""
	}
	perm := fi.Mode().Perm()
	st, ok := fi.Sys().(*syscall.Stat_t)
	owned := ok && int(st.Uid) == os.Geteuid()
	if perm&0o004 == 0 && (perm&0o040 == 0 || !owned) {
		return ""
	}
	return fmt.Sprintf("配置文件 %s 的权限是 %04o，别的用户也能读到里面的令牌与密码哈希；建议 chmod 600", file, perm)
}

// realPath 解开路径里已存在部分的软链接，保留尚不存在的尾部。
func realPath(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for cur := p; ; {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// escapeGlob 让一个真实路径能原样当 glob 用。花括号没有转义写法，换成 ? 匹配任意单字符。
func escapeGlob(p string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `{`, `?`, `}`, `?`).Replace(p)
}

func uniq(in ...string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
