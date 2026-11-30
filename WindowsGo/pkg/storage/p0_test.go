package storage

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type errProtector struct{}

func (errProtector) Protect([]byte) ([]byte, error)   { return nil, errors.New("dpapi unavailable") }
func (errProtector) Unprotect([]byte) ([]byte, error) { return nil, errors.New("dpapi unavailable") }
func (errProtector) Scheme() string                   { return "DPAPI" }

// TestP0AppendAccessToken 验证 dlink 带查询串与不带查询串时均不会生成双问号 URL。
func TestP0AppendAccessToken(t *testing.T) {
	got1, err := appendAccessToken("https://d.pcs.baidu.com/file/abc?fid=1&sign=xyz", "tok123")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(got1, "?") != 1 {
		t.Fatalf("带参数 dlink 生成非法双问号 URL: %s", got1)
	}
	u1, _ := url.Parse(got1)
	if u1.Query().Get("access_token") != "tok123" || u1.Query().Get("fid") != "1" || u1.Query().Get("sign") != "xyz" {
		t.Fatalf("查询参数合并错误: %s", got1)
	}

	got2, err := appendAccessToken("https://example.com/dl/42", "tok456")
	if err != nil {
		t.Fatal(err)
	}
	u2, _ := url.Parse(got2)
	if u2.Query().Get("access_token") != "tok456" {
		t.Fatalf("无参数 dlink 拼接错误: %s", got2)
	}
}

// TestP0SanitizeHTTPErr 验证 *url.Error 中的敏感查询参数被彻底脱敏且保留底层错误链。
func TestP0SanitizeHTTPErr(t *testing.T) {
	raw := &url.Error{
		Op:  "Get",
		URL: "https://pan.baidu.com/rest/2.0/xpan/file?access_token=SECRET_AT&refresh_token=SECRET_RT&client_secret=SECRET_CS&method=list",
		Err: context.DeadlineExceeded,
	}
	clean := sanitizeHTTPErr(raw)
	if !errors.Is(clean, context.DeadlineExceeded) {
		t.Fatalf("脱敏后丢失底层错误链: %v", clean)
	}
	msg := clean.Error()
	for _, leak := range []string{"SECRET_AT", "SECRET_RT", "SECRET_CS"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("错误串仍泄漏敏感凭据 %s: %s", leak, msg)
		}
	}
	if !strings.Contains(msg, "method=list") {
		t.Fatalf("非敏感参数不应被破坏: %s", msg)
	}
}

// TestP0BaiduCredStoreNoPlainFallback 验证注入保护器失败时绝不降级写明文。
func TestP0BaiduCredStoreNoPlainFallback(t *testing.T) {
	p := filepath.Join(t.TempDir(), "baidu.json")
	s := NewBaiduCredStore(p, errProtector{})
	if err := s.Save(BaiduCredData{AccessToken: "live-token"}); err == nil {
		t.Fatal("保护器失败应返回错误，禁止明文降级")
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("保护器失败不应落盘任何凭证文件")
	}
}

