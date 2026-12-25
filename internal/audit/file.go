package audit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// logFile 是审计文件的写入端。文件会被轮转走、会写满，所以每次写之前认一遍路径上还是不是
// 自己打开的那个；写失败的计数，恢复后补一条说明丢了几条。由 Logger.mu 保护。
type logFile struct {
	path string
	f    *os.File
	id   os.FileInfo // f 的身份
	// tornLine 表示文件末尾是半行，下一条要另起一行。
	tornLine bool

	lost  int    // 连续写失败的条数，0 表示正常
	since string // 第一条写失败的时间
}

func openLogFile(path string) (*logFile, error) {
	l := &logFile{path: path}
	return l, l.open()
}

// open 打开路径上的文件（没有就新建），换掉原来打开的那个。
func (l *logFile) open() error {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	id, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.close()
	l.f, l.id, l.tornLine = f, id, endsMidLine(l.path, id)
	return nil
}

func (l *logFile) close() error {
	if l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	return f.Close()
}

// append 写一条记录，返回错误时这条没有写进去，文件里也不会留下半截。
func (l *logFile) append(r Record) error {
	if cur, err := os.Stat(l.path); l.f == nil || os.IsNotExist(err) || (err == nil && !os.SameFile(cur, l.id)) {
		if err := l.open(); err != nil {
			return l.failed(r, err)
		}
	}
	var buf []byte
	if l.tornLine {
		buf = append(buf, '\n')
	}
	if l.lost > 0 {
		buf = appendLine(buf, Record{Time: r.Time, Event: "audit_gap", StartedAt: l.since, Lost: l.lost,
			Message: fmt.Sprintf("审计写入失败，期间丢了 %d 条", l.lost)})
	}
	n, err := l.f.Write(appendLine(buf, r))
	if err != nil {
		l.trim(n)
		return l.failed(r, err)
	}
	l.lost, l.tornLine = 0, false
	return nil
}

func (l *logFile) failed(r Record, err error) error {
	if l.lost == 0 {
		l.since = r.Time
	}
	l.lost++
	return err
}

// trim 截掉没写完的 n 字节；截不掉就记着末尾是半行。
func (l *logFile) trim(n int) {
	if n <= 0 {
		return
	}
	st, err := l.f.Stat()
	if err != nil || l.f.Truncate(st.Size()-int64(n)) != nil {
		l.tornLine = true
	}
}

// appendLine 把记录编码成一行接到 buf 后面。Record 里唯一可能编不出来的是 Args，去掉它再编。
func appendLine(buf []byte, r Record) []byte {
	b, err := json.Marshal(r)
	if err != nil {
		r.Args = nil
		b, _ = json.Marshal(r)
	}
	return append(append(buf, b...), '\n')
}

// endsMidLine 报告普通文件的末尾是不是缺换行，多半是上次写到一半断了。
func endsMidLine(path string, st os.FileInfo) bool {
	if !st.Mode().IsRegular() || st.Size() == 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	last := make([]byte, 1)
	_, err = f.ReadAt(last, st.Size()-1)
	return err == nil && last[0] != '\n'
}
