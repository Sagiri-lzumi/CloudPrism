package web

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/bind"
)

// NicState 是单张网卡的实时状态与监听详情（供前端「网络管理」单列页动态展示）。
type NicState struct {
	Iface      string   `json:"iface"`      // 网卡名（如 WireGuard / wg0 / WLAN / 以太网）
	Kind       string   `json:"kind"`       // "vpn" | "lan" | "virtual"
	Online     bool     `json:"online"`     // 当前是否有可用 IP
	IPs        []string `json:"ips"`        // 当前 IPv4 地址列表
	Enabled    bool     `json:"enabled"`    // 用户是否允许此网卡访问
	Port       int      `json:"port"`       // 配置的独立监听端口（0 = 跟随主端口）
	ActivePort int      `json:"activePort"` // 当前实际监听端口（0 = 未监听）
	Listening  bool     `json:"listening"`  // 是否至少有一个地址成功监听
	Error      string   `json:"error"`      // 最近一次监听失败原因（如端口被占用）
	URLs       []string `json:"urls"`       // 带访问令牌的完整链接（80 端口自动省去 :80）
	BaseURLs   []string `json:"baseUrls"`   // 不带令牌的干净地址（如 http://10.0.0.2）
}

// NetworkSnapshot 是「网络管理」单列页的完整实时快照。
type NetworkSnapshot struct {
	LocalURL     string     `json:"localUrl"`     // http://127.0.0.1:<port>（始终可用）
	LocalPort    int        `json:"localPort"`    // 主回环端口
	Token        string     `json:"token"`        // 当前远端访问令牌
	ActiveCount  int        `json:"activeCount"`  // 当前活跃的远端监听地址数量
	LegacyLan    bool       `json:"legacyLan"`    // 是否处于旧版全局 0.0.0.0 兼容模式
	AllowedHosts []string   `json:"allowedHosts"` // config.json 配置的额外放行域名
	IsLocal      bool       `json:"isLocal"`      // 当前请求是否来自本机回环
	Interfaces   []NicState `json:"interfaces"`   // 全部网卡（在线 + 离线已保存规则）
}

// nicBinding 是一条正在运行中的单网卡 IP 监听器。
type nicBinding struct {
	iface string
	ip    string
	port  int
	ln    net.Listener
}

// netManager 负责按网卡动态启停 TCP 监听器并实时同步 guard 的 Host 白名单。
//
// 核心约束：
//   - 本机 127.0.0.1:<localPort> 始终由 Server 主监听器承接，永不受网卡规则影响；
//   - 每张非回环网卡按白名单规则决定是否监听及监听端口（例如 WireGuard 绑 80，
//     192.168.x.x Wi-Fi / 以太网保持关闭不监听且在 guard 层拒绝）；
//   - 后台定时（每 5 秒）与按需（前端保存/刷新）自动对账网卡上下线和 IP 变更，无需重启。
type netManager struct {
	srv *Server
	lan *bind.Lan
	log *slog.Logger

	// ifaceScan 允许单测注入假网卡列表（生产默认 enumerateSystemIfaces）。
	ifaceScan func() []sysIface
	// listenFn 允许单测注入假 net.Listen（生产默认 net.Listen）。
	listenFn func(network, address string) (net.Listener, error)

	// reconcileMu 串行化 Reconcile 与令牌轮换，防止并发对账复活已禁用网卡或将旧令牌写回 guard。
	reconcileMu sync.Mutex

	mu       sync.Mutex
	rules    map[string]bind.NicRule // iface -> rule
	bindings map[string]*nicBinding  // "ip:port" -> binding
	lastErr  map[string]string       // iface -> error text
	stopCh   chan struct{}
	stopped  bool
}

// sysIface 是枚举出的单张系统网卡摘要。
type sysIface struct {
	name string
	kind string // "vpn" | "lan" | "virtual"
	ips  []string
}

// vpnIfaceHints 识别 WireGuard / 异地组网 / VPN 隧道网卡，优先排在列表顶部。
var vpnIfaceHints = []string{
	"wireguard", "wg", "tailscale", "zerotier", "easytier",
	"wintun", "openvpn", "tun", "tap-", "tunnel",
}

