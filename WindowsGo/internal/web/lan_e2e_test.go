package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/appstate"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/bind"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/web"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/secret"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/settings"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/transfer"
)

// 动态多网卡监听与访问闸门的**端到端**验证。
//
// 主监听器恒绑 127.0.0.1（随机端口），随后通过本机 POST /api/net/apply 动态启用
// 本机真实非回环网卡的独立端口监听，再用真实局域网 IPv4 发起 socket 请求，
// 覆盖非回环来源 + Cookie 授权 + 同源媒体路由 + 本机专属端点隔离 + /api/net/status 脱敏。

// firstLanIface 取本机第一个可用于非回环访问的网卡名与 IPv4 地址。
func firstLanIface(t *testing.T) (ifaceName, ip string) {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("枚举网卡失败: %v", err)
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			return ifc.Name, ip4.String()
		}
	}
	t.Skip("本机没有可用的局域网 IPv4 地址，跳过端到端验证")
	return "", ""
}

// pickFreePort 在指定 IP 上探测一个空闲 TCP 端口（立即关闭供动态网卡规则绑定）。
func pickFreePort(t *testing.T, ip string) int {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Skipf("无法在 %s 分配临时监听端口: %v", ip, err)
	}
	_, p, err := net.SplitHostPort(ln.Addr().String())
	_ = ln.Close()
	if err != nil {
		t.Fatalf("解析临时端口失败: %v", err)
	}
	port, err := strconv.Atoi(p)
	if err != nil {
		t.Fatalf("解析端口数字失败: %v", err)
	}
	return port
}

