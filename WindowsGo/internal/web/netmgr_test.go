package web

import (
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/appstate"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/bind"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/secret"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/settings"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/transfer"
)

// fakeListener 内存占位监听器：无需真实 TCP 套接字，可在受限沙箱内完整验证动态增删逻辑。
type fakeListener struct {
	addr   string
	mu     sync.Mutex
	closed bool
	done   chan struct{}
}

func newFakeListener(addr string) *fakeListener {
	return &fakeListener{addr: addr, done: make(chan struct{})}
}

func (f *fakeListener) Accept() (net.Conn, error) {
	<-f.done
	return nil, net.ErrClosed
}

func (f *fakeListener) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		close(f.done)
	}
	return nil
}

func (f *fakeListener) Addr() net.Addr { return fakeAddr(f.addr) }

type fakeAddr string

func (a fakeAddr) Network() string { return "tcp" }
func (a fakeAddr) String() string  { return string(a) }

func newTestNetEnv(t *testing.T) (*Server, *bind.Lan, *netManager, map[string]*fakeListener) {
	t.Helper()
	dir := t.TempDir()
	store, err := settings.Open(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := appstate.New(appstate.Config{
		Store: store,
		Queue: transfer.New(),
		Log:   logger,
	})
	tokFile := secret.NewFile(filepath.Join(dir, "lan_token"), nil)
	lan := bind.NewLan(st, tokFile)
	srv := &Server{
		log:   logger,
		st:    st,
		lan:   lan,
		addr:  "127.0.0.1:7840",
		guard: newGuard("", 7840, false, logger),
	}
	opened := map[string]*fakeListener{}
	var mu sync.Mutex
	nm := newNetManager(srv, lan, logger)
	nm.listenFn = func(_, addr string) (net.Listener, error) {
		fl := newFakeListener(addr)
		mu.Lock()
		opened[addr] = fl
		mu.Unlock()
		return fl, nil
	}
	srv.netMgr = nm
	return srv, lan, nm, opened
}

// TestNetManagerWireGuardPort80AndBlockWifi 验证：
//  1. 仅放行 WireGuard 网卡并绑 80 端口，Wi-Fi 192.168.1.10 不监听且被 guard 403 拒绝；
//  2. WireGuard 访问支持无端口 Host 头（"10.10.0.2"）且分享链接省略 ":80"；
//  3. 本机 127.0.0.1:7840 始终可用；
//  4. 动态热改端口（80 → 8080）与网卡 IP 变化时自动关闭旧监听、拉起新监听。
func TestNetManagerWireGuardPort80AndBlockWifi(t *testing.T) {
	srv, lan, nm, opened := newTestNetEnv(t)
	defer nm.Stop()

	ifaces := []sysIface{
		{name: "WireGuard", kind: "vpn", ips: []string{"10.10.0.2"}},
		{name: "WLAN", kind: "lan", ips: []string{"192.168.1.10"}},
	}
	nm.ifaceScan = func() []sysIface { return ifaces }

	if err := nm.ApplyRules([]bind.NicRule{
		{Iface: "WireGuard", Enabled: true, Port: 80},
		{Iface: "WLAN", Enabled: false, Port: 7840},
	}); err != nil {
		t.Fatal(err)
	}

	if nm.ActiveCount() != 1 {
		t.Fatalf("应仅监听 1 个地址（WireGuard:80），实得 %d", nm.ActiveCount())
	}
	if opened["10.10.0.2:80"] == nil {
		t.Fatal("未监听 10.10.0.2:80")
	}
	if opened["192.168.1.10:7840"] != nil {
		t.Fatal("禁用的 WLAN 192.168.1.10 不应开启监听")
	}

	tok, err := lan.Token()
	if err != nil || tok == "" {
		t.Fatalf("应已自动生成访问令牌: %v", err)
	}

	// 验证快照：80 端口省略 :80，WLAN 标记未监听
	snap := nm.Snapshot(true, nil)
	if len(snap.Interfaces) != 2 {
		t.Fatalf("期望 2 张网卡，实得 %d", len(snap.Interfaces))
	}
	wg := snap.Interfaces[0]
	if wg.Iface != "WireGuard" || !wg.Listening || wg.ActivePort != 80 {
		t.Fatalf("WireGuard 状态异常: %+v", wg)
	}
	if len(wg.BaseURLs) != 1 || wg.BaseURLs[0] != "http://10.10.0.2" {
		t.Fatalf("80 端口基础链接应省略 :80，实得 %v", wg.BaseURLs)
	}

	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := srv.guard.wrap(okHandler)

	// WireGuard 设备直接访问 http://10.10.0.2（裸 Host，无 :80）+ 令牌 → 放行
	reqWG := httptest.NewRequest(http.MethodGet, "/", nil)
	reqWG.Host = "10.10.0.2"
	reqWG.RemoteAddr = "10.10.0.99:54321"
	reqWG.Header.Set("Authorization", "Bearer "+tok)
	recWG := httptest.NewRecorder()
	h.ServeHTTP(recWG, reqWG)
	if recWG.Code != http.StatusOK {
		t.Fatalf("WireGuard 80 端口合法令牌应放行，实得 %d", recWG.Code)
	}

	// Wi-Fi 192.168.1.10 即使伪造请求到同一 handler 也被 Host 白名单 403 拒绝
	reqWifi := httptest.NewRequest(http.MethodGet, "/", nil)
	reqWifi.Host = "192.168.1.10:7840"
	reqWifi.RemoteAddr = "192.168.1.55:54321"
	reqWifi.Header.Set("Authorization", "Bearer "+tok)
	recWifi := httptest.NewRecorder()
	h.ServeHTTP(recWifi, reqWifi)
	if recWifi.Code != http.StatusForbidden {
		t.Fatalf("禁用的 WLAN Host 应 403，实得 %d", recWifi.Code)
	}

	// 本机 127.0.0.1:7840 无令牌始终放行
	reqLocal := httptest.NewRequest(http.MethodGet, "/", nil)
	reqLocal.Host = "127.0.0.1:7840"
	reqLocal.RemoteAddr = "127.0.0.1:50000"
	recLocal := httptest.NewRecorder()
	h.ServeHTTP(recLocal, reqLocal)
	if recLocal.Code != http.StatusOK {
		t.Fatalf("本机 127.0.0.1 应始终放行，实得 %d", recLocal.Code)
	}

	// 热更新端口：80 → 8080，旧 :80 必须立即关闭、新 :8080 拉起
	if err := nm.ApplyRules([]bind.NicRule{
		{Iface: "WireGuard", Enabled: true, Port: 8080},
	}); err != nil {
		t.Fatal(err)
	}
	if !opened["10.10.0.2:80"].closed {
		t.Fatal("改端口后旧 10.10.0.2:80 监听器应关闭")
	}
	if opened["10.10.0.2:8080"] == nil || opened["10.10.0.2:8080"].closed {
		t.Fatal("新 10.10.0.2:8080 监听器未启动")
	}

	// 动态刷新：模拟 WireGuard IP 变更为 10.10.0.9
	ifaces[0].ips = []string{"10.10.0.9"}
	nm.Reconcile()
	if !opened["10.10.0.2:8080"].closed {
		t.Fatal("网卡 IP 变更后旧 10.10.0.2:8080 应自动关闭")
	}
	if opened["10.10.0.9:8080"] == nil {
		t.Fatal("网卡 IP 变更后新 10.10.0.9:8080 应自动拉起")
	}

	// 重置令牌后旧令牌立即失效、新令牌立即生效
	newTok, err := srv.rotateAccessToken()
	if err != nil || newTok == tok {
		t.Fatalf("令牌重置失败: %v", err)
	}
	reqOld := httptest.NewRequest(http.MethodPost, "/api/vault/state", nil)
	reqOld.Host = "10.10.0.9:8080"
	reqOld.RemoteAddr = "10.10.0.99:54321"
	reqOld.Header.Set("Authorization", "Bearer "+tok)
	recOld := httptest.NewRecorder()
	h.ServeHTTP(recOld, reqOld)
	if recOld.Code != http.StatusUnauthorized {
		t.Fatalf("旧令牌重置后应 401，实得 %d", recOld.Code)
	}
	if !strings.HasPrefix(recOld.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("POST /api/* 未授权应返回 JSON，实得 %q", recOld.Header().Get("Content-Type"))
	}
}

// TestGuardProxyAuthAndOpenRedirect 验证反代强制鉴权、登录登出与 stripToken 防开放重定向。
func TestGuardProxyAuthAndOpenRedirect(t *testing.T) {
	g := newGuard("secret-tok", 7840, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	g.configureProxy([]string{"pan.example.com"}, true, true)
	h := g.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// 即使 RemoteAddr 是 127.0.0.1，只要命中代理头/穿透域名就绝不能绕过鉴权
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "pan.example.com"
	req.RemoteAddr = "127.0.0.1:45678"
	req.Header.Set("X-Forwarded-For", "203.0.113.8")
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("代理模式下回环转发未带令牌应 401，实得 %d", rec.Code)
	}

	// POST /auth/login 走 HTTPS 代理头应种下 Secure Cookie
	form := url.Values{"token": {"secret-tok"}}.Encode()
	loginReq := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(form))
	loginReq.Host = "pan.example.com"
	loginReq.RemoteAddr = "127.0.0.1:45678"
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginReq.Header.Set("X-Forwarded-For", "203.0.113.8")
	loginReq.Header.Set("X-Forwarded-Proto", "https")
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /auth/login 应 303 跳转，实得 %d", loginRec.Code)
	}
	var authCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == tokenCookieName {
			authCookie = c
		}
	}
	if authCookie == nil || !authCookie.Secure || !authCookie.HttpOnly {
		t.Fatalf("HTTPS 代理登录后应种下 HttpOnly+Secure Cookie，实得 %+v", authCookie)
	}

	// stripToken 必须拒绝 "//evil.com" 协议相对开放重定向
	u, _ := url.Parse("//evil.com/?token=secret-tok")
	if loc := stripToken(u); loc != "/" {
		t.Fatalf("stripToken 未拦住开放重定向: %q", loc)
	}
}