// virtualOnlyHints 识别虚拟机/容器/代理等虚拟网卡（非 VPN 组网）。
var virtualOnlyHints = []string{
	"vmware", "vmnet", "virtualbox", "hyper-v", "vethernet",
	"wsl", "docker", "mihomo", "clash", "loopback",
}

func classifyIface(name string) string {
	low := strings.ToLower(name)
	for _, h := range vpnIfaceHints {
		if strings.Contains(low, h) {
			return "vpn"
		}
	}
	for _, h := range virtualOnlyHints {
		if strings.Contains(low, h) {
			return "virtual"
		}
	}
	return "lan"
}

func enumerateSystemIfaces() []sysIface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	out := make([]sysIface, 0, len(ifaces))
	for i := range ifaces {
		ifc := &ifaces[i]
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		var ips []string
		seen := map[string]bool{}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			s := ip4.String()
			if !seen[s] {
				seen[s] = true
				ips = append(ips, s)
			}
		}
		if len(ips) == 0 {
			continue
		}
		out = append(out, sysIface{
			name: ifc.Name,
			kind: classifyIface(ifc.Name),
			ips:  ips,
		})
	}
	return out
}

func newNetManager(srv *Server, lan *bind.Lan, log *slog.Logger) *netManager {
	if log == nil {
		log = slog.Default()
	}
	m := &netManager{
		srv:       srv,
		lan:       lan,
		log:       log,
		ifaceScan: enumerateSystemIfaces,
		listenFn:  net.Listen,
		rules:     map[string]bind.NicRule{},
		bindings:  map[string]*nicBinding{},
		lastErr:   map[string]string{},
		stopCh:    make(chan struct{}),
	}
	if lan != nil {
		for _, r := range lan.Rules() {
			m.rules[r.Iface] = r
		}
	}
	return m
}

// Start 执行首次网卡对账并启动 5 秒后台动态刷新循环（检测 WireGuard 上下线与 IP 变更）。
func (m *netManager) Start() {
	m.Reconcile()
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				m.Reconcile()
			case <-m.stopCh:
				return
			}
		}
	}()
}

// Stop 停止后台监测循环并关闭全部动态网卡监听器（不触碰主 127.0.0.1 监听器）。
func (m *netManager) Stop() {
	m.mu.Lock()
	if !m.stopped {
		m.stopped = true
		close(m.stopCh)
	}
	toClose := make([]*nicBinding, 0, len(m.bindings))
	for k, b := range m.bindings {
		toClose = append(toClose, b)
		delete(m.bindings, k)
	}
	m.mu.Unlock()

	for _, b := range toClose {
		_ = b.ln.Close()
	}
	if m.srv != nil && m.srv.guard != nil {
		m.srv.guard.setDynamicBindings(nil)
	}
}

// ApplyRules 保存并立即热应用新的逐网卡配置（无需重启程序）。
// 全流程持 reconcileMu 串行，防并发写盘与内存规则倒挂；同步清零旧版 KeyLanEnabled，
// 避免「全部网卡关掉后重启却静默回退 0.0.0.0 全网监听」的安全陷阱。
func (m *netManager) ApplyRules(rules []bind.NicRule) error {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()

	if m.lan != nil {
		if err := m.lan.SaveRules(rules); err != nil {
			return err
		}
		if m.lan.Enabled() {
			_ = m.lan.SetEnabled(false)
		}
	}
	m.mu.Lock()
	next := make(map[string]bind.NicRule, len(rules))
	for _, r := range rules {
		name := strings.TrimSpace(r.Iface)
		if name == "" {
			continue
		}
		r.Iface = name
		next[name] = r
	}
	m.rules = next
	m.mu.Unlock()

	m.reconcileLocked()
	return nil
}

