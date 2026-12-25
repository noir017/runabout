package audit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// inflight 把"已经开始、还没结束"的事记在审计文件旁边的 <审计文件>.inflight/ 里：
// 一件一个文件，结束记录写完就删。进程被强杀或断电时来不及写结束记录，
// 下次启动照着剩下的文件补上，所以每件事都有结束记录，而且只有一条。
type inflight struct {
	dir string
	// lock 是目录锁。同一份审计被另一个实例占着时，那些事还在它那边进行，不能当成没结束的来补。
	lock *os.File
}

// openInflight 打开目录并拿锁，返回上次剩下的记录。
func openInflight(dir string) (*inflight, []Record, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	lock, err := os.Open(dir)
	if err != nil {
		return nil, nil, err
	}
	// 锁随进程退出自动释放；文件系统不支持锁就当只有自己一个实例。
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		lock.Close()
		return nil, nil, errors.New("另一个实例正在用同一份审计日志")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	var left []Record
	for _, e := range entries {
		event, id, ok := strings.Cut(strings.TrimSuffix(e.Name(), ".json"), "-")
		if !ok || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var r Record
		if raw, err := os.ReadFile(filepath.Join(dir, e.Name())); err != nil || json.Unmarshal(raw, &r) != nil {
			r = Record{} // 写到一半断的，只剩文件名可用
		}
		r.Event, r.CallID = event, id
		left = append(left, r)
	}
	return &inflight{dir: dir, lock: lock}, left, nil
}

func (f *inflight) path(event, id string) string {
	return filepath.Join(f.dir, event+"-"+id+".json")
}

func (f *inflight) begin(r Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return os.WriteFile(f.path(r.Event, r.CallID), b, 0o600)
}

func (f *inflight) end(event, id string) { _ = os.Remove(f.path(event, id)) }

func (f *inflight) close() { _ = f.lock.Close() }

// begin 登记一件刚开始的事；r 是到目前为止已知的内容，结束时由 finish 写正式记录。
func (l *Logger) begin(r Record) {
	if l.running == nil || r.CallID == "" {
		return
	}
	r.Time = now()
	if err := l.running.begin(r); err != nil {
		l.log.Warn("登记进行中的调用失败，服务异常退出时它不会有审计记录", "call_id", r.CallID, "err", err)
	}
}

// finish 写下结束记录并注销登记。先写再删：中间断了，下次启动靠 call_id 认出已经写过。
func (l *Logger) finish(r Record) {
	l.Write(r)
	if l.running != nil && r.CallID != "" {
		l.running.end(r.Event, r.CallID)
	}
}

// recover 给上次没来得及结束的事补上结束记录。
func (l *Logger) recover(left []Record) {
	if len(left) == 0 {
		return
	}
	done, err := l.written(left)
	if err != nil {
		l.log.Warn("读审计日志失败，补记录时可能重复", "err", err)
	}
	n := 0
	for _, r := range left {
		if !done[r.Event+r.CallID] {
			r.StartedAt, r.Time = r.Time, ""
			r.Interrupted, r.IsError = true, true
			r.Message = "服务在它结束前就退出了（崩溃、断电或被强制结束），没有等到结果；可能还在执行"
			if !l.write(r) {
				continue // 登记留着，下次启动再补
			}
			n++
		}
		l.running.end(r.Event, r.CallID)
	}
	if n > 0 {
		l.log.Warn("上次退出时有调用没结束，已补进审计", "count", n)
	}
}

// written 找出 left 里已经有结束记录的，键是事件名加编号。
func (l *Logger) written(left []Record) (map[string]bool, error) {
	want := map[string]bool{}
	for _, r := range left {
		want[r.Event+r.CallID] = true
	}
	out := map[string]bool{}
	err := eachLine(l.cfg.File, func(line []byte) {
		if !bytes.Contains(line, []byte(`"call_id":"`)) {
			return
		}
		var r struct {
			Event  string `json:"event"`
			CallID string `json:"call_id"`
		}
		if json.Unmarshal(line, &r) == nil && want[r.Event+r.CallID] {
			out[r.Event+r.CallID] = true
		}
	})
	return out, err
}

// eachLine 逐行读文件，行长不限；文件不存在当作空的。
func eachLine(path string, fn func(line []byte)) error {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	rd := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := rd.ReadBytes('\n')
		fn(line)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("读 %s: %w", path, err)
		}
	}
}
