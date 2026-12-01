package streaming

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cache"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/session"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
)

func newRecorderEnv(t *testing.T, plain []byte) (*Server, *Entry, *storage.Local, *session.Session) {
	t.Helper()
	root := t.TempDir()
	backend, err := storage.NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	sess := session.New(testPW)
	uploadPlain(t, sess, backend, plain, "media/video.cpenc")

	srv := NewServer(sess, backend)
	entry, err := srv.RegisterStream(context.Background(), "media/video.cpenc", "视频 测试.mp4")
	if err != nil {
		t.Fatal(err)
	}
	return srv, entry, backend, sess
}

// TestEmptyFileRFC9110NoSocket 验证空文件返回 200 OK（无 Range）和 416 bytes */0（带 Range）。
func TestEmptyFileRFC9110NoSocket(t *testing.T) {
	srv, entry, _, _ := newRecorderEnv(t, []byte{})
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, entry.URLPath(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("空文件无 Range 应 200，实得 %d", rec.Code)
	}
	if rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "0" {
		t.Fatalf("空文件响应体或 Content-Length 异常: len=%d cl=%q", rec.Body.Len(), rec.Header().Get("Content-Length"))
	}
	if rec.Header().Get("ETag") == "" {
		t.Fatal("空文件应返回 ETag")
	}

	req2 := httptest.NewRequest(http.MethodGet, entry.URLPath(), nil)
	req2.Header.Set("Range", "bytes=0-0")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("空文件带 Range 应 416，实得 %d", rec2.Code)
	}
	if cr := rec2.Header().Get("Content-Range"); cr != "bytes */0" {
		t.Fatalf("416 Content-Range = %q，期望 bytes */0", cr)
	}
}

// TestStreamAndDownloadETagAndIfRange 验证 /s/ 与 /d/ 的 ETag 输出及 If-Range 命中/失配语义。
func TestStreamAndDownloadETagAndIfRange(t *testing.T) {
	plain := testPlain(32) // 8192 字节
	srv, entry, _, _ := newRecorderEnv(t, plain)
	dlEntry, err := srv.RegisterDownload(context.Background(), "media/video.cpenc", "视频 测试.mp4")
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. /s/ 首次探测拿 ETag
	recHead := httptest.NewRecorder()
	h.ServeHTTP(recHead, httptest.NewRequest(http.MethodHead, entry.URLPath(), nil))
	etag := recHead.Header().Get("ETag")
	if !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) {
		t.Fatalf("/s/ 应返回强 ETag，实得 %q", etag)
	}

	// 2. If-Range 匹配 → 206 Partial Content
	reqMatch := httptest.NewRequest(http.MethodGet, entry.URLPath(), nil)
	reqMatch.Header.Set("Range", "bytes=100-199")
	reqMatch.Header.Set("If-Range", etag)
	recMatch := httptest.NewRecorder()
	h.ServeHTTP(recMatch, reqMatch)
	if recMatch.Code != http.StatusPartialContent {
		t.Fatalf("If-Range 匹配应 206，实得 %d", recMatch.Code)
	}
	if !bytes.Equal(recMatch.Body.Bytes(), plain[100:200]) {
		t.Fatal("If-Range 匹配返回字节不一致")
	}

	// 3. If-Range 失配 → 忽略 Range 返回 200 OK（从 0 开始）
	reqMiss := httptest.NewRequest(http.MethodGet, entry.URLPath(), nil)
	reqMiss.Header.Set("Range", "bytes=100-199")
	reqMiss.Header.Set("If-Range", `"stale-etag"`)
	recMiss := httptest.NewRecorder()
	h.ServeHTTP(recMiss, reqMiss)
	if recMiss.Code != http.StatusOK {
		t.Fatalf("If-Range 失配应 200，实得 %d", recMiss.Code)
	}
	if !bytes.Equal(recMiss.Body.Bytes(), plain) {
		t.Fatalf("If-Range 失配应返回完整文件（%d 字节），实得 %d", len(plain), recMiss.Body.Len())
	}

	// 4. /d/ 同样支持 ETag + If-Range（匹配 206、失配 200）
	reqDL := httptest.NewRequest(http.MethodGet, dlEntry.URLPath(), nil)
	reqDL.Header.Set("Range", "bytes=0-127")
	reqDL.Header.Set("If-Range", etag)
	recDL := httptest.NewRecorder()
	h.ServeHTTP(recDL, reqDL)
	if recDL.Code != http.StatusPartialContent || recDL.Header().Get("ETag") != etag {
		t.Fatalf("/d/ If-Range 匹配异常: code=%d etag=%q", recDL.Code, recDL.Header().Get("ETag"))
	}
	if !bytes.Equal(recDL.Body.Bytes(), plain[:128]) {
		t.Fatal("/d/ Range 内容不一致")
	}

	reqDLMiss := httptest.NewRequest(http.MethodGet, dlEntry.URLPath(), nil)
	reqDLMiss.Header.Set("Range", "bytes=0-127")
	reqDLMiss.Header.Set("If-Range", `"wrong"`)
	recDLMiss := httptest.NewRecorder()
	h.ServeHTTP(recDLMiss, reqDLMiss)
	if recDLMiss.Code != http.StatusOK || !bytes.Equal(recDLMiss.Body.Bytes(), plain) {
		t.Fatalf("/d/ If-Range 失配应退化 200 全量，实得 code=%d len=%d", recDLMiss.Code, recDLMiss.Body.Len())
	}
}

