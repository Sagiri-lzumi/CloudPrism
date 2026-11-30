package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 访问闸门（本机常驻 + 多网卡白名单 + 远端令牌 + 宿主机端点隔离）。
//
// 安全模型：
//
//	0a. Host 白名单（全量生效）：只放行本机回环 + 主端口、当前已启用的动态网卡绑定
//	    (ip, port)（80/443 端口自动兼容省略端口的 Host 头）、以及 config.json 显式
//	    配置的 allowed_hosts；未启用的网卡（如 192.168.x.x Wi-Fi）既不监听也不在白名单。
//	0b. Origin 校验（状态变更方法）：阻断跨源 CSRF 盲打。
//	1.  本机回环始终可用且免令牌（除非显式开启 require_auth_for_proxy 且请求来自代理）。
//	2.  非回环来源全路径要求令牌（支持 POST /auth/login、?token= 一次性链接、
//	    HttpOnly Cookie、Authorization: Bearer）；token 为空时 fail-closed 全部拒绝。
//	3.  宿主机副作用端点（关进程、本机目录浏览/直读/导出/下载/同步/缓存改路径/百度授权/
//	    修改网络监听策略）仅限本机回环，远端即使持正确令牌也 403。
const tokenCookieName = "cp_lan_token"

// localOnlyPaths 是仅允许本机回环访问的端点集合。
var localOnlyPaths = map[string]string{
	"/api/app/quit":             "退出程序",
	"/api/fs/drives":            "本机目录浏览",
	"/api/fs/dirs":              "本机目录浏览",
	"/api/fs/mkdir":             "本机目录浏览",
	"/api/transfer/scanpaths":   "本机路径直读",
	"/api/transfer/uploadpaths": "本机路径直读",
	"/api/transfer/download":    "下载到本机磁盘",
	"/api/files/export":         "导出到本机磁盘",
	"/api/settings/setcache":    "修改本机缓存目录",
	"/api/settings/purgecache":  "清空本机缓存",
	"/api/settings/setautolock": "修改自动锁定策略",
	"/api/settings/setsyncdir":  "配置本机同步目录",
	"/api/settings/syncnow":     "触发本机目录同步",
	"/api/vault/baiduauthurl":   "在本机打开百度授权页",
	"/api/vault/baidusaveauth":  "修改本机百度授权",
	"/api/vault/baiduclearauth": "清除本机百度授权",
	"/api/lan/setenabled":       "修改本机网络监听策略",
	"/api/lan/rotatetoken":      "重置远端访问令牌",
	"/api/net/refresh":          "刷新本机网卡监听",
	"/api/net/apply":            "修改本机网络监听策略",
	"/api/net/removerule":       "修改本机网络监听策略",
	"/api/net/rotatetoken":      "重置远端访问令牌",
}

// hostPort 描述一个活跃的 (IP/Host, Port) 监听绑定。
type hostPort struct {
	host string
	port int
}

// guard 实现访问闸门。
type guard struct {
	tokMu sync.RWMutex
	token string // 访问令牌；空串 = 纯本机 fail-closed 模式（支持运行期原子热刷新）

	log  *slog.Logger
	port int  // 主回环监听端口
	lan  bool // 旧版全局 0.0.0.0 局域网档兼容标志

	// devOrigin 是开发模式额外放行的回环前端源（CP_DEV_ORIGIN）。
	devOrigin string

	// 动态多网卡监听白名单与穿透代理配置（由 netManager / config 热更新）。
	bindMu              sync.RWMutex
	dynBindings         map[string]struct{} // 归一化 "ip:port"，80/443 额外存裸 "ip"
	allowedHosts        map[string]struct{} // config.json 的 allowed_hosts
	trustProxyHeaders   bool
	requireAuthForProxy bool

	mu    sync.Mutex
	fails map[string]*failRecord // key = 客户端 IP

	// 本机接口地址缓存（仅旧版 g.lan==true 时使用）。
	ifMu     sync.Mutex
	ifAddrs  map[string]struct{}
	ifCached time.Time
}