// TestP0OverwriteSmallLocal 验证 Local 后端小文件安全覆盖不会残留临时文件。
func TestP0OverwriteSmallLocal(t *testing.T) {
	root := t.TempDir()
	b, err := NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "m1.bin")
	if err := os.WriteFile(src, []byte("first-version"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := OverwriteSmall(context.Background(), b, src, ".cloudprism_vault"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("second-version-longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := OverwriteSmall(context.Background(), b, src, ".cloudprism_vault"); err != nil {
		t.Fatal(err)
	}
	got, err := b.DownloadRange(context.Background(), ".cloudprism_vault", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "second-version-longer" {
		t.Fatalf("覆盖后内容不符: %q", got)
	}
	if ok, _ := b.Exists(context.Background(), ".cloudprism_vault.cpnew"); ok {
		t.Fatal("不应残留 .cpnew 临时文件")
	}
}

// failRenameBackend 用于复现 OverwriteSmall 回退分支：首次与第二次 Rename 均失败，
// 验证旧目标被删后绝不会误删唯一完好的 .cpnew 临时副本。
type failRenameBackend struct {
	*Local
	renameErr error
}

func (f *failRenameBackend) Rename(ctx context.Context, old, new string) error {
	return f.renameErr
}

// TestOverwriteSmallPreservesTmpOnSecondRenameFail 验证删旧目标后第二次改名失败时保留 tmpRemote。
func TestOverwriteSmallPreservesTmpOnSecondRenameFail(t *testing.T) {
	loc, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "v1.bin")
	_ = os.WriteFile(src, []byte("old-marker"), 0o600)
	if err := OverwriteSmall(context.Background(), loc, src, ".cloudprism_vault"); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(src, []byte("new-marker"), 0o600)
	wantErr := errors.New("transient rename error")
	fb := &failRenameBackend{Local: loc, renameErr: wantErr}
	err = OverwriteSmall(context.Background(), fb, src, ".cloudprism_vault")
	if !errors.Is(err, wantErr) {
		t.Fatalf("期望返回第二次改名错误 %v，实得 %v", wantErr, err)
	}
	ok, _ := loc.Exists(context.Background(), ".cloudprism_vault.cpnew")
	if !ok {
		t.Fatal("旧目标已删且二次改名失败时，必须保留 .cpnew 作为唯一完好副本")
	}
}

// TestPartedForgetAndBaiduCachePrefixAndSignKey 验证目录前缀失效与百度 SignKey 保留。
func TestPartedForgetAndBaiduCachePrefixAndSignKey(t *testing.T) {
	loc, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := NewParted(loc, 4<<20)
	p.mu.Lock()
	p.cache["dir/a.cpenc"] = &remoteLayout{parted: true}
	p.cache["other/b.cpenc"] = &remoteLayout{parted: true}
	p.mu.Unlock()
	p.forget("dir")
	p.mu.Lock()
	_, hitA := p.cache["dir/a.cpenc"]
	_, hitB := p.cache["other/b.cpenc"]
	p.mu.Unlock()
	if hitA || !hitB {
		t.Fatalf("Parted.forget(dir) 应清理子路径并保留其他目录: hitA=%v hitB=%v", hitA, hitB)
	}

	bc := newBaiduEntryCache()
	bc.seedDir("/dir", []baiduEntry{{Name: "a.cpenc", Size: 10}})
	bc.seedDir("/other", []baiduEntry{{Name: "b.cpenc", Size: 20}})
	bc.remove("/dir")
	bc.mu.Lock()
	_, bHitA := bc.items["/dir/a.cpenc"]
	_, bHitB := bc.items["/other/b.cpenc"]
	bc.mu.Unlock()
	if bHitA || !bHitB {
		t.Fatalf("baiduEntryCache.remove(/dir) 应清理子路径并保留其他目录: hitA=%v hitB=%v", bHitA, bHitB)
	}

	bb := NewBaidu(BaiduCredData{AppKey: "k", SecretKey: "s", SignKey: "keep-sign-key", AccessToken: "t"}, nil)
	if got := bb.Credentials().SignKey; got != "keep-sign-key" {
		t.Fatalf("Baidu.Credentials() 必须保留 SignKey，实得 %q", got)
	}
}

// TestPartedRetryShrinkNoPanicAndSingleFallback 回归防线：
//  1. 缓存旧分卷布局失效后远端缩容变短（start >= lay2.size）时，readLogical 不得触发负容量 panic；
//  2. 远端从分卷被重传为更小的单对象时，DownloadRange 与 DownloadRangeInto 重试均能无缝回退读取单对象。
func TestPartedRetryShrinkNoPanicAndSingleFallback(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	loc, err := NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	p := NewParted(loc, 4<<20)

	// 场景 1：缓存记录有 200B 分卷，但实际远端仅剩 10B 分卷（part-2 已被外部重传缩容删除）
	if err := os.WriteFile(filepath.Join(root, "shrink.cpenc.part-1"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.cache["shrink.cpenc"] = &remoteLayout{
		parted: true,
		found:  true,
		size:   200,
		parts: []partedPart{
			{index: 1, name: "shrink.cpenc.part-1", start: 0, length: 100},
			{index: 2, name: "shrink.cpenc.part-2", start: 100, length: 100},
		},
		at: time.Now(),
	}
	p.mu.Unlock()

	got, err := p.DownloadRange(ctx, "shrink.cpenc", 120, 150)
	if err != nil || len(got) != 0 {
		t.Fatalf("缩容越界重试应安全返回空切片而非 panic/错误: len=%d err=%v", len(got), err)
	}

	// 场景 2：缓存记录为分卷，但外部已改传为单对象 "single.cpenc"
	if err := os.WriteFile(filepath.Join(root, "single.cpenc"), []byte("hello-single"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedStaleParted := func() {
		p.mu.Lock()
		p.cache["single.cpenc"] = &remoteLayout{
			parted: true,
			found:  true,
			size:   200,
			parts: []partedPart{
				{index: 1, name: "single.cpenc.part-1", start: 0, length: 100},
				{index: 2, name: "single.cpenc.part-2", start: 100, length: 100},
			},
			at: time.Now(),
		}
		p.mu.Unlock()
	}

	seedStaleParted()
	gotSingle, err := p.DownloadRange(ctx, "single.cpenc", 0, 11)
	if err != nil || string(gotSingle) != "hello-single" {
		t.Fatalf("DownloadRange 分卷改单对象重试失败: got=%q err=%v", gotSingle, err)
	}

	seedStaleParted()
	dst := make([]byte, 12)
	n, err := p.DownloadRangeInto(ctx, "single.cpenc", 0, 11, dst)
	if err != nil || string(dst[:n]) != "hello-single" {
		t.Fatalf("DownloadRangeInto 分卷改单对象重试失败: got=%q err=%v", dst[:n], err)
	}
}
