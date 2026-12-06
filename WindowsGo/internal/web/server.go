// Package web 提供 CloudPrism 的 Web 服务模式：HTTP server + JSON API + SSE 事件。
//
// 架构（v32 起，替代 Wails 桌面 app）：
//   - HTTP server 监听本机（默认）/ 局域网（可选档，须带访问令牌）+ 端口顺延
//   - /api/* JSON API 封装 internal/bind 各域方法（含本机目录浏览 LocalFS）
//   - /api/events SSE 推送状态帧 + 瞬时事件（替代 Wails EventsEmit）
//   - / 静态前端（内嵌 frontend/dist）
//   - /s/* /t/* /d/* 媒体、缩略图、下载——直接复用 appstate 的流式解密代理，
//     同源同端口，不再另起 127.0.0.1 代理端口
//
// 业务逻辑（internal/appstate + internal/bind + pkg/*）完全复用，不依赖 Wails。
package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/appstate"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/bind"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/loggingx"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/paths"
)

// Server 是 Web 服务模式的总装配：HTTP server + API + SSE + 静态前端 + 代理流。
type Server struct {
	log      *slog.Logger
	st       *appstate.State
	holder   *bind.ContextHolder
	vault    *bind.Vault
	baidu    *bind.Baidu
	files    *bind.Files
	transfer *bind.Transfer
	settings *bind.Settings
	preview  *bind.Preview
	localfs  *bind.LocalFS // 本机目录浏览（网页版目录选择器的数据源）
	lan      *bind.Lan     // 局域网访问档（开关/令牌/可分享地址）
	distFS   fs.FS         // 内嵌前端 dist（main.go 注入）

	// guard 是访问闸门：回环来源放行，非回环来源要求访问令牌（局域网档）；
	// token 为空时为 fail-closed 的纯本机模式。Listen 时构造。
	guard *guard

	// SSE 事件收集器：appstate.Emit 注入此收集器，事件进 SSE 广播；
	// 记录每个客户端是否来自本机回环，以便令牌轮换/禁用网卡时精准踢断远端长连接。
	mu      sync.Mutex
	clients map[chan event]*sseClient

	// 10Hz 状态帧合帧循环（替代 Wails 时代的 bind.Events 专用循环）。
	// Listen 启动、Shutdown 停止；帧走 collect 进 SSE 广播。
	frameMu   sync.Mutex
	frameStop chan struct{}

	// quit 由 /api/app/quit 触发：前端 NavRail「退出」经此优雅关闭进程。
	quit chan struct{}

	// shutdownCh 在 Shutdown 时关闭，通知所有长连 SSE goroutine 立即退出，
	// 避免 srv.Shutdown 每次都要等满 5 秒超时。
	shutdownOnce sync.Once
	shutdownCh   chan struct{}

	addr string // 实际监听地址（端口冲突后可能与配置不同）
	ln   net.Listener
	srv  *http.Server

	// netMgr 管理逐网卡/逐端口动态热重载监听（与主 127.0.0.1 监听器并行）。
	netMgr *netManager

	// versionFn 注入运行时版本诊断串（main.go 接入 app.Version）。
	versionFn func() string

	// proxy 配置快照（供 ConfigureProxy 与网络状态页展示）。
	allowedHosts      []string
	trustProxyHeaders bool
	proxyAuthEnabled  bool
	configuredPort    int // config.json 配置的起始端口（用于提示端口顺延）

	// staticETags 缓存内嵌静态文件的弱/强 ETag（distFS 只读不可变，按首次访问惰性计算）。
	etagMu      sync.RWMutex
	staticETags map[string]string
}

// frame 是每帧载荷：全局快照 + 传输任务明细（活跃期 10Hz，空闲期降频并省略未变任务以省电省流量）。
// 当 TasksOmitted=true 时表示任务列表相对上一帧未变化，前端保留已有 ui.tasks 不清空。
type frame struct {
	Snap         appstate.Snapshot   `json:"snap"`
	Tasks        []appstate.TaskView `json:"tasks,omitempty"`
	TasksOmitted bool                `json:"tasksOmitted,omitempty"`
	TasksRev     uint64              `json:"tasksRev,omitempty"`
}

// 合帧周期与空闲心跳参数。
const (
	frameInterval     = 100 * time.Millisecond // 活跃传输/同步期 10Hz
	idleFrameInterval = 1 * time.Second        // 已连接空闲期降频至 1Hz（状态变更仍即时推送）
	sseKeepaliveEvery = 15 * time.Second       // 无事件期间定时发注释心跳检测半开连接
)

// event 是 SSE 单条事件：name 作为 event: 名，data JSON 序列化。
type event struct {
	name string
	data any
}

// sseClient 记录单个 SSE 长连接的来源、高优控制事件通道与主动踢断通道。
// ctrl 与高频帧通道隔离，确保 st:locked / st:op-progress 绝不被 10Hz 帧缓冲挤丢。
type sseClient struct {
	isLocal   bool
	ctrl      chan event
	closeOnce sync.Once
	done      chan struct{}
}

func (c *sseClient) kick() {
	c.closeOnce.Do(func() { close(c.done) })
}

// New 构造 Web server（未启动；Listen 才监听）。distFS 是内嵌的前端 dist（main.go 注入）。
func New(log *slog.Logger, st *appstate.State, holder *bind.ContextHolder,
	vault *bind.Vault, files *bind.Files, transfer *bind.Transfer,
	settings *bind.Settings, preview *bind.Preview, localfs *bind.LocalFS,
	lan *bind.Lan, distFS fs.FS) *Server {
	s := &Server{
		log:         log,
		st:          st,
		holder:      holder,
		vault:       vault,
		baidu:       bind.NewBaidu(st, holder),
		files:       files,
		transfer:    transfer,
		settings:    settings,
		preview:     preview,
		localfs:     localfs,
		lan:         lan,
		distFS:      distFS,
		clients:     make(map[chan event]*sseClient),
		quit:        make(chan struct{}),
		shutdownCh:  make(chan struct{}),
		staticETags: make(map[string]string),
	}
	// 注入 Emit 收集器：appstate 事件 → SSE 广播
	st.SetEmit(s.collect)
	return s
}

// Listen 建立监听并返回实际地址（供 main 在启动浏览器前拿到完整 URL）。
//
// host 为 "127.0.0.1"（默认，纯本机）或 "0.0.0.0"（局域网档）。
// token 为空串表示不启用访问闸门（纯本机模式）；非空时启用 guard：
// 回环来源免令牌，其余来源必须携带令牌。
func (s *Server) Listen(host string, port int, token string) (string, error) {
	mux := http.NewServeMux()
	s.registerAPI(mux)
	s.registerStatic(mux)
	s.registerStream(mux)

	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return "", fmt.Errorf("监听 %s:%d 失败: %w", host, port, err)
	}
	s.ln = ln
	s.addr = ln.Addr().String()
	// 访问闸门始终启用（token 为空即 fail-closed 的纯本机模式）：
	// 动态网卡白名单与远端令牌由 netManager 实时维护。
	s.guard = newGuard(token, s.Port(), s.log)
	if len(s.allowedHosts) > 0 || s.trustProxyHeaders || s.proxyAuthEnabled {
		s.guard.configureProxy(s.allowedHosts, s.trustProxyHeaders, s.proxyAuthEnabled)
	}
	if devOrigin := strings.TrimSpace(os.Getenv("CP_DEV_ORIGIN")); devOrigin != "" {
		s.guard.allowDevOrigin(devOrigin)
		s.log.Warn("开发模式放行额外前端源", "origin", devOrigin)
	}
	s.srv = &http.Server{Handler: s.guard.wrap(mux), ReadHeaderTimeout: 10 * time.Second}
	s.netMgr = newNetManager(s, s.lan, s.log)
	s.log.Info("Web 服务启动", "addr", s.addr)
	// 监听成功后启动 10Hz 状态帧合帧循环（Serve 阻塞前就绪，首帧即可达 SSE）。
	s.startFrameLoop()
	return s.addr, nil
}