// RemoveRule 删除一条离线网卡的已保存规则并刷新监听状态。
// 同样串行化并清零旧版 KeyLanEnabled，避免删掉最后一条规则后重启静默回退 0.0.0.0。
func (m *netManager) RemoveRule(iface string) error {
	iface = strings.TrimSpace(iface)
	if iface == "" {
		return nil
	}
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()

	m.mu.Lock()
	delete(m.rules, iface)
	list := make([]bind.NicRule, 0, len(m.rules))
	for _, r := range m.rules {
		list = append(list, r)
	}
	m.mu.Unlock()

	if m.lan != nil {
		if err := m.lan.SaveRules(list); err != nil {
			return err
		}
		if m.lan.Enabled() {
			_ = m.lan.SetEnabled(false)
		}
	}
	m.reconcileLocked()
	return nil
}

// activeIPSet 返回当前活跃动态网卡绑定的 IP 集合（供兼容端点过滤已禁用网卡 IP）。
func (m *netManager) activeIPSet() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]bool, len(m.bindings))
	for _, b := range m.bindings {
		out[b.ip] = true
	}
	return out
}

// Reconcile 扫描当前系统网卡，按已启用规则热增删监听器，并原子同步 guard 白名单与令牌。
func (m *netManager) Reconcile() {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	m.reconcileLocked()
}

// reconcileLocked 是 Reconcile 的内部实现（调用方须已持有 reconcileMu）。
func (m *netManager) reconcileLocked() {
	if m.srv == nil || m.srv.guard == nil {
		return
	}

	ifaces := m.ifaceScan()
	primaryPort := m.srv.Port()

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}

	// 计算期望的监听目标表：addr("ip:port") -> {iface, ip, port}
	type wantItem struct {
		iface string
		ip    string
		port  int
	}
	desired := map[string]wantItem{}
	enabledAny := false
	for _, r := range m.rules {
		if r.Enabled {
			enabledAny = true
			break
		}
	}

	// 只要启用了任意一张非回环网卡，就必须先拿到有效访问令牌（fail-closed）
	var activeTok string
	var tokErr error
	if enabledAny || m.srv.LanActive() || m.srv.proxyAuthEnabled {
		if m.lan != nil {
			activeTok, tokErr = m.lan.Token()
		}
	}

	m.lastErr = map[string]string{}
	if enabledAny && (tokErr != nil || activeTok == "") {
		errMsg := "访问令牌不可用，出于安全考虑已拒绝开启远端网卡监听"
		if tokErr != nil {
			errMsg += "：" + tokErr.Error()
		}
		for _, r := range m.rules {
			if r.Enabled {
				m.lastErr[r.Iface] = errMsg
			}
		}
	} else if !m.srv.LanActive() {
		// 非旧版 0.0.0.0 模式下，为每张已启用且在线的网卡绑定精确的 (ip, port)
		for _, ifc := range ifaces {
			r, ok := m.rules[ifc.name]
			if !ok || !r.Enabled {
				continue
			}
			port := r.Port
			if port <= 0 {
				port = primaryPort
			}
			if port <= 0 {
				continue
			}
			for _, ip := range ifc.ips {
				addr := net.JoinHostPort(ip, strconv.Itoa(port))
				desired[addr] = wantItem{iface: ifc.name, ip: ip, port: port}
			}
		}
	}

	// 1) 关闭不再需要或端口/IP 已变更的旧监听器
	var toClose []*nicBinding
	for addr, b := range m.bindings {
		if w, ok := desired[addr]; !ok || w.iface != b.iface {
			toClose = append(toClose, b)
			delete(m.bindings, addr)
		}
	}
	m.mu.Unlock()

	for _, b := range toClose {
		_ = b.ln.Close()
		m.log.Info("已关闭网卡监听", "iface", b.iface, "addr", net.JoinHostPort(b.ip, strconv.Itoa(b.port)))
	}

	// 2) 拉起新增的监听器（在锁外执行 net.Listen，不阻塞并发查询）
	var newlyOpened []*nicBinding
	newErrs := map[string]string{}
	for addr, w := range desired {
		m.mu.Lock()
		_, exists := m.bindings[addr]
		stopped := m.stopped
		m.mu.Unlock()
		if exists || stopped {
			continue
		}
		ln, err := m.listenFn("tcp", addr)
		if err != nil {
			msg := fmt.Sprintf("监听 %s 失败: %v", addr, err)
			newErrs[w.iface] = msg
			m.log.Warn("动态网卡监听失败", "iface", w.iface, "addr", addr, "err", err)
			continue
		}
		b := &nicBinding{iface: w.iface, ip: w.ip, port: w.port, ln: ln}
		newlyOpened = append(newlyOpened, b)
		m.log.Info("已开启网卡监听", "iface", w.iface, "addr", addr)
	}

	var staleOpened []*nicBinding
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		for _, b := range newlyOpened {
			_ = b.ln.Close()
		}
		return
	}
	for _, b := range newlyOpened {
		// 锁外 Listen 期间若网卡规则已被禁用或端口已改，立即丢弃防止复活已禁用网卡
		curRule, ok := m.rules[b.iface]
		wantPort := curRule.Port
		if wantPort <= 0 {
			wantPort = primaryPort
		}
		if !ok || !curRule.Enabled || wantPort != b.port {
			staleOpened = append(staleOpened, b)
			continue
		}
		addr := net.JoinHostPort(b.ip, strconv.Itoa(b.port))
		m.bindings[addr] = b
		if m.srv.srv != nil {
			go func(binding *nicBinding) {
				if err := m.srv.srv.Serve(binding.ln); err != nil &&
					!errors.Is(err, http.ErrServerClosed) &&
					!errors.Is(err, net.ErrClosed) {
					m.log.Warn("网卡监听异常退出", "iface", binding.iface, "err", err)
				}
			}(b)
		}
	}
	for iface, msg := range newErrs {
		m.lastErr[iface] = msg
	}

	activeHP := make([]hostPort, 0, len(m.bindings))
	for _, b := range m.bindings {
		activeHP = append(activeHP, hostPort{host: b.ip, port: b.port})
	}
	hasRemote := len(activeHP) > 0 || m.srv.LanActive() || m.srv.proxyAuthEnabled
	m.mu.Unlock()

	for _, b := range staleOpened {
		_ = b.ln.Close()
	}

	// 3) 原子刷新访问闸门的活跃网卡白名单与令牌（在 reconcileMu 保护下重读权威最新令牌，
	// 防止覆盖并发轮换后的新令牌；无远端监听时令牌置空保持 fail-closed）
	m.srv.guard.setDynamicBindings(activeHP)
	if hasRemote {
		latestTok := activeTok
		if m.lan != nil {
			if t, err := m.lan.Token(); err == nil && t != "" {
				latestTok = t
			}
		}
		if latestTok != "" {
			m.srv.guard.setToken(latestTok)
		} else {
			m.srv.guard.setToken("")
		}
	} else {
		m.srv.guard.setToken("")
	}
	// 关闭过任意远端网卡监听器时，主动踢断存量远端 SSE 长连接，避免旧连接继续收帧
	if len(toClose) > 0 {
		m.srv.kickRemoteSSE()
	}
}

