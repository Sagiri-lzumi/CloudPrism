package streaming

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
)

// TestP0RegistryLookupCopyAndLRU 验证按值拷贝避免并发清零竞争，以及满容量 LRU 淘汰。
func TestP0RegistryLookupCopyAndLRU(t *testing.T) {
	reg := NewRegistry()
	var k [32]byte
	for i := range k {
		k[i] = byte(i + 1)
	}
	e := &Entry{
		Kind:       KindStream,
		Token:      "0123456789abcdef0123456789abcdef",
		RemotePath: "a.cpenc",
		Key:        k,
		Created:    time.Now(),
	}
	if _, err := reg.Add(e); err != nil {
		t.Fatal(err)
	}
	cp, ok := reg.Lookup(e.Token)
	if !ok {
		t.Fatal("Lookup 应命中")
	}
	reg.Revoke(e.Token)
	// 原条目已被清零，但按值拷贝的 cp.Key 必须保持完整无竞争
	if cp.Key != k {
		t.Fatal("Revoke 不应影响已拷贝出的副本密钥")
	}

	// 填满 MaxEntries 后再加一条，应淘汰最旧条目而不报错
	base := time.Now().Add(-time.Hour)
	for i := 0; i < MaxEntries; i++ {
		tok := fmt.Sprintf("%032x", i+1)
		if _, err := reg.Add(&Entry{
			Kind:       KindThumb,
			Token:      tok,
			RemotePath: fmt.Sprintf("p/%d", i),
			Created:    base.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			t.Fatalf("第 %d 条注册失败: %v", i, err)
		}
	}
	if _, err := reg.Add(&Entry{
		Kind:       KindThumb,
		Token:      "ffffffffffffffffffffffffffffffff",
		RemotePath: "p/new",
		Created:    time.Now(),
	}); err != nil {
		t.Fatalf("满容量 LRU 淘汰失败: %v", err)
	}
	if reg.Len() != MaxEntries {
		t.Fatalf("LRU 淘汰后容量应为 %d，实得 %d", MaxEntries, reg.Len())
	}
}

// TestRangeNonBytesAndEmptyBytes 回归防线（MED-09）：
// 非 bytes= 单位的 Range 头应回 200 全量（不截断为 206）；bytes=- 空范围应回 416。
func TestRangeNonBytesAndEmptyBytes(t *testing.T) {
	if _, ok := ParseRangeHeader("bytes=-", 1000); ok {
		t.Fatal("bytes=- 应被拒绝（ok=false -> 416）")
	}
	plain := testPlain(20) // 5120 B
	e := newEnv(t, plain)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, e.entry.URLPath(), nil)
	req.Header.Set("Range", "items=1-5")
	e.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("非 bytes= Range 应按 RFC 9110 回 200 全量，实得 %d", rec.Code)
	}
	if rec.Body.Len() != len(plain) {
		t.Fatalf("非 bytes= Range 响应长度应为 %d，实得 %d", len(plain), rec.Body.Len())
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, e.entry.URLPath(), nil)
	req2.Header.Set("Range", "bytes=-")
	e.srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("bytes=- 应回 416，实得 %d", rec2.Code)
	}
}

type failAfterHeadBackend struct {
	storage.Backend
	failRead bool
}

func (f *failAfterHeadBackend) DownloadRange(ctx context.Context, path string, start, end int64) ([]byte, error) {
	if f.failRead {
		return nil, fmt.Errorf("%w: mid-stream fail", storage.ErrBackend)
	}
	return f.Backend.DownloadRange(ctx, path, start, end)
}

// TestZipRevokeAndMidStreamAbort 回归防线（MED-04 + Low）：
//  1. RevokePath / RevokePrefix 必须同步吊销包含目标成员的 KindZip 令牌；
//  2. uniqueZipMemberName 转义 Windows DOS 保留设备名；
//  3. /d-zip/ 发头后中途读取失败必须以 http.ErrAbortHandler 中止，绝不静默发完整 EOF。
func TestZipRevokeAndMidStreamAbort(t *testing.T) {
	seen := map[string]bool{}
	if got := uniqueZipMemberName("CON.txt", seen); got != "_CON.txt" {
		t.Fatalf("ZIP 成员名 CON.txt 应转义为 _CON.txt，实得 %q", got)
	}

	reg := NewRegistry()
	e1, err := reg.Add(&Entry{
		Kind:       KindZip,
		Token:      "11111111111111111111111111111111",
		RemotePath: "zip:11111111111111111111111111111111",
		ZipItems:   []ZipItem{{RemotePath: "dir/a.cpenc", DisplayName: "a.txt"}},
		Created:    time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	reg.RevokePath("dir/a.cpenc")
	if reg.Get(e1.Token) != nil {
		t.Fatal("RevokePath 应吊销包含该成员文件的 KindZip 令牌")
	}

	e2, err := reg.Add(&Entry{
		Kind:       KindZip,
		Token:      "22222222222222222222222222222222",
		RemotePath: "zip:22222222222222222222222222222222",
		ZipItems:   []ZipItem{{RemotePath: "album/sub/b.cpenc", DisplayName: "b.txt"}},
		Created:    time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	reg.RevokePrefix("album")
	if reg.Get(e2.Token) != nil {
		t.Fatal("RevokePrefix 应吊销包含该目录下成员的 KindZip 令牌")
	}

	// 验证 /d-zip/ 发头后中途读取失败触发 http.ErrAbortHandler
	env := newEnv(t, testPlain(10))
	fb := &failAfterHeadBackend{Backend: env.srv.backend}
	srv := NewServer(env.sess, fb)
	zipEntry, err := srv.RegisterZip(context.Background(), "pack.zip", []ZipSource{
		{RemotePath: env.entry.RemotePath, DisplayName: "ok.bin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fb.failRead = true

	var panVal any
	func() {
		defer func() { panVal = recover() }()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, zipEntry.URLPath(), nil)
		srv.Handler().ServeHTTP(rec, req)
	}()
	if !errors.Is(panVal.(error), http.ErrAbortHandler) {
		t.Fatalf("/d-zip/ 中途失败应以 http.ErrAbortHandler 中止流，实得 panic=%v", panVal)
	}
}