// SetVersionFn 注入版本号诊断函数（供 /api/app/version 输出真实 Go/前端构建指纹）。
func (s *Server) SetVersionFn(fn func() string) {
	s.versionFn = fn
}

// SetConfiguredPort 记录 config.json 配置的期望主端口，供网络状态页提示是否因占用发生顺延。
func (s *Server) SetConfiguredPort(port int) {
	s.configuredPort = port
}

// ConfiguredPort 返回配置的主监听起始端口（未显式设置时返回实际监听端口）。
func (s *Server) ConfiguredPort() int {
	if s.configuredPort > 0 {
		return s.configuredPort
	}
	return s.Port()
}

// ConfigureProxy 注入来自 config.json 的穿透白名单域名与反向代理安全策略。
// 可在 Listen 之前或之后调用；若 netMgr 已初始化则立即触发对账刷新访问令牌状态。
func (s *Server) ConfigureProxy(allowedHosts []string, trustProxy, requireAuthForProxy bool) {
	s.allowedHosts = append([]string(nil), allowedHosts...)
	s.trustProxyHeaders = trustProxy
	s.proxyAuthEnabled = requireAuthForProxy
	if s.guard != nil {
		s.guard.configureProxy(s.allowedHosts, trustProxy, requireAuthForProxy)
	}
	if s.netMgr != nil {
		s.netMgr.Reconcile()
	}
}

// StartNetworkManager 启动动态多网卡/多端口热重载监听与 5 秒网卡变化监测循环。
// 须在 Listen 成功后调用；不会影响主 127.0.0.1 监听器。
func (s *Server) StartNetworkManager() {
	if s.netMgr != nil {
		s.netMgr.Start()
	}
}

// NetworkActiveCount 返回当前活跃的动态网卡远端监听数。
func (s *Server) NetworkActiveCount() int {
	if s.netMgr == nil {
		return 0
	}
	return s.netMgr.ActiveCount()
}

// Port 返回实际监听端口；未监听时返回 0。
func (s *Server) Port() int {
	_, portStr, err := net.SplitHostPort(s.addr)
	if err != nil {
		return 0
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		return 0
	}
	return p
}

// Serve 开始服务（阻塞直到 Shutdown）。Listen 后调用。
func (s *Server) Serve() error {
	return s.srv.Serve(s.ln)
}

// Addr 返回实际监听地址。
func (s *Server) Addr() string { return s.addr }

// Shutdown 停止 server（先停帧循环、动态网卡监听并踢断 SSE 长连，再停 HTTP）。
func (s *Server) Shutdown(ctx context.Context) error {
	s.stopFrameLoop()
	if s.netMgr != nil {
		s.netMgr.Stop()
	}
	s.shutdownOnce.Do(func() { close(s.shutdownCh) })
	return s.srv.Shutdown(ctx)
}

// QuitCh 返回前端退出信号通道（/api/app/quit 触发）。
func (s *Server) QuitCh() <-chan struct{} { return s.quit }

// buildFrame 组装一帧状态载荷（合帧循环与 SSE 首帧共用，避免两处判定漂移）。
//
// 任务明细的携带条件不能只看 TransferActive：终态任务（done/failed/cancelled）
// 按设计保留在队列里供「传输」页重试与清空（见 appstate.ClearFinished），
// 只在有在飞任务时才带上，前端 ui.tasks 就会被逐帧置空 —— 于是传输页在没有
// 传输的每一刻都是空态，重试/清空两个动作永远点不到（实测：上传一完成，列表
// 立刻空掉、两个按钮双双置灰，而队列里那两个任务还在）。
// 故改为「在飞传输 或 队列非空」都带上；队列由用户主动清空，清空后自然停发，
// 空转时不会长期背着任务明细（每任务约 200B × 10Hz）。
func (s *Server) buildFrame() frame {
	f := frame{Snap: s.st.Snapshot()}
	if tasks := s.st.Tasks(); f.Snap.TransferActive || len(tasks) > 0 {
		f.Tasks = tasks
	}
	return f
}

// tasksDigest 计算任务列表的轻量指纹，用于判断任务状态/进度是否发生变化，
// 避免空闲时将未变化的终态任务以 10Hz 重复序列化广播。
func tasksDigest(tasks []appstate.TaskView) string {
	if len(tasks) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(tasks) * 32)
	for _, t := range tasks {
		b.WriteString(strconv.FormatInt(t.ID, 10))
		b.WriteByte(':')
		b.WriteString(t.State)
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(t.DoneBytes, 10))
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(t.DoneItems))
		b.WriteByte('/')
		b.WriteString(strconv.Itoa(t.TotalItems))
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(int(t.Progress * 1000)))
		b.WriteByte(':')
		b.WriteString(t.ErrorMsg)
		b.WriteByte(';')
	}
	return b.String()
}

// snapChangeDigest 计算除 ConnectedSec 以外的快照变更指纹，用于空闲期立即感知状态变化。
func snapChangeDigest(snap appstate.Snapshot) string {
	snap.ConnectedSec = 0
	raw, _ := json.Marshal(snap)
	return string(raw)
}

// startFrameLoop 启动自适应状态帧合帧循环（幂等：重复调用以首次为准）。
// 活跃传输/同步期保持 10Hz 流畅刷新；空闲已连接期降频至 1Hz（状态变更立即推送）；
// 未连接空闲期仅在状态变化时推送（由 handleSSE 15s keepalive 维持探活），大幅降低手机电量与流量开销。
func (s *Server) startFrameLoop() {
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	if s.frameStop != nil {
		return // 已启动
	}
	stop := make(chan struct{})
	s.frameStop = stop
	go func() {
		defer func() {
			if rec := recover(); rec != nil && s.log != nil {
				s.log.Error("状态帧循环异常恢复", "panic", rec)
			}
		}()
		t := time.NewTicker(frameInterval)
		defer t.Stop()
		var (
			lastSentAt      time.Time
			lastSnapDigest  string
			lastTasksDigest string
			tasksRev        uint64
		)
		for {
			select {
			case now := <-t.C:
				// 无任何 SSE 订阅者（浏览器全关仅挂托盘）时直接跳过，避免 10Hz 无意义锁争用
				s.mu.Lock()
				hasClients := len(s.clients) > 0
				s.mu.Unlock()
				if !hasClients {
					continue
				}
				f := s.buildFrame()
				tDigest := tasksDigest(f.Tasks)
				tasksChanged := tDigest != lastTasksDigest
				if tasksChanged {
					tasksRev++
				}
				f.TasksRev = tasksRev
				sDigest := snapChangeDigest(f.Snap)
				snapChanged := sDigest != lastSnapDigest
				active := f.Snap.TransferActive || f.Snap.Sync.Running

				shouldSend := active || snapChanged || tasksChanged
				if !shouldSend && f.Snap.Connected && now.Sub(lastSentAt) >= idleFrameInterval {
					shouldSend = true
				}
				if !shouldSend {
					continue
				}
				// 任务列表未变化且非空时省略重传全量 tasks（前端见 tasksOmitted=true 保留现有 ui.tasks）；
				// 若队列刚被清空（tasksChanged && len(f.Tasks)==0），TasksOmitted=false 通知前端清空。
				if !tasksChanged && len(f.Tasks) > 0 {
					f.Tasks = nil
					f.TasksOmitted = true
				}
				lastSentAt = now
				lastSnapDigest = sDigest
				lastTasksDigest = tDigest
				s.collect("st:frame", f)
			case <-stop:
				return
			}
		}
	}()
}