// TestBoundedVsOpenEndedRangeCap 验证显式闭区间放宽至 4MiB，开放式 Range 仍截断在 2MiB。
func TestBoundedVsOpenEndedRangeCap(t *testing.T) {
	// 5MiB 明文，足以同时区分 2MiB 与 4MiB 截断
	plain := make([]byte, 5<<20)
	for i := range plain {
		plain[i] = byte(i * 31)
	}
	srv, entry, _, _ := newRecorderEnv(t, plain)
	h := srv.Handler()

	// 开放式 bytes=0- → 截断至 MaxResponseBytes (2MiB)
	reqOpen := httptest.NewRequest(http.MethodGet, entry.URLPath(), nil)
	reqOpen.Header.Set("Range", "bytes=0-")
	recOpen := httptest.NewRecorder()
	h.ServeHTTP(recOpen, reqOpen)
	if recOpen.Code != http.StatusPartialContent {
		t.Fatalf("开放 Range 应 206，实得 %d", recOpen.Code)
	}
	if int64(recOpen.Body.Len()) != MaxResponseBytes {
		t.Fatalf("开放 Range 应截断在 %d，实得 %d", MaxResponseBytes, recOpen.Body.Len())
	}

	// 显式闭区间 bytes=0-3145727 (3MiB) → 完整返回 3MiB（小于 4MiB 上限）
	req3M := httptest.NewRequest(http.MethodGet, entry.URLPath(), nil)
	req3M.Header.Set("Range", fmt.Sprintf("bytes=0-%d", (3<<20)-1))
	rec3M := httptest.NewRecorder()
	h.ServeHTTP(rec3M, req3M)
	if rec3M.Code != http.StatusPartialContent {
		t.Fatalf("3MiB 闭区间 Range 应 206，实得 %d", rec3M.Code)
	}
	if rec3M.Body.Len() != 3<<20 {
		t.Fatalf("3MiB 闭区间应完整返回，实得 %d", rec3M.Body.Len())
	}

	// 显式闭区间超过 4MiB → 截断至 MaxBoundedRangeBytes (4MiB)
	reqOver := httptest.NewRequest(http.MethodGet, entry.URLPath(), nil)
	reqOver.Header.Set("Range", fmt.Sprintf("bytes=0-%d", (5<<20)-1))
	recOver := httptest.NewRecorder()
	h.ServeHTTP(recOver, reqOver)
	if int64(recOver.Body.Len()) != MaxBoundedRangeBytes {
		t.Fatalf("超 4MiB 闭区间应截断至 %d，实得 %d", MaxBoundedRangeBytes, recOver.Body.Len())
	}
}

