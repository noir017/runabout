package globmatch

import "testing"

func TestMatch(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"*.go", "main.go", true},
		{"*.go", "cmd/main.go", false},
		{"**/*.go", "cmd/a/main.go", true},
		{"**/*.go", "main.go", true},
		{"/proc/**", "/proc/1/status", true},
		{"/proc/**", "/proc", false},
		{"~/.ssh/id_*", "~/.ssh/id_rsa", true},
		{"**/.ssh/id_*", "/home/alice/.ssh/id_rsa", true},
		{"**/.ssh/id_*", "/root/.ssh/id_ed25519", true},
		{"**/.ssh/id_*", "~/.ssh/id_rsa", true},
		{"**/.ssh/id_*", "/home/alice/.ssh/known_hosts", false},
		{"**/.aws/credentials", "/home/alice/.aws/credentials", true},
		{"**/.netrc", ".netrc", true},
		{"internal/{mcp,auth}/*.go", "internal/auth/oauth.go", true},
		{"internal/{mcp,auth}/*.go", "internal/tools/shell.go", false},
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/y/b", true},
		{"*_test.go", "shell_test.go", true},
	}
	for _, c := range cases {
		if got := Match(c.pattern, c.name); got != c.want {
			t.Errorf("Match(%q, %q) = %v, 期望 %v", c.pattern, c.name, got, c.want)
		}
	}
}

func TestValidate(t *testing.T) {
	for _, p := range []string{"", "/a/**", "**/.ssh/id_*", "/a/{b,c}/d", "/a/{b,{c,d}}", "/a/[a-z]?", "/a/[^x]*", "/a/[{]b", `/a/\[b`, "~/x"} {
		if err := Validate(p); err != nil {
			t.Errorf("%q 应合法: %v", p, err)
		}
	}
	for _, p := range []string{"/a/[b/**", "/a/[]", "/a/{b,c", "/a/b}", "/a/{b,[c}/d", `/a/b\`, "/a/[b/c]"} {
		if Validate(p) == nil {
			t.Errorf("%q 应报错", p)
		}
	}
}

func TestOverlaps(t *testing.T) {
	cases := []struct {
		pattern, glob string
		want          bool
	}{
		{"**/.ssh/id_*", "/home/u/.ssh/*", true},
		{"**/.ssh/id_*", "/home/u/.ssh/id_r?a", true},
		{"**/.ssh/id_*", "/home/u/.s*/id_rsa", true},
		{"**/.ssh/id_*", "/home/*/.ssh/[a-z]d*", true},
		{"**/.ssh/id_*", "/home/u/.ssh/config*", false},
		{"**/.ssh/id_*", "/home/u/*/id_rsa", false}, // * 不匹配 .ssh
		{"**/.ssh/*_rsa", "/home/u/.ssh/*_key", false},
		{"**/.ssh/*_rsa", "/home/u/.ssh/a*a", true},
		{"/etc/shadow", "/etc/*", true},
		{"/etc/shadow", "/etc/*.conf", false},
		{"/etc/shadow", "/etc/s????w", true},
		{"/etc/shadow", "/etc/s???w", false},
		{"/etc/shadow", "/etc/*/x", false},
		{"**/.netrc", "/home/u/*", false},
		{"**/.netrc", "/home/u/.*", true},
		{"/srv/{a,b}/key", "/srv/b/k*", true},
		{"/srv/keys/**", "/srv/k*/x", true},
		{"/srv/keys/**", "/srv/k*", false},
		{"/a/**/b", "/a/*", true},
		{"/a/b", "/a/[", false},
	}
	for _, tc := range cases {
		if got := Overlaps(tc.pattern, tc.glob); got != tc.want {
			t.Errorf("Overlaps(%q, %q) = %v，应为 %v", tc.pattern, tc.glob, got, tc.want)
		}
	}
}