// stopFrameLoop 停止合帧循环（幂等；未启动/已停止时无操作）。
func (s *Server) stopFrameLoop() {
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	if s.frameStop == nil {
		return
	}
	close(s.frameStop)
	s.frameStop = nil
}

/* ----------------------------------------------------------- 路由注册 */

func (s *Server) registerAPI(mux *http.ServeMux) {
	// SSE 事件流
	mux.HandleFunc("/api/events", s.handleSSE)

	// App 域
	mux.HandleFunc("/api/app/ping", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Token string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return "pong:" + req.Token, nil
	}))
	mux.HandleFunc("/api/app/version", s.wrapErr(func(r *http.Request) (any, error) {
		return s.version(), nil
	}))
	// 会话来源查询：告知前端当前访问是本机回环还是远端设备（如 WireGuard 手机），
	// 前端据此自动切换上传方式（本机直读 vs 浏览器选文件）与隐藏宿主机专用操作。
	mux.HandleFunc("/api/app/session", s.wrapErr(func(r *http.Request) (any, error) {
		isLocal := s.guard == nil || s.guard.isTrustedLoopback(r)
		hasRemote := s.NetworkActiveCount() > 0 || s.proxyAuthEnabled
		return map[string]any{
			"isLocal":   isLocal,
			"hasRemote": hasRemote,
		}, nil
	}))
	mux.HandleFunc("/api/app/quit", s.wrapErr(func(r *http.Request) (any, error) {
		// 延迟 200ms 让本响应先刷新，再通知 main 收尾退出。
		go func() {
			time.Sleep(200 * time.Millisecond)
			select {
			case s.quit <- struct{}{}:
			default:
			}
		}()
		return nil, nil
	}))
	// 仅本机：读取脱敏运行日志尾部（最近 64KiB），方便桌面「设置 → 关于」就地诊断排查。
	mux.HandleFunc("/api/app/logtail", s.wrapErr(func(r *http.Request) (any, error) {
		content, logPath, err := loggingx.ReadTail(paths.DataDir(), 64<<10)
		if err != nil {
			return nil, fmt.Errorf("读取运行日志失败: %w", err)
		}
		return map[string]string{
			"content": content,
			"path":    logPath,
		}, nil
	}))

	// Vault 域
	mux.HandleFunc("/api/vault/state", s.wrapErr(func(r *http.Request) (any, error) { return s.vault.State(), nil }))
	mux.HandleFunc("/api/vault/open", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req appstate.OpenRequest
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		// 远端访问细粒度防护：禁止在宿主机任意路径新建本地密库或探测未登记目录，
		// 但允许凭主密码解锁已登记在 RecentVaults 中的既有本地密库（方便外出自动锁库后自解）。
		if s.guard != nil && !s.guard.isTrustedLoopback(r) && strings.EqualFold(strings.TrimSpace(req.Kind), "local") {
			if req.Create {
				return nil, errors.New("出于安全限制，仅允许在本机新建本地文件夹密库")
			}
			if !s.isRegisteredLocalVault(req.LocalDir, req.VaultPath) {
				return nil, errors.New("出于安全限制，远端仅允许解锁本机已登记过的本地密库")
			}
		}
		return s.vault.Open(req)
	}))
	mux.HandleFunc("/api/vault/lock", s.wrapErr(func(r *http.Request) (any, error) {
		s.vault.Lock()
		return nil, nil
	}))
	mux.HandleFunc("/api/vault/recents", s.wrapErr(func(r *http.Request) (any, error) {
		return s.vault.RecentVaults(), nil
	}))
	mux.HandleFunc("/api/vault/forget", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Key string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.vault.ForgetRecent(req.Key)
	}))
	mux.HandleFunc("/api/vault/listother", s.wrapErr(func(r *http.Request) (any, error) {
		return s.vault.ListOtherVaults()
	}))
	mux.HandleFunc("/api/vault/connectother", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ VaultPath, MasterPassword string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		// 远端切换子目录密库同样受本地已登记白名单约束，防止借 connectother 探测未登记宿主机目录
		if s.guard != nil && !s.guard.isTrustedLoopback(r) {
			if kind, addr := s.st.BackendKindAndAddr(); strings.EqualFold(kind, "local") {
				if !s.isRegisteredLocalVault(addr, req.VaultPath) {
					return nil, errors.New("出于安全限制，远端仅允许切换到本机已登记过的本地密库")
				}
			}
		}
		return nil, s.vault.ConnectOtherVault(req.VaultPath, req.MasterPassword)
	}))
	mux.HandleFunc("/api/vault/renamevault", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ NewName string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.vault.RenameVault(req.NewName)
	}))
	mux.HandleFunc("/api/vault/regenrecovery", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ MasterPassword string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return s.vault.RegenerateRecoveryCode(req.MasterPassword)
	}))
	mux.HandleFunc("/api/vault/resume", s.wrapErr(func(r *http.Request) (any, error) {
		return s.vault.ResumePending()
	}))
	mux.HandleFunc("/api/vault/requeststats", s.wrapErr(func(r *http.Request) (any, error) {
		return nil, s.vault.RequestStats()
	}))
	mux.HandleFunc("/api/vault/baidustatus", s.wrapErr(func(r *http.Request) (any, error) {
		return s.baidu.Status(), nil
	}))
	mux.HandleFunc("/api/vault/baiduauthurl", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ AppID, AppKey string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return s.baidu.AuthURL(req.AppID, req.AppKey)
	}))
	mux.HandleFunc("/api/vault/baidusaveauth", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ AppID, AppKey, SecretKey, SignKey, Code string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.baidu.SaveAuth(req.AppID, req.AppKey, req.SecretKey, req.SignKey, req.Code)
	}))
	mux.HandleFunc("/api/vault/baiduclearauth", s.wrapErr(func(r *http.Request) (any, error) {
		return nil, s.baidu.ClearAuth()
	}))

	// LocalFS 域（网页版目录选择器）。
	//
	// 这三条取代了原先的 /api/{vault,settings}/choose*dir —— 旧实现由本进程弹
	// IFileOpenDialog，而 Show(owner=0) 没有属主窗口，对话框会跑到浏览器窗口
	// 后面（用户看到的是「后台莫名跳出个框」）。现在改为：后端只负责列目录，
	// 选择器整个跑在网页里，选完把**绝对路径**回传。
	//
	// 三个端点都登记在 auth.go 的 localOnlyPaths：它们能读出主机任意目录名，
	// 与「只有本机能弹原生框」的原能力边界必须一致。见 platform/win/localfs.go。
	mux.HandleFunc("/api/fs/drives", s.wrapErr(func(r *http.Request) (any, error) {
		return s.localfs.Drives()
	}))
	mux.HandleFunc("/api/fs/dirs", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct {
			Path  string
			Files bool // 「上传文件」选择器要选文件；其余调用点保持 false
		}
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return s.localfs.ListDir(req.Path, req.Files)
	}))
	mux.HandleFunc("/api/fs/mkdir", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Parent, Name string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return s.localfs.MakeDir(req.Parent, req.Name)
	}))

	// Files 域
	mux.HandleFunc("/api/files/list", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct {
			Remote string
			Silent bool // 后台静默刷新：不续期自动锁空闲计时
		}
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		ctx, cancel := s.reqCtx(r)
		defer cancel()
		return s.files.ListCtx(ctx, req.Remote, req.Silent)
	}))
	mux.HandleFunc("/api/files/newfolder", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Parent, Name string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.files.NewFolder(req.Parent, req.Name)
	}))
	mux.HandleFunc("/api/files/rename", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Remote, Name string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.files.Rename(req.Remote, req.Name)
	}))
	mux.HandleFunc("/api/files/delete", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Remotes []string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		// 返回入队任务数：删除是**异步**的（进传输队列），调用方据此提示
		// 「已开始删除 N 项」，真正的成败去传输任务列表看。
		n, err := s.files.Delete(req.Remotes)
		if err != nil {
			return nil, err
		}
		return map[string]any{"enqueued": n}, nil
	}))
	mux.HandleFunc("/api/files/export", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		// Dir 由前端选定（网页版目录选择器），后端不再弹原生对话框。
		var req struct{ Remote, Dir string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return s.files.Export(req.Remote, req.Dir)
	}))

	// Settings 域
	mux.HandleFunc("/api/settings/get", s.wrapErr(func(r *http.Request) (any, error) { return s.settings.Get(), nil }))
	mux.HandleFunc("/api/settings/settheme", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Index int }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.settings.SetTheme(req.Index)
	}))
	mux.HandleFunc("/api/settings/setfontsize", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Px int }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.settings.SetFontSize(req.Px)
	}))
	mux.HandleFunc("/api/settings/setcache", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct {
			LimitMB int
			Path    string
		}
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.settings.SetCache(req.LimitMB, req.Path)
	}))
	mux.HandleFunc("/api/settings/setchunksize", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ MB int }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.settings.SetChunkSize(req.MB)
	}))
	mux.HandleFunc("/api/settings/cacheinfo", s.wrapErr(func(r *http.Request) (any, error) { return s.settings.CacheInfo(), nil }))
	mux.HandleFunc("/api/settings/purgecache", s.wrapErr(func(r *http.Request) (any, error) { return s.settings.PurgeCache() }))
	mux.HandleFunc("/api/settings/settransfer", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ ChunkIndex, Concurrent int }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.settings.SetTransfer(req.ChunkIndex, req.Concurrent)
	}))
	mux.HandleFunc("/api/settings/setautolock", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Index int }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.settings.SetAutoLock(req.Index)
	}))
	mux.HandleFunc("/api/settings/setmaxcores", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ N int }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.settings.SetMaxCores(req.N)
	}))
	mux.HandleFunc("/api/settings/setsyncdir", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Dir string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.settings.SetSyncDir(req.Dir)
	}))
	mux.HandleFunc("/api/settings/syncnow", s.wrapErr(func(r *http.Request) (any, error) { return s.settings.SyncNow() }))

	// Network 域（单列「网络管理」：逐网卡开关 + 独立端口绑定 + 动态热重载）
	mux.HandleFunc("/api/net/status", s.wrapErr(func(r *http.Request) (any, error) {
		if s.netMgr == nil {
			return NetworkSnapshot{AllowedHosts: []string{}, Interfaces: []NicState{}}, nil
		}
		isLocal := s.guard == nil || s.guard.isTrustedLoopback(r)
		return s.netMgr.Snapshot(isLocal, s.allowedHosts), nil
	}))
	mux.HandleFunc("/api/net/refresh", s.wrapErr(func(r *http.Request) (any, error) {
		if s.netMgr == nil {
			return NetworkSnapshot{AllowedHosts: []string{}, Interfaces: []NicState{}}, nil
		}
		s.netMgr.Reconcile()
		isLocal := s.guard == nil || s.guard.isTrustedLoopback(r)
		return s.netMgr.Snapshot(isLocal, s.allowedHosts), nil
	}))
	mux.HandleFunc("/api/net/apply", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct {
			Rules []bind.NicRule `json:"rules"`
		}
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		if s.netMgr == nil {
			return nil, errors.New("网络管理器未初始化")
		}
		if err := s.netMgr.ApplyRules(req.Rules); err != nil {
			return nil, err
		}
		isLocal := s.guard == nil || s.guard.isTrustedLoopback(r)
		return s.netMgr.Snapshot(isLocal, s.allowedHosts), nil
	}))
	mux.HandleFunc("/api/net/removerule", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct {
			Iface string `json:"iface"`
		}
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		if s.netMgr == nil {
			return nil, errors.New("网络管理器未初始化")
		}
		if err := s.netMgr.RemoveRule(req.Iface); err != nil {
			return nil, err
		}
		isLocal := s.guard == nil || s.guard.isTrustedLoopback(r)
		return s.netMgr.Snapshot(isLocal, s.allowedHosts), nil
	}))
	mux.HandleFunc("/api/net/setextrahosts", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct {
			Hosts []string `json:"hosts"`
		}
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		if s.netMgr == nil {
			return nil, errors.New("网络管理器未初始化")
		}
		if err := s.netMgr.SetExtraHosts(req.Hosts); err != nil {
			return nil, err
		}
		isLocal := s.guard == nil || s.guard.isTrustedLoopback(r)
		return s.netMgr.Snapshot(isLocal, s.allowedHosts), nil
	}))
	mux.HandleFunc("/api/net/rotatetoken", s.wrapErr(func(r *http.Request) (any, error) {
		tok, err := s.rotateAccessToken()
		if err != nil {
			return nil, err
		}
		return map[string]string{"token": tok}, nil
	}))

	// Transfer 域
	mux.HandleFunc("/api/transfer/upload", s.handleUpload)

	// 直读本机路径上传（按钮通路）。网页版路径选择器给出**绝对路径**，
	// 后端自己打开这些文件，内容完全不经过浏览器 —— 因此不在 C 盘留一份
	// 等大的暂存副本（用户 2026-09-27 的诉求：导入文件夹不该吃浏览器缓存）。
	//
	// 两个端点都登记在 auth.go 的 localOnlyPaths：它们比 /api/fs/*（只泄露
	// 目录名）更硬 —— 能让后端读取主机上**任意路径的文件内容**。远端即便
	// 持有访问令牌也必须拒绝，否则等于把主机文件系统交给整个局域网。
	//
	// 为什么分两个端点：/scanpaths 只扫描、不入队，给用户一份「待上传清单」
	// 确认（误选整个盘符的代价太大）；确认后才由 /uploadpaths 真正入队。
	// 扫描与入队同源于 appstate.expandLocalPaths，清单与实际传输不会不一致。
	mux.HandleFunc("/api/transfer/scanpaths", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Paths []string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		if len(req.Paths) == 0 {
			return nil, fmt.Errorf("未选择任何文件或文件夹")
		}
		return appstate.ScanUploadPaths(req.Paths)
	}))
	mux.HandleFunc("/api/transfer/uploadpaths", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct {
			Paths     []string
			RemoteDir string
		}
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		if len(req.Paths) == 0 {
			return nil, fmt.Errorf("未选择任何文件或文件夹")
		}
		ids, err := s.transfer.UploadWithIDs(req.Paths, req.RemoteDir)
		if err != nil {
			return nil, err
		}
		if ids == nil {
			ids = []int64{}
		}
		return map[string]any{"enqueued": len(ids), "taskIds": ids}, nil
	}))

	mux.HandleFunc("/api/transfer/tasks", s.wrapErr(func(r *http.Request) (any, error) { return s.transfer.Tasks(), nil }))
	mux.HandleFunc("/api/transfer/downloadurl", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct {
			Remote  string
			Display string
		}
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		if req.Remote == "" {
			return nil, fmt.Errorf("缺少 remote")
		}
		ctx, cancel := s.reqCtx(r)
		defer cancel()
		url, err := s.preview.DownloadURLCtx(ctx, req.Remote, req.Display)
		if err != nil {
			return nil, bind.Wrap(err)
		}
		if s.guard != nil && !s.guard.isTrustedLoopback(r) {
			url = s.guard.signStreamURL(url)
		}
		return map[string]string{"url": url}, nil
	}))
	mux.HandleFunc("/api/transfer/downloadzip", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct {
			Items []appstate.ZipTarget `json:"items"`
			Name  string               `json:"name"`
		}
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		if len(req.Items) == 0 {
			return nil, fmt.Errorf("未选择需要打包下载的文件")
		}
		ctx, cancel := s.reqCtx(r)
		defer cancel()
		u, err := s.transfer.DownloadZipURLCtx(ctx, req.Items, req.Name)
		if err != nil {
			return nil, err
		}
		if s.guard != nil && !s.guard.isTrustedLoopback(r) {
			u = s.guard.signStreamURL(u)
		}
		return map[string]string{"url": u}, nil
	}))
	mux.HandleFunc("/api/transfer/retry", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Id int64 }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.transfer.Retry(req.Id)
	}))
	mux.HandleFunc("/api/transfer/cancel", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Id int64 }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		return nil, s.transfer.Cancel(req.Id)
	}))
	mux.HandleFunc("/api/transfer/cancelall", s.wrapErr(func(r *http.Request) (any, error) { return nil, s.transfer.CancelAll() }))
	mux.HandleFunc("/api/transfer/clearfinished", s.wrapErr(func(r *http.Request) (any, error) { return nil, s.transfer.ClearFinished() }))

	// Preview 域
	mux.HandleFunc("/api/preview/mediaurl", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Remote, Display string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		ctx, cancel := s.reqCtx(r)
		defer cancel()
		u, err := s.preview.MediaURLCtx(ctx, req.Remote, req.Display)
		if err != nil {
			return nil, err
		}
		if s.guard != nil && !s.guard.isTrustedLoopback(r) {
			u = s.guard.signStreamURL(u)
		}
		return u, nil
	}))
	mux.HandleFunc("/api/preview/thumburl", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Remote string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		ctx, cancel := s.reqCtx(r)
		defer cancel()
		u, err := s.preview.ThumbURLCtx(ctx, req.Remote)
		if err != nil {
			return nil, err
		}
		if s.guard != nil && !s.guard.isTrustedLoopback(r) {
			u = s.guard.signStreamURL(u)
		}
		return u, nil
	}))
	mux.HandleFunc("/api/preview/revoke", s.wrapJSON(func(r *http.Request, body []byte) (any, error) {
		var req struct{ Token string }
		if err := decodeJSON(body, &req); err != nil {
			return nil, err
		}
		s.preview.Revoke(req.Token)
		return nil, nil
	}))
}

