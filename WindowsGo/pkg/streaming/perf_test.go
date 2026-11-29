package streaming

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cache"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/pipeline"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/session"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
)

// perfSpyBackend 包装本地后端，统计 DownloadRange 呼叫次数以验证合批、预读与缓存命中效果。
type perfSpyBackend struct {
	storage.Backend
	dlCalls atomic.Int64
}

func (c *perfSpyBackend) DownloadRange(ctx context.Context, path string, start, end int64) ([]byte, error) {
	c.dlCalls.Add(1)
	return c.Backend.DownloadRange(ctx, path, start, end)
}

// TestStreamingUpstreamBatching 验证 2MiB Range 请求的上游调用被合并为「首窗 256KiB + 后续 1 次合批」，
// 不再退化为 8 次串行 256KiB 请求，同时明文逐字节无损。
func TestStreamingUpstreamBatching(t *testing.T) {
	plain := testPlain(2 * 4096) // 2 MiB
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := session.New(testPW)
	uploadPlain(t, sess, local, plain, "media/batch.cpenc")

	cb := &perfSpyBackend{Backend: local}
	srv := NewServer(sess, cb)
	defer srv.Close()

	entry, err := srv.RegisterStream(context.Background(), "media/batch.cpenc", "batch.mp4")
	if err != nil {
		t.Fatal(err)
	}
	cb.dlCalls.Store(0) // 清零注册阶段的文件头拉取计数

	req := httptest.NewRequest(http.MethodGet, entry.URLPath(), nil)
	req.Header.Set("Range", "bytes=0-")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("应返回 206，实得 %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), plain) {
		t.Fatal("合批解密结果与原始明文不一致")
	}
	if calls := cb.dlCalls.Load(); calls != 2 {
		t.Fatalf("2MiB Range 应仅发 2 次上游 DownloadRange（256KiB 首窗 + 1.75MiB 合批），实得 %d", calls)
	}
}

// TestDownloadRangeAndNoCachePollution 验证 /d/ 端点支持 HTTP Range 断点续传、读穿已有缓存，
// 且未命中时不向分块缓存写回数据（避免大文件下载驱逐常看视频缓存）。
func TestDownloadRangeAndNoCachePollution(t *testing.T) {
	plain := testPlain(20) // 5120 B
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := session.New(testPW)
	uploadPlain(t, sess, local, plain, "media/dl.cpenc")

	cc, err := cache.Open(cache.Options{Root: t.TempDir(), Scope: "test-scope", ChunkMB: 4, LimitMB: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()

	cb := &perfSpyBackend{Backend: local}
	srv := NewServer(sess, cb)
	srv.SetChunkCache(cc)
	defer srv.Close()

	dlEntry, err := srv.RegisterDownload(context.Background(), "media/dl.cpenc", "测试文件.bin")
	if err != nil {
		t.Fatal(err)
	}
	// 1) Range 断点续传下载
	req := httptest.NewRequest(http.MethodGet, dlEntry.URLPath(), nil)
	req.Header.Set("Range", "bytes=100-599")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("/d/ Range 应返回 206，实得 %d", rec.Code)
	}
	if rec.Header().Get("Accept-Ranges") != "bytes" {
		t.Errorf("/d/ 应声明 Accept-Ranges: bytes，实得 %q", rec.Header().Get("Accept-Ranges"))
	}
	wantCR := fmt.Sprintf("bytes 100-599/%d", len(plain))
	if rec.Header().Get("Content-Range") != wantCR {
		t.Errorf("Content-Range = %q，期望 %q", rec.Header().Get("Content-Range"), wantCR)
	}
	if !bytes.Equal(rec.Body.Bytes(), plain[100:600]) {
		t.Fatal("/d/ Range 返回明文不匹配")
	}

	// 2) 全量下载后，分块缓存条目数仍须为 0（不回写污染缓存）
	reqFull := httptest.NewRequest(http.MethodGet, dlEntry.URLPath(), nil)
	recFull := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recFull, reqFull)
	if recFull.Code != http.StatusOK || !bytes.Equal(recFull.Body.Bytes(), plain) {
		t.Fatalf("/d/ 全量下载失败: code=%d len=%d", recFull.Code, recFull.Body.Len())
	}
	if _, entries := cc.Stats(); entries != 0 {
		t.Fatalf("/d/ 下载不得写入分块缓存，实得条目数 %d", entries)
	}

	// 3) 若 /s/ 已将文件写入缓存，/d/ 应直接读穿缓存（零后端调用）
	stEntry, err := srv.RegisterStream(context.Background(), "media/dl.cpenc", "测试文件.bin")
	if err != nil {
		t.Fatal(err)
	}
	recStream := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recStream, httptest.NewRequest(http.MethodGet, stEntry.URLPath(), nil))
	if recStream.Code != http.StatusOK {
		t.Fatalf("/s/ 预热缓存失败: %d", recStream.Code)
	}

	cb.dlCalls.Store(0)
	recCached := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recCached, httptest.NewRequest(http.MethodGet, dlEntry.URLPath(), nil))
	if recCached.Code != http.StatusOK || !bytes.Equal(recCached.Body.Bytes(), plain) {
		t.Fatalf("/d/ 读穿缓存失败: code=%d", recCached.Code)
	}
	if calls := cb.dlCalls.Load(); calls != 0 {
		t.Errorf("/d/ 应命中 /s/ 已缓存内容（0 次后端请求），实得 %d", calls)
	}
}

