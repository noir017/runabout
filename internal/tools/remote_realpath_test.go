package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/policy"
)

// 远端的软链、~ 写法和相对路径，最后落到哪个文件就按哪个文件查黑名单，和本机一致。
func TestRemoteDenyListFollowsRealPath(t *testing.T) {
	d, dir := newFleetDeps(t, config.Fleet{})
	t.Setenv("HOME", dir) // 假 ssh 的家目录
	secret := filepath.Join(dir, "private")
	d.Cfg.Policy.TargetDenyPaths = map[string][]string{"web1": {secret, secret + "/**"}}
	d.Paths = policy.NewPathGuard(d.Cfg.Policy, dir)
	key := filepath.Join(dir, ".ssh", "id_rsa")
	mustWrite(t, key, "KEY-MATERIAL\n")
	mustWrite(t, filepath.Join(secret, "x.txt"), "KEY-MATERIAL\n")
	mustWrite(t, filepath.Join(dir, "plain.txt"), "hello\n")
	for link, to := range map[string]string{
		"notes.txt": key, "sshlink": filepath.Dir(key), "privlink": secret, "ok.txt": filepath.Join(dir, "plain.txt"),
	} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	at := func(p string) string { return filepath.Join(dir, p) }
	denied := func(what string, out string, isErr bool) {
		t.Helper()
		if !isErr || !strings.Contains(out, "敏感路径") {
			t.Errorf("%s 应被黑名单拒绝，实际：%s", what, out)
		}
	}
	for _, p := range []string{at("notes.txt"), at("sshlink/id_rsa"), at("privlink/x.txt"), "~/private/x.txt", "private/x.txt"} {
		out, isErr := call(t, &readTool{d: d}, map[string]any{"target": "web1", "path": p})
		denied("read "+p, out, isErr)
		out, isErr = call(t, &editTool{d: d}, map[string]any{
			"target": "web1", "path": p, "old_string": "KEY", "new_string": "BAD"})
		denied("edit "+p, out, isErr)
		out, isErr = call(t, &applyPatchTool{d: d}, map[string]any{
			"target": "web1", "patch": "*** Begin Patch\n*** Update File: " + p + "\n@@\n-KEY-MATERIAL\n+BAD\n*** End Patch"})
		denied("apply_patch "+p, out, isErr)
		out, _ = call(t, &searchTool{d: d}, map[string]any{"target": "web1", "path": p, "pattern": "MATERIAL"})
		if strings.Contains(out, "KEY-MATERIAL") {
			t.Errorf("search %s 不该搜出内容：%s", p, out)
		}
	}
	// 新建也一样，哪怕中间几级目录还不存在。
	for _, p := range []string{at("sshlink/authorized_keys"), "~/private/new.txt", at("privlink/a/b/new.txt")} {
		out, isErr := call(t, &editTool{d: d}, map[string]any{
			"target": "web1", "path": p, "old_string": "", "new_string": "x\n"})
		denied("edit 新建 "+p, out, isErr)
		out, isErr = call(t, &applyPatchTool{d: d}, map[string]any{
			"target": "web1", "patch": "*** Begin Patch\n*** Add File: " + p + "\n+x\n*** End Patch"})
		denied("apply_patch 新建 "+p, out, isErr)
		out, isErr = call(t, &applyPatchTool{d: d}, map[string]any{
			"target": "web1", "patch": "*** Begin Patch\n*** Update File: plain.txt\n*** Move to: " + p + "\n*** End Patch"})
		denied("apply_patch 改名到 "+p, out, isErr)
	}
	for f, want := range map[string]string{key: "KEY-MATERIAL\n", filepath.Join(secret, "x.txt"): "KEY-MATERIAL\n", at("plain.txt"): "hello\n"} {
		if got := readFile(t, f); got != want {
			t.Errorf("%s 被改动了：%q", f, got)
		}
	}
	onlyFiles(t, secret, "x.txt")
	onlyFiles(t, filepath.Dir(key), "id_rsa")

	// 不相干的软链照常能用。
	if out, isErr := call(t, &readTool{d: d}, map[string]any{"target": "web1", "path": at("ok.txt")}); isErr || !strings.Contains(out, "hello") {
		t.Errorf("普通软链应能读：%s", out)
	}
	if out, isErr := call(t, &editTool{d: d}, map[string]any{
		"target": "web1", "path": "sub/new/a.txt", "old_string": "", "new_string": "x\n"}); isErr {
		t.Errorf("普通位置应能新建：%s", out)
	}
	if out, _ := call(t, &searchTool{d: d}, map[string]any{"target": "web1", "path": at("ok.txt"), "pattern": "hel"}); !strings.Contains(out, "hello") {
		t.Errorf("起点是普通软链时应搜得到：%s", out)
	}
}