// reqCtx 合并 HTTP 请求上下文与进程根上下文：客户端断开、页面切目录取消或进程退出均可立即中止。
func (s *Server) reqCtx(r *http.Request) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	if s.holder != nil {
		if root := s.holder.Context(); root != nil {
			stop := context.AfterFunc(root, cancel)
			return ctx, func() {
				stop()
				cancel()
			}
		}
	}
	return ctx, cancel
}

// version 返回运行时版本信息（由 main.go 注入 app.Version；测试缺省返回 web-mode）。
func (s *Server) version() string {
	if s.versionFn != nil {
		return s.versionFn()
	}
	return "web-mode"
}

// rotateAccessToken 重置访问令牌并即时刷新运行期访问闸门（仅在存在远端访问能力时写入，
// 纯本机模式下维持空令牌 fail-closed 不变），同时主动踢断存量远端 SSE 长连接，使旧设备立刻失效。
func (s *Server) rotateAccessToken() (string, error) {
	if s.netMgr != nil {
		s.netMgr.reconcileMu.Lock()
		defer s.netMgr.reconcileMu.Unlock()
	}
	tok, err := s.lan.Rotate()
	if err != nil {
		return "", err
	}
	if s.guard != nil && (s.NetworkActiveCount() > 0 || s.proxyAuthEnabled || s.guard.proxyAuthRequired() || s.guard.hasExtraHosts()) {
		s.guard.setToken(tok)
	}
	s.kickRemoteSSE()
	return tok, nil
}