type failRecord struct {
	count     int
	blockTill time.Time
	seen      time.Time
}

const (
	maxFails       = 6
	blockWindow    = 30 * time.Second
	failTTL        = 10 * time.Minute
	maxFailEntries = 2048
)

// newGuard 构造访问闸门。token 为空串时进入 fail-closed 的纯本机模式。
func newGuard(token string, port int, lan bool, log *slog.Logger) *guard {
	if log == nil {
		log = slog.Default()
	}
	return &guard{
		token: token,
		port:  port,
		lan:   lan,
		log:   log,
		fails: map[string]*failRecord{},
	}
}

func (g *guard) getToken() string {
	g.tokMu.RLock()
	defer g.tokMu.RUnlock()
	return g.token
}

// setToken 运行期热更新访问令牌（重置令牌或动态网卡启停时调用）。
// 传空串立即切回 fail-closed 拒绝对外访问。
func (g *guard) setToken(tok string) {
	g.tokMu.Lock()
	g.token = tok
	g.tokMu.Unlock()
}

// setDynamicBindings 原子替换当前活跃网卡绑定的 Host 白名单。
// 对 80 与 443 端口额外纳入无端口裸地址，因为浏览器访问默认端口会省略 :80/:443。
func (g *guard) setDynamicBindings(list []hostPort) {
	next := make(map[string]struct{}, len(list)*2)
	for _, b := range list {
		h := strings.ToLower(strings.Trim(b.host, "[]"))
		if h == "" || b.port <= 0 {
			continue
		}
		next[h+":"+strconv.Itoa(b.port)] = struct{}{}
		if b.port == 80 || b.port == 443 {
			next[h] = struct{}{}
		}
	}
	g.bindMu.Lock()
	g.dynBindings = next
	g.bindMu.Unlock()
}

// configureProxy 写入来自 config.json 的穿透域名白名单与反向代理安全策略。
func (g *guard) configureProxy(allowedHosts []string, trustProxy, requireAuthForProxy bool) {
	set := make(map[string]struct{}, len(allowedHosts))
	for _, raw := range allowedHosts {
		h := strings.ToLower(strings.TrimSpace(raw))
		if h != "" {
			set[h] = struct{}{}
		}
	}
	g.bindMu.Lock()
	g.allowedHosts = set
	g.trustProxyHeaders = trustProxy
	g.requireAuthForProxy = requireAuthForProxy
	g.bindMu.Unlock()
}

func (g *guard) allowDevOrigin(origin string) {
	g.devOrigin = origin
}

// isTrustedLoopback 判断请求是否属于可信的本机回环来源。
// 开启 requireAuthForProxy 时，经反向代理转发或命中 allowed_hosts 的回环请求
// 按远端处理（必须鉴权 + 受 localOnlyPaths 限制），杜绝反代绕过鉴权。
func (g *guard) isTrustedLoopback(r *http.Request) bool {
	if !isLoopback(r) {
		return false
	}
	g.bindMu.RLock()
	reqProxyAuth := g.requireAuthForProxy
	allowed := g.allowedHosts
	g.bindMu.RUnlock()
	if !reqProxyAuth {
		return true
	}
	if r.Header.Get("X-Forwarded-For") != "" ||
		r.Header.Get("X-Real-IP") != "" ||
		r.Header.Get("CF-Connecting-IP") != "" {
		return false
	}
	if len(allowed) > 0 && matchesAllowedHost(r.Host, allowed) {
		return false
	}
	return true
}