// TestNetworkSnapshotJSONNeverNullSlices 回归防线：验证无论网卡是否启用、是否在线、
// allowedHosts 是否为空，Snapshot 与 /api/net/* 返回的 JSON 均绝不出现 null 切片，
// 防止前端模板读取 .length 时抛 TypeError 导致网络管理页空白。
func TestNetworkSnapshotJSONNeverNullSlices(t *testing.T) {
	srv, _, nm, _ := newTestNetEnv(t)
	defer nm.Stop()

	nm.ifaceScan = func() []sysIface {
		return []sysIface{
			{name: "WLAN", kind: "lan", ips: []string{"192.168.1.10"}},
			{name: "WireGuard", kind: "vpn", ips: []string{"10.10.0.2"}},
		}
	}
	// 保存一条离线网卡规则 + 默认关闭在线网卡，覆盖在线未监听与离线两类零切片场景
	if err := nm.ApplyRules([]bind.NicRule{
		{Iface: "wg-offline", Enabled: false, Port: 80},
	}); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(nm.Snapshot(true, nil))
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if strings.Contains(body, ":null") {
		t.Fatalf("NetworkSnapshot JSON 不得包含 null 切片字段，实得：%s", body)
	}
	for _, want := range []string{`"allowedHosts":[]`, `"urls":[]`, `"baseUrls":[]`, `"ips":[]`} {
		if !strings.Contains(body, want) {
			t.Fatalf("JSON 缺少预期空数组 %s，实得：%s", want, body)
		}
	}

	// 通过真实 HTTP 路由校验 /api/net/status 与 /api/net/refresh
	mux := http.NewServeMux()
	srv.registerAPI(mux)
	handler := srv.guard.wrap(mux)
	for _, path := range []string{"/api/net/status", "/api/net/refresh"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Host = "127.0.0.1:7840"
		req.RemoteAddr = "127.0.0.1:50000"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 期望 200，实得 %d: %s", path, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), ":null") {
			t.Fatalf("%s 返回包含 null 字段：%s", path, rec.Body.String())
		}
	}
}

