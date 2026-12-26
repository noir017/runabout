package tools

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleettest"
)

// 机器卡住时文件工具到点就返回，不会一直挂着；锁也要放开，恢复之后还能接着改。
func TestRemoteFileToolsTimeOut(t *testing.T) {
	ssh := fleettest.New(t)
	d, _ := newFleetDepsWithSSH(t, config.Fleet{Hosts: []config.FleetHost{{Name: "web1"}}}, nil, ssh.Path)
	d.Cfg.Tools.Shell.DefaultTimeout = 300 * time.Millisecond
	f := filepath.Join(t.TempDir(), "a.txt")
	writeTestFile(t, f, "one\ntwo\n")

	ssh.Hang(t, true)
	start := time.Now()
	for name, do := range map[string]func() (string, bool){
		"read":        func() (string, bool) { return call(t, &readTool{d: d}, map[string]any{"target": "web1", "path": f}) },
		"edit":        func() (string, bool) { return changeFile(t, d, "edit", "web1", f, "one", "1") },
		"apply_patch": func() (string, bool) { return changeFile(t, d, "apply_patch", "web1", f, "one", "1") },
	} {
		if out, isErr := do(); !isErr || !strings.Contains(out, "超时") {
			t.Errorf("%s 应超时报错: %s", name, out)
		}
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("三次调用共用了 %s", d)
	}
	ssh.Hang(t, false)
	d.Cfg.Tools.Shell.DefaultTimeout = 30 * time.Second

	// 读完之后、写回时才卡住：说不准有没有写成，要如实说；锁放开后能接着改。
	stuck, _ := newFleetDepsWithSSH(t, config.Fleet{}, nil, hookSSH(t, "0", 3, "sleep 5"))
	stuck.Cfg.Tools.Shell.DefaultTimeout = 2 * time.Second
	if out, isErr := changeFile(t, stuck, "edit", "web1", f, "one", "1"); !isErr || !strings.Contains(out, "要么还是原样") {
		t.Errorf("写回时卡住，应说明不确定: %s", out)
	}
	stuck.Cfg.Tools.Shell.DefaultTimeout = 30 * time.Second
	if out, isErr := changeFile(t, stuck, "edit", "web1", f, "two", "2"); isErr {
		t.Errorf("恢复之后应能接着改: %s", out)
	}
}