// wrap 把闸门套在业务 handler 外面。
func (g *guard) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 规则 0a：Host 白名单（含回环 DNS rebinding 与未授权网卡双重封锁）
		if !g.hostAllowed(r.Host) {
			g.log.Warn("拒绝 Host 非白名单的请求（疑似 DNS rebinding 或禁用网卡）",
				"host", r.Host, "path", r.URL.Path)
			http.Error(w, "请求目标不在本服务允许列表", http.StatusForbidden)
			return
		}
		// 规则 0b：状态变更方法的 Origin 校验（CSRF 防线）
		if !g.originAllowed(r) {
			g.log.Warn("拒绝跨源状态变更请求（疑似 CSRF）",
				"origin", r.Header.Get("Origin"), "path", r.URL.Path)
			http.Error(w, "跨源请求被拒绝", http.StatusForbidden)
			return
		}

		// 登录与登出端点（供远端 POST 表单认证与退出登录，令牌不入 URL 历史）
		if r.URL.Path == "/auth/logout" && r.Method == http.MethodPost {
			g.clearCookie(w, r)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		if r.URL.Path == "/auth/login" && r.Method == http.MethodPost {
			g.handleLogin(w, r)
			return
		}

		if g.isTrustedLoopback(r) {
			next.ServeHTTP(w, r) // 规则 1：本机回环始终无摩擦放行
			return
		}

		ip := g.clientIP(r)
		activeToken := g.getToken()

		// 规则 2：纯本机模式下非回环直接拒绝（fail-closed）
		if activeToken == "" {
			g.log.Warn("拒绝非本机访问（当前未启用远端访问）", "ip", ip, "path", r.URL.Path)
			writeUnauthorized(w, r, "本程序当前只允许本机访问。")
			return
		}

		if g.blocked(ip) {
			w.Header().Set("Retry-After", "30")
			http.Error(w, "尝试过于频繁，请稍后再试", http.StatusTooManyRequests)
			return
		}

		// 首次访问携带 ?token=：验证通过后种 Cookie 并跳转到去令牌的干净相对 URL
		if q := r.URL.Query().Get("token"); q != "" {
			if !tokenEqual(q, activeToken) {
				g.recordFail(ip)
				g.log.Warn("远端访问令牌错误", "ip", ip, "path", r.URL.Path)
				writeUnauthorized(w, r, "访问令牌不正确。")
				return
			}
			g.clearFail(ip)
			g.setCookie(w, r, activeToken)
			http.Redirect(w, r, stripToken(r.URL), http.StatusFound)
			return
		}

		// 已授权设备：Cookie 或 Authorization: Bearer 二者之一即可
		ok := false
		if c, err := r.Cookie(tokenCookieName); err == nil && tokenEqual(c.Value, activeToken) {
			ok = true
		} else if b, found := bearerToken(r); found && tokenEqual(b, activeToken) {
			ok = true
		}
		if !ok {
			// SSE 自动重连不计入爆破失败次数，防止重置令牌后已打开的页面瞬间把自己封禁
			if r.URL.Path != "/api/events" {
				g.recordFail(ip)
			}
			g.log.Warn("远端访问未授权", "ip", ip, "path", r.URL.Path)
			writeUnauthorized(w, r, "需要访问令牌。")
			return
		}
		g.clearFail(ip)

		// 规则 3：本机专属端点，远端即使令牌正确也拒绝
		if why, only := localOnlyPaths[r.URL.Path]; only {
			g.log.Warn("拒绝远端调用本机专属端点", "ip", ip, "path", r.URL.Path)
			writeLocalOnlyErr(w, r, why)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// handleLogin 处理 POST /auth/login（表单或 JSON 提交访问令牌），
// 相比 GET ?token= 避免令牌残留在浏览器历史和代理日志里。
func (g *guard) handleLogin(w http.ResponseWriter, r *http.Request) {
	if g.isTrustedLoopback(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	ip := g.clientIP(r)
	activeToken := g.getToken()
	if activeToken == "" {
		writeUnauthorized(w, r, "本程序当前只允许本机访问。")
		return
	}
	if g.blocked(ip) {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "尝试过于频繁，请稍后再试", http.StatusTooManyRequests)
		return
	}
	var got string
	ct := r.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		var body struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
		got = strings.TrimSpace(body.Token)
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		_ = r.ParseForm()
		got = strings.TrimSpace(r.FormValue("token"))
	}
	if got == "" || !tokenEqual(got, activeToken) {
		g.recordFail(ip)
		g.log.Warn("登录页令牌校验失败", "ip", ip)
		writeUnauthorized(w, r, "访问令牌不正确。")
		return
	}
	g.clearFail(ip)
	g.setCookie(w, r, activeToken)
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`{"ok":true}`))
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// isHTTPS 判断当前请求是否经由 HTTPS 到达（含可信反代 X-Forwarded-Proto）。
func (g *guard) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	g.bindMu.RLock()
	trust := g.trustProxyHeaders
	g.bindMu.RUnlock()
	return trust && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