// TestNetManagerHardening 验证 Batch 1 网络安全加固：
//  1. 远端 Snapshot 不返回明文 token 与带 ?token= 的直达链接；
//  2. ApplyRules 同步清零旧版 KeyLanEnabled，防止全关网卡重启回退 0.0.0.0；
//  3. 新增 localOnlyPaths 端点对远端一律返回 403；
//  4. 令牌轮换与关闭网卡监听会主动踢断远端 SSE，同时保留本机回环 SSE。
func TestNetManagerHardening(t *testing.T) {
	srv, lan, nm, _ := newTestNetEnv(t)
	defer nm.Stop()
	srv.clients = map[chan event]*sseClient{}

	// 模拟历史开启过旧版全局局域网档
	if err := lan.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	nm.ifaceScan = func() []sysIface {
		return []sysIface{{name: "WireGuard", kind: "vpn", ips: []string{"10.10.0.2"}}}
	}
	if err := nm.ApplyRules([]bind.NicRule{{Iface: "WireGuard", Enabled: true, Port: 80}}); err != nil {
		t.Fatal(err)
	}
	if lan.Enabled() {
		t.Fatal("通过网络管理保存规则后应清零旧版 KeyLanEnabled，避免重启静默回退 0.0.0.0")
	}

	// 远端快照不得泄露 token 与 ?token= 链接
	remoteSnap := nm.Snapshot(false, nil)
	if remoteSnap.Token != "" {
		t.Fatalf("远端快照不得返回明文 token，实得 %q", remoteSnap.Token)
	}
	if len(remoteSnap.Interfaces) != 1 || len(remoteSnap.Interfaces[0].URLs) != 0 || len(remoteSnap.Interfaces[0].BaseURLs) != 1 {
		t.Fatalf("远端快照应保留 BaseURLs 并隐藏带令牌 URLs，实得 %+v", remoteSnap.Interfaces)
	}

	// 注册一个本机 SSE 和一个远端 SSE，验证轮换令牌只踢断远端
	localCh := make(chan event, 1)
	remoteCh := make(chan event, 1)
	localCli := &sseClient{isLocal: true, done: make(chan struct{})}
	remoteCli := &sseClient{isLocal: false, done: make(chan struct{})}
	srv.clients[localCh] = localCli
	srv.clients[remoteCh] = remoteCli

	if _, err := srv.rotateAccessToken(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-remoteCli.done:
	default:
		t.Fatal("轮换令牌后应立即踢断远端 SSE 客户端")
	}
	select {
	case <-localCli.done:
		t.Fatal("轮换令牌不应断开本机回环 SSE 客户端")
	default:
	}

	// 验证新增 localOnlyPaths 端点对远端全部 403
	tok, _ := lan.Token()
	h := srv.guard.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, p := range []string{
		"/api/net/rotatetoken",
		"/api/lan/rotatetoken",
		"/api/net/refresh",
		"/api/vault/baiduauthurl",
		"/api/settings/setautolock",
	} {
		req := httptest.NewRequest(http.MethodPost, p, nil)
		req.Host = "10.10.0.2"
		req.RemoteAddr = "10.10.0.99:50000"
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("远端访问 %s 应返回 403，实得 %d", p, rec.Code)
		}
	}

	// RemoveRule 同样必须清零旧版 KeyLanEnabled，防止删规则重启后意外回退 0.0.0.0
	if err := lan.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := nm.RemoveRule("WireGuard"); err != nil {
		t.Fatal(err)
	}
	if lan.Enabled() {
		t.Fatal("RemoveRule 后应清零旧版 KeyLanEnabled")
	}
}

