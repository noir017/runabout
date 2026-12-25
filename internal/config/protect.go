package config

import (
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/noir017/runabout/internal/globmatch"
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

// normalizeDataDir 展开 data_dir 开头的 ~ 并转成绝对路径。黑名单按绝对路径比对，
// 相对写法会让自动加的保护不生效。
func (c *Config) normalizeDataDir() error {
	dir := strings.TrimSpace(c.Server.DataDir)
	if dir == "" {
		return fmt.Errorf("server.data_dir 不能为空")
	}
	abs, legacy, err := absPath("server.data_dir", dir)
	if err != nil {
		return err
	}
	// 旧版本不展开 ~，会在启动目录下建一个名叫 ~ 的目录。状态还在那里就接着用，
	// 换到新位置等于丢掉全部已发出的授权。
	if hasState(legacy) && !hasState(abs) {
		c.warnings = append(c.warnings, fmt.Sprintf("server.data_dir 写的是 %s，但旧版本没有展开 ~，"+
			"OAuth 状态实际在 %s，先继续用它；停服务后把里面的文件挪到 %s 即可", dir, legacy, abs))
		abs = legacy
	}
	c.Server.DataDir = abs
	return nil
}

// normalizeAuditFile 给审计文件填默认位置，写了的和 data_dir 一样展开 ~、转成绝对路径。
func (c *Config) normalizeAuditFile() error {
	file := strings.TrimSpace(c.Audit.File)
	if !c.Audit.Enabled {
		return nil
	}
	if file == "" {
		c.Audit.File = filepath.Join(c.Server.DataDir, "audit.jsonl")
		return nil
	}
	abs, legacy, err := absPath("audit.file", file)
	if err != nil {
		return err
	}
	if _, err := os.Stat(legacy); err == nil && legacy != abs {
		c.warnings = append(c.warnings, fmt.Sprintf("audit.file 写的是 %s，旧版本没有展开 ~，"+
			"之前的审计在 %s；从现在起写到 %s", file, legacy, abs))
	}
	c.Audit.File = abs
	return nil
}

// absPath 展开 p 开头的 ~ 并转成绝对路径。legacy 是旧版本不展开 ~ 时落到的位置，没有 ~ 时与 abs 相同。
func absPath(label, p string) (abs, legacy string, err error) {
	if legacy, err = filepath.Abs(p); err != nil {
		return "", "", fmt.Errorf("%s %q 无法转成绝对路径: %w", label, p, err)
	}
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return legacy, legacy, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", fmt.Errorf("%s %q 里的 ~ 无法展开: %w", label, p, err)
	}
	return filepath.Join(home, p[1:]), legacy, nil
}

func hasState(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "oauth.json"))
	return err == nil
}

// normalizeDenyPaths 校验并补全各处黑名单。写错的条目不会报错也不会生效，
// 看上去有保护其实没有，所以拒绝启动。
func (c *Config) normalizeDenyPaths() error {
	p := &c.Policy
	for _, l := range []struct {
		label string
		pats  *[]string
	}{
		{"policy.write_deny_paths", &p.WriteDenyPaths},
		{"policy.read_deny_paths", &p.ReadDenyPaths},
		{"policy.deny_paths", &p.DenyPaths},
	} {
		out, err := denyPatterns(l.label, *l.pats)
		if err != nil {
			return err
		}
		*l.pats = out
	}
	if len(p.TargetDenyPaths) == 0 {
		return nil
	}
	// 本机没暴露时也认它的名字：写了只是用不上，不是写错。
	known := map[string]bool{c.Fleet.LocalTargetName(): true}
	for _, h := range c.Fleet.Hosts {
		known[h.Name] = true
	}
	cleaned := make(map[string][]string, len(p.TargetDenyPaths))
	for _, raw := range slices.Sorted(maps.Keys(p.TargetDenyPaths)) {
		name := c.Fleet.CanonTarget(raw)
		if !known[name] {
			return fmt.Errorf("policy.target_deny_paths 里的机器 %q 不存在；可用的有 %s",
				raw, strings.Join(slices.Sorted(maps.Keys(known)), "、"))
		}
		out, err := denyPatterns("policy.target_deny_paths."+name, p.TargetDenyPaths[raw])
		if err != nil {
			return err
		}
		cleaned[name] = append(cleaned[name], out...)
	}
	p.TargetDenyPaths = cleaned
	return nil
}

// denyPatterns 校验一组黑名单，并让目录名连同里面的东西一起挡：末段不含通配符、
// 或以斜杠结尾的条目补一条 <路径>/**。
func denyPatterns(label string, pats []string) ([]string, error) {
	out := make([]string, 0, len(pats))
	for i, raw := range pats {
		pat := strings.TrimSpace(raw)
		if pat == "" {
			continue
		}
		if err := globmatch.Validate(pat); err != nil {
			return nil, fmt.Errorf("%s[%d] %q 的通配写法不对，不会匹配任何路径：%w", label, i, raw, err)
		}
		isDir := strings.HasSuffix(pat, "/")
		pat = path.Clean(pat)
		out = append(out, pat)
		if isDir || !strings.ContainsAny(path.Base(pat), `*?[\`) {
			out = append(out, strings.TrimSuffix(pat, "/")+"/**")
		}
	}
	return uniq(out...), nil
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
