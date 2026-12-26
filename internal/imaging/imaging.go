// Package imaging 在图片返回给模型前做尺寸与体积控制：
// 解码前限制像素数，超限的图缩放到长边上限并重新编码为 JPEG。
package imaging

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"

	"github.com/disintegration/imaging"

	_ "image/gif"
	_ "image/png"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/webp"
)

const (
	// DefaultMaxEdge 是长边上限：超过它的图会被缩小。
	// 模型读图前通常会把长边缩到 1568 左右，再大只是白费带宽和内存。
	DefaultMaxEdge = 1568
	// DefaultMaxBytes 是处理后图片的体积上限。
	DefaultMaxBytes = 1536 << 10 // 1.5 MiB
	// DefaultMaxPixels 是解码前的像素数上限，用来挡住解压炸弹。
	// 30MP 已覆盖 6K 截图，解码后约 120MB，容器里不至于打爆内存。
	DefaultMaxPixels = 30_000_000

	initialQuality = 80
	minQuality     = 40
	maxRounds      = 16
)

// Options 控制一次处理。零值字段会取默认值。
type Options struct {
	MaxEdge   int
	MaxBytes  int
	MaxPixels int
}

func (o Options) withDefaults() Options {
	if o.MaxEdge <= 0 {
		o.MaxEdge = DefaultMaxEdge
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}
	if o.MaxPixels <= 0 {
		o.MaxPixels = DefaultMaxPixels
	}
	return o
}

// Result 是一次处理的结果。Resized 为 false 时 Data 与输入完全相同。
type Result struct {
	Data         []byte
	MIME         string
	Width        int
	Height       int
	SourceWidth  int
	SourceHeight int
	SourceBytes  int
	Resized      bool
	Quality      int
}

// Process 按需缩放并编码图片。支持的格式：png、jpeg、gif（取第一帧）、webp、bmp。
func Process(data []byte, opt Options) (*Result, error) {
	opt = opt.withDefaults()

	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("无法解析图片（支持 png/jpeg/gif/webp/bmp）: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("图片尺寸异常: %dx%d", cfg.Width, cfg.Height)
	}
	if pixels := int64(cfg.Width) * int64(cfg.Height); pixels > int64(opt.MaxPixels) {
		return nil, fmt.Errorf("图片 %dx%d 共 %d 像素，超过解码上限 %d 像素；请先用 shell 里的图像工具缩小",
			cfg.Width, cfg.Height, pixels, opt.MaxPixels)
	}
	mime := mimeForFormat(format)
	if mime == "" {
		return nil, fmt.Errorf("不支持的图片格式 %q", format)
	}

	res := &Result{
		Data: data, MIME: mime,
		Width: cfg.Width, Height: cfg.Height,
		SourceWidth: cfg.Width, SourceHeight: cfg.Height,
		SourceBytes: len(data),
	}
	if cfg.Width <= opt.MaxEdge && cfg.Height <= opt.MaxEdge && len(data) <= opt.MaxBytes {
		return res, nil
	}

	// 手机照片常常横着存，靠 EXIF 里的方向告诉看图软件要转。重新编码会丢掉 EXIF，
	// 所以先按它转正；宽高可能因此对调。
	src, err := imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(true))
	if err != nil {
		return nil, fmt.Errorf("解码图片失败: %w", err)
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	res.SourceWidth, res.SourceHeight = w, h
	tw, th := w, h
	if longEdge := max(w, h); longEdge > opt.MaxEdge {
		scale := float64(opt.MaxEdge) / float64(longEdge)
		tw = max(1, int(math.Round(float64(w)*scale)))
		th = max(1, int(math.Round(float64(h)*scale)))
	}

	quality := initialQuality
	var last bytes.Buffer
	var rendered image.Image
	renderedW, renderedH := -1, -1
	for round := 0; round < maxRounds; round++ {
		// 只降质量时尺寸不变，复用上一次的缩放结果，避免每轮重算。
		if tw != renderedW || th != renderedH {
			rendered = render(src, tw, th)
			renderedW, renderedH = tw, th
		}
		last.Reset()
		if err := jpeg.Encode(&last, rendered, &jpeg.Options{Quality: quality}); err != nil {
			return nil, fmt.Errorf("编码 JPEG 失败: %w", err)
		}
		if last.Len() <= opt.MaxBytes {
			out := make([]byte, last.Len())
			copy(out, last.Bytes())
			res.Data = out
			res.MIME = "image/jpeg"
			res.Width, res.Height = tw, th
			res.Resized = true
			res.Quality = quality
			return res, nil
		}
		// 先降质量，到下限后继续缩尺寸；按超出比例估缩放系数，
		// 一次缩到位，避免在噪声图上磨很多轮。
		if quality > minQuality {
			quality = max(minQuality, quality-10)
			continue
		}
		if tw <= 64 && th <= 64 {
			break
		}
		ratio := math.Sqrt(float64(opt.MaxBytes) / float64(last.Len()))
		scale := math.Min(0.95, math.Max(0.80, ratio*0.95))
		tw = max(64, int(float64(tw)*scale))
		th = max(64, int(float64(th)*scale))
		quality = 80
	}
	return nil, fmt.Errorf("图片压缩到 %dx%d、质量 %d 后仍有 %d 字节，超过上限 %d 字节",
		tw, th, quality, last.Len(), opt.MaxBytes)
}

// render 把 src 缩放到 w×h 并铺在白底上。JPEG 没有 alpha，
// 透明区域直接编码会变成黑色，截图和图表会很难看。
// 缩放用 imaging 的 Lanczos：临时缓冲是 目标宽×源高×4 字节，
// 而 x/image 的 kernel 缩放器要 ×32 字节（float64），大图峰值能差 200MB 以上。
func render(src image.Image, w, h int) *image.RGBA {
	if b := src.Bounds(); b.Dx() != w || b.Dy() != h {
		src = imaging.Resize(src, w, h, imaging.Lanczos)
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, src.Bounds().Min, draw.Over)
	return dst
}

func mimeForFormat(format string) string {
	switch format {
	case "png":
		return "image/png"
	case "jpeg":
		return "image/jpeg"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	case "bmp":
		return "image/bmp"
	}
	return ""
}
