package fleet

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCapWriterDefaultLimitIs40K(t *testing.T) {
	w := NewCapWriter(0)
	if w.limit != 40_000 {
		t.Fatalf("默认 limit=%d，期望 40000", w.limit)
	}
}

func TestCapWriterSpillLazyNoFileUnderLimit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")
	w := NewCapWriterWithSpill(100, SpillConfig{Dir: dir, MaxBytes: 1024})
	defer w.Close()

	// 写入恰好等于上限（100 字节），不应触发落盘或建目录。
	if n, err := w.Write(bytes.Repeat([]byte("a"), 50)); err != nil || n != 50 {
		t.Fatalf("Write 1: n=%d err=%v", n, err)
	}
	if n, err := w.Write(bytes.Repeat([]byte("b"), 50)); err != nil || n != 50 {
		t.Fatalf("Write 2: n=%d err=%v", n, err)
	}
	if w.Truncated() {
		t.Fatal("恰好等于上限不应截断")
	}
	if info := w.SpillInfo(); info.Path != "" {
		t.Fatalf("未超限不应创建落盘文件，得到 %+v", info)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("未超限不应创建落盘目录，stat err=%v", err)
	}
}

func TestCapWriterSpillExactBytesAndUTF8(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")
	w := NewCapWriterWithSpill(30, SpillConfig{
		Dir:      dir,
		Prefix:   "test-utf8",
		MaxBytes: 1024,
	})
	defer w.Close()

	// 构造含多字节中文与换行的数据，并故意把多字节字符拆开跨 Write 和跨阈值写入。
	chunks := [][]byte{
		[]byte("第一行：你好"),
		{0xE4, 0xB8},       // "世" 的前 2 字节
		{0x96, 0xE7, 0x95}, // "世" 的第 3 字节 + "界" 的前 2 字节
		[]byte("\x8C\n第二行：跨越阈值的中文🚀内容\n"),
		[]byte("第三行：后续追加内容，确保逐字节一致\n"),
	}
	var expected []byte
	for _, c := range chunks {
		expected = append(expected, c...)
		if n, err := w.Write(c); err != nil || n != len(c) {
			t.Fatalf("Write 失败: n=%d len=%d err=%v", n, len(c), err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	if !w.Truncated() {
		t.Fatal("应触发截断")
	}
	if !utf8.ValidString(w.String()) {
		t.Fatalf("摘要输出应为合法 UTF-8: %q", w.String())
	}

	info := w.SpillInfo()
	if info.Path == "" {
		t.Fatal("超限后应生成落盘路径")
	}
	if info.Capped {
		t.Fatalf("未超硬上限不应标 Capped: %+v", info)
	}
	if info.Bytes != int64(len(expected)) || info.TotalBytes != int64(len(expected)) {
		t.Fatalf("字节数不匹配: info=%+v want=%d", info, len(expected))
	}
	if info.Lines != 3 {
		t.Fatalf("行数=%d，期望 3", info.Lines)
	}

	// 检查目录与文件权限（0700 / 0600）。
	dirStat, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirStat.Mode().Perm(); perm != 0o700 {
		t.Fatalf("落盘目录权限=%o，期望 0700", perm)
	}
	fileStat, err := os.Stat(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fileStat.Mode().Perm(); perm != 0o600 {
		t.Fatalf("落盘文件权限=%o，期望 0600", perm)
	}

	got, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, expected) {
		t.Fatalf("落盘内容与原始输入不一致:\n got=%q\nwant=%q", got, expected)
	}
}

func TestCapWriterSpillHardCap(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")

	// 1) 恰好等于硬上限时不标 Capped；再多写 1 字节才标 Capped。
	wExact := NewCapWriterWithSpill(20, SpillConfig{Dir: dir, MaxBytes: 50})
	defer wExact.Close()
	data50 := bytes.Repeat([]byte("x"), 50)
	wExact.Write(data50)
	info := wExact.SpillInfo()
	if info.Capped || info.Bytes != 50 || info.TotalBytes != 50 {
		t.Fatalf("恰好达到硬上限不应标 Capped: %+v", info)
	}
	wExact.Write([]byte("Z"))
	info = wExact.SpillInfo()
	if !info.Capped || info.Bytes != 50 || info.TotalBytes != 51 {
		t.Fatalf("超过硬上限 1 字节后应标 Capped 并停止写入: %+v", info)
	}
	wExact.Close()
	got, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data50) {
		t.Fatalf("落盘内容应精确停在硬上限: len=%d", len(got))
	}

	// 2) 单次大写入直接跨过 limit 和 MaxBytes。
	wBig := NewCapWriterWithSpill(20, SpillConfig{Dir: dir, MaxBytes: 64})
	defer wBig.Close()
	big := []byte(strings.Repeat("0123456789", 20)) // 200 字节
	wBig.Write(big)
	wBig.Write([]byte("tail-ignored"))
	wBig.Close()

	bigInfo := wBig.SpillInfo()
	if !bigInfo.Capped || bigInfo.Bytes != 64 || bigInfo.TotalBytes != 212 {
		t.Fatalf("单次大写入硬上限状态异常: %+v", bigInfo)
	}
	gotBig, err := os.ReadFile(bigInfo.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBig, big[:64]) {
		t.Fatalf("硬上限截断内容不匹配: len=%d", len(gotBig))
	}
}

func TestCapWriterSpillDisabledAndBinary(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")

	// MaxBytes == 0 关闭落盘。
	wOff := NewCapWriterWithSpill(20, SpillConfig{Dir: dir, MaxBytes: 0})
	wOff.Write(bytes.Repeat([]byte("a"), 100))
	wOff.Close()
	if wOff.SpillInfo().Path != "" {
		t.Fatalf("MaxBytes=0 不应落盘: %+v", wOff.SpillInfo())
	}

	// 二进制模式始终不落盘，即便传入了 SpillConfig。
	wBin := newCapWriter(20, true, SpillConfig{Dir: dir, MaxBytes: 1024})
	wBin.Write(bytes.Repeat([]byte{0x89, 0x50, 0x4E, 0x47}, 30))
	wBin.Close()
	if wBin.SpillInfo().Path != "" {
		t.Fatalf("二进制模式不应落盘: %+v", wBin.SpillInfo())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("关闭落盘与二进制模式均不应建目录，stat err=%v", err)
	}
}

func TestCapWriterSpillDegradesGracefullyWhenUnwritable(t *testing.T) {
	// 用一个普通文件充当目录路径，确保 MkdirAll 必定失败（即使在 root 下也稳定复现）。
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := NewCapWriterWithSpill(20, SpillConfig{Dir: blocker, MaxBytes: 1024})
	defer w.Close()

	input := strings.Repeat("hello", 20)
	n, err := w.Write([]byte(input))
	if err != nil || n != len(input) {
		t.Fatalf("落盘失败绝不能影响 Write 返回值: n=%d err=%v", n, err)
	}
	if !w.Truncated() {
		t.Fatal("降级后仍应正常做头尾截断")
	}
	if info := w.SpillInfo(); info.Path != "" {
		t.Fatalf("降级后不应返回落盘路径: %+v", info)
	}
	if !strings.Contains(w.String(), "中间省略") {
		t.Fatalf("降级后摘要应正常包含省略标记: %q", w.String())
	}
}

func TestSpillCleanupTTLCountAndSize(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()

	// 1) 非 .log 文件不受清理影响。
	keepOther := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keepOther, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2) 过期的 .log 文件应被 TTL 清理。
	expired := filepath.Join(dir, "shell-expired.log")
	if err := os.WriteFile(expired, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-48 * time.Hour)
	if err := os.Chtimes(expired, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 3) 4 个未过期文件，按修改时间递增：清理后只保留最新的 2 个（因为新落盘再占 1 个，MaxFiles=3）。
	names := make([]string, 4)
	for i := 0; i < 4; i++ {
		p := filepath.Join(dir, fmt.Sprintf("shell-recent-%d.log", i))
		if err := os.WriteFile(p, bytes.Repeat([]byte("a"), 100), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(time.Duration(i-10) * time.Minute)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		names[i] = p
	}

	w := NewCapWriterWithSpill(10, SpillConfig{
		Dir:           dir,
		MaxBytes:      1024,
		MaxAge:        24 * time.Hour,
		MaxFiles:      3,
		MaxTotalBytes: 10 << 20,
	})
	w.Write(bytes.Repeat([]byte("z"), 40))
	w.Close()

	if _, err := os.Stat(keepOther); err != nil {
		t.Fatalf("非 .log 文件不应被删除: %v", err)
	}
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Fatalf("过期文件应被清理: err=%v", err)
	}
	if _, err := os.Stat(names[0]); !os.IsNotExist(err) {
		t.Fatalf("最旧文件 0 应按数量上限被清理")
	}
	if _, err := os.Stat(names[1]); !os.IsNotExist(err) {
		t.Fatalf("较旧文件 1 应按数量上限被清理")
	}
	if _, err := os.Stat(names[2]); err != nil {
		t.Fatalf("较新文件 2 应保留: %v", err)
	}
	if _, err := os.Stat(names[3]); err != nil {
		t.Fatalf("最新文件 3 应保留: %v", err)
	}
	if _, err := os.Stat(w.SpillInfo().Path); err != nil {
		t.Fatalf("新创建的落盘文件应存在: %v", err)
	}

	// 4) 按总容量清理：只允许 150 字节，100 字节的文件最多留 1 个。
	CleanupSpillDir(dir, 24*time.Hour, 100, 150)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var logBytes int64
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".log") {
			fi, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			logBytes += fi.Size()
		}
	}
	if logBytes > 150 {
		t.Fatalf("按总容量清理后仍超出上限: %d > 150", logBytes)
	}
}

