package audit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// events 读出文件里每行的事件和用户，每一行都必须能解析。
func events(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		var r Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Errorf("解析不了的行 %q: %v", line, err)
			continue
		}
		out = append(out, r.Event+":"+r.User)
	}
	return out
}

func expect(t *testing.T, path string, want ...string) {
	t.Helper()
	if got := events(t, path); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("%s 里应是 %v，得到 %v", filepath.Base(path), want, got)
	}
}

// 日志被轮转走（改名）或删掉之后，新记录写进原路径的新文件，不用重启。
func TestAuditFollowsRotatedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l := open(t, path)
	defer l.Close()
	l.Write(Record{Event: "e", User: "1"})
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	l.Write(Record{Event: "e", User: "2"})
	expect(t, path+".1", "e:1")
	expect(t, path, "e:2")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	l.Write(Record{Event: "e", User: "3"})
	expect(t, path, "e:3")
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("新文件权限应是 600，得到 %o", st.Mode().Perm())
	}
	if l.State() != "ok" {
		t.Errorf("状态应是 ok，得到 %s", l.State())
	}
}

// limitFileSize 用文件大小上限模拟磁盘写满：超过的部分写不进去，写到一半就断。
func limitFileSize(t *testing.T, n uint64) (restore func()) {
	t.Helper()
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: n, Max: old.Max}); err != nil {
		t.Fatal(err)
	}
	restore = func() { _ = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old) }
	t.Cleanup(restore)
	return restore
}

// 写满时状态变成 failing；恢复后写明丢了几条，不留半截记录。
func TestAuditRecoversFromFullDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l := open(t, path)
	defer l.Close()
	l.Write(Record{Event: "e", User: "1"})
	st, _ := os.Stat(path)
	restore := limitFileSize(t, uint64(st.Size())+20)
	l.Write(Record{Event: "e", User: "lost"})
	l.Write(Record{Event: "e", User: "lost"})
	if l.State() != "failing" {
		t.Errorf("写不进去时状态应是 failing，得到 %s", l.State())
	}
	restore()
	l.Write(Record{Event: "e", User: "2"})
	expect(t, path, "e:1", "audit_gap:", "e:2")
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "丢了 2 条") || !strings.Contains(string(raw), `"lost":2`) {
		t.Errorf("应写明丢了几条:\n%s", raw)
	}
	if l.State() != "ok" {
		t.Errorf("恢复后状态应是 ok，得到 %s", l.State())
	}
}

// 上次断在半行上（断电、旧版本写满过）：新记录另起一行，不接在后面。
func TestAuditStartsOnFreshLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.WriteFile(path, []byte("{\"event\":\"e\"}\n{\"event\":\"ha"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := open(t, path)
	defer l.Close()
	l.Write(Record{Event: "e", User: "1"})
	raw, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var r Record
	if len(lines) != 3 || json.Unmarshal([]byte(lines[2]), &r) != nil || r.User != "1" {
		t.Errorf("新记录应单独成行:\n%s", raw)
	}
}
