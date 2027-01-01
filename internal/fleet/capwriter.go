package fleet

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"unicode/utf8"
)

// CapWriter 是带上限的输出收集器：超过上限后保留开头一半与末尾一半，
// 中间省略。命令输出往往"开头有报错、结尾有结论"，两端都不能丢。
//
// 默认是文本模式，截断和游标边界会对齐到 UTF-8 字符边界；二进制模式
// （NewCapWriterBinary）不做任何对齐，按原始字节切分。
type CapWriter struct {
	limit  int
	binary bool
	// tailCap 是末尾最多留多少字节，默认是上限减去开头那一半，见 keepFullTail。
	tailCap int

	spillCfg SpillConfig

	mu            sync.Mutex
	head          []byte
	tail          []byte
	total         int
	newlines      int64
	lastByte      byte
	closed        bool
	spillDisabled bool
	spillTried    bool
	spillFailed   bool
	spillCapped   bool
	spillPath     string
	spillBytes    int64
	spillFile     *os.File
}

func NewCapWriter(limit int) *CapWriter {
	if limit <= 0 {
		limit = DefaultMaxOutputBytes
	}
	return &CapWriter{limit: limit, tailCap: limit - limit/2}
}

// NewCapWriterWithSpill 返回带超限自动落盘能力的文本收集器。
// spill.MaxBytes <= 0 时与 NewCapWriter 等价，不落盘。
func NewCapWriterWithSpill(limit int, spill SpillConfig) *CapWriter {
	w := NewCapWriter(limit)
	if spill.MaxBytes > 0 {
		w.spillCfg = spill.normalized()
	}
	return w
}

// NewCapWriterBinary 返回二进制模式的收集器：截断与游标都按原始字节切分，
// 不做 UTF-8 对齐。读取任意文件（图片、压缩包）时必须用它，否则边界上的
// 0x80-0xBF 会被当成半个字符丢掉。
func NewCapWriterBinary(limit int) *CapWriter {
	w := NewCapWriter(limit)
	w.binary = true
	return w
}

// keepFullTail 让末尾留足 limit 字节，用于会从中途的游标读起的输出（后台任务的 only_new）：
// 那时开头一半早已交付过，末尾只留一半的话，新增再多也只拿得出半个上限。须在写入之前调用。
func (w *CapWriter) keepFullTail() { w.tailCap = w.limit }

// newCapWriter 按调用方是否声明二进制输出选择收集器。
func newCapWriter(limit int, binary bool, spill SpillConfig) *CapWriter {
	if binary {
		return NewCapWriterBinary(limit)
	}
	return NewCapWriterWithSpill(limit, spill)
}

func (w *CapWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	// 必须原样返回输入长度：io.Writer 的约定是 n < len(p) 即视为 short write，
	// exec 会据此判定命令启动失败。
	written := len(p)
	newTotal := w.total + written
	if !w.binary && w.spillCfg.MaxBytes > 0 && !w.spillDisabled && !w.closed && newTotal > w.limit {
		w.openSpillLocked()
		w.writeSpillLocked(p)
	}
	w.newlines += int64(bytes.Count(p, []byte{'\n'}))
	w.lastByte = p[len(p)-1]
	w.total = newTotal
	headCap := w.limit / 2
	if len(w.head) < headCap {
		n := headCap - len(w.head)
		if n > len(p) {
			n = len(p)
		}
		w.head = append(w.head, p[:n]...)
		p = p[n:]
	}
	if len(p) == 0 {
		return written, nil
	}
	w.tail = append(w.tail, p...)
	if len(w.tail) > w.tailCap {
		w.tail = w.tail[len(w.tail)-w.tailCap:]
	}
	return written, nil
}

// openSpillLocked 建落盘文件并刷入已缓冲的全部输出，只尝试一次。
// 必须在 head + tail 丢弃任何字节之前调用，否则文件里会缺一段。
func (w *CapWriter) openSpillLocked() {
	if w.spillTried {
		return
	}
	w.spillTried = true
	f, path, err := createSpillFile(w.spillCfg)
	if err != nil {
		slog.Warn("创建超限输出落盘文件失败，降级为纯截断", "dir", w.spillCfg.Dir, "err", err)
		w.spillFailed = true
		return
	}
	w.spillFile = f
	w.spillPath = path
	w.writeSpillLocked(w.head)
	w.writeSpillLocked(w.tail)
}

// EnsureSpill 保证已写入的输出能在落盘文件里找到，返回是否做到。没超过自身上限的流
// 平时不落盘；两个流合计超限、它也要被裁成预览时，由调用方在写入结束后补落。
func (w *CapWriter) EnsureSpill() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.spillPath != "" {
		return true
	}
	if w.binary || w.spillCfg.MaxBytes <= 0 || w.spillDisabled || w.spillTried || w.total > len(w.head)+len(w.tail) {
		return false
	}
	w.openSpillLocked()
	if w.closed {
		w.closeSpillFileLocked()
		liveSpills.Delete(w.spillPath)
	}
	return w.spillPath != ""
}

