// Package thumb 提供远程图片的服务端缩略图生成与两级缓存。
//
// 与参考实现 thumbnail.py 的职责对齐但实现有意不同
// （差异清单见阶段 8 文档）：
//
//   - Python 取密文头部明文后**原样**交给 QImage 渐进解析（可能是不完整的
//     半张图，能否出图由前端判定）；Go 端在服务端把头部数据**解码为完整
//     缩略图**（等比缩放到 192px 宽 + JPEG 重编码），前端拿到的永远是
//     自包含的小 JPEG，无需支持渐进/半图语义。
//   - Python 磁盘缓存落在 %TEMP%/cloudprism_thumbs；Go 端落在
//     data/thumb-cache/（程序数据目录，便于随密库迁移与清理）。
//
// 一致的隐私约束：缩略图明文一律不落盘，磁盘缓存为 AES-GCM 加密形态
// （nonce 12 + tag 16 + 密文，布局与 Python 逐字节兼容，密钥同为会话派生）。
package thumb

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"

	// 格式注册：image.Decode 按内容匹配**已注册**格式，未注册即返回
	// `image: unknown format`。标准库的 PNG/GIF 不会被 image 包自动注册，
	// 同样必须空白导入——漏一项的后果是缩略图静默退化成占位图标（前端不报错）。
	// 回归守卫见 internal/appstate/thumb_format_test.go（不能放在本目录：
	// 本目录的 thumb_test.go 自己 import 了 image/png|gif 造夹具，会把
	// 缺失的解码器顺带注册上，使测试永远全绿而真实二进制是坏的）。
	_ "image/gif"
	_ "image/png"

	// x/image 提供的附加格式（标准库 image 不认 BMP/WebP）
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// ThumbWidth 缩略图目标宽度（像素）。高度按源图比例等比得出。
const ThumbWidth = 192

// ThumbMaxHeight 缩略图输出高度上限（像素），防止窄长图绕过宽度缩放造成超大画布分配。
const ThumbMaxHeight = 1024

// JPEGQuality 重编码质量（q82 对照 Python QImage 保存的质量档）。
const JPEGQuality = 82

const (
	// maxDecodeEdge 与 maxDecodePixels 在调用 image.Decode 前由 image.DecodeConfig 校验，
	// 拦截声明极大尺寸的压缩炸弹（如 30000×30000 或 192×10000000 的 PNG/GIF/WebP），防止 OOM。
	maxDecodeEdge   = 16384
	maxDecodePixels = 40_000_000
)

// decodeAny 按内容解码任意受支持格式（PNG/JPEG/GIF/BMP/WebP），解码前先校验图片尺寸上限。
func decodeAny(data []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxDecodeEdge || cfg.Height > maxDecodeEdge ||
		int64(cfg.Width)*int64(cfg.Height) > maxDecodePixels {
		return nil, fmt.Errorf("thumb: 图片尺寸超出安全上限 (%dx%d)", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}

// scale192 等比缩放到 ThumbWidth × ThumbMaxHeight 包围盒内（原图更小则保持原尺寸，不放大糊图）。
//
// draw.BiLinear 双线性采样是质量与耗时的平衡点（列表小图无需 Lanczos）。
func scale192(src image.Image) image.Image {
	b := src.Bounds()
	w, h := int64(b.Dx()), int64(b.Dy())
	if w <= ThumbWidth && h <= ThumbMaxHeight {
		return src
	}
	if w > ThumbWidth {
		h = h * ThumbWidth / w
		w = ThumbWidth
	}
	if h > ThumbMaxHeight {
		w = w * ThumbMaxHeight / h
		h = ThumbMaxHeight
	}
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, int(w), int(h)))
	draw.BiLinear.Scale(dst, dst.Bounds(), src, b, draw.Src, nil)
	return dst
}

// encodeJPEG 编码为 JPEG 字节：非不透明像素先合成到白底（JPEG 无 alpha
// 通道，透明 PNG 不做合成会得到黑底/花边）。
func encodeJPEG(src image.Image) ([]byte, error) {
	if rgba, ok := src.(*image.RGBA); !ok || !fullyOpaque(rgba) {
		src = ontoWhite(src)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, src, &jpeg.Options{Quality: JPEGQuality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// fullyOpaque 判断 RGBA 是否所有像素 alpha=255。
func fullyOpaque(rgba *image.RGBA) bool {
	for i := 3; i < len(rgba.Pix); i += 4 {
		if rgba.Pix[i] != 255 {
			return false
		}
	}
	return true
}

// ontoWhite 把任意图像按 alpha 混合到同尺寸纯白画布上。
func ontoWhite(src image.Image) *image.RGBA {
	b := src.Bounds()
	canvas := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for x := 0; x < b.Dx(); x++ {
		for y := 0; y < b.Dy(); y++ {
			canvas.SetRGBA(x, y, color.RGBA{255, 255, 255, 255})
		}
	}
	draw.Draw(canvas, canvas.Bounds(), src, b.Min, draw.Over)
	return canvas
}
