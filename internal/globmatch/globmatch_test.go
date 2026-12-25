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