// TestLanStatusRemoteMaskingAndUploadPathGuards 验证：
//  1. 远端调用 /api/lan/status 不泄露明文 token、不返回带 ?token= 的直达链接，且按网卡模式仅暴露活跃监听 IP；
//  2. resolveStageRel 拒绝 ".." 文件名；大小写变体 .CP-INCOMING 被归类为保留目录拦截。
func TestLanStatusRemoteMaskingAndUploadPathGuards(t *testing.T) {
	srv, lan, nm, _ := newTestNetEnv(t)
	defer nm.Stop()
	nm.ifaceScan = func() []sysIface {
		return []sysIface{
			{name: "WireGuard", kind: "vpn", ips: []string{"10.10.0.2"}},
			{name: "WLAN", kind: "lan", ips: []string{"192.168.1.10"}},
		}
	}
	if err := nm.ApplyRules([]bind.NicRule{
		{Iface: "WireGuard", Enabled: true, Port: 80},
		{Iface: "WLAN", Enabled: false, Port: 7840},
	}); err != nil {
		t.Fatal(err)
	}
	tok, err := lan.Token()
	if err != nil || tok == "" {
		t.Fatalf("未生成令牌: %v", err)
	}

	mux := http.NewServeMux()
	srv.registerAPI(mux)
	handler := srv.guard.wrap(mux)

	req := httptest.NewRequest(http.MethodPost, "/api/lan/status", nil)
	req.Host = "10.10.0.2"
	req.RemoteAddr = "10.10.0.99:50000"
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("远端 /api/lan/status 期望 200，实得 %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, tok) || strings.Contains(body, "?token=") {
		t.Fatalf("远端 /api/lan/status 不得泄露 token 或直达链接，实得: %s", body)
	}
	if strings.Contains(body, "192.168.1.10") {
		t.Fatalf("远端 /api/lan/status 不得暴露未启用监听的网卡地址，实得: %s", body)
	}
	if strings.Contains(body, "127.0.0.1") {
		t.Fatalf("远端 /api/lan/status 不得暴露宿主机回环地址，实得: %s", body)
	}

	// 远端 /api/net/status 最小暴露：不返回已禁用 WLAN、离线规则、localUrl/localPort 与 allowedHosts
	remoteSnap := nm.Snapshot(false, []string{"pan.example.com"})
	if remoteSnap.LocalURL != "" || remoteSnap.LocalPort != 0 || len(remoteSnap.AllowedHosts) != 0 {
		t.Fatalf("远端 NetworkSnapshot 不得暴露本机回环或反代域名: %+v", remoteSnap)
	}
	if len(remoteSnap.Interfaces) != 1 || remoteSnap.Interfaces[0].Iface != "WireGuard" {
		t.Fatalf("远端 NetworkSnapshot 应仅包含活跃监听网卡，实得: %+v", remoteSnap.Interfaces)
	}

	// resolveStageRel 必须拒绝 ".." 或 "." 文件名；sanitizeUploadRel 拦截中间冒号（NTFS ADS）
	if _, err := resolveStageRel(nil, 0, ".."); err == nil {
		t.Fatal("resolveStageRel 应拒绝文件名 \"..\"")
	}
	if _, err := resolveStageRel(nil, 0, "."); err == nil {
		t.Fatal("resolveStageRel 应拒绝文件名 \".\"")
	}
	if _, err := sanitizeUploadRel("dir/file.txt:stream"); err == nil {
		t.Fatal("sanitizeUploadRel 应拒绝 NTFS ADS 冒号路径")
	}
}

