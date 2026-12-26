package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/policy"
)

func denyBase() *config.Config {
	cfg := config.Default()
	cfg.Auth.StaticTokens = []config.StaticToken{{Name: "t", Token: "x"}}
	cfg.Fleet.Hosts = []config.FleetHost{{Name: "web1"}}
	return cfg
}

// TestBrokenDenyPathsRejected 验证黑名单写错时拒绝启动并指出是哪一项，而不是悄悄不生效。
func TestBrokenDenyPathsRejected(t *testing.T) {
	cases := []struct {
		name string
		edit func(*config.Config)
		want string // 空表示应能启动
	}{
		{"机器名写错", func(c *config.Config) {
			c.Policy.TargetDenyPaths = map[string][]string{"wbe1": {"/srv/**"}}
		}, `policy.target_deny_paths 里的机器 "wbe1"`},
		{"方括号没闭合", func(c *config.Config) { c.Policy.DenyPaths = []string{"/a/**", "/srv/[secret/**"} }, "policy.deny_paths[1]"},
		{"花括号没闭合", func(c *config.Config) { c.Policy.DenyPaths = []string{"/srv/{a,b/**"} }, "policy.deny_paths[0]"},
		{"读黑名单", func(c *config.Config) { c.Policy.ReadDenyPaths = []string{"/srv/[a"} }, "policy.read_deny_paths[0]"},
		{"写黑名单", func(c *config.Config) { c.Policy.WriteDenyPaths = []string{"/srv/[a"} }, "policy.write_deny_paths[0]"},
		{"按机器的黑名单", func(c *config.Config) {
			c.Policy.TargetDenyPaths = map[string][]string{"web1": {"/srv/[a"}}
		}, "policy.target_deny_paths.web1[0]"},
		{"机群里的黑名单", func(c *config.Config) { c.Fleet.Hosts[0].DenyPaths = []string{"/srv/[a"} }, "fleet.hosts[0].deny_paths[0]"},
		{"正常写法", func(c *config.Config) {
			c.Policy.DenyPaths = []string{"~/x/**", "/srv/{a,b}/[a-z]?.key", "**/*.pem", "/srv/plain", ""}
			c.Policy.TargetDenyPaths = map[string][]string{" web1 ": {"/x"}, "local": {"/y"}}
		}, ""},
		{"不暴露本机时写了 local", func(c *config.Config) {
			no := false
			c.Fleet.ExposeLocal = &no
			c.Policy.TargetDenyPaths = map[string][]string{"local": {"/y"}}
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := denyBase()
			tc.edit(cfg)
			err := cfg.Normalize()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("不该报错: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("应拒绝启动并指出 %s，实际: %v", tc.want, err)
			}
		})
	}
}

// TestDenyDirectoryCoversContents 验证黑名单写目录名就连里面的东西一起挡，带不带末尾斜杠都一样。
func TestDenyDirectoryCoversContents(t *testing.T) {
	cfg := denyBase()
	cfg.Policy.DenyPaths = []string{"/srv/private", "/srv/slash/", "**/vault", "/srv/{one,two}", "/opt/*"}
	cfg.Policy.TargetDenyPaths = map[string][]string{" web1 ": {"/srv/web"}}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	guard := policy.NewPathGuard(cfg.Policy, "/")
	for p, denied := range map[string]bool{
		"/srv/private": true, "/srv/private/key": true, "/srv/private/a/b": true,
		"/srv/slash": true, "/srv/slash/key": true, "/home/x/vault/key": true,
		"/srv/one/key": true, "/srv/two/key": true, "/srv/web/key": true,
		"/srv/privateer": false, "/srv/other/key": false,
		"/opt/a": true, "/opt/a/b": false, // * 不跨层，照旧
	} {
		if got := guard.ForTarget("web1").IsReadDeniedLiteral(p); got != denied {
			t.Errorf("%s 是否拒绝应为 %v，实际 %v", p, denied, got)
		}
	}
}