func (w *CapWriter) writeSpillLocked(chunk []byte) {
	if len(chunk) == 0 || w.spillFile == nil || w.spillCapped || w.spillFailed {
		return
	}
	remain := w.spillCfg.MaxBytes - w.spillBytes
	if remain <= 0 {
		w.spillCapped = true
		w.closeSpillFileLocked()
		return
	}
	toWrite := chunk
	hitCap := false
	if int64(len(toWrite)) > remain {
		toWrite = toWrite[:remain]
		hitCap = true
	}
	n, err := w.spillFile.Write(toWrite)
	w.spillBytes += int64(n)
	if err != nil {
		slog.Warn("写入超限输出落盘文件失败，降级为纯截断", "path", w.spillPath, "err", err)
		w.spillFailed = true
		path := w.spillPath
		w.spillPath = ""
		w.spillBytes = 0
		w.spillCapped = false
		w.closeSpillFileLocked()
		if path != "" {
			liveSpills.Delete(path)
			_ = os.Remove(path)
		}
		return
	}
	if hitCap {
		w.spillCapped = true
		w.closeSpillFileLocked()
	}
}

func (w *CapWriter) closeSpillFileLocked() {
	if w.spillFile != nil {
		_ = w.spillFile.Close()
		w.spillFile = nil
	}
}

// Close 关闭落盘文件句柄（若已创建）。可安全重复调用。
func (w *CapWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	liveSpills.Delete(w.spillPath)
	if w.spillFile == nil {
		return nil
	}
	err := w.spillFile.Close()
	w.spillFile = nil
	return err
}

// DiscardSpill 关闭并删除已创建的落盘文件，且阻止后续写入再触发落盘。
// 用于不再展示给调用方的分支流（如前台正常结束时丢弃备用的 combined 落盘，或转后台后丢弃 stdout/stderr 落盘）。
func (w *CapWriter) DiscardSpill() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.spillDisabled = true
	w.closeSpillFileLocked()
	if w.spillPath != "" {
		liveSpills.Delete(w.spillPath)
		_ = os.Remove(w.spillPath)
		w.spillPath = ""
	}
	w.spillBytes = 0
	w.spillCapped = false
}

// Since 返回绝对写入偏移 off 之后仍然保留的输出。
//
// off 是单调递增的总写入字节数，不能用 String() 的下标代替：截断后省略标记
// 的长度和 tail 的位置都会变化，字符串下标会指向错误的字节。
//
// 返回的 text 从 off 开始；如果这段内容已被头尾裁剪掉一部分，text 会从现存
// 最早的位置开始，并插入标记说明丢了多少字节。文本模式下 off 落在多字节
// 字符中间时（上一次 Write 把字符切开），向后跳到下一个完整字符，跳过的
// 字节同样计入 skipped；二进制模式不做对齐。skipped 是丢失的字节数
// （0 表示没有丢），next 是下一次读取应传入的偏移，不会小于 off。
func (w *CapWriter) Since(off int) (text string, skipped, next int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sinceLocked(off)
}

func (w *CapWriter) sinceLocked(off int) (string, int, int) {
	return w.clipLocked(off, w.limit)
}

// Preview 和 Since 一样从 off 读起，但这段输出超过收集器上限、且完整内容已经落盘时，
// 只返回头尾合计 n 字节：反正能从文件里查，没必要把上限那么多内容都塞给调用方。
// 没落盘（关闭或失败）时丢了就找不回来，照 Since 给足上限；n <= 0 等同 Since。
func (w *CapWriter) Preview(off, n int) (text string, skipped, next int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if n <= 0 || w.spillPath == "" || w.total-off <= w.limit {
		return w.sinceLocked(off)
	}
	return w.clipLocked(off, n)
}

// Clip 返回全部输出的头尾合计 n 字节；本来就不超过 n 时原样返回。
func (w *CapWriter) Clip(n int) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	text, _, _ := w.clipLocked(0, n)
	return text
}

// clipLocked 把 off 之后仍保留的输出再裁成头尾合计不超过 n 字节。
func (w *CapWriter) clipLocked(off, n int) (string, int, int) {
	headPart, tailPart, skipped, next := w.partsLocked(off)
	if len(headPart)+len(tailPart) <= n {
		return renderOutput(headPart, tailPart, skipped, w.total), skipped, next
	}
	before := len(headPart) + len(tailPart)
	if skipped == 0 {
		// 没有缺口，head、tail 只是缓冲的分界，接起来再按 n 重新分头尾。
		body := append(append(make([]byte, 0, before), headPart...), tailPart...)
		headPart, tailPart = body, body
	}
	// 一边用不满一半时，剩下的让给另一边。
	headN := n / 2
	tailN := n - headN
	if len(headPart) < headN {
		headN = len(headPart)
		tailN = n - headN
	} else if len(tailPart) < tailN {
		tailN = len(tailPart)
		headN = n - tailN
	}
	headPart = headPart[:headN]
	tailPart = tailPart[len(tailPart)-tailN:]
	if !w.binary {
		headPart = headPart[:completePrefixLen(headPart)]
		tailPart = tailPart[continuationPrefixLen(tailPart):]
	}
	skipped += before - len(headPart) - len(tailPart)
	return renderOutput(headPart, tailPart, skipped, w.total), skipped, next
}