// TestNoPrefetchQuerySkipsBackgroundFetch 验证 ?noprefetch=1 跳过缓存开启时的后台预读。
func TestNoPrefetchQuerySkipsBackgroundFetch(t *testing.T) {
	// 4MiB 足够触发块缓存预读（默认 ChunkSize=1MiB，预读 2 块）
	plain := make([]byte, 4<<20)
	for i := range plain {
		plain[i] = byte(i)
	}
	root := t.TempDir()
	local, err := storage.NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	cb := &countingBackend{Backend: local}
	sess := session.New(testPW)
	uploadPlain(t, sess, local, plain, "media/video.cpenc")

	cs, err := cache.Open(cache.Options{Root: t.TempDir(), Scope: "noprefetch", ChunkMB: 1, LimitMB: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	srv := NewServer(sess, cb)
	srv.SetChunkCache(cs)
	entry, err := srv.RegisterStream(context.Background(), "media/video.cpenc", "video.mp4")
	if err != nil {
		t.Fatal(err)
	}
	callsBefore, _ := cb.stats()

	req := httptest.NewRequest(http.MethodGet, entry.URLPath()+"?noprefetch=1", nil)
	req.Header.Set("Range", "bytes=0-1023")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("noprefetch 请求应 206，实得 %d", rec.Code)
	}
	// 稍等以确认不会有异步预读触发额外拉取
	time.Sleep(80 * time.Millisecond)
	callsAfter, _ := cb.stats()
	if delta := callsAfter - callsBefore; delta != 1 {
		t.Fatalf("?noprefetch=1 应仅拉取 1 个首块，不应触发预读，实得新增 %d 次 DownloadRange", delta)
	}
}

// TestRegisterAndServeZipStore 验证 /d-zip/ 流式 Store 打包解密、重名编号与空文件成员。
func TestRegisterAndServeZipStore(t *testing.T) {
	root := t.TempDir()
	backend, err := storage.NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	sess := session.New(testPW)
	p1 := testPlain(40) // 10240 字节
	p2 := []byte("hello cloudprism zip store")
	p3 := []byte{} // 空文件也应正常打包
	uploadPlain(t, sess, backend, p1, "media/a.cpenc")
	uploadPlain(t, sess, backend, p2, "media/b.cpenc")
	uploadPlain(t, sess, backend, p3, "media/empty.cpenc")

	srv := NewServer(sess, backend)
	entry, err := srv.RegisterZip(context.Background(), "手机打包测试", []ZipSource{
		{RemotePath: "media/a.cpenc", DisplayName: "dup.bin"},
		{RemotePath: "media/b.cpenc", DisplayName: "../../evil/dup.bin"}, // 路径穿越清洗 + 重名自动编号
		{RemotePath: "media/empty.cpenc", DisplayName: "empty.txt"},
	})
	if err != nil {
		t.Fatalf("RegisterZip 失败: %v", err)
	}
	if !strings.HasPrefix(entry.URLPath(), "/d-zip/") || !strings.HasSuffix(entry.DisplayName, ".zip") {
		t.Fatalf("ZIP 路径或文件名异常: path=%q name=%q", entry.URLPath(), entry.DisplayName)
	}

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, entry.URLPath(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /d-zip/ 应 200，实得 %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("Content-Type = %q，期望 application/zip", ct)
	}

	raw := rec.Body.Bytes()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("输出的 ZIP 归档损坏: %v", err)
	}
	if len(zr.File) != 3 {
		t.Fatalf("期望 3 个成员，实得 %d", len(zr.File))
	}
	got := map[string][]byte{}
	for _, f := range zr.File {
		if f.Method != zip.Store {
			t.Errorf("成员 %q 压缩方式应为 Store(0)，实得 %d", f.Name, f.Method)
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		got[f.Name] = b
	}
	if !bytes.Equal(got["dup.bin"], p1) {
		t.Fatal("成员 dup.bin 明文不一致")
	}
	if !bytes.Equal(got["dup (1).bin"], p2) {
		t.Fatalf("重名且路径穿越的成员应归一化为 dup (1).bin，实得键=%v", got)
	}
	if b, ok := got["empty.txt"]; !ok || len(b) != 0 {
		t.Fatalf("空文件成员异常: ok=%v len=%d", ok, len(b))
	}
}
