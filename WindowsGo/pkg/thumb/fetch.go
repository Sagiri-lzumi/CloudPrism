package thumb

import (
	"context"
	"errors"
	"fmt"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cryptox"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/session"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
)

// headerEstimate 加密文件头估算长度（同 transfer.HeaderEstimate=51；
// 这里只用于把容器大小换算成明文上界做分派判断，不进协议）。
const headerEstimate = 51

// headerMargin 估算超大图前缀拉取时的头部余量，覆盖变长盐/扩展头避免切少。
const headerMargin = 64

// MaxWholeBytes 明文总长在此阈值内的图片整文件解密后缩放。
//
// Go 标准库的 JPEG/PNG 解码器不像 QImage 支持渐进/半图解析：截断数据
// 一律解码失败。因此小/中图（覆盖绝大多数照片）必须拿全量明文；超大
// 文件（>8MiB 的长图/大分辨率图）退而求其次：只取头部 512KiB 试解码，
// 失败即回退占位图标（对齐 Python 端大图「数据不足返回 None」的语义）。
const MaxWholeBytes = 8 << 20

// MaxSourceBytes 取超大文件时最多拉取的明文上限（对照 thumbnail.py:31）。
const MaxSourceBytes = 512 * 1024

// globalFetchSem 在调用方未传 Cache 时兜底限制缩略图远端拉取并发数。
var globalFetchSem = make(chan struct{}, maxConcurrentFetch)

// MakeThumbnail 把任意受支持格式的图片字节解码为缩略图 JPEG。
//
// 源数据不完整（头部截断导致解码失败）时返回错误，调用方回退占位图标；
// 对照 Python 端「数据不足返回 None 由 QImage 判定」的同一语义。
func MakeThumbnail(data []byte) ([]byte, error) {
	src, err := decodeAny(data)
	if err != nil {
		return nil, fmt.Errorf("缩略图解码失败: %w", err)
	}
	thumb, err := encodeJPEG(scale192(src))
	if err != nil {
		return nil, fmt.Errorf("缩略图重编码失败: %w", err)
	}
	return thumb, nil
}

// Fetch 取远程图片的缩略图（服务端缩放 JPEG），两级缓存 + 负缓存 + 单飞去重 + 并发限流。
//
// 优化要点：
//   - 正缓存与失败负缓存（5 分钟，仅缓存格式/超限/容器损坏等确定性失败，不缓存网络错误）优先短路；
//   - 同一路径并发请求走 singleflight 合并，整库并发拉取受信号量（6）约束；
//   - 小图（≤8MiB）单次 DownloadRange(0, size-1) 同时取回文件头与全部密文，把旧实现 4 次后端往返压到 1 次；
//   - 就地解密后立即清零内存中的原图明文，延续零知识内存保护。
func Fetch(ctx context.Context, sess *session.Session, backend storage.Backend,
	remotePath string, cache *Cache) ([]byte, error) {
	if cache != nil {
		if hit := cache.Get(remotePath); hit != nil {
			return hit, nil
		}
		if negErr, failed := cache.isFailed(remotePath); failed {
			return nil, negErr
		}
		return cache.doSingleFlight(ctx, remotePath, func(gen uint64) ([]byte, error) {
			if hit := cache.Get(remotePath); hit != nil {
				return hit, nil
			}
			if negErr, failed := cache.isFailed(remotePath); failed {
				return nil, negErr
			}
			return fetchUncached(ctx, sess, backend, remotePath, cache, gen)
		})
	}
	return fetchUncached(ctx, sess, backend, remotePath, nil, 0)
}

// fetchUncached 执行无缓存命中时的单次拉取、解析头、原地解密与缩放编码。
func fetchUncached(ctx context.Context, sess *session.Session, backend storage.Backend,
	remotePath string, cache *Cache, gen uint64) ([]byte, error) {
	if sess == nil || backend == nil {
		return nil, errors.New("缩略图源会话或后端未就绪")
	}

	sem := globalFetchSem
	if cache != nil && cache.sem != nil {
		sem = cache.sem
	}
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	// 先探大小决定拉取区间（百度后端在 ListDir 回填缓存后此处 0 次网络请求）
	size, err := backend.GetSize(ctx, remotePath)
	if err != nil {
		return nil, fmt.Errorf("缩略图源探测失败: %w", err)
	}
	plainTotal := size - headerEstimate
	if plainTotal < 0 {
		err = fmt.Errorf("缩略图源容器损坏（大小 %d < 头）", size)
		if cache != nil {
			cache.markFailedIfGen(remotePath, err, gen)
		}
		return nil, err
	}
	if plainTotal == 0 {
		err = errors.New("缩略图源为空")
		if cache != nil {
			cache.markFailedIfGen(remotePath, err, gen)
		}
		return nil, err
	}

	// 单次 DownloadRange 同时拿文件头与密文主体，消除原先 4 次串行后端往返
	fetchEnd := size - 1
	if plainTotal > MaxWholeBytes {
		fetchEnd = min(size-1, int64(headerEstimate+MaxSourceBytes+headerMargin-1))
	}
	raw, err := backend.DownloadRange(ctx, remotePath, 0, fetchEnd)
	if err != nil {
		return nil, fmt.Errorf("缩略图源下载失败: %w", err)
	}
	defer clear(raw) // 解密与编码结束后立即清零原图明文缓冲

	header, err := cryptox.ParseBytes(raw)
	if err != nil {
		err = fmt.Errorf("缩略图源容器头无效: %w", err)
		if cache != nil {
			cache.markFailedIfGen(remotePath, err, gen)
		}
		return nil, err
	}
	hl := header.CipherOffset()
	if hl >= int64(len(raw)) {
		err = errors.New("缩略图源为空")
		if cache != nil {
			cache.markFailedIfGen(remotePath, err, gen)
		}
		return nil, err
	}

	key, err := sess.DeriveKey(header.Salt)
	if err != nil {
		return nil, fmt.Errorf("缩略图派生密钥失败: %w", err)
	}
	defer clear(key[:])

	ctr, err := cryptox.NewCTR(key[:], header.IV)
	if err != nil {
		return nil, fmt.Errorf("缩略图构造解密器失败: %w", err)
	}
	ct := raw[hl:]
	if plainTotal > MaxWholeBytes && int64(len(ct)) > MaxSourceBytes {
		ct = ct[:MaxSourceBytes]
	}
	ctr.XORAt(ct, ct, 0)

	thumb, err := MakeThumbnail(ct)
	if err != nil {
		err = fmt.Errorf("缩略图生成失败（数据不足或格式不支持）: %w", err)
		if cache != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, storage.ErrBackend) {
			cache.markFailedIfGen(remotePath, err, gen)
		}
		return nil, err
	}
	if cache != nil {
		cache.putIfGen(remotePath, thumb, gen)
	}
	return thumb, nil
}