// setCookie 种下访问 Cookie；HTTPS 场景自动附带 Secure 属性。
func (g *guard) setCookie(w http.ResponseWriter, r *http.Request, tok string) {
	http.SetCookie(w, &http.Cookie{
		Name:     tokenCookieName,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		Secure:   g.isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   30 * 24 * 3600,
	})
}

// clearCookie 清除远端访问 Cookie（退出登录）。
func (g *guard) clearCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     tokenCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   g.isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

func (g *guard) blocked(ip string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked()
	rec := g.fails[ip]
	if rec == nil {
		return false
	}
	return time.Now().Before(rec.blockTill)
}

func (g *guard) recordFail(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked()
	rec := g.fails[ip]
	if rec == nil {
		rec = &failRecord{}
		g.fails[ip] = rec
	}
	rec.count++
	rec.seen = time.Now()
	if rec.count >= maxFails {
		rec.blockTill = time.Now().Add(blockWindow)
		rec.count = 0
	}
}

func (g *guard) clearFail(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.fails, ip)
}

func (g *guard) pruneLocked() {
	now := time.Now()
	cut := now.Add(-failTTL)
	for k, rec := range g.fails {
		if rec.seen.Before(cut) && now.After(rec.blockTill) {
			delete(g.fails, k)
		}
	}
	// 表仍满时绝不整表清空（防攻击者发 2049 个伪造来源瞬间洗白正在封禁的 IP），
	// 而是优先淘汰最旧的未封禁记录（必要时再按最久未见淘汰 25% 腾出空间）。
	if len(g.fails) < maxFailEntries {
		return
	}
	type kv struct {
		ip      string
		seen    time.Time
		blocked bool
	}
	items := make([]kv, 0, len(g.fails))
	for k, rec := range g.fails {
		items = append(items, kv{ip: k, seen: rec.seen, blocked: now.Before(rec.blockTill)})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].blocked != items[j].blocked {
			return !items[i].blocked // 未封禁者优先淘汰，保留处于封禁期的攻击源
		}
		return items[i].seen.Before(items[j].seen)
	})
	drop := len(items) / 4
	if drop < 1 {
		drop = 1
	}
	for i := 0; i < drop; i++ {
		delete(g.fails, items[i].ip)
	}
}

/* ----------------------------------------------------------- Host/Origin 白名单 */

const ifaceCacheTTL = 30 * time.Second

