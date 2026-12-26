package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleettest"
)

// searchSetup 是一种搜索环境：本机或远端，用 rg 还是退回别的命令。
type searchSetup struct {
	name, target string
	d            *Deps
}

// searchSetups 列出全部组合：本机有无 rg；远端有无 rg，没有时登录 shell 和 grep、find
// 用系统的，或全换成 busybox 的。
func searchSetups(t *testing.T) []searchSetup {
	t.Helper()
	var out []searchSetup
	add := func(name, target string, sh fleettest.Shell, rg bool) {
		ssh := fleettest.NewShell(t, sh)
		d, _ := newFleetDepsWithSSH(t, config.Fleet{Hosts: []config.FleetHost{{Name: "web1"}}}, nil, ssh.Path)
		d.Cfg.Tools.Search.UseRipgrep = rg
		out = append(out, searchSetup{name, target, d})
	}
	noRG := t.TempDir()
	for _, name := range []string{"sh", "grep", "find", "head", "tr", "xargs", "sort", "stat", "cat", "ls", "date"} {
		if p, err := exec.LookPath(name); err == nil {
			_ = os.Symlink(p, filepath.Join(noRG, name))
		}
	}
	sh := fleettest.Shell{Argv: []string{"/bin/sh"}}
	add("本机 内置引擎", "local", sh, false)
	add("远端 grep/find", "web1", fleettest.Shell{Argv: []string{"/bin/sh"}, Path: noRG}, true)
	if _, err := exec.LookPath("rg"); err == nil {
		add("本机 rg", "local", sh, true)
		add("远端 rg", "web1", sh, true)
	}
	for _, s := range fleettest.Shells(t) {
		if s.Name == "busybox" {
			add("远端 busybox", "web1", s, true)
			// OpenWrt 的 busybox 默认不带 stat。
			slim := t.TempDir()
			es, _ := os.ReadDir(s.Path)
			for _, e := range es {
				if e.Name() != "stat" {
					_ = os.Symlink(filepath.Join(s.Path, e.Name()), filepath.Join(slim, e.Name()))
				}
			}
			add("远端 busybox 没有 stat", "web1", fleettest.Shell{Argv: []string{filepath.Join(slim, "ash")}, Path: slim}, true)
		}
	}
	return out
}
