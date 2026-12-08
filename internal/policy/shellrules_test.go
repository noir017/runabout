package policy

import "testing"

// TestCopySourceUnresolvedIsReadOnly 确认 cp/rsync/scp 的源解析不出来时不再要求确认，
// 目标解析不出来、mv 的源和目标解析不出来时照旧确认。
func TestCopySourceUnresolvedIsReadOnly(t *testing.T) {
	g := newTestGuard(t)
	allowed := []string{
		`cp "$SRC" ./backup/`,
		`cp -a "$SRC" "${SRC}.bak-1"`,
		`rsync -a "$SRC/" /tmp/mirror/`,
		`scp "$FILE" backup-host:/tmp/x`,
	}
	for _, cmd := range allowed {
		if v := g.Inspect(cmd); v.Blocked() {
			t.Errorf("复制命令的源只是被读取，本应放行: %q\n%s", cmd, v.Explain())
		}
	}
	confirms := []string{
		`cp ./a "$DEST"`,
		`cp -t "$DEST" a b`,
		`rsync -a --remove-source-files "$SRC" /tmp/x/`,
		`mv "$SRC" ./dest`,
		`mv ./build "$DEST"`,
		`cp "$SRC" /etc/nginx/nginx.conf`,
	}
	for _, cmd := range confirms {
		if v := g.Inspect(cmd); v.Action != ActionConfirm {
			t.Errorf("%q 本应要求确认，实际 %s\n%s", cmd, v.Action, v.Explain())
		}
	}
}