// kickRemoteSSE 主动断开所有非本机回环的 SSE 长连接（令牌轮换或禁用网卡时调用），
// 保留本机 127.0.0.1 控制台连接不受影响。
func (s *Server) kickRemoteSSE() {
	s.mu.Lock()
	var victims []*sseClient
	for _, c := range s.clients {
		if !c.isLocal {
			victims = append(victims, c)
		}
	}
	s.mu.Unlock()
	for _, c := range victims {
		c.kick()
	}
}

// isRegisteredLocalVault 判断 (localDir, vaultPath) 是否匹配本机已登记的最近本地密库。
func (s *Server) isRegisteredLocalVault(localDir, vaultPath string) bool {
	wantDir := strings.ToLower(filepath.Clean(strings.TrimSpace(localDir)))
	wantVP := strings.Trim(strings.TrimSpace(vaultPath), "/\\")
	if wantDir == "" || wantDir == "." {
		return false
	}
	for _, rec := range s.vault.RecentVaults() {
		kind, _ := rec["backend_type"].(string)
		if !strings.EqualFold(kind, "local") {
			continue
		}
		p, _ := rec["path"].(string)
		vp, _ := rec["vault_path"].(string)
		if strings.ToLower(filepath.Clean(strings.TrimSpace(p))) == wantDir &&
			strings.Trim(strings.TrimSpace(vp), "/\\") == wantVP {
			return true
		}
	}
	return false
}

// decodeJSON 严格解析 API JSON 请求体（空体容忍；畸形 JSON 直接返回 400）。
func decodeJSON(body []byte, dst any) error {
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("请求体 JSON 格式错误: %w", err)
	}
	return nil
}

/* ----------------------------------------------------------- SSE 事件 */