// newE2EServer 启动主回环 127.0.0.1 服务并通过 /api/net/apply 动态放行指定网卡。
// 返回本机回环地址、远端网卡基础 URL 与自动生成的访问令牌。
func newE2EServer(t *testing.T, ifaceName, lanIP string) (localBase, remoteBase, token string) {
	t.Helper()

	dir := t.TempDir()
	store, err := settings.Open(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("打开设置存储失败: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := appstate.New(appstate.Config{Store: store, Queue: transfer.New(), Log: logger})
	holder := bind.NewContextHolder()
	lan := bind.NewLan(st, secret.NewFile(filepath.Join(dir, "lan_token"), nil))

	dist := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<html>cp</html>")}}
	srv := web.New(logger, st, holder,
		bind.NewVault(st, holder), bind.NewFiles(st, holder), bind.NewTransfer(st, holder),
		bind.NewSettings(st, holder), bind.NewPreview(st, holder), bind.NewLocalFS(), lan, dist)

	addr, err := srv.Listen("127.0.0.1", 0, "")
	if err != nil {
		t.Fatalf("监听 127.0.0.1 失败: %v", err)
	}
	srv.StartNetworkManager()
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	localBase = "http://" + addr
	lanPort := pickFreePort(t, lanIP)
	payload, _ := json.Marshal(map[string]any{
		"rules": []bind.NicRule{{Iface: ifaceName, Enabled: true, Port: lanPort}},
	})
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Post(localBase+"/api/net/apply", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("调用 /api/net/apply 失败: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/net/apply 应返回 200，got %d body=%s", resp.StatusCode, body)
	}
	var snap web.NetworkSnapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		t.Fatalf("解析 /api/net/apply 响应失败: %v body=%s", err, body)
	}
	if snap.Token == "" || snap.ActiveCount == 0 {
		t.Fatalf("启用网卡后应已生成令牌并开启监听，got %+v", snap)
	}
	remoteBase = "http://" + net.JoinHostPort(lanIP, strconv.Itoa(lanPort))
	return localBase, remoteBase, snap.Token
}

// noRedirectClient 不跟随重定向：需要观察 302 本身。
func noRedirectClient() *http.Client {
	return &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func TestLanE2EAccessGate(t *testing.T) {
	ifaceName, lanIP := firstLanIface(t)
	localBase, base, token := newE2EServer(t, ifaceName, lanIP)
	cl := noRedirectClient()

	// 1) 本机（127.0.0.1）免令牌可用 —— 始终常驻不可禁用。
	resp, err := cl.Get(localBase + "/")
	if err != nil {
		t.Fatalf("回环请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("回环访问应 200，got %d", resp.StatusCode)
	}

	// 2) 非回环网卡来源无令牌 → 401 中文提示页。
	resp2, err := cl.Get(base + "/")
	if err != nil {
		t.Fatalf("远端网卡请求失败（可能被 Windows 防火墙拦截本机自连）: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("远端无令牌应 401，got %d", resp2.StatusCode)
	}
	if body, _ := io.ReadAll(resp2.Body); len(body) == 0 {
		t.Error("401 应带可读提示页正文（而不是裸状态码）")
	}

	// 3) 带令牌的直达链接 → 302 + 种 HttpOnly Cookie + 跳转到去令牌干净 URL。
	resp3, err := cl.Get(base + "/?token=" + token)
	if err != nil {
		t.Fatalf("带令牌请求失败: %v", err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusFound {
		t.Fatalf("带 token 应 302，got %d", resp3.StatusCode)
	}
	if loc := resp3.Header.Get("Location"); loc != "/" {
		t.Errorf("跳转目标应去掉 token，got %q", loc)
	}
	var cookie *http.Cookie
	for _, c := range resp3.Cookies() {
		if c.Name == "cp_lan_token" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("应种下访问 Cookie")
	}
	if !cookie.HttpOnly {
		t.Error("Cookie 应 HttpOnly")
	}

	// 4) 带 Cookie 的远端访问可用（静态资源同样受闸门保护）。
	for _, path := range []string{"/", "/assets/index-x.js"} {
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		if err != nil {
			t.Fatalf("构造请求 %s 失败: %v", path, err)
		}
		req.AddCookie(cookie)
		r, err := cl.Do(req)
		if err != nil {
			t.Fatalf("带 Cookie 请求 %s 失败: %v", path, err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Errorf("带 Cookie 访问 %s 应 200，got %d", path, r.StatusCode)
		}
	}

	// 5) 媒体路由 /s/ 与其余 API 共用同一道闸门：无 Cookie 必须 401。
	reqMedia, err := http.NewRequest(http.MethodGet, base+"/s/abc/file.mp4", nil)
	if err != nil {
		t.Fatalf("构造媒体请求失败: %v", err)
	}
	rm, err := cl.Do(reqMedia)
	if err != nil {
		t.Fatalf("媒体路由请求失败: %v", err)
	}
	rm.Body.Close()
	if rm.StatusCode != http.StatusUnauthorized {
		t.Errorf("远端无令牌访问媒体路由应 401，got %d", rm.StatusCode)
	}

	// 6) 本机专属端点：远端即使令牌正确也 403。
	reqQuit, err := http.NewRequest(http.MethodPost, base+"/api/app/quit", nil)
	if err != nil {
		t.Fatalf("构造退出请求失败: %v", err)
	}
	reqQuit.AddCookie(cookie)
	rq, err := cl.Do(reqQuit)
	if err != nil {
		t.Fatalf("本机专属端点请求失败: %v", err)
	}
	rq.Body.Close()
	if rq.StatusCode != http.StatusForbidden {
		t.Errorf("远端来源调用 /api/app/quit 应 403，got %d", rq.StatusCode)
	}
}

// TestNetE2EStatusEndpoint 验证 /api/net/status 在远端 + Cookie 下可用且不泄露明文令牌与本机回环。
func TestNetE2EStatusEndpoint(t *testing.T) {
	ifaceName, lanIP := firstLanIface(t)
	_, base, token := newE2EServer(t, ifaceName, lanIP)

	// 无令牌：被闸门挡下
	r0, err := http.Post(base+"/api/net/status", "application/json", nil)
	if err != nil {
		t.Fatalf("请求 /api/net/status 失败: %v", err)
	}
	r0.Body.Close()
	if r0.StatusCode != http.StatusUnauthorized {
		t.Errorf("无令牌访问 /api/net/status 应 401，got %d", r0.StatusCode)
	}

	// 带 Cookie：返回活跃网卡信息，但不得回传明文 token 与 127.0.0.1
	req, err := http.NewRequest(http.MethodPost, base+"/api/net/status", nil)
	if err != nil {
		t.Fatalf("构造状态请求失败: %v", err)
	}
	req.AddCookie(&http.Cookie{Name: "cp_lan_token", Value: token})
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("带 Cookie 请求 /api/net/status 失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/net/status 应 200，got %d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), lanIP) {
		t.Errorf("/api/net/status 应包含活跃网卡地址 %s，got %s", lanIP, body)
	}
	if strings.Contains(string(body), token) || strings.Contains(string(body), "127.0.0.1") {
		t.Errorf("远端 /api/net/status 不得泄露明文 token 或本机回环，got %s", body)
	}
}
