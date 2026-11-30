package bind

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/appstate"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/secret"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/settings"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/transfer"
)

// TestLanTokenCacheAndRotate 验证令牌生成、内存缓存幂等与 Rotate 刷新。
func TestLanTokenCacheAndRotate(t *testing.T) {
	dir := t.TempDir()
	store, err := settings.Open(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	st := appstate.New(appstate.Config{
		Store: store,
		Queue: transfer.New(),
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	lan := NewLan(st, secret.NewFile(filepath.Join(dir, "lan_token"), nil))

	t1, err := lan.Token()
	if err != nil || t1 == "" {
		t.Fatalf("首次生成令牌失败: %v", err)
	}
	t2, err := lan.Token()
	if err != nil || t2 != t1 {
		t.Fatalf("重复读取令牌应命中缓存保持幂等: got %q want %q", t2, t1)
	}
	t3, err := lan.Rotate()
	if err != nil || t3 == "" || t3 == t1 {
		t.Fatalf("轮换令牌应生成新值: got %q old %q err=%v", t3, t1, err)
	}
	if t4, err := lan.Token(); err != nil || t4 != t3 {
		t.Fatalf("轮换后缓存应同步更新: got %q want %q", t4, t3)
	}
}

// TestLanRulesValidationAndDedup 验证网卡规则端口校验、空名过滤与同名去重。
func TestLanRulesValidationAndDedup(t *testing.T) {
	dir := t.TempDir()
	store, err := settings.Open(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	st := appstate.New(appstate.Config{
		Store: store,
		Queue: transfer.New(),
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	lan := NewLan(st, nil)

	if err := lan.SaveRules([]NicRule{{Iface: "wg0", Enabled: true, Port: 70000}}); err == nil {
		t.Fatal("超范围端口应报错")
	}
	if err := lan.SaveRules([]NicRule{
		{Iface: "  ", Enabled: true, Port: 80},
		{Iface: "WireGuard", Enabled: false, Port: 8080},
		{Iface: " WireGuard ", Enabled: true, Port: 80},
		{Iface: "WLAN", Enabled: false, Port: 0},
	}); err != nil {
		t.Fatalf("保存合法规则失败: %v", err)
	}
	got := lan.Rules()
	if len(got) != 2 || got[0].Iface != "WireGuard" || !got[0].Enabled || got[0].Port != 80 || got[1].Iface != "WLAN" {
		t.Fatalf("规则清洗/去重结果不符预期: %+v", got)
	}
}