// collect 是 appstate.Emit 注入的收集器：事件 → SSE 广播给所有客户端。
// 高优控制事件（st:locked / st:op-progress）走独立 ctrl 通道，绝不被高频 st:frame 挤丢；
// st:frame 走最新覆盖策略，慢客户端不会堆积陈旧帧。
func (s *Server) collect(name string, data any) {
	ev := event{name: name, data: data}
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch, cli := range s.clients {
		if name != "st:frame" && cli != nil && cli.ctrl != nil {
			select {
			case cli.ctrl <- ev:
			default:
				// 极端情况下队列满：尝试丢弃最旧的非 locked 控制消息（如 op-progress）保住最新指令
				select {
				case old := <-cli.ctrl:
					if old.name == "st:locked" && name != "st:locked" {
						select {
						case cli.ctrl <- old:
						default:
						}
						continue
					}
				default:
				}
				select {
				case cli.ctrl <- ev:
				default:
				}
			}
			continue
		}
		select {
		case ch <- ev:
		default:
			// 慢客户端：丢弃最旧一帧并写入最新帧，保证醒来即见最新状态
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

const (
	// maxRemoteSSEClients 限制远端并发 SSE 连接数，防止耗尽连接与拖慢 collect 广播；
	// maxTotalSSEClients 为含本机在内的总上限，保证远端打满时本机控制台仍可接入。
	maxRemoteSSEClients = 64
	maxTotalSSEClients  = 128
	sseWriteTimeout     = 10 * time.Second
)

func writeSSEWithDeadline(w http.ResponseWriter, flusher http.Flusher, writeFn func() error) error {
	rc := http.NewResponseController(w)
	// 单次写出设定上限防止慢/卡死 TCP 无限挂死 goroutine；写完立刻复位避免影响 15s 空闲心跳。
	_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	err := writeFn()
	if err == nil {
		flusher.Flush()
	}
	_ = rc.SetWriteDeadline(time.Time{})
	return err
}

func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, ev event) error {
	var dataBytes []byte
	if ev.data != nil {
		dataBytes, _ = json.Marshal(ev.data)
	}
	return writeSSEWithDeadline(w, flusher, func() error {
		_, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, string(dataBytes))
		return err
	})
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "SSE 不支持", http.StatusInternalServerError)
		return
	}

	ch := make(chan event, 8)
	ctrl := make(chan event, 32)
	isLocal := s.guard == nil || s.guard.isTrustedLoopback(r)
	client := &sseClient{isLocal: isLocal, ctrl: ctrl, done: make(chan struct{})}
	s.mu.Lock()
	if len(s.clients) >= maxTotalSSEClients {
		s.mu.Unlock()
		http.Error(w, "实时事件连接数已达上限", http.StatusServiceUnavailable)
		return
	}
	if !isLocal {
		remoteCnt := 0
		for _, c := range s.clients {
			if c != nil && !c.isLocal {
				remoteCnt++
			}
		}
		if remoteCnt >= maxRemoteSSEClients {
			s.mu.Unlock()
			http.Error(w, "远端实时事件连接数已达上限", http.StatusServiceUnavailable)
			return
		}
	}
	s.clients[ch] = client
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.clients, ch)
		s.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// 禁止 Nginx / 反向代理缓冲 SSE 事件流，保证状态帧与操作进度实时到达
	w.Header().Set("X-Accel-Buffering", "no")

	// 声明浏览器默认重连退避（2 秒），并立即发一帧完整真实快照（带齐终态任务，绝不发空帧）。
	if err := writeSSEWithDeadline(w, flusher, func() error {
		_, err := fmt.Fprint(w, "retry: 2000\n\n")
		return err
	}); err != nil {
		return
	}
	if err := writeSSEEvent(w, flusher, event{name: "st:frame", data: s.buildFrame()}); err != nil {
		return
	}

	keepalive := time.NewTicker(sseKeepaliveEvery)
	defer keepalive.Stop()

	for {
		// 优先排空高优控制事件（st:locked / st:op-progress），防止被帧流淹没
		select {
		case ev := <-ctrl:
			if err := writeSSEEvent(w, flusher, ev); err != nil {
				return
			}
			continue
		default:
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCh:
			return
		case <-client.done:
			return
		case ev := <-ctrl:
			if err := writeSSEEvent(w, flusher, ev); err != nil {
				return
			}
		case ev := <-ch:
			if err := writeSSEEvent(w, flusher, ev); err != nil {
				return
			}
		case <-keepalive.C:
			if err := writeSSEWithDeadline(w, flusher, func() error {
				_, err := fmt.Fprint(w, ": keepalive\n\n")
				return err
			}); err != nil {
				return
			}
		}
	}
}

/* ----------------------------------------------------------- 静态前端 */

// staticETag 返回内嵌静态资源的弱 ETag（带引号，如 W/"abcd..."）；
// distFS 在运行期只读不变，首次计算后缓存到内存。
func (s *Server) staticETag(rel string) string {
	s.etagMu.RLock()
	if tag, ok := s.staticETags[rel]; ok {
		s.etagMu.RUnlock()
		return tag
	}
	s.etagMu.RUnlock()

	data, err := fs.ReadFile(s.distFS, rel)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	tag := `W/"` + hex.EncodeToString(sum[:12]) + `"`
	s.etagMu.Lock()
	if s.staticETags == nil {
		s.staticETags = make(map[string]string)
	}
	s.staticETags[rel] = tag
	s.etagMu.Unlock()
	return tag
}

// matchIfNoneMatch 按 RFC 9110 弱等价规则校验 If-None-Match 请求头。
func matchIfNoneMatch(header, etag string) bool {
	if header == "" || etag == "" {
		return false
	}
	norm := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	for _, part := range strings.Split(header, ",") {
		p := strings.TrimSpace(part)
		if p == "*" {
			return true
		}
		if strings.TrimPrefix(p, "W/") == norm {
			return true
		}
	}
	return false
}

func (s *Server) registerStatic(mux *http.ServeMux) {
	// distFS 已是 frontend/dist 子树（main.go 注入 fs.Sub 后的结果）
	fileServer := http.FileServer(http.FS(s.distFS))
	// 静态资源统一走 gzip（SSE / API / 媒体流不经过此路由，见 compress.go）
	serve := withGzip(fileServer)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// /api/* /s/ /t/ /d/ 等由各自路由模式接管；此处只处理静态资源。
		rel := strings.TrimPrefix(r.URL.Path, "/")
		if rel != "" {
			// 文件存在则直接服务；不存在（SPA 历史路由）回退 index.html。
			if info, err := fs.Stat(s.distFS, rel); err == nil && !info.IsDir() {
				// 仅对 /assets/* 下带内容 hash 的 Vite 产物设一年 immutable；
				// .html 禁止缓存，其余无 hash 静态资源（如 brand.png / manifest.json）走 ETag 协商缓存。
				if strings.EqualFold(filepath.Ext(rel), ".html") {
					w.Header().Set("Cache-Control", "no-store")
				} else {
					if strings.HasPrefix(rel, "assets/") {
						w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
					} else {
						w.Header().Set("Cache-Control", "no-cache")
					}
					if etag := s.staticETag(rel); etag != "" {
						w.Header().Set("ETag", etag)
						if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
							matchIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
							// 与 200 响应保持一致，通知中间缓存按 Accept-Encoding 区分表示
							w.Header().Add("Vary", "Accept-Encoding")
							w.WriteHeader(http.StatusNotModified)
							return
						}
					}
				}
				serve.ServeHTTP(w, r)
				return
			}
		}
		// index.html / 未知路径：no-store 强制每次取最新（防旧前端缓存）
		w.Header().Set("Cache-Control", "no-store")
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/"
		serve.ServeHTTP(w, r2)
	})
}

/* ----------------------------------------------------------- 代理流 */

func (s *Server) registerStream(mux *http.ServeMux) {
	// /s/* 媒体预览 + /t/* 缩略图 + /d/* 下载。
	// 三者都直接复用 appstate 当前连接的流式解密代理 —— 不再另起
	// 127.0.0.1 代理端口，因此媒体流量与本机/局域网访问共用同一个端口
	// 与同一道鉴权闸门（远端浏览器拿到的也是同源相对路径）。
	//
	// streamer 每请求取一次：连接建立/锁库/换连时 appstate 会整体替换
	// 代理实例，缓存指针会拿到过期对象。
	streamer := func(w http.ResponseWriter, r *http.Request) {
		// 播放/预览/下载流式传输属于用户活跃访问：续期空闲自动锁，避免看视频中途被锁库
		s.st.Activity()
		proxy := s.st.StreamProxy()
		if proxy == nil {
			http.NotFound(w, r)
			return
		}
		proxy.Handler().ServeHTTP(w, r)
	}
	mux.HandleFunc("/s/", streamer)
	mux.HandleFunc("/t/", streamer)
	mux.HandleFunc("/d/", streamer)
	mux.HandleFunc("/d-zip/", streamer)
}

/* ----------------------------------------------------------- API 包装 */