// hostAllowed 判断 Host 头是否指向本服务允许的监听目标。
//
// 兼容四类合法来源：
//  1. 本机回环（127.0.0.1 / localhost / ::1）+ 主端口（若主端口为 80/443 允许省略端口）；
//  2. 动态网络管理已启用的活跃网卡绑定 (ip, port)（绑定 80/443 端口时允许无端口 Host，如 "10.0.0.2"）；
//  3. config.json 显式配置的 allowed_hosts（如自定义域名/MagicDNS）；
//  4. 旧版全局局域网档（g.lan == true）的本机非回环接口 + 主端口。
func (g *guard) hostAllowed(hostport string) bool {
	if hostport == "" {
		return false
	}
	var host, port string
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		host = strings.ToLower(strings.Trim(h, "[]"))
		port = p
	} else {
		// 无端口形式（仅允许 80/443 默认端口或 allowed_hosts 中显式登记的主机名）
		if strings.Contains(hostport, ":") && !strings.HasPrefix(hostport, "[") {
			return false
		}
		host = strings.ToLower(strings.Trim(hostport, "[]"))
		port = ""
	}
	if host == "" {
		return false
	}

	// 1) 回环白名单：始终允许
	switch host {
	case "127.0.0.1", "localhost", "::1":
		if port == strconv.Itoa(g.port) {
			return true
		}
		if port == "" && (g.port == 80 || g.port == 443) {
			return true
		}
		return false
	}

	// 2) 动态网卡绑定白名单 & 3) allowed_hosts
	g.bindMu.RLock()
	dyn := g.dynBindings
	allowed := g.allowedHosts
	g.bindMu.RUnlock()

	if len(dyn) > 0 {
		key := host
		if port != "" {
			key = host + ":" + port
		}
		if _, ok := dyn[key]; ok {
			return true
		}
	}
	if len(allowed) > 0 && matchesAllowedHost(hostport, allowed) {
		return true
	}

	// 4) 旧版全局局域网档兼容
	if !g.lan {
		return false
	}
	if port != strconv.Itoa(g.port) && !(port == "" && (g.port == 80 || g.port == 443)) {
		return false
	}
	_, ok := g.interfaceAddrs()[host]
	return ok
}

func matchesAllowedHost(hostport string, allowed map[string]struct{}) bool {
	low := strings.ToLower(strings.TrimSpace(hostport))
	if _, ok := allowed[low]; ok {
		return true
	}
	if h, _, err := net.SplitHostPort(low); err == nil {
		h = strings.Trim(h, "[]")
		if _, ok := allowed[h]; ok {
			return true
		}
	}
	return false
}

func (g *guard) originAllowed(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if g.devOrigin != "" && origin == g.devOrigin {
		host := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
		if host == "localhost" {
			return true
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return true
		}
	}
	return g.hostAllowed(u.Host)
}

func (g *guard) interfaceAddrs() map[string]struct{} {
	g.ifMu.Lock()
	defer g.ifMu.Unlock()
	now := time.Now()
	if g.ifAddrs != nil && now.Sub(g.ifCached) < ifaceCacheTTL {
		return g.ifAddrs
	}
	set := make(map[string]struct{})
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
				set[ipnet.IP.String()] = struct{}{}
			}
		}
	}
	g.ifAddrs = set
	g.ifCached = now
	return set
}

/* ----------------------------------------------------------- 辅助函数 */

func isLoopback(r *http.Request) bool {
	return isLoopbackAddr(r.RemoteAddr)
}

func isLoopbackAddr(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// clientIP 方法支持在可信本地反代模式下提取真实客户端 IP 做限流。
// 优先取 X-Forwarded-For 最右侧合法 IP（由受信任的本机反代直接追加），
// 绝不采信最左侧（客户端可随意伪造 X-Forwarded-For 首段或自造头绕过封禁）。
func (g *guard) clientIP(r *http.Request) string {
	g.bindMu.RLock()
	trust := g.trustProxyHeaders
	g.bindMu.RUnlock()
	if trust && isLoopback(r) {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.Trim(strings.TrimSpace(parts[i]), "[]")
				if ip := net.ParseIP(cand); ip != nil {
					return ip.String()
				}
			}
		}
		if xri := strings.Trim(strings.TrimSpace(r.Header.Get("X-Real-IP")), "[]"); xri != "" {
			if ip := net.ParseIP(xri); ip != nil {
				return ip.String()
			}
		}
		if cf := strings.Trim(strings.TrimSpace(r.Header.Get("CF-Connecting-IP")), "[]"); cf != "" {
			if ip := net.ParseIP(cf); ip != nil {
				return ip.String()
			}
		}
	}
	return clientIP(r)
}

