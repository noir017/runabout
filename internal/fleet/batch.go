package fleet

import (
	"context"
	"crypto/rand"
	"fmt"
	"strconv"
	"strings"
)

// StatResult 是 StatMany 里一个路径的结果，含义同 FS.Stat。
type StatResult struct {
	Info FileInfo
	Err  error
}

// Part 是 ReadParts 要读的一段：从第 From 行（1 起）开始最多 N 行，含义同 FS.ReadLines。
type Part struct {
	Path              string
	From, N, MaxBytes int
}

// PartHeadBytes 是 ReadParts 顺带取回的文件开头的长度，够判断文件类型。readPartsScript 里写的是同一个数。
const PartHeadBytes = 8192

// PartData 是一段的内容，连同所在文件的开头。
type PartData struct {
	Head, Lines []byte
	Err         error
}

func (l LocalFS) StatMany(ctx context.Context, paths []string) ([]StatResult, error) {
	out := make([]StatResult, len(paths))
	for i, p := range paths {
		out[i].Info, out[i].Err = l.Stat(ctx, p)
	}
	return out, ctx.Err()
}

func (l LocalFS) ReadParts(ctx context.Context, parts []Part) ([]PartData, error) {
	out := make([]PartData, len(parts))
	for i, p := range parts {
		d := &out[i]
		if d.Head, d.Err = l.ReadHead(ctx, p.Path, PartHeadBytes); d.Err == nil {
			d.Lines, d.Err = l.ReadLines(ctx, p.Path, p.From, p.N, p.MaxBytes)
		}
	}
	return out, ctx.Err()
}

// 成批脚本在一条 ssh 里依次做完几件事，每件都在子 shell 里做，后面各打一行带随机标记的退出码
// （标准错误也打一行），据此切开各自的输出。内容可以是任意字节，标记事先猜不到，不会混淆。
const batchPrelude = `mark=$1; shift
end() { printf '\n%s %d\n' "$mark" "$1"; printf '\n%s 0\n' "$mark" >&2; }
`

const statManyScript = batchPrelude + `for path; do
( set -- "$path"
` + statScript + `
); end $?
done`

const readPartsScript = batchPrelude + `while [ $# -gt 0 ]; do
( exec < "$1" || exit 1; head -c 8192 ); end $?
( ` + linesScript + ` ); end $?
shift 4
done`

func (r *RemoteFS) StatMany(ctx context.Context, paths []string) ([]StatResult, error) {
	args := make([]string, len(paths))
	for i, p := range paths {
		args[i] = QuotePath(p)
	}
	res, err := r.runBatch(ctx, statManyScript, args, len(paths), len(paths)*(64<<10))
	if err != nil {
		return nil, err
	}
	out := make([]StatResult, len(paths))
	for i, p := range paths {
		out[i].Info, out[i].Err = parseStat(p, res[i])
	}
	return out, nil
}

func (r *RemoteFS) ReadParts(ctx context.Context, parts []Part) ([]PartData, error) {
	var args []string
	total := 0
	for _, p := range parts {
		args = append(args, QuotePath(p.Path), strconv.Itoa(p.From), strconv.Itoa(p.N), strconv.Itoa(p.MaxBytes))
		total += PartHeadBytes + p.MaxBytes
	}
	res, err := r.runBatch(ctx, readPartsScript, args, 2*len(parts), total)
	if err != nil {
		return nil, err
	}
	out := make([]PartData, len(parts))
	for i := range parts {
		head, lines := res[2*i], res[2*i+1]
		switch {
		case head.ExitCode != 0:
			out[i].Err = commandError(head)
		case lines.ExitCode != 0:
			out[i].Err = commandError(lines)
		default:
			out[i].Head, out[i].Lines = []byte(head.Stdout), []byte(lines.Stdout)
		}
	}
	return out, nil
}

// runBatch 执行一个成批脚本，返回其中 n 步各自的输出和退出码。maxOut 是各步输出合计的上限。
// 有一步的结果没回来就整批算失败：说不清后面的是没做还是丢了。
func (r *RemoteFS) runBatch(ctx context.Context, script string, args []string, n, maxOut int) ([]Result, error) {
	if n == 0 {
		return nil, nil
	}
	mark := rand.Text()
	res, err := r.runBinary(ctx, shScript(script, append([]string{mark}, args...)...), "", maxOut+n*(len(mark)+16))
	if err != nil {
		return nil, err
	}
	out := splitBatch(res.Stdout, mark)
	if len(out) != n {
		if res.ExitCode != 0 {
			return nil, commandError(res)
		}
		return nil, fmt.Errorf("远端返回的结果不完整：要 %d 份，只收到 %d 份", n, len(out))
	}
	if stderr := splitBatch(res.Stderr, mark); len(stderr) == n {
		for i := range out {
			out[i].Stderr = stderr[i].Stdout
		}
	}
	return out, nil
}

// splitBatch 按标记行切开成批脚本的输出，不完整的最后一份丢掉。
func splitBatch(s, mark string) []Result {
	var out []Result
	for sep := "\n" + mark + " "; ; {
		body, rest, ok := strings.Cut(s, sep)
		if !ok {
			return out
		}
		code, rest, ok := strings.Cut(rest, "\n")
		n, err := strconv.Atoi(code)
		if !ok || err != nil {
			return out
		}
		out = append(out, Result{Stdout: body, ExitCode: n})
		s = rest
	}
}
