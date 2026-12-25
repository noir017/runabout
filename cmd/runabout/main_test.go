package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

// output 跑一次子命令，返回标准输出。
func output(t *testing.T, args ...string) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	runErr := run(args)
	os.Stdout = old
	w.Close()
	raw, _ := io.ReadAll(r)
	return string(raw), runErr
}

// 任何子命令后面写 --help 都是要看用法，不能报错，更不能真的执行。
func TestHelpFlagPrintsUsage(t *testing.T) {
	for _, args := range [][]string{
		{"--help"}, {"-h"}, {"help"}, {"serve", "--help"}, {"gen-token", "--help"}, {"gen-token", "-h"},
		{"hash-password", "--help"}, {"check-policy", "--help"}, {"clients", "-h"}, {"version", "--help"},
	} {
		out, err := output(t, args...)
		if err != nil || !strings.Contains(out, "用法：") {
			t.Errorf("%v 应打印用法并正常退出，得到 %v:\n%s", args, err, out)
		}
	}
	// 命令自己的 --help 不算。
	if out, err := output(t, "check-policy", "ls", "--help"); err != nil || strings.Contains(out, "用法：") {
		t.Errorf("check-policy 应检查 ls --help 这条命令，得到 %v:\n%s", err, out)
	}
	if out, err := output(t, "gen-token"); err != nil || len(strings.TrimSpace(out)) < 40 {
		t.Errorf("gen-token 应照常生成，得到 %q, %v", out, err)
	}
	for _, name := range []string{"RB_ALLOW_ANON_INITIALIZE", "RB_CONFIG"} {
		if !strings.Contains(usage, name) {
			t.Errorf("用法里漏了 %s", name)
		}
	}
}