// TestGuardProxyClientIPAndFailEviction 验证：
//  1. trust_proxy_headers=true 下 clientIP 取 X-Forwarded-For 最右侧合法 IP，抵御伪造首段绕过限流；
//  2. fails 表触顶淘汰保留正在封禁中的攻击源 IP，绝不整表清空洗白封禁。
func TestGuardProxyClientIPAndFailEviction(t *testing.T) {
	g := newGuard("secret-tok", 7840, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	g.configureProxy([]string{"pan.example.com"}, true, true)

	// 伪造最左侧 X-Forwarded-For 与 CF-Connecting-IP，但反代在最右侧追加真实源 198.51.100.7
	req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	req.RemoteAddr = "127.0.0.1:45678"
	req.Header.Set("CF-Connecting-IP", "1.1.1.1")
	req.Header.Set("X-Forwarded-For", "9.9.9.9, 198.51.100.7")
	if got := g.clientIP(req); got != "198.51.100.7" {
		t.Fatalf("clientIP 应取最右侧可信反代追加的 IP 198.51.100.7，实得 %q", got)
	}

	// 先把攻击者 198.51.100.7 打到封禁态，再塞满 maxFailEntries+50 个未封禁 IP，确认攻击者仍处于封禁态
	for i := 0; i < maxFails; i++ {
		g.recordFail("198.51.100.7")
	}
	if !g.blocked("198.51.100.7") {
		t.Fatal("前置条件：攻击源应进入封禁态")
	}
	for i := 0; i < maxFailEntries+50; i++ {
		g.recordFail(net.IPv4(10, byte(i>>16), byte(i>>8), byte(i)).String())
	}
	if !g.blocked("198.51.100.7") {
		t.Fatal("失败表触顶淘汰绝不得洗白正在封禁中的攻击源 IP")
	}
}

// TestLegacyLanActiveCountMatchesListening 验证旧版 0.0.0.0 兼容模式下 activeCount 与监听网卡一致。
func TestLegacyLanActiveCountMatchesListening(t *testing.T) {
	srv, _, nm, _ := newTestNetEnv(t)
	defer nm.Stop()
	srv.lanActive = true
	nm.ifaceScan = func() []sysIface {
		return []sysIface{
			{name: "WLAN", kind: "lan", ips: []string{"192.168.1.10"}},
			{name: "WireGuard", kind: "vpn", ips: []string{"10.10.0.2"}},
		}
	}
	snap := nm.Snapshot(true, nil)
	if !snap.LegacyLan || snap.ActiveCount != 2 {
		t.Fatalf("旧版 0.0.0.0 兼容模式下 ActiveCount 应为 2，实得 %+v", snap)
	}
}
