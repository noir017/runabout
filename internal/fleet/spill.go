package fleet

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxOutputBytes 是未显式指定输出上限时的默认值（~40 KB）。
	DefaultMaxOutputBytes = 40_000
	// DefaultSpillMaxBytes 是单个落盘文件的默认硬上限（10 MiB）。
	DefaultSpillMaxBytes int64 = 10 << 20
	// DefaultSpillMaxAge 是落盘文件的默认保留时长。
	DefaultSpillMaxAge = 24 * time.Hour
	// DefaultSpillMaxFiles 是落盘目录默认最多保留的文件数。
	DefaultSpillMaxFiles = 200
	// DefaultSpillMaxTotalBytes 是落盘目录默认的总容量上限（200 MiB）。
	DefaultSpillMaxTotalBytes int64 = 200 << 20
)

// SpillConfig 控制超限输出的自动落盘行为。MaxBytes <= 0 表示关闭落盘。
type SpillConfig struct {
	// Dir 是落盘目录；留空默认 filepath.Join(os.TempDir(), "runabout-output")。
	Dir string
	// Prefix 是落盘文件名前缀；留空默认 "shell"。
	Prefix string
	// MaxBytes 是单个落盘文件的硬上限字节数；<= 0 不落盘。
	MaxBytes int64
	// MaxAge 是旧落盘文件的 TTL；<= 0 使用 DefaultSpillMaxAge。
	MaxAge time.Duration
	// MaxFiles 是目录内最多保留的落盘文件数；<= 0 使用 DefaultSpillMaxFiles。
	MaxFiles int
	// MaxTotalBytes 是目录内落盘文件的总容量上限；<= 0 使用 DefaultSpillMaxTotalBytes。
	MaxTotalBytes int64
}

// SpillInfo 描述一次超限落盘的结果。Path 为空表示未落盘（未超限、已关闭或落盘失败降级）。
type SpillInfo struct {
	Path       string
	Bytes      int64
	TotalBytes int64
	Lines      int64
	Capped     bool
	MaxBytes   int64
}

// DefaultSpillDir 返回本机默认落盘目录。
func DefaultSpillDir() string {
	return filepath.Join(os.TempDir(), "runabout-output")
}

func (c SpillConfig) normalized() SpillConfig {
	if strings.TrimSpace(c.Dir) == "" {
		c.Dir = DefaultSpillDir()
	}
	c.Prefix = sanitizeSpillPrefix(c.Prefix)
	if c.Prefix == "" {
		c.Prefix = "shell"
	}
	if c.MaxAge <= 0 {
		c.MaxAge = DefaultSpillMaxAge
	}
	if c.MaxFiles <= 0 {
		c.MaxFiles = DefaultSpillMaxFiles
	}
	if c.MaxTotalBytes <= 0 {
		c.MaxTotalBytes = DefaultSpillMaxTotalBytes
	}
	return c
}

func sanitizeSpillPrefix(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func joinSpillPrefix(base, suffix string) string {
	base = sanitizeSpillPrefix(base)
	suffix = sanitizeSpillPrefix(suffix)
	if base == "" {
		base = "shell"
	}
	if suffix == "" {
		return base
	}
	return base + "-" + suffix
}

// createSpillFile 创建落盘目录与唯一落盘文件（目录 0700，文件 0600），
// 并顺带清理超过 TTL、数量或总容量上限的旧落盘文件。
func createSpillFile(cfg SpillConfig) (*os.File, string, error) {
	cfg = cfg.normalized()
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, "", err
	}
	// 创建新文件前顺带清理旧文件，预留 1 个名额给即将创建的当前文件。
	maxKeep := cfg.MaxFiles - 1
	if maxKeep < 0 {
		maxKeep = 0
	}
	CleanupSpillDir(cfg.Dir, cfg.MaxAge, maxKeep, cfg.MaxTotalBytes)

	ts := time.Now().UTC().Format("20060102-150405")
	var rnd [4]byte
	for i := 0; i < 8; i++ {
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, "", err
		}
		name := fmt.Sprintf("%s-%s-%s.log", cfg.Prefix, ts, hex.EncodeToString(rnd[:]))
		full := filepath.Join(cfg.Dir, name)
		f, err := os.OpenFile(full, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			liveSpills.Store(full, struct{}{})
			return f, full, nil
		}
		if os.IsExist(err) {
			continue
		}
		return nil, "", err
	}
	return nil, "", fmt.Errorf("无法生成不冲突的落盘文件名")
}

// liveSpills 是还在收输出的落盘文件。清理只看修改时间的话，后台任务安静一阵，
// 它的文件就会被当成旧的删掉，而返回里还写着"正在持续落盘至……"。
var liveSpills sync.Map // 路径 → struct{}

// CleanupSpillDir 清理 dir 下超过 maxAge、超过 maxFiles 或超过 maxTotalBytes 的旧 .log 落盘文件。
// 还在收输出的文件不删，但照样占名额和容量。
// 忽略单个文件的删除错误，避免并发清理或权限异常影响主流程。
func CleanupSpillDir(dir string, maxAge time.Duration, maxFiles int, maxTotalBytes int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := time.Now()
	type fileItem struct {
		path    string
		name    string
		modTime time.Time
		size    int64
	}
	var kept []fileItem
	var totalBytes int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		full := filepath.Join(dir, e.Name())
		if _, live := liveSpills.Load(full); live {
			maxFiles = max(maxFiles-1, 0)
			totalBytes += info.Size()
			continue
		}
		if maxAge > 0 && now.Sub(info.ModTime()) > maxAge {
			_ = os.Remove(full)
			continue
		}
		kept = append(kept, fileItem{
			path:    full,
			name:    e.Name(),
			modTime: info.ModTime(),
			size:    info.Size(),
		})
	}
	if len(kept) == 0 {
		return
	}
	// 最新的排在前面，按数量与总容量保留最新的文件，淘汰最旧的。
	sort.Slice(kept, func(i, j int) bool {
		if !kept[i].modTime.Equal(kept[j].modTime) {
			return kept[i].modTime.After(kept[j].modTime)
		}
		return kept[i].name > kept[j].name
	})
	for idx, item := range kept {
		overCount := maxFiles >= 0 && idx >= maxFiles
		overBytes := maxTotalBytes > 0 && totalBytes+item.size > maxTotalBytes
		if overCount || overBytes {
			_ = os.Remove(item.path)
			continue
		}
		totalBytes += item.size
	}
}