// maxJSONBodyBytes 是 JSON 端点的请求体上限。
//
// 这些端点的入参都是几十字节的结构体；此前用无上限的 io.ReadAll 读 body，
// 意味着任何一个能访问本服务的客户端只要持续发送数据就能把进程内存吃光。
// 上传端点（multipart）不走这里，故不受此上限影响。
const maxJSONBodyBytes = 1 << 20

// apiMethodOK 校验 /api 端点的方法：只认 POST。
//
// 为什么钉死 POST：状态变更端点若接受 GET，就绕过了 originAllowed 的跨源
// 校验（该校验只覆盖非 GET 方法），而跨源 GET 恰恰是「简单请求」——不带
// Origin、不需要预检、响应读不回也不影响副作用。于是本机浏览器里打开的
// 任意网页都能盲打 /api/vault/lock、/api/app/quit、/api/settings/purgecache、
// /api/transfer/cancelall …（回环来源本来还免令牌，等于零门槛）。
// 前端 lib/api.ts 的 call() 本来就全部走 POST，故这里直接收紧到 POST。
func apiMethodOK(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodPost {
		return true
	}
	w.Header().Set("Allow", "POST")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusMethodNotAllowed)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    "internal",
		"message": "该接口只接受 POST 请求",
	})
	return false
}

// wrapErr 包装无 body 的 API：取 handler 返回 (any, error)，error 转 JSON。
func (s *Server) wrapErr(h func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !apiMethodOK(w, r) {
			return
		}
		v, err := h(r)
		s.writeJSON(w, v, err)
	}
}

// wrapJSON 包装带 body 的 API：读 body（有上限）→ handler → JSON。
func (s *Server) wrapJSON(h func(*http.Request, []byte) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !apiMethodOK(w, r) {
			return
		}
		var body []byte
		if r.Body != nil {
			b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBodyBytes))
			if err != nil {
				s.writeJSON(w, nil, fmt.Errorf("请求体读取失败（上限 %d 字节）: %w", maxJSONBodyBytes, err))
				return
			}
			body = b
		}
		v, err := h(r, body)
		s.writeJSON(w, v, err)
	}
}

// handleUpload 处理浏览器 multipart 上传：文件先落暂存目录（保留原始
// 文件名与**相对路径**），再经 appstate.UploadPaths 入传输队列。
//
// 浏览器 FormData 用 <input type=file> / webkitdirectory 或拖放产生 File 对象，
// 与 Wails 时代的本地路径语义不同：此处理器把 multipart 内容 staging 成
// 暂存文件作为任务 LocalPath。**文件夹上传靠 paths 字段还原目录结构**——
// paths 与 files 是同序平行数组，第 i 项是第 i 个文件的相对路径（如
// `photos/2026/a.jpg`）。暂存目录按该相对路径镜像成嵌套目录，于是
// appstate.UploadPaths 走目录展开路径时 walk 出的 rel 就是真实相对路径，
// 逐段加密与逐层 Mkdir 全部复用既有实现。
//
// 不传 paths（旧客户端/脚本调用）时退化为按文件名平铺，与历史行为一致。
//
// 暂存文件的回收**不在这里做**：任务入队是异步的，本函数返回时任务尚未读取
// 本地文件。回收由任务终态回调 appstate.reapStagedUpload 负责；只有入队失败
// 的分支才由本函数兜底清理。
const (
	maxUploadRemoteDirBytes = 64 << 10 // remoteDir 字段上限（超出报错而非静默截断）
	maxUploadPathsBytes     = 16 << 20 // paths 清单字段上限（超出报错而非静默截断）
	maxUploadFileParts      = 10000    // 单次上传最多允许的文件数
	maxUploadTotalParts     = 10064    // 单次上传最多允许的 multipart 总段数
)

// handleUpload 处理浏览器 multipart 上传：直接通过 MultipartReader 流式写入
// data/tmp/ 暂存目录（绝不经 ParseMultipartForm 溢出系统 %TEMP%，且内存 O(1)），
// 兼容任意字段顺序（先落临时名再按 paths 原子归位到嵌套目录），再经 UploadPaths 入队。
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apiMethodOK(w, r)
		return
	}
	// multipart 流式落盘期间豁免自动锁并刷新活跃时间，避免远端弱网大文件传一半被自动锁杀掉
	if s.st != nil {
		s.st.BeginUploadActivity()
		defer s.st.EndUploadActivity()
	}
	mr, err := r.MultipartReader()
	if err != nil {
		s.writeJSON(w, nil, fmt.Errorf("解析上传表单失败: %w", err))
		return
	}

	tmpBase, ok := paths.TempDir(true)
	if !ok {
		s.writeJSON(w, nil, fmt.Errorf("无法创建自管临时目录 %s（拒绝回退系统临时目录）", tmpBase))
		return
	}
	stageDir, err := os.MkdirTemp(tmpBase, appstate.StagedUploadDirPrefix)
	if err != nil {
		s.writeJSON(w, nil, fmt.Errorf("创建暂存目录失败: %w", err))
		return
	}
	// 原始分片先写进独立隐藏子目录，彻底避免业务文件名为 .cp-raw-N 时与后续条目冲突
	incomingDir := filepath.Join(stageDir, ".cp-incoming")
	if err := os.MkdirAll(incomingDir, 0o755); err != nil {
		_ = os.RemoveAll(stageDir)
		s.writeJSON(w, nil, fmt.Errorf("创建暂存收件目录失败: %w", err))
		return
	}
	enqueued := false
	defer func() {
		if !enqueued {
			_ = os.RemoveAll(stageDir)
		}
	}()

	type rawStaged struct {
		tmpPath  string
		filename string
	}
	var (
		remoteDir  string
		rawPaths   string
		staged     []rawStaged
		totalParts int
	)

	for {
		part, perr := mr.NextPart()
		if errors.Is(perr, io.EOF) {
			break
		}
		if perr != nil {
			s.writeJSON(w, nil, fmt.Errorf("读取上传流失败: %w", perr))
			return
		}
		totalParts++
		if totalParts > maxUploadTotalParts {
			_ = part.Close()
			s.writeJSON(w, nil, fmt.Errorf("单次上传段数超过上限（%d）", maxUploadFileParts))
			return
		}
		field := part.FormName()
		switch field {
		case "remoteDir":
			b, rerr := io.ReadAll(io.LimitReader(part, maxUploadRemoteDirBytes+1))
			_ = part.Close()
			if rerr != nil {
				s.writeJSON(w, nil, fmt.Errorf("读取目标目录失败: %w", rerr))
				return
			}
			if len(b) > maxUploadRemoteDirBytes {
				s.writeJSON(w, nil, fmt.Errorf("目标目录路径超过长度上限"))
				return
			}
			remoteDir = string(b)
		case "paths":
			b, rerr := io.ReadAll(io.LimitReader(part, maxUploadPathsBytes+1))
			_ = part.Close()
			if rerr != nil {
				s.writeJSON(w, nil, fmt.Errorf("读取路径清单失败: %w", rerr))
				return
			}
			if len(b) > maxUploadPathsBytes {
				s.writeJSON(w, nil, fmt.Errorf("上传路径清单超过大小上限"))
				return
			}
			rawPaths = string(b)
		case "files":
			if len(staged) >= maxUploadFileParts {
				_ = part.Close()
				s.writeJSON(w, nil, fmt.Errorf("单次上传文件数超过上限（%d）", maxUploadFileParts))
				return
			}
			tmpFile := filepath.Join(incomingDir, fmt.Sprintf("%d", len(staged)))
			dst, cerr := os.Create(tmpFile)
			if cerr != nil {
				_ = part.Close()
				s.writeJSON(w, nil, fmt.Errorf("创建暂存文件失败: %w", cerr))
				return
			}
			_, cpErr := io.Copy(dst, part)
			_ = part.Close()
			closeErr := dst.Close()
			if cpErr != nil {
				s.writeJSON(w, nil, fmt.Errorf("写入暂存文件失败: %w", cpErr))
				return
			}
			if closeErr != nil {
				s.writeJSON(w, nil, fmt.Errorf("关闭暂存文件失败: %w", closeErr))
				return
			}
			staged = append(staged, rawStaged{tmpPath: tmpFile, filename: part.FileName()})
		default:
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
		}
	}

	if len(staged) == 0 {
		s.writeJSON(w, nil, fmt.Errorf("未选择文件"))
		return
	}

	var rels []string
	if rawPaths != "" {
		if err := json.Unmarshal([]byte(rawPaths), &rels); err != nil {
			s.writeJSON(w, nil, fmt.Errorf("解析上传路径清单失败: %w", err))
			return
		}
	}

	// 将流式落盘的临时文件按清洗后的相对路径同卷 O(1) 归位，禁止同批次重名静默覆盖。
	seenRel := make(map[string]bool, len(staged))
	for i, st := range staged {
		rawRel := ""
		if i < len(rels) {
			rawRel = rels[i]
		}
		rel, rerr := resolveStageRel(rels, i, st.filename)
		if rerr != nil {
			s.writeJSON(w, nil, fmt.Errorf("上传路径非法 %q: %w", rawRel, rerr))
			return
		}
		// Windows NTFS 大小写不敏感：按小写归一化拦截 .cp-incoming 保留目录，防止覆盖收件文件
		key := strings.ToLower(rel)
		if key == ".cp-incoming" || strings.HasPrefix(key, ".cp-incoming/") {
			s.writeJSON(w, nil, fmt.Errorf("上传路径使用了保留目录名: %q", rel))
			return
		}
		if seenRel[key] {
			// 移动端相册多选常出现同名扁平文件（如多张 image.jpg）：对不含子目录段的扁平上传自动编号去重，
			// 避免整批拒收；带子目录路径的重复条目仍拒绝覆盖，防静默吞文件。
			if !strings.Contains(rel, "/") {
				ext := filepath.Ext(rel)
				stem := strings.TrimSuffix(rel, ext)
				for seq := 1; ; seq++ {
					cand := fmt.Sprintf("%s (%d)%s", stem, seq, ext)
					ck := strings.ToLower(cand)
					if !seenRel[ck] {
						rel = cand
						key = ck
						break
					}
				}
			} else {
				s.writeJSON(w, nil, fmt.Errorf("上传清单包含重复路径，已拒绝覆盖: %s", rel))
				return
			}
		}
		seenRel[key] = true
		dstPath := filepath.Join(stageDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			s.writeJSON(w, nil, fmt.Errorf("创建暂存子目录失败: %w", err))
			return
		}
		if err := os.Rename(st.tmpPath, dstPath); err != nil {
			s.writeJSON(w, nil, fmt.Errorf("归位暂存文件失败: %w", err))
			return
		}
	}
	// 移除空的临时收件目录，防止 UploadPaths 把它当空子目录上传
	_ = os.Remove(incomingDir)

	ids, err := s.st.UploadPathsWithIDs(r.Context(), []string{stageDir}, remoteDir)
	if err != nil {
		s.writeJSON(w, nil, bind.Wrap(err))
		return
	}
	enqueued = true
	if ids == nil {
		ids = []int64{}
	}
	s.writeJSON(w, map[string]any{"enqueued": len(staged), "taskIds": ids}, nil)
}