func tokenEqual(got, want string) bool {
	ga := sha256.Sum256([]byte(got))
	gb := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(ga[:], gb[:]) == 1
}

func bearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(h[len(prefix):]), true
}

// stripToken 返回去掉 token 查询参数的站内相对 URL，并防范 "//evil.com" 开放重定向。
func stripToken(u *url.URL) string {
	q := u.Query()
	q.Del("token")
	out := u.Path
	// 防开放重定向：任何以 "//" 或 "/\" 开头的路径都会被浏览器当成协议相对外部 URL
	if out == "" || strings.HasPrefix(out, "//") || strings.HasPrefix(out, "/\\") || !strings.HasPrefix(out, "/") {
		out = "/"
	}
	if enc := q.Encode(); enc != "" {
		out += "?" + enc
	}
	return out
}

// needTokenPage 是未授权远端访问时展示的登录提示页模板（表单改 POST /auth/login）。
var needTokenPage = template.Must(template.New("need-token").Parse(`<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>需要访问令牌 · CloudPrism</title>
<style>
 body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;
      background:#f5f6f8;color:#1f2328;font:14px/1.6 system-ui,"Segoe UI","Microsoft YaHei",sans-serif}
 @media(prefers-color-scheme:dark){
  body{background:#121316;color:#e6edf3}
  .card{background:#1b1e24;box-shadow:0 8px 28px rgba(0,0,0,.4)}
  p,ol{color:#9aa4b2}
  input{background:#121316;color:#e6edf3;border-color:#30363d}
 }
 .card{max-width:520px;margin:24px;padding:28px 30px;background:#fff;border-radius:14px;
       box-shadow:0 1px 3px rgba(0,0,0,.08),0 8px 28px rgba(0,0,0,.06)}
 h1{margin:0 0 6px;font-size:18px}
 p{margin:8px 0;color:#57606a}
 ol{margin:10px 0 0;padding-left:20px;color:#57606a}
 li{margin:4px 0}
 form{margin-top:16px;display:flex;gap:8px}
 input{flex:1;padding:8px 10px;border:1px solid #d0d7de;border-radius:8px;font:inherit}
 button{padding:8px 16px;border:0;border-radius:8px;background:#1f6feb;color:#fff;font:inherit;cursor:pointer}
</style></head><body>
<div class="card">
  <h1>需要访问令牌</h1>
  <p>{{.Reason}}</p>
  <ol>
    <li>在<strong>运行本程序的那台电脑</strong>上打开 CloudPrism 界面</li>
    <li>进入侧栏「网络」管理页</li>
    <li>复制对应网卡带令牌的访问链接，或将访问令牌粘贴到下方登录</li>
  </ol>
  <form method="post" action="/auth/login">
    <input name="token" type="password" placeholder="粘贴访问令牌" autocomplete="off" autofocus>
    <button type="submit">进入</button>
  </form>
</div></body></html>
`))

// writeUnauthorized 对 JSON POST API 返回结构化 401 JSON，对浏览器页面返回中文登录页。
func writeUnauthorized(w http.ResponseWriter, r *http.Request, reason string) {
	if strings.HasPrefix(r.URL.Path, "/api/") &&
		(r.Method == http.MethodPost || strings.Contains(r.Header.Get("Accept"), "application/json")) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"code":    "unauthorized",
			"message": reason,
		})
		return
	}
	writeNeedTokenPage(w, reason)
}

func writeNeedTokenPage(w http.ResponseWriter, reason string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnauthorized)
	_ = needTokenPage.Execute(w, struct{ Reason string }{Reason: reason})
}

func writeLocalOnlyErr(w http.ResponseWriter, r *http.Request, why string) {
	msg := "该操作仅允许在本机执行（" + why + "）"
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		http.Error(w, msg, http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": "internal", "message": msg})
}
