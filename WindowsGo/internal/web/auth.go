package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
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
	"/api/app/logtail":          "查看本机运行日志",
	"/api/fs/drives":            "本机目录浏览",
	"/api/fs/dirs":              "本机目录浏览",
	"/api/fs/mkdir":             "本机目录浏览",
	"/api/transfer/scanpaths":   "本机路径直读",
	"/api/transfer/uploadpaths": "本机路径直读",
	"/api/files/export":         "导出到本机磁盘",
	"/api/settings/setcache":    "修改本机缓存目录",
	"/api/settings/purgecache":  "清空本机缓存",
	"/api/settings/setautolock": "修改自动锁定策略",
	"/api/settings/setsyncdir":  "配置本机同步目录",
	"/api/settings/syncnow":     "触发本机目录同步",
	"/api/vault/baiduauthurl":   "在本机打开百度授权页",
	"/api/vault/baidusaveauth":  "修改本机百度授权",
	"/api/vault/baiduclearauth": "清除本机百度授权",
	"/api/net/refresh":          "刷新本机网卡监听",
	"/api/net/apply":            "修改本机网络监听策略",
	"/api/net/removerule":       "修改本机网络监听策略",
	"/api/net/setextrahosts":    "修改额外允许访问域名",
	"/api/net/rotatetoken":      "重置远端访问令牌",
}