// TestDataDirSpellings 验证 data_dir 的各种写法都落到绝对路径，自动加的保护真的挡得住 oauth.json。
func TestDataDirSpellings(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, cwd := filepath.Join(root, "home"), filepath.Join(root, "cwd")
	mkfile := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mkfile(filepath.Join(home, "keep"))
	mkfile(filepath.Join(cwd, "keep"))
	mkfile(filepath.Join(root, "real", "oauth.json"))
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Chdir(cwd)

	load := func(dataDir string) *config.Config {
		t.Helper()
		cfg := denyBase()
		cfg.Server.DataDir = dataDir
		if err := cfg.Normalize(); err != nil {
			t.Fatalf("data_dir=%q: %v", dataDir, err)
		}
		return cfg
	}
	guarded := func(cfg *config.Config, file string) {
		t.Helper()
		if !policy.NewPathGuard(cfg.Policy, cwd).IsReadDenied(file) {
			t.Errorf("data_dir=%s 时 %s 应读不到", cfg.Server.DataDir, file)
		}
	}
	for in, want := range map[string]string{
		"state":                     filepath.Join(cwd, "state"),
		"~/state":                   filepath.Join(home, "state"),
		filepath.Join(root, "link"): filepath.Join(root, "link"),
	} {
		cfg := load(in)
		if cfg.Server.DataDir != want {
			t.Errorf("data_dir=%q 应为 %s，实际 %s", in, want, cfg.Server.DataDir)
		}
		if cfg.Audit.File != filepath.Join(want, "audit.jsonl") {
			t.Errorf("审计文件应跟着 data_dir 走，实际 %s", cfg.Audit.File)
		}
		mkfile(filepath.Join(want, "oauth.json"))
		guarded(cfg, filepath.Join(want, "oauth.json"))
	}
	guarded(load(filepath.Join(root, "link")), filepath.Join(root, "real", "oauth.json"))

	// 旧版本不展开 ~，会在启动目录下建一个名叫 ~ 的目录。状态还在那里就接着用，免得升级后授权全丢。
	legacy := filepath.Join(cwd, "~", "old")
	mkfile(filepath.Join(legacy, "oauth.json"))
	cfg := load("~/old")
	if cfg.Server.DataDir != legacy || !strings.Contains(strings.Join(cfg.Warnings(), "\n"), legacy) {
		t.Errorf("应沿用 %s 并提醒，实际 %s %q", legacy, cfg.Server.DataDir, cfg.Warnings())
	}
	guarded(cfg, filepath.Join(legacy, "oauth.json"))
	mkfile(filepath.Join(home, "old", "oauth.json"))
	if cfg := load("~/old"); cfg.Server.DataDir != filepath.Join(home, "old") {
		t.Errorf("挪到家目录后应改用新位置，实际 %s", cfg.Server.DataDir)
	}
}

// 进程的环境变量里常有令牌，runabout 自己的也在其中：env_strip_prefixes 特意不带给子 shell 的，
// 不能从 /proc 里绕回来。名单被配置覆盖掉时也要在。
func TestProcessEnvironIsProtected(t *testing.T) {
	cfg := denyBase()
	cfg.Policy.ReadDenyPaths = []string{"/etc/shadow"}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	g, err := policy.NewShellGuard(cfg.Policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	for cmd, want := range map[string]policy.Action{
		"cat /proc/self/environ":                          policy.ActionConfirm,
		`tr '\0' '\n' < /proc/$PPID/environ`:              policy.ActionConfirm,
		`xargs -0 -n1 echo < /proc/1/task/1/environ`:      policy.ActionConfirm,
		"sudo strings /proc/1234/environ | grep -i token": policy.ActionConfirm,
		"cat /proc/self/status /proc/cpuinfo":             policy.ActionAllow,
		"ls -l /proc/1234/environ":                        policy.ActionAllow,
		"cat ./environ":                                   policy.ActionAllow,
	} {
		if v := g.Inspect(cmd); v.Action != want {
			t.Errorf("%q 本应为 %s，实际 %s", cmd, want, v.Action)
		}
	}
}