// resolveStageRel 得出第 i 个上传文件的暂存相对路径。
//
// 优先取 paths[i]（清洗后）；该下标不存在、或清洗后为空串（客户端没上报路径信息）
// 时退回 multipart 里的原始文件名，等价于平铺上传。文件名同样过 filepath.Base，
// 防止构造出带目录分隔符的文件名越出暂存根。
//
// 非法路径返回错误：调用方整体拒绝本次上传，不做「丢掉这段路径继续传」的降级，
// 否则用户会得到一棵缺目录的密库树却毫无提示。
// isWindowsReservedName 判断单段文件名是否命中 Windows DOS 保留设备名
// （如 CON/PRN/AUX/NUL/COM1-9/LPT1-9，含带扩展名或尾部空格/点的变体）。
func isWindowsReservedName(seg string) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(seg), " .")
	if trimmed == "" {
		return false
	}
	stem, _, _ := strings.Cut(trimmed, ".")
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	}
	return false
}

func resolveStageRel(rels []string, i int, filename string) (string, error) {
	rel := ""
	if i < len(rels) {
		cleaned, err := sanitizeUploadRel(rels[i])
		if err != nil {
			return "", err
		}
		rel = cleaned
	}
	if rel != "" {
		return rel, nil
	}
	if strings.ContainsRune(filename, 0) {
		return "", errors.New("文件名含 NUL")
	}
	base := filepath.Base(filepath.Clean(filename))
	if base == "." || base == ".." || base == string(filepath.Separator) || base == "" || strings.ContainsRune(base, ':') {
		return "", errors.New("无法从文件名推出可用名称")
	}
	if isWindowsReservedName(base) {
		return "", fmt.Errorf("文件名使用了 Windows 保留设备名: %q", base)
	}
	return base, nil
}

// sanitizeUploadRel 清洗浏览器上报的相对路径。
//
// 这是**不可信输入**：可能来自被篡改的客户端，可能含 `..`、绝对路径、盘符、
// NTFS 备用数据流冒号、NUL。任何一段非法都返回错误，由调用方整体拒绝本次上传——
// 宁可报错也不能静默丢掉目录结构（那正是 v38 前的老毛病）。
//
// 返回 POSIX 风格（/ 分隔）的相对路径；空串表示"无可用的路径信息"，调用方
// 按文件名平铺处理。
func sanitizeUploadRel(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("路径含 NUL")
	}
	// 统一分隔符后再判定，防止 Windows 风格反斜杠绕过检查
	p := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if p == "" {
		return "", nil
	}
	if strings.HasPrefix(p, "/") {
		return "", errors.New("路径为绝对路径")
	}
	// 禁止路径任意位置出现冒号（同时拦截 Windows 盘符 C:/... 与 NTFS ADS 如 file.txt:stream）
	if strings.ContainsRune(p, ':') {
		return "", errors.New("路径含非法冒号（盘符或 ADS 流）")
	}

	segs := make([]string, 0, 8)
	for _, seg := range strings.Split(p, "/") {
		switch seg {
		case "", ".":
			continue // 冗余段直接丢弃
		case "..":
			return "", errors.New("路径含上跳段 ..")
		}
		if isWindowsReservedName(seg) {
			return "", fmt.Errorf("路径含 Windows 保留设备名: %q", seg)
		}
		segs = append(segs, seg)
	}
	if len(segs) == 0 {
		return "", nil
	}
	clean := path.Clean(strings.Join(segs, "/"))
	// path.Clean 之后仍以 .. 开头说明构造异常，兜底再拦一次
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("路径清洗后仍为上跳路径")
	}
	return clean, nil
}

func (s *Server) writeJSON(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		wrapped := bind.Wrap(err)
		apiErr, ok := wrapped.(*bind.ApiError)
		if !ok {
			apiErr = &bind.ApiError{Code: "internal", Message: wrapped.Error()}
		}
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(apiErr)
		return
	}
	if v == nil {
		_, _ = w.Write([]byte(`{"ok":true}`))
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}
