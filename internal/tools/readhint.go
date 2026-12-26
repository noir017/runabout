package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/policy"
)

const (
	// maxHintEntries 是为了给候选而读取的目录项上限，避免在超大目录上耗太久。
	maxHintEntries = 5000
	// maxSimilarNames 是报错里最多列出的近似文件名个数。
	maxSimilarNames = 5
	// hintListTimeout 是远端列目录的超时；只是锦上添花，不能拖慢报错。
	hintListTimeout = 10 * time.Second
)

// entryFiles 是项目里常见的入口说明文件，按这个顺序列出实际存在的那些。
var entryFiles = []string{"README.md", "AGENTS.md", "CLAUDE.md"}

type hintEntry struct {
	name  string
	isDir bool
}

// missingFileHint 在 read 找不到文件时给出候选：同目录下大小写不敏感的近似文件名，
// 以及实际存在的常见入口文件。文件其实存在（报错另有原因）或拿不到目录内容时返回空。
func missingFileHint(ctx context.Context, d *Deps, target targetInfo, guard *policy.PathGuard, abs string, statErr error) string {
	var dir, want string
	var entries []hintEntry
	var dirMissing bool
	if target.remote {
		dir, want = path.Dir(abs), path.Base(abs)
		entries, dirMissing = listRemoteDir(ctx, d, target, dir)
	} else {
		if !errors.Is(statErr, os.ErrNotExist) {
			return ""
		}
		dir, want = filepath.Dir(abs), filepath.Base(abs)
		entries, dirMissing = listLocalDir(dir)
	}
	if dirMissing {
		return fmt.Sprintf("所在目录 %s 也不存在（或不可读）。", dir)
	}
	denied := func(name string) bool {
		full := path.Join(dir, name)
		if target.remote {
			return guard.IsReadDeniedLiteral(full)
		}
		return guard.IsReadDenied(filepath.Join(dir, name))
	}
	var visible []hintEntry
	for _, e := range entries {
		if e.name == want {
			return "" // 文件在，报错另有原因（权限等），不瞎给候选
		}
		if !denied(e.name) {
			visible = append(visible, e)
		}
	}

	similar := similarNames(want, visible)
	seen := map[string]bool{}
	for _, s := range similar {
		seen[strings.TrimSuffix(s, "/")] = true
	}
	var entry []string
	for _, ef := range entryFiles {
		for _, e := range visible {
			if !e.isDir && strings.EqualFold(e.name, ef) && !seen[e.name] {
				entry = append(entry, e.name)
				seen[e.name] = true
			}
		}
	}

	var lines []string
	if len(similar) > 0 {
		lines = append(lines, "同目录下名字相近的："+strings.Join(similar, "、"))
	}
	if len(entry) > 0 {
		lines = append(lines, "同目录下实际存在的入口文件："+strings.Join(entry, "、"))
	}
	return strings.Join(lines, "\n")
}

func listLocalDir(dir string) ([]hintEntry, bool) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, true
	}
	defer f.Close()
	des, err := f.ReadDir(maxHintEntries)
	// 空目录会返回 io.EOF，目录在，只是没有候选。
	if err != nil && len(des) == 0 && !errors.Is(err, io.EOF) {
		return nil, true
	}
	out := make([]hintEntry, 0, len(des))
	for _, e := range des {
		out = append(out, hintEntry{name: e.Name(), isDir: e.IsDir()})
	}
	return out, false
}

func listRemoteDir(ctx context.Context, d *Deps, target targetInfo, dir string) ([]hintEntry, bool) {
	ctx, cancel := context.WithTimeout(ctx, hintListTimeout)
	defer cancel()
	script := fmt.Sprintf("cd -- %s 2>/dev/null || exit 3; ls -1Ap 2>/dev/null | head -n %d",
		fleet.QuotePath(dir), maxHintEntries)
	res, err := d.fleetOrLocal().Run(ctx, fleet.Spec{Target: target.name, Command: script, MaxOutputBytes: 512 << 10, Repeatable: true})
	if err != nil || res.TimedOut {
		return nil, false
	}
	if res.ExitCode == 3 {
		return nil, true
	}
	var out []hintEntry
	for _, line := range strings.Split(res.Stdout, "\n") {
		if line == "" {
			continue
		}
		e := hintEntry{name: line}
		if strings.HasSuffix(line, "/") {
			e = hintEntry{name: strings.TrimSuffix(line, "/"), isDir: true}
		}
		out = append(out, e)
	}
	return out, false
}

// similarNames 挑出与 want 大小写不敏感地相同、只差扩展名、或编辑距离很小的名字。
// 目录名带 / 后缀，按相近程度排序。
func similarNames(want string, entries []hintEntry) []string {
	lw := strings.ToLower(want)
	stem := func(s string) string {
		if ext := path.Ext(s); ext != "" && ext != s {
			return strings.TrimSuffix(s, ext)
		}
		return s
	}
	limit := 1
	if n := len([]rune(lw)); n >= 6 {
		limit = 2
	} else if n < 3 {
		limit = 0
	}
	type cand struct {
		name  string
		score int
	}
	var cands []cand
	for _, e := range entries {
		le := strings.ToLower(e.name)
		score := -1
		switch {
		case le == lw:
			score = 0
		case stem(le) == stem(lw) && stem(lw) != "":
			score = 1
		default:
			if dist := editDistance(le, lw, limit); dist <= limit {
				score = 1 + dist
			}
		}
		if score < 0 {
			continue
		}
		name := e.name
		if e.isDir {
			name += "/"
		}
		cands = append(cands, cand{name, score})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score < cands[j].score
		}
		return cands[i].name < cands[j].name
	})
	out := make([]string, 0, min(len(cands), maxSimilarNames))
	for i := 0; i < len(cands) && i < maxSimilarNames; i++ {
		out = append(out, cands[i].name)
	}
	return out
}

// editDistance 计算按字符的编辑距离；超过 limit 时提前返回 limit+1。
func editDistance(a, b string, limit int) int {
	ra, rb := []rune(a), []rune(b)
	if d := len(ra) - len(rb); d > limit || -d > limit {
		return limit + 1
	}
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		rowMin := cur[0]
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			rowMin = min(rowMin, cur[j])
		}
		if rowMin > limit {
			return limit + 1
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}