func TestCapWriterSpillConcurrent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")
	w := NewCapWriterWithSpill(64, SpillConfig{Dir: dir, MaxBytes: 10 << 20})

	var wg sync.WaitGroup
	// 并发写
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			chunk := []byte(fmt.Sprintf("worker-%d-line-payload\n", id))
			for j := 0; j < 50; j++ {
				_, _ = w.Write(chunk)
			}
		}(i)
	}
	// 并发读
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			off := 0
			for j := 0; j < 50; j++ {
				_, _, off = w.Since(off)
				_ = w.String()
				_ = w.Total()
				_ = w.Lines()
				_ = w.Truncated()
				_ = w.SpillInfo()
			}
		}()
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// 重复 Close 安全。
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	info := w.SpillInfo()
	if info.Path == "" {
		t.Fatal("并发写入超限后应落盘")
	}
	got, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	if int(info.Bytes) != len(got) || int(info.TotalBytes) != len(got) {
		t.Fatalf("并发落盘字节数不一致: info=%+v fileLen=%d", info, len(got))
	}
}

// 任务还在跑、输出安静了一阵：清理旧文件时不能把它的落盘文件删掉；任务结束后照常清理。
func TestSpillCleanupSparesLiveFiles(t *testing.T) {
	dir := t.TempDir()
	cfg := SpillConfig{Dir: dir, MaxBytes: 1 << 10, MaxFiles: 3}
	live := NewCapWriterWithSpill(10, cfg)
	_, _ = live.Write([]byte(strings.Repeat("a", 2000))) // 到了单文件上限，但任务还没结束
	path := live.SpillInfo().Path
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	churn := func() {
		for range 5 {
			w := NewCapWriterWithSpill(10, cfg)
			_, _ = w.Write([]byte(strings.Repeat("b", 100)))
			_ = w.Close()
		}
	}
	churn()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("任务还在跑，落盘文件却被清理了: %v", err)
	}
	if es, _ := os.ReadDir(dir); len(es) > 3 {
		t.Errorf("还在写的也占名额，总数不应超过 3，得到 %d", len(es))
	}
	_ = live.Close()
	churn()
	if _, err := os.Stat(path); err == nil {
		t.Error("任务结束后应照常清理")
	}
}