// ActiveCount 返回当前成功监听的远端网卡地址数量。
func (m *netManager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.bindings)
}

// Snapshot 构造当前实时网络状态快照（含在线网卡与离线已保存规则）。
func (m *netManager) Snapshot(isLocal bool, allowedHosts []string) NetworkSnapshot {
	ifaces := m.ifaceScan()
	port := m.srv.Port()
	legacyLan := m.srv.LanActive()
	localURL := ""
	localPort := port
	if isLocal && port > 0 {
		localURL = formatOriginURL("127.0.0.1", port)
	} else if !isLocal {
		// 远端不暴露宿主机回环入口、本机端口与额外反代域名清单
		localPort = 0
		allowedHosts = nil
	}
	// 远端设备仅允许查看干净地址，不暴露明文令牌与带 ?token= 的直达链接
	tok := ""
	if isLocal && m.lan != nil {
		if t, err := m.lan.Token(); err == nil {
			tok = t
		}
	}

	m.mu.Lock()
	rulesCopy := make(map[string]bind.NicRule, len(m.rules))
	for k, v := range m.rules {
		rulesCopy[k] = v
	}
	bindByIface := map[string][]*nicBinding{}
	for _, b := range m.bindings {
		bindByIface[b.iface] = append(bindByIface[b.iface], b)
	}
	errCopy := make(map[string]string, len(m.lastErr))
	for k, v := range m.lastErr {
		errCopy[k] = v
	}
	activeCount := len(m.bindings)
	m.mu.Unlock()

	seenIface := map[string]bool{}
	list := make([]NicState, 0, len(ifaces)+len(rulesCopy))
	legacyCount := 0
	for _, ifc := range ifaces {
		seenIface[ifc.name] = true
		r := rulesCopy[ifc.name]
		st := NicState{
			Iface:    ifc.name,
			Kind:     ifc.kind,
			Online:   true,
			IPs:      nonNilStrings(ifc.ips),
			Enabled:  r.Enabled,
			Port:     r.Port,
			Error:    errCopy[ifc.name],
			URLs:     []string{},
			BaseURLs: []string{},
		}
		if bs := bindByIface[ifc.name]; len(bs) > 0 {
			st.Listening = true
			st.ActivePort = bs[0].port
			sort.Slice(bs, func(i, j int) bool { return bs[i].ip < bs[j].ip })
			for _, b := range bs {
				base := formatOriginURL(b.ip, b.port)
				st.BaseURLs = append(st.BaseURLs, base)
				if tok != "" {
					st.URLs = append(st.URLs, base+"/?token="+tok)
				}
			}
		} else if legacyLan && port > 0 {
			// 旧版全局 0.0.0.0 兼容展示：同步计入 activeCount，消除抬头「仅本机」与卡片「监听中」矛盾
			st.Listening = true
			st.ActivePort = port
			for _, ip := range ifc.ips {
				legacyCount++
				base := formatOriginURL(ip, port)
				st.BaseURLs = append(st.BaseURLs, base)
				if tok != "" {
					st.URLs = append(st.URLs, base+"/?token="+tok)
				}
			}
		}
		if !isLocal {
			// 远端最小暴露：隐藏已禁用网卡与本机诊断错误，仅展示当前实际开放的活跃入口
			if !st.Listening {
				continue
			}
			st.Error = ""
		}
		list = append(list, st)
	}
	if legacyLan && activeCount == 0 {
		activeCount = legacyCount
	}

	// 已保存但当前离线（例如 WireGuard 暂未连接）的网卡规则仅对本机展示，避免向远端泄露宿主机拓扑
	if isLocal {
		for name, r := range rulesCopy {
			if seenIface[name] {
				continue
			}
			list = append(list, NicState{
				Iface:    name,
				Kind:     classifyIface(name),
				Online:   false,
				IPs:      []string{},
				Enabled:  r.Enabled,
				Port:     r.Port,
				Error:    errCopy[name],
				URLs:     []string{},
				BaseURLs: []string{},
			})
		}
	}

	// 排序：已开启优先 → VPN/WireGuard 优先 → 局域网次之 → 虚拟网卡在后 → 按名排序
	kindRank := func(k string) int {
		switch k {
		case "vpn":
			return 0
		case "lan":
			return 1
		default:
			return 2
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Enabled != list[j].Enabled {
			return list[i].Enabled
		}
		ri, rj := kindRank(list[i].Kind), kindRank(list[j].Kind)
		if ri != rj {
			return ri < rj
		}
		if list[i].Online != list[j].Online {
			return list[i].Online
		}
		return list[i].Iface < list[j].Iface
	})

	return NetworkSnapshot{
		LocalURL:     localURL,
		LocalPort:    localPort,
		Token:        tok,
		ActiveCount:  activeCount,
		LegacyLan:    legacyLan,
		AllowedHosts: nonNilStrings(allowedHosts),
		IsLocal:      isLocal,
		Interfaces:   list,
	}
}

// nonNilStrings 将 nil 字符串切片归一为空切片 []string{}，
// 防止 Go encoding/json 输出 null 导致前端访问 .length 抛出渲染异常。
func nonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// formatOriginURL 拼装干净的 HTTP 根地址：80 端口省略 ":80"（如 http://10.0.0.2）。
func formatOriginURL(host string, port int) string {
	if port == 80 {
		return "http://" + host
	}
	return fmt.Sprintf("http://%s:%d", host, port)
}