// TestStreamingPrefetchNextWindow 验证 /s/ 顺序 Range 播放结束后会自动后台预读下一段 2MiB 到缓存，
// 使紧接着的第二次 Range 请求实现 0 次后端下载调用。
func TestStreamingPrefetchNextWindow(t *testing.T) {
	plain := testPlain(4 * 4096) // 4 MiB（两段 2MiB）
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := session.New(testPW)
	uploadPlain(t, sess, local, plain, "media/prefetch.cpenc")

	cc, err := cache.Open(cache.Options{Root: t.TempDir(), Scope: "prefetch-scope", ChunkMB: 8, LimitMB: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()

	cb := &perfSpyBackend{Backend: local}
	srv := NewServer(sess, cb)
	srv.SetChunkCache(cc)
	defer srv.Close()

	entry, err := srv.RegisterStream(context.Background(), "media/prefetch.cpenc", "prefetch.mp4")
	if err != nil {
		t.Fatal(err)
	}

	// 请求首段 2MiB（bytes=0-），完成后应触发第二段 [2MiB, 4MiB) 后台预读
	req1 := httptest.NewRequest(http.MethodGet, entry.URLPath(), nil)
	req1.Header.Set("Range", "bytes=0-")
	rec1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusPartialContent || !bytes.Equal(rec1.Body.Bytes(), plain[:MaxResponseBytes]) {
		t.Fatalf("首段响应异常: code=%d len=%d", rec1.Code, rec1.Body.Len())
	}

	// 等待后台预读落入缓存
	cr2 := pipeline.PlaintextToCipher(entry.Header.CipherOffset(), MaxResponseBytes, int64(len(plain)))
	if cr2.CtEnd > entry.CipherSize {
		cr2.CtEnd = entry.CipherSize
	}
	deadline := time.Now().Add(3 * time.Second)
	for !cc.Has(entry.RemotePath, entry.CipherSize, cr2.CtStart, cr2.CtEnd-1) {
		if time.Now().After(deadline) {
			t.Fatal("等待后台预读下一段 2MiB 超时")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 第二段 Range 请求应完全命中预读缓存，不再触发后端 DownloadRange
	cb.dlCalls.Store(0)
	req2 := httptest.NewRequest(http.MethodGet, entry.URLPath(), nil)
	req2.Header.Set("Range", fmt.Sprintf("bytes=%d-", MaxResponseBytes))
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusPartialContent || !bytes.Equal(rec2.Body.Bytes(), plain[MaxResponseBytes:]) {
		t.Fatalf("第二段响应异常: code=%d len=%d", rec2.Code, rec2.Body.Len())
	}
	if calls := cb.dlCalls.Load(); calls != 0 {
		t.Errorf("预读命中后第二段应 0 次后端下载，实得 %d", calls)
	}
}