// partsLocked 取出 off 之后仍保留的输出，分成缺口前后两段。skipped 为 0 时两段首尾相接。
func (w *CapWriter) partsLocked(off int) (headPart, tailPart []byte, skipped, next int) {
	if off < 0 {
		off = 0
	}
	if off > w.total {
		// 游标越界（正常调用不可达）：读取按末尾算，但返回的游标不回退，
		// 否则调用方下次会重复拿到已经交付过的区间。
		return nil, nil, 0, off
	}
	if off == w.total {
		return nil, nil, 0, w.total
	}
	h := len(w.head)
	gapStart, gapEnd := h, w.total-len(w.tail)

	if gapStart >= gapEnd {
		// 没有截断：head+tail 连续覆盖整个流，下标就是绝对偏移。
		var body []byte
		if off <= h {
			body = make([]byte, 0, len(w.head)-off+len(w.tail))
			body = append(body, w.head[off:]...)
			body = append(body, w.tail...)
		} else {
			body = w.tail[off-h:]
		}
		n := 0
		if !w.binary && off > 0 {
			n = continuationPrefixLen(body)
		}
		// n > 0 时游标落在被上一次 Write 切开的字符中间，跳过续字节并计入 skipped。
		return nil, body[n:], n, w.total
	}

	if off < gapStart {
		// head 末尾可能切在多字节字符中间，半个字符无法还原，整段丢掉；
		// 起点也可能落在字符中间，向后对齐。off=0 是流的开头，没有前一次
		// 写入留下的半个字符，不对齐。
		body := w.head[off:]
		if !w.binary && off > 0 {
			body = body[continuationPrefixLen(body):]
		}
		end := len(body)
		if !w.binary {
			end = completePrefixLen(body)
		}
		headPart = body[:end]
		skipped = gapEnd - off - end
	} else if off < gapEnd {
		// 游标落在被省略的区间里，从现存最早的 tail 开始给。
		skipped = gapEnd - off
	}
	if off <= gapEnd {
		// tail 开头可能是被裁掉字符的续字节，跳过。
		n := 0
		if !w.binary {
			n = continuationPrefixLen(w.tail)
		}
		tailPart = w.tail[n:]
		skipped += n
	} else {
		// 游标在 tail 内，起点同样可能落在字符中间。
		tailPart = w.tail[off-gapEnd:]
		if !w.binary {
			n := continuationPrefixLen(tailPart)
			tailPart = tailPart[n:]
			skipped += n
		}
	}
	return headPart, tailPart, skipped, w.total
}

// renderOutput 拼出一次读取的文本：head 部分、省略标记、tail 部分。
func renderOutput(headPart, tailPart []byte, skipped, total int) string {
	if skipped == 0 {
		return string(headPart) + string(tailPart)
	}
	var b strings.Builder
	b.Write(headPart)
	if len(headPart) > 0 {
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "…（中间省略 %d 字节，共 %d 字节）…\n", skipped, total)
	b.Write(tailPart)
	return b.String()
}

// completePrefixLen 返回 b 中最后一个完整 UTF-8 字符的结束位置。
// 末尾如果是被截断的多字节字符，从它的起始字节起都算不完整。
func completePrefixLen(b []byte) int {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if !utf8.RuneStart(b[i]) {
			continue
		}
		if utf8.FullRune(b[i:]) {
			return len(b)
		}
		return i
	}
	return len(b)
}

// continuationPrefixLen 返回 b 开头连续 UTF-8 续字节的个数（最多 3 个）。
func continuationPrefixLen(b []byte) int {
	n := 0
	for n < len(b) && n < utf8.UTFMax-1 && !utf8.RuneStart(b[n]) {
		n++
	}
	return n
}

// String 返回收集到的文本，必要时插入省略标记。
func (w *CapWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	text, _, _ := w.sinceLocked(0)
	return text
}

// Total 返回写入的总字节数。
func (w *CapWriter) Total() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.total
}

// Lines 返回已写入的总行数。
func (w *CapWriter) Lines() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.linesLocked()
}

func (w *CapWriter) linesLocked() int64 {
	if w.total == 0 {
		return 0
	}
	if w.lastByte == '\n' {
		return w.newlines
	}
	return w.newlines + 1
}

// Truncated 报告是否发生了截断。
func (w *CapWriter) Truncated() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.total > w.limit
}

// SpillInfo 返回当前落盘状态快照。未触发落盘或降级失败时 Path 为空。
func (w *CapWriter) SpillInfo() SpillInfo {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.spillPath == "" {
		return SpillInfo{}
	}
	return SpillInfo{
		Path:       w.spillPath,
		Bytes:      w.spillBytes,
		TotalBytes: int64(w.total),
		Lines:      w.linesLocked(),
		Capped:     w.spillCapped,
		MaxBytes:   w.spillCfg.MaxBytes,
	}
}
