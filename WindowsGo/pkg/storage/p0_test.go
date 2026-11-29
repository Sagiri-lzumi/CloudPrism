package storage

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
