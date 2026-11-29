package thumb

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/pipeline"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/session"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
)

type spyThumbBackend struct {
	storage.Backend
	delay    time.Duration
	dlCalls  atomic.Int64
	getSizes atomic.Int64
}

func (s *spyThumbBackend) GetSize(ctx context.Context, path string) (int64, error) {
	s.getSizes.Add(1)
	return s.Backend.GetSize(ctx, path)
}

func (s *spyThumbBackend) DownloadRange(ctx context.Context, path string, start, end int64) ([]byte, error) {
	s.dlCalls.Add(1)
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	return s.Backend.DownloadRange(ctx, path, start, end)
}

func makeSamplePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encryptToBackend(t *testing.T, sess *session.Session, b storage.Backend, plain []byte, remote string) {
	t.Helper()
	src := filepath.Join(t.TempDir(), "src.bin")
	if err := os.WriteFile(src, plain, 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "enc.bin")
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	enc := &pipeline.Encryptor{Sess: sess}
	if _, err := enc.EncryptFile(context.Background(), src, f, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.UploadChunked(context.Background(), dst, remote, 0, nil); err != nil {
		t.Fatal(err)
	}
}

// TestThumbSinglePassFetchAndNegCache 验证小图缩略图单次 DownloadRange 完成，
// 损坏/不可解码图片命中失败负缓存，Remove 后负缓存自动解除。
func TestThumbSinglePassFetchAndNegCache(t *testing.T) {
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := session.New("thumb-opt-pw")
	encryptToBackend(t, sess, local, makeSamplePNG(t, 320, 240), "photo.cpenc")
	encryptToBackend(t, sess, local, []byte("not-a-valid-image-payload"), "bad.cpenc")

	spy := &spyThumbBackend{Backend: local}
	cache := NewCache(sess, filepath.Join(t.TempDir(), "thumbs"))
	defer cache.Close()

	// 1) 正常小图：仅 1 次 GetSize + 1 次 DownloadRange（旧实现需要 4 次后端往返）
	jpg, err := Fetch(context.Background(), sess, spy, "photo.cpenc", cache)
	if err != nil {
		t.Fatalf("Fetch 正常图片失败: %v", err)
	}
	if len(jpg) < 4 || jpg[0] != 0xFF || jpg[1] != 0xD8 {
		t.Fatalf("输出应为有效 JPEG，len=%d", len(jpg))
	}
	if spy.dlCalls.Load() != 1 || spy.getSizes.Load() != 1 {
		t.Errorf("小图应仅 1 次 GetSize + 1 次 DownloadRange，实得 size=%d dl=%d",
			spy.getSizes.Load(), spy.dlCalls.Load())
	}

	// 2) 损坏/非图片载荷：首次解码失败写入负缓存，第二次不再请求后端
	spy.dlCalls.Store(0)
	spy.getSizes.Store(0)
	if _, err := Fetch(context.Background(), sess, spy, "bad.cpenc", cache); err == nil {
		t.Fatal("无效图片应返回错误")
	}
	if spy.dlCalls.Load() != 1 {
		t.Fatalf("首次失败应拉取 1 次，实得 %d", spy.dlCalls.Load())
	}
	if _, err := Fetch(context.Background(), sess, spy, "bad.cpenc", cache); err == nil {
		t.Fatal("命中负缓存应继续返回错误")
	}
	if spy.dlCalls.Load() != 1 || spy.getSizes.Load() != 1 {
		t.Errorf("命中负缓存不应再请求后端，实得 size=%d dl=%d",
			spy.getSizes.Load(), spy.dlCalls.Load())
	}

	// 3) Remove 清除负缓存后允许再次探测
	cache.Remove("bad.cpenc")
	if _, err := Fetch(context.Background(), sess, spy, "bad.cpenc", cache); err == nil {
		t.Fatal("重新拉取无效图片仍应失败")
	}
	if spy.dlCalls.Load() != 2 {
		t.Errorf("Remove 清负缓存后应重新拉取 1 次，实得总计 %d", spy.dlCalls.Load())
	}
}

// TestThumbSingleFlightDedup 验证同一张图片的并发缩略图请求由 singleflight 合并为单次后端拉取。
func TestThumbSingleFlightDedup(t *testing.T) {
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := session.New("thumb-sf-pw")
	encryptToBackend(t, sess, local, makeSamplePNG(t, 256, 256), "same.cpenc")

	spy := &spyThumbBackend{Backend: local, delay: 40 * time.Millisecond}
	cache := NewCache(sess, filepath.Join(t.TempDir(), "thumbs"))
	defer cache.Close()

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	results := make([][]byte, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = Fetch(context.Background(), sess, spy, "same.cpenc", cache)
		}(i)
	}
	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("并发请求 %d 失败: %v", i, errs[i])
		}
		if len(results[i]) == 0 {
			t.Fatalf("并发请求 %d 返回空缩略图", i)
		}
	}
	if calls := spy.dlCalls.Load(); calls != 1 {
		t.Errorf("同路径并发 %d 次应经 singleflight 合并为 1 次后端下载，实得 %d", n, calls)
	}
}