// publicBootstrapPaths 是不含任何敏感业务数据的公开前端引导资产（仅放行 GET/HEAD，
// 仍受 Host 白名单保护），避免手机浏览器/PWA 首次拉取图标与 manifest 时触发 401/429。
var publicBootstrapPaths = map[string]bool{
	"/manifest.json": true,
	"/brand.png":     true,
	"/favicon.ico":   true,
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
	port int // 主回环监听端口

	// devOrigin 是开发模式额外放行的回环前端源（CP_DEV_ORIGIN）。
	devOrigin string

	// 动态多网卡监听白名单与穿透代理配置（由 netManager / config 热更新）。
	bindMu              sync.RWMutex
	dynBindings         map[string]struct{} // 归一化 "ip:port"，80/443 额外存裸 "ip"
	dynPorts            map[string]struct{} // 当前活跃远端监听端口（供本机 .local mDNS 校验）
	allowedHosts        map[string]struct{} // config.json 的 allowed_hosts
	extraHosts          map[string]struct{} // UI 热配置的额外 Host/NAT 端口映射白名单
	localMDNSHost       string              // 本机 "<hostname>.local"（小写）
	trustProxyHeaders   bool
	requireAuthForProxy bool

	mu    sync.Mutex
	fails map[string]*failRecord // key = 客户端 IP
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
func newGuard(token string, port int, log *slog.Logger) *guard {
	if log == nil {
		log = slog.Default()
	}
	mdnsHost := ""
	if hn, err := os.Hostname(); err == nil {
		if h := strings.ToLower(strings.TrimSpace(hn)); h != "" && !strings.ContainsAny(h, " /:\\") {
			if strings.HasSuffix(h, ".local") {
				mdnsHost = h
			} else {
				mdnsHost = h + ".local"
			}
		}
	}
	return &guard{
		token:         token,
		port:          port,
		log:           log,
		localMDNSHost: mdnsHost,
		fails:         map[string]*failRecord{},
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
	ports := make(map[string]struct{}, len(list))
	for _, b := range list {
		h := strings.ToLower(strings.Trim(b.host, "[]"))
		if h == "" || b.port <= 0 {
			continue
		}
		ps := strconv.Itoa(b.port)
		next[h+":"+ps] = struct{}{}
		ports[ps] = struct{}{}
		if b.port == 80 || b.port == 443 {
			next[h] = struct{}{}
			ports[""] = struct{}{}
		}
	}
	g.bindMu.Lock()
	g.dynBindings = next
	g.dynPorts = ports
	g.bindMu.Unlock()
}

// normalizeHostEntry 将配置或请求中的 Host / Host:Port 归一化为统一的小写形式，
// 确保带方括号的 IPv6 字面量（如 "[fd7a::1]" 与 "fd7a::1"）在白名单匹配时一致。
func normalizeHostEntry(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "" {
		return ""
	}
	if h, p, err := net.SplitHostPort(low); err == nil {
		h = strings.Trim(h, "[]")
		if h == "" || p == "" {
			return ""
		}
		return net.JoinHostPort(h, p)
	}
	if strings.HasPrefix(low, "[") || strings.HasSuffix(low, "]") {
		if !strings.HasPrefix(low, "[") || !strings.HasSuffix(low, "]") {
			return ""
		}
		inner := low[1 : len(low)-1]
		if inner == "" || strings.ContainsAny(inner, "[]") {
			return ""
		}
		return inner
	}
	return low
}

// setExtraHosts 运行期热更新界面配置的额外 Host / 端口映射白名单（无需重启）。
func (g *guard) setExtraHosts(hosts []string) {
	set := make(map[string]struct{}, len(hosts))
	for _, raw := range hosts {
		if h := normalizeHostEntry(raw); h != "" {
			set[h] = struct{}{}
		}
	}
	g.bindMu.Lock()
	g.extraHosts = set
	g.bindMu.Unlock()
}

// hasExtraHosts 返回当前是否配置了界面动态额外放行域名。
func (g *guard) hasExtraHosts() bool {
	g.bindMu.RLock()
	defer g.bindMu.RUnlock()
	return len(g.extraHosts) > 0
}

// proxyAuthRequired 返回当前是否启用了配置侧的反代强制鉴权。
func (g *guard) proxyAuthRequired() bool {
	g.bindMu.RLock()
	defer g.bindMu.RUnlock()
	return g.requireAuthForProxy
}

// mdnsHost 返回本机 mDNS 主机名（如 "my-pc.local"）；未知时为空串。
func (g *guard) mdnsHost() string {
	return g.localMDNSHost
}

// configureProxy 写入来自 config.json 的穿透域名白名单与反向代理安全策略。
func (g *guard) configureProxy(allowedHosts []string, trustProxy, requireAuthForProxy bool) {
	set := make(map[string]struct{}, len(allowedHosts))
	for _, raw := range allowedHosts {
		if h := normalizeHostEntry(raw); h != "" {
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
// 命中 UI 动态配置的 extra_hosts（或配置了 extra_hosts 且携带代理转发头），
// 以及开启 requireAuthForProxy 后经反向代理转发或命中 allowed_hosts 的回环请求，
// 一律按远端处理（必须鉴权 + 受 localOnlyPaths 限制），杜绝反代/隧道绕过鉴权。
func (g *guard) isTrustedLoopback(r *http.Request) bool {
	if !isLoopback(r) {
		return false
	}
	g.bindMu.RLock()
	reqProxyAuth := g.requireAuthForProxy
	allowed := g.allowedHosts
	extra := g.extraHosts
	g.bindMu.RUnlock()
	hasProxyHdr := r.Header.Get("X-Forwarded-For") != "" ||
		r.Header.Get("X-Real-IP") != "" ||
		r.Header.Get("CF-Connecting-IP") != "" ||
		r.Header.Get("Forwarded") != ""
	// UI 热配置的 extra_hosts 面向外部穿透/反代，不受 config.json 默认 require_auth_for_proxy=false 豁免
	if len(extra) > 0 {
		if matchesAllowedHost(r.Host, extra) || hasProxyHdr {
			return false
		}
	}
	if !reqProxyAuth {
		return true
	}
	if hasProxyHdr {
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

		// 登录与登出端点（供远端 POST 表单/JSON 认证与退出登录，令牌不入 URL 历史）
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

		// 放行无敏感业务数据的公开前端引导资产（仅 GET/HEAD，已通过 Host 白名单），
		// 避免手机端首次拉取 manifest/图标时吃掉 401/429 配额或导致 PWA 图标失效。
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && publicBootstrapPaths[r.URL.Path] {
			next.ServeHTTP(w, r)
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

		if rem := g.blockRemainingSec(ip); rem > 0 {
			writeRateLimited(w, r, rem)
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
			// 微信内置浏览器拦截：首次点开 ?token= 时不立即 302 剥离令牌，方便用户点右上角
			// 「在默认浏览器中打开」时 URL 仍保留令牌自动登录；点页内按钮携带 stay=1 才继续在微信内打开。
			if isWeChatUA(r.UserAgent()) && r.URL.Query().Get("stay") != "1" {
				if c, err := r.Cookie(tokenCookieName); err != nil || !tokenEqual(c.Value, activeToken) {
					writeWeChatGuidePage(w, appendStayParam(r.URL))
					return
				}
			}
			g.setCookie(w, r, activeToken)
			http.Redirect(w, r, stripToken(r.URL), http.StatusFound)
			return
		}

		// 已授权设备：Cookie、Authorization: Bearer 或流媒体绑定 activeToken 的 HMAC ?mt= 三者之一即可。
		// 注意：只有显式携带了错误的 Authorization: Bearer（主动提交凭据）才计入失败次数；
		// 被动缺 Cookie 或旧 Cookie/旧 mt（例如 PC 重置令牌后手机残余请求、iOS mediaserverd）
		// 一律只返回 401 不计入 429，杜绝 6 次自锁。
		ok := false
		activeCredFailed := false
		if c, err := r.Cookie(tokenCookieName); err == nil && tokenEqual(c.Value, activeToken) {
			ok = true
		} else if b, found := bearerToken(r); found {
			if tokenEqual(b, activeToken) {
				ok = true
			} else {
				activeCredFailed = true
			}
		} else if (r.Method == http.MethodGet || r.Method == http.MethodHead) && g.verifyStreamMT(r, activeToken) {
			ok = true
		}
		if !ok {
			if activeCredFailed {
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
		if wantsJSON(r) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	ip := g.clientIP(r)
	activeToken := g.getToken()
	if activeToken == "" {
		writeUnauthorized(w, r, "本程序当前只允许本机访问。")
		return
	}
	if rem := g.blockRemainingSec(ip); rem > 0 {
		writeRateLimited(w, r, rem)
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
		writeUnauthorized(w, r, "访问令牌不正确，请核对后重试。")
		return
	}
	g.clearFail(ip)
	g.setCookie(w, r, activeToken)
	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`{"ok":true}`))
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// isHTTPS 判断当前请求是否经由 HTTPS 到达（仅在可信本机反代回环来源下采信 X-Forwarded-Proto，
// 防止明文局域网客户端伪造该头导致种下 Secure Cookie 后在 HTTP 下失效）。
func (g *guard) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	g.bindMu.RLock()
	trust := g.trustProxyHeaders
	g.bindMu.RUnlock()
	return trust && isLoopback(r) && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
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
	return g.blockRemainingSec(ip) > 0
}

// blockRemainingSec 返回该 IP 封禁剩余秒数（未封禁返回 0）。
func (g *guard) blockRemainingSec(ip string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked()
	rec := g.fails[ip]
	if rec == nil {
		return 0
	}
	rem := time.Until(rec.blockTill)
	if rem <= 0 {
		return 0
	}
	sec := int((rem + time.Second - 1) / time.Second)
	if sec < 1 {
		sec = 1
	}
	return sec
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

// hostAllowed 判断 Host 头是否指向本服务允许的监听目标。
//
// 兼容三类合法来源：
//  1. 本机回环（127.0.0.1 / localhost / ::1）+ 主端口（若主端口为 80/443 允许省略端口）；
//  2. 动态网络管理已启用的活跃网卡绑定 (ip, port)（绑定 80/443 端口时允许无端口 Host，如 "10.0.0.2"）；
//  3. config.json 显式配置的 allowed_hosts（如自定义域名/MagicDNS）。
func (g *guard) hostAllowed(hostport string) bool {
	if hostport == "" {
		return false
	}
	var host, port string
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		host = strings.ToLower(strings.Trim(h, "[]"))
		port = p
	} else {
		// 无端口形式：方括号 IPv6 必须成对闭合，其余形式不得含孤立冒号或方括号
		if strings.HasPrefix(hostport, "[") || strings.HasSuffix(hostport, "]") {
			if !strings.HasPrefix(hostport, "[") || !strings.HasSuffix(hostport, "]") {
				return false
			}
			inner := hostport[1 : len(hostport)-1]
			if inner == "" || strings.ContainsAny(inner, "[]") {
				return false
			}
			host = strings.ToLower(inner)
		} else {
			if strings.ContainsAny(hostport, ":[]") {
				return false
			}
			host = strings.ToLower(hostport)
		}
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

	// 2) 动态网卡绑定白名单、本机 .local mDNS、3) allowed_hosts / extraHosts
	g.bindMu.RLock()
	dyn := g.dynBindings
	dynPorts := g.dynPorts
	allowed := g.allowedHosts
	extra := g.extraHosts
	mdns := g.localMDNSHost
	g.bindMu.RUnlock()

	if len(dyn) > 0 {
		key := host
		if port != "" {
			key = host + ":" + port
		}
		if _, ok := dyn[key]; ok {
			return true
		}
		// 安全放行本机 <hostname>.local:<活跃监听端口>（仅在有非回环网卡启用且端口匹配时生效）
		if mdns != "" && host == mdns {
			if _, ok := dynPorts[port]; ok {
				return true
			}
		}
	}
	if len(allowed) > 0 && matchesAllowedHost(hostport, allowed) {
		return true
	}
	return len(extra) > 0 && matchesAllowedHost(hostport, extra)
}

func matchesAllowedHost(hostport string, allowed map[string]struct{}) bool {
	norm := normalizeHostEntry(hostport)
	if norm == "" {
		return false
	}
	if _, ok := allowed[norm]; ok {
		return true
	}
	if h, _, err := net.SplitHostPort(norm); err == nil {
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
	// 仅允许 http/https Origin，防止非 Web 协议头混入
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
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

// parseStreamPath 从流式媒体/缩略图/下载 URL 路径提取 (kind, streamToken)。
func parseStreamPath(urlPath string) (kind, tok string, ok bool) {
	trimmed := strings.TrimPrefix(urlPath, "/")
	parts := strings.SplitN(trimmed, "/", 3)
	if len(parts) < 2 || parts[1] == "" {
		return "", "", false
	}
	switch parts[0] {
	case "s", "t", "d", "d-zip":
		return parts[0], parts[1], true
	default:
		return "", "", false
	}
}

// computeStreamMT 计算绑定 activeToken 的 128-bit HMAC-SHA256 流式能力签名。
// 一旦重置访问令牌或关闭远端访问，activeToken 变化使所有历史签发链接立即失效。
func computeStreamMT(activeToken, kind, streamTok string) string {
	mac := hmac.New(sha256.New, []byte(activeToken))
	mac.Write([]byte("cp-stream-v1:" + kind + ":" + streamTok))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// signStreamURL 为远端签发的 /s/ /t/ /d/ /d-zip/ 相对链接附加 ?mt=<hmac> 参数，
// 解决 iOS mediaserverd、PWA 独立容器外跳与 Android DownloadManager 不带 Cookie 的 401 问题。
func (g *guard) signStreamURL(rawURL string) string {
	activeToken := g.getToken()
	if activeToken == "" || rawURL == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	kind, tok, ok := parseStreamPath(u.Path)
	if !ok {
		return rawURL
	}
	q := u.Query()
	q.Set("mt", computeStreamMT(activeToken, kind, tok))
	u.RawQuery = q.Encode()
	return u.String()
}

// verifyStreamMT 校验 GET/HEAD 流式请求附带的 ?mt= HMAC 签名是否与当前 activeToken 匹配。
func (g *guard) verifyStreamMT(r *http.Request, activeToken string) bool {
	mt := strings.TrimSpace(r.URL.Query().Get("mt"))
	if mt == "" || activeToken == "" {
		return false
	}
	kind, tok, ok := parseStreamPath(r.URL.Path)
	if !ok {
		return false
	}
	want := computeStreamMT(activeToken, kind, tok)
	return subtle.ConstantTimeCompare([]byte(mt), []byte(want)) == 1
}

// isWeChatUA 检测微信内置浏览器 UA。
func isWeChatUA(ua string) bool {
	return strings.Contains(strings.ToLower(ua), "micromessenger")
}

// appendStayParam 在当前站内相对 URL 上追加 stay=1（供微信引导页「继续在当前窗口打开」使用）。
func appendStayParam(u *url.URL) string {
	out := u.Path
	if out == "" || strings.HasPrefix(out, "//") || strings.HasPrefix(out, "/\\") || !strings.HasPrefix(out, "/") {
		out = "/"
	}
	q := u.Query()
	q.Set("stay", "1")
	if enc := q.Encode(); enc != "" {
		out += "?" + enc
	}
	return out
}

// stripToken 返回去掉 token / stay 查询参数的站内相对 URL，并防范 "//evil.com" 开放重定向。
func stripToken(u *url.URL) string {
	q := u.Query()
	q.Del("token")
	q.Del("stay")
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

// needTokenPage 是未授权远端访问时展示的登录提示页模板（移动端 16px 防放大 + 原地 fetch 登录不污染历史栈）。
var needTokenPage = template.Must(template.New("need-token").Parse(`<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<title>需要访问令牌 · CloudPrism</title>
<style>
 html,body{margin:0;overscroll-behavior:none}
 body{min-height:100vh;min-height:100dvh;box-sizing:border-box;
      padding:calc(16px + env(safe-area-inset-top)) calc(16px + env(safe-area-inset-right)) calc(16px + env(safe-area-inset-bottom)) calc(16px + env(safe-area-inset-left));
      display:flex;align-items:center;justify-content:center;
      background:#f5f6f8;color:#1f2328;font:14px/1.6 system-ui,"Segoe UI","Microsoft YaHei",sans-serif}
 @media(prefers-color-scheme:dark){
  body{background:#121316;color:#e6edf3}
  .card{background:#1b1e24;box-shadow:0 8px 28px rgba(0,0,0,.4)}
  p,ol{color:#9aa4b2}
  input{background:#121316;color:#e6edf3;border-color:#30363d}
 }
 .card{width:100%;max-width:520px;box-sizing:border-box;padding:24px 26px;background:#fff;border-radius:14px;
       box-shadow:0 1px 3px rgba(0,0,0,.08),0 8px 28px rgba(0,0,0,.06)}
 h1{margin:0 0 6px;font-size:18px}
 p{margin:8px 0;color:#57606a}
 .err{color:#cf222e;min-height:1.4em}
 @media(prefers-color-scheme:dark){.err{color:#f85149}}
 ol{margin:10px 0 0;padding-left:20px;color:#57606a}
 li{margin:4px 0}
 form{margin-top:16px;display:flex;gap:8px}
 input{flex:1;min-width:0;padding:10px 12px;border:1px solid #d0d7de;border-radius:8px;font:inherit;touch-action:manipulation}
 button{padding:10px 18px;border:0;border-radius:8px;background:#1f6feb;color:#fff;font:inherit;cursor:pointer;white-space:nowrap;touch-action:manipulation}
 button:disabled{opacity:.6;cursor:wait}
 @media(max-width:640px),(hover:none) and (pointer:coarse){
  input{font-size:16px}
 }
</style></head><body>
<div class="card">
  <h1>需要访问令牌</h1>
  <p id="msg">{{.Reason}}</p>
  <ol>
    <li>在<strong>运行本程序的那台电脑</strong>上打开 CloudPrism 界面</li>
    <li>进入侧栏「网络」管理页</li>
    <li>扫描二维码、复制带令牌直达链接，或粘贴访问令牌到下方登录</li>
  </ol>
  <form id="loginForm" method="post" action="/auth/login">
    <input id="tok" name="token" type="password" placeholder="粘贴访问令牌" autocomplete="off"
           autocapitalize="none" autocorrect="off" spellcheck="false" enterkeyhint="go">
    <button id="btn" type="submit">进入</button>
  </form>
</div>
<script>
(function(){
  var f=document.getElementById('loginForm'),i=document.getElementById('tok'),
      b=document.getElementById('btn'),m=document.getElementById('msg');
  if(!f||!window.fetch)return;
  f.addEventListener('submit',function(e){
    e.preventDefault();
    var v=(i.value||'').trim();
    if(!v){m.textContent='请输入访问令牌。';m.className='err';i.focus();return;}
    b.disabled=true;
    fetch('/auth/login',{
      method:'POST',
      headers:{'Content-Type':'application/json','Accept':'application/json'},
      body:JSON.stringify({token:v})
    }).then(function(r){
      if(r.ok){window.location.replace('/');return;}
      return r.json().catch(function(){return{};}).then(function(d){
        m.textContent=(d&&d.message)||'访问令牌不正确，请重试。';
        m.className='err';
        i.select();
      });
    }).catch(function(){
      m.textContent='网络请求失败，请检查与电脑的连接后重试。';
      m.className='err';
    }).finally(function(){b.disabled=false;});
  });
})();
</script>
</body></html>
`))

// rateLimitPage 是触发 429 频控时展示的倒计时页面，避免 PWA 无地址栏时困在纯文本页。
var rateLimitPage = template.Must(template.New("rate-limit").Parse(`<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<title>请稍后再试 · CloudPrism</title>
<style>
 html,body{margin:0;overscroll-behavior:none}
 body{min-height:100vh;min-height:100dvh;box-sizing:border-box;
      padding:calc(16px + env(safe-area-inset-top)) 16px calc(16px + env(safe-area-inset-bottom));
      display:flex;align-items:center;justify-content:center;
      background:#f5f6f8;color:#1f2328;font:14px/1.6 system-ui,"Segoe UI","Microsoft YaHei",sans-serif}
 @media(prefers-color-scheme:dark){
  body{background:#121316;color:#e6edf3}
  .card{background:#1b1e24;box-shadow:0 8px 28px rgba(0,0,0,.4)}
  p{color:#9aa4b2}
 }
 .card{width:100%;max-width:440px;padding:24px 26px;background:#fff;border-radius:14px;
       box-shadow:0 1px 3px rgba(0,0,0,.08),0 8px 28px rgba(0,0,0,.06)}
 h1{margin:0 0 8px;font-size:18px}
 p{margin:8px 0;color:#57606a}
 .act{margin-top:16px;display:flex;gap:10px}
 a{display:inline-block;padding:9px 16px;border-radius:8px;background:#1f6feb;color:#fff;text-decoration:none}
 a.dis{opacity:.5;pointer-events:none}
</style></head><body>
<div class="card">
  <h1>尝试过于频繁</h1>
  <p>令牌连续校验失败次数过多，请等待 <strong id="sec">{{.Sec}}</strong> 秒后再试。</p>
  <div class="act"><a id="back" class="dis" href="/">返回登录</a></div>
</div>
<script>
(function(){
  var s={{.Sec}},el=document.getElementById('sec'),a=document.getElementById('back');
  var t=setInterval(function(){
    s--;if(s<=0){clearInterval(t);el.textContent='0';a.className='';return;}
    el.textContent=String(s);
  },1000);
})();
</script>
</body></html>
`))

// wechatGuidePage 在微信内置浏览器打开带 ?token= 的直达链接时展示，保留地址栏令牌不提前 302 剥离。
var wechatGuidePage = template.Must(template.New("wechat-guide").Parse(`<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<title>在浏览器中打开 · CloudPrism</title>
<style>
 html,body{margin:0;overscroll-behavior:none}
 body{min-height:100vh;min-height:100dvh;box-sizing:border-box;
      padding:calc(16px + env(safe-area-inset-top)) 16px calc(16px + env(safe-area-inset-bottom));
      display:flex;align-items:center;justify-content:center;
      background:#f5f6f8;color:#1f2328;font:14px/1.6 system-ui,"Segoe UI","Microsoft YaHei",sans-serif}
 @media(prefers-color-scheme:dark){
  body{background:#121316;color:#e6edf3}
  .card{background:#1b1e24;box-shadow:0 8px 28px rgba(0,0,0,.4)}
  p{color:#9aa4b2}
  .sec{background:#282c34;color:#e6edf3}
 }
 .card{width:100%;max-width:460px;padding:24px 26px;background:#fff;border-radius:14px;
       box-shadow:0 1px 3px rgba(0,0,0,.08),0 8px 28px rgba(0,0,0,.06)}
 h1{margin:0 0 8px;font-size:18px}
 p{margin:8px 0;color:#57606a}
 .act{margin-top:18px;display:flex;flex-wrap:wrap;gap:10px}
 a{display:inline-block;padding:10px 16px;border-radius:8px;text-decoration:none;font-weight:500}
 .sec{background:#eaeef2;color:#1f2328}
</style></head><body>
<div class="card">
  <h1>建议在系统浏览器中打开</h1>
  <p>检测到当前处于微信内置浏览器。请点击右上角 <strong>⋯</strong>，选择<strong>「在默认浏览器中打开」</strong>（Safari / Chrome）以获得完整的视频流播、文件下载与上传体验。</p>
  <p>当前网址中的一次性访问令牌已完整保留，切换浏览器后将自动登录。</p>
  <div class="act">
    <a class="sec" href="{{.StayURL}}">继续在微信内打开</a>
  </div>
</div>
</body></html>
`))

func wantsJSON(r *http.Request) bool {
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/api/") && r.Method == http.MethodPost
}

// writeUnauthorized 对 JSON API 或 Accept: application/json 返回结构化 401 JSON，其余返回中文登录页。
func writeUnauthorized(w http.ResponseWriter, r *http.Request, reason string) {
	if wantsJSON(r) {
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

func writeRateLimited(w http.ResponseWriter, r *http.Request, remSec int) {
	w.Header().Set("Retry-After", strconv.Itoa(remSec))
	w.Header().Set("Cache-Control", "no-store")
	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"code":    "internal",
			"message": "尝试过于频繁，请 " + strconv.Itoa(remSec) + " 秒后再试",
		})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusTooManyRequests)
	_ = rateLimitPage.Execute(w, struct{ Sec int }{Sec: remSec})
}

func writeWeChatGuidePage(w http.ResponseWriter, stayURL string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = wechatGuidePage.Execute(w, struct{ StayURL string }{StayURL: stayURL})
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
