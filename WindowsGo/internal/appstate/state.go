// Package appstate 是应用唯一有状态对象，取代参考实现的 AppController。
//
// 职责边界（见 docs/ARCHITECTURE.md 分层表）：
//   - 允许依赖 pkg/* 与 internal/*，禁止依赖绑定层 —— UI 事件一律
//     经注入的 Emit 函数出口（internal/web 的帧循环在装配时注入）；
//   - 连接 / 锁库 / 文件浏览 / 传输编排 / 同步 / 统计 / 自动锁全部收口于此，
//     internal/bind 各域只做薄适配，不写业务逻辑。
//
// 线程模型：所有公开方法并发安全（内部互斥锁）；PBKDF2 派生的秒级耗时
// 阶段在调用方 goroutine 内同步执行 —— 每个 HTTP 请求各占一条 goroutine，
// 不会冻结界面（参考实现 run_busy 的背景线程需求在 Go 侧天然消失）。
package appstate

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cache"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cryptox"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/session"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/settings"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/streaming"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/thumb"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/transfer"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/vault"
)

// 状态错误哨兵：绑定层据此映射错误码（见 internal/bind/apierr.go）。
var (
	// ErrLocked 需要连接才能执行的操作在未连接/已锁定状态被调用。
	ErrLocked = errors.New("密库已锁定，请先连接密库")
	// ErrBusy 需要独占的操作被并发重复触发（如同一轮统计/同步进行中）。
	ErrBusy = errors.New("上一轮操作尚未完成，请稍候")
	// ErrNoResume 没有可续传的未完成任务。
	ErrNoResume = errors.New("没有可续传的任务")
)

// Config 是 State 的装配依赖（main.go 提供；测试注入替身）。
type Config struct {
	Store *settings.Store
	Queue *transfer.Queue
	Log   *slog.Logger
	// BaiduCred 百度网盘凭证存储（DPAPI 加密落盘 data/baidu.json，装配层
	// 注入）；nil 时百度后端一律按「未授权」处理（storage.Build 语义）。
	BaiduCred *storage.BaiduCredStore
	// Emit 事件出口（nil 时静默丢弃），New 后可用 SetEmit 替换。
	// 名称与载荷见各文件中的 emitXxx 注释；10Hz 合帧由 bind/events
	// 决定发不发、何时发，本层只保证「状态变化即调用」。
	Emit func(name string, data any)
}

// retryCipherEntry 记录同会话上传任务失败后保留的已加密暂存容器与临时远端目标，
// 使自动重试或手动重试跳过重复加密并沿已传字节/分卷断点续传。
type retryCipherEntry struct {
	cipherPath string // data/tmp 下的加密容器临时路径
	tmpRemote  string // 覆盖上传使用的临时远端路径（空表示直传目标路径）
	srcSize    int64
	srcMtimeNS int64
}

// connState 一次成功连接的全部上下文（nil 表示未连接）。
type connState struct {
	sess      *session.Session
	backend   storage.Backend
	metaMu    sync.RWMutex
	meta      *cryptox.VaultMetadata
	vaultPath string // 子目录密库根前缀（"" = 后端根目录）
	label     string // 后端显示名（本地文件夹 / WebDAV / 百度网盘）
	addr      string // 后端地址/路径
	kind      string // local / webdav / baidu
	connected time.Time
	queueGen  uint64 // 连接绑定时对应的传输队列代际号，供原子入队防跨库污染

	// connCtx 绑定本次密库连接生命周期：锁库/切库立即取消，打断在飞的 ExportRemote / ThumbURL / MediaURL。
	connCtx    context.Context
	connCancel context.CancelFunc

	// dirMu/createdDirs 缓存本连接已建好的远端目录，支撑队列 worker 懒建树避免 60s HTTP 超时。
	dirMu       sync.Mutex
	createdDirs map[string]bool

	// retryMu/retryEnc 缓存同会话失败上传任务的已加密临时容器，供重试复用（锁库/清理时必删）。
	retryMu  sync.Mutex
	retryEnc map[int64]retryCipherEntry

	engine *vault.SyncEngine // 文件夹同步引擎（随连接创建）

	cache *thumb.Cache // 缩略图加密缓存（会话绑定，锁库时丢弃）

	// mediaCache 是大文件分块读缓存（<缓存根>/media/<scope>），装配失败
	// 时为 nil —— 读取链路自动退回直连远端，不影响功能。
	mediaCache *cache.Store

	proxy *streaming.Server // 流式解密代理（不监听端口，由 web 同源路由调用）

	// transfer 状态回调装配由 connect 完成：任务完成/失败时驱动
	// 续传记录持久化（见 worker.go 的回调接线）。
}

// getMeta 并发安全读取密库元信息快照（防与 RenameCurrentVault/RegenerateRecoveryCode 数据竞争）。
func (c *connState) getMeta() *cryptox.VaultMetadata {
	if c == nil {
		return nil
	}
	c.metaMu.RLock()
	defer c.metaMu.RUnlock()
	return c.meta
}

// setMeta 并发安全替换密库元信息快照。
func (c *connState) setMeta(m *cryptox.VaultMetadata) {
	if c == nil {
		return
	}
	c.metaMu.Lock()
	c.meta = m
	c.metaMu.Unlock()
}

// State 是应用唯一有状态对象。
type State struct {
	cfg Config

	// connOpMu 串行化 OpenVault / ConnectOtherVault / LockVault 的完整状态切换，
	// 防止并发连接把队列 Runner 与 s.conn 错配到不同密库并泄漏代理/缓存句柄。
	connOpMu sync.Mutex

	mu      sync.RWMutex
	conn    *connState // nil = 未连接
	lockSeq int64      // 每次显式锁库或切库清场递增，防止并发 PBKDF2 解锁在锁库后把连接装回

	// baiduCred 百度凭证存储（cfg.BaiduCred 拷贝，OpenVault/Bind 授权直用）
	baiduCred *storage.BaiduCredStore

	// emitFn 事件出口（cfg.Emit 的初始值；SetEmit 在装配期替换为
	// bind/events 的 Forward）。只在启动连接前设置，无并发窗口不加锁。
	emitFn func(name string, data any)

	// 续传横幅：连接时由 pending 记录探测，>0 表示可提供续传入口。
	resumeCount int

	// 云端占用统计（stats.go）：seq 竞态防护，最新一轮结果才回填；statsCancel 随锁库立即中止遍历。
	statsSeq      int64
	statsRunning  bool
	statsDone     bool // 最新一轮是否已产出结果
	statsTotal    int64
	statsFiles    int64
	statsFailed   bool
	statsFinished time.Time
	statsCancel   context.CancelFunc

	// 同步批次状态（sync.go）。syncSeq 用于隔离锁库/切库后旧协程回写。
	syncSeq    int64
	syncRun    syncState
	syncCancel context.CancelFunc // 在飞批次的取消句柄（锁库/重入时触发）

	// 自动锁（autolock.go）。activeUploads 跟踪在途浏览器 multipart 落盘上传，防止慢速上传中途被自动锁杀掉。
	autoLockMin   int
	lastActive    time.Time
	autoLockStop  chan struct{}
	activeUploads atomic.Int32

	// dirSeq 单调递增的目录变更序号：建目录/重命名/上传完成/删除完成/同步落库时递增，
	// 随 Snapshot 广播，驱动多端/多标签协同静默刷新目录列表与已展开目录树。
	dirSeq atomic.Uint64

	// 解锁防爆破限流器（authlimit.go）：控制并发 PBKDF2 槽位与连续输错退避。
	unlockLim *unlockLimiter
}

// New 构造应用状态。装配方保证 cfg.Store / cfg.Queue 非 nil。
func New(cfg Config) *State {
	s := &State{
		cfg:        cfg,
		emitFn:     cfg.Emit,
		baiduCred:  cfg.BaiduCred,
		lastActive: time.Now(),
		unlockLim:  newUnlockLimiter(),
	}
	// 装配队列终态回调（任务完成/失败 → 续传记录与横幅计数同步）
	s.bindTaskCallbacks()
	return s
}

// Log 返回日志器（供 bind 层复用同一实例）。
func (s *State) Log() *slog.Logger { return s.cfg.Log }

// Store 返回设置存储（bind 层读键值用）。
func (s *State) Store() *settings.Store { return s.cfg.Store }

// Queue 返回传输队列（bind 层经 appstate 方法间接使用，直接引用仅装配用）。
func (s *State) Queue() *transfer.Queue { return s.cfg.Queue }

// BaiduCreds 返回百度凭证存储（nil = 未装配，OpenVault kind=baidu 恒「未授权」）。
func (s *State) BaiduCreds() *storage.BaiduCredStore { return s.baiduCred }

// StreamProxy 返回当前连接的流式解密代理；未连接或代理未装配时返回 nil。
//
// web 层用它在同源路径 /s/ /t/ /d/ 上直接挂载代理处理器：媒体流量因此与
// 其余 API 走同一个监听端口、同一道鉴权闸门，本机与局域网行为一致。
func (s *State) StreamProxy() *streaming.Server {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.conn == nil {
		return nil
	}
	return s.conn.proxy
}

// ---------------------------------------------------------------------------
// 事件出口
// ---------------------------------------------------------------------------

// emit 转发事件；nil 出口静默丢弃（测试可不注入）。
func (s *State) emit(name string, data any) {
	if s.emitFn != nil {
		s.emitFn(name, data)
	}
}

// SetEmit 装配期替换事件出口。State 先于 OnStartup 构造（当时合帧器
// 尚未创建），startup 里 NewEvents 后经此注入 Forward；测试也能注入
// 收集器替代 cfg.Emit。调用需先于任何连接（无并发窗口，不加锁）。
func (s *State) SetEmit(fn func(name string, data any)) {
	s.emitFn = fn
}

// 事件名常量：bind/events 原样转发给前端（前缀 st 区分瞬时事件与帧）。
const (
	// EventOpProgress 向导/恢复码等长操作的阶段进度文案（低频，直发）。
	EventOpProgress = "st:op-progress"
	// EventLocked 自动锁/手动锁触发后广播（前端立即回引导态）。
	EventLocked = "st:locked"
)

// ---------------------------------------------------------------------------
// 状态快照（事件帧与一次性查询共用）
// ---------------------------------------------------------------------------

// TaskView 是传输任务的前端视图（ID 为队列内稳定标识）。
type TaskView struct {
	ID          int64   `json:"id"`
	DisplayName string  `json:"name"`
	Direction   string  `json:"direction"`
	State       string  `json:"state"`
	Progress    float64 `json:"progress"`
	TotalBytes  int64   `json:"totalBytes"`
	DoneBytes   int64   `json:"doneBytes"`
	// DoneItems/TotalItems 仅删除任务有意义（条目口径）；传输任务恒为 0。
	DoneItems  int    `json:"doneItems"`
	TotalItems int    `json:"totalItems"`
	ErrorMsg   string `json:"errorMsg"`
	RemotePath string `json:"remote"`
	RemoteDir  string `json:"remoteDir"` // 上传任务的目标父目录 remote；删除任务=被删条目的父目录
	LocalPath  string `json:"local"`
}

// Snapshot 是前端订阅的全局状态帧（10Hz 合帧器每帧取一次）。
type Snapshot struct {
	Connected    bool   `json:"connected"`
	VaultName    string `json:"vaultName"`
	VaultPath    string `json:"vaultPath"`
	Backend      string `json:"backend"` // 显示名
	BackendID    string `json:"backendId"`
	FilenameEnc  bool   `json:"filenameEnc"`
	HasRecovery  bool   `json:"hasRecovery"`
	ConnectedSec int64  `json:"connectedSec"`
	ResumeCount  int    `json:"resumeCount"`
	AutoLockMin  int    `json:"autoLockMin"`

	TransferActive bool  `json:"transferActive"`
	TransferDone   int64 `json:"transferDone"`
	TransferTotal  int64 `json:"transferTotal"`
	TransferTasks  int   `json:"transferTasks"`

	Sync SyncStatus `json:"sync"`

	StatsDone   bool   `json:"statsDone"`
	StatsTotal  int64  `json:"statsTotal"`
	StatsFiles  int64  `json:"statsFiles"`
	StatsFailed bool   `json:"statsFailed"`
	DirSeq      uint64 `json:"dirSeq"` // 目录变更单调序号（多端协同刷新信号）
}

// bumpDirSeq 递增目录变更序号，驱动前端多端协同刷新目录列表与目录树。
func (s *State) bumpDirSeq() {
	s.dirSeq.Add(1)
}

// Snapshot 取当前全局状态（轻量拼接，10Hz 调用无压力）。
func (s *State) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	syncSnap := s.syncRun
	if syncSnap.Errors == nil {
		// 保证 JSON 序列化为 [] 而非 null，与前端 SyncStatus.errors: string[] 契约一致
		syncSnap.Errors = []string{}
	}
	snap := Snapshot{
		ResumeCount: s.resumeCount,
		AutoLockMin: s.autoLockMin,
		Sync:        syncSnap,
		StatsDone:   s.statsDone,
		StatsTotal:  s.statsTotal,
		StatsFiles:  s.statsFiles,
		StatsFailed: s.statsFailed,
		DirSeq:      s.dirSeq.Load(),
	}
	if c := s.conn; c != nil {
		meta := c.getMeta()
		snap.Connected = true
		snap.VaultName = vaultDisplayName(meta)
		snap.VaultPath = c.vaultPath
		snap.Backend = c.label
		snap.BackendID = c.addr
		if meta != nil {
			snap.FilenameEnc = meta.FilenameEnc
			snap.HasRecovery = meta.HasRecovery
		}
		snap.ConnectedSec = int64(time.Since(c.connected).Seconds())
	}
	// 活动态**不能**被字节总数门禁（此前 `total > 0` 是唯一入口）：删除任务的
	// TotalBytes 恒为 0，只要队列里全是删除任务，聚合就是 (0,0)，一旦用它做
	// 开关，删除期间 TransferTasks 恒为 0 ⇒ 侧栏角标消失、底部传输栏不出现，
	// 正好把用户最想看到的「正在删除」藏起来。
	done, total := s.cfg.Queue.Aggregate()
	unfinished := len(s.cfg.Queue.UnfinishedTasks())
	// 活动态仅以未终结任务数为准，避免失败/取消任务残留导致 TransferActive 永久卡死
	snap.TransferActive = unfinished > 0
	snap.TransferTasks = unfinished
	if total > 0 {
		snap.TransferDone = done
		snap.TransferTotal = total
	}
	return snap
}

// vaultDisplayName 密库展示名：自定义名称优先，空则回退 vault_id 截短
// （对照 app.py _vault_display_name）。
func vaultDisplayName(meta *cryptox.VaultMetadata) string {
	if meta == nil {
		return ""
	}
	if name := strings.TrimSpace(meta.Name); name != "" {
		return name
	}
	// vault_id 为 16 字节 UUID，展示前 8 个 hex + 省略号
	id := meta.VaultID
	if len(id) > 4 {
		return hexPrefix(id) + "…"
	}
	return ""
}

// ---------------------------------------------------------------------------
// 连接态访问器
// ---------------------------------------------------------------------------

// currentLockSeq 返回当前锁库/切库代次（长耗时 PBKDF2 派生前采样，装配前比对）。
func (s *State) currentLockSeq() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lockSeq
}

// Connected 是否已连接密库。
func (s *State) Connected() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.conn != nil
}

// BackendKindAndAddr 返回当前已连接密库的后端类型（local/webdav/baidu）与地址，未连接返回空串。
func (s *State) BackendKindAndAddr() (kind, addr string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if c := s.conn; c != nil {
		return c.kind, c.addr
	}
	return "", ""
}

// Meta 返回当前密库元信息（未连接返回 nil；只读共享，勿修改）。
func (s *State) Meta() *cryptox.VaultMetadata {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if c := s.conn; c != nil {
		return c.getMeta()
	}
	return nil
}

// requireConn 取当前连接；未连接返回 ErrLocked。
func (s *State) requireConn() (*connState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.conn == nil {
		return nil, ErrLocked
	}
	return s.conn, nil
}

// contextWithTimeout 网络操作统一超时（后端无响应不悬挂 UI 操作）。
func contextWithTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, d)
}

// mergeConnCtx 合并调用方 ctx 与密库会话级 connCtx：任意一方取消（如锁库、进程退出或客户端断连）
// 都会立即中断操作，防止 ExportRemote / ThumbURL / MediaURL 在锁库后继续运行。
func mergeConnCtx(parent context.Context, conn *connState) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if conn != nil && conn.connCtx != nil {
		stop := context.AfterFunc(conn.connCtx, cancel)
		return ctx, func() {
			stop()
			cancel()
		}
	}
	return ctx, cancel
}

func hexPrefix(b []byte) string {
	const hexd = "0123456789abcdef"
	out := make([]byte, 8)
	for i := 0; i < 4 && i < len(b); i++ {
		out[2*i] = hexd[b[i]>>4]
		out[2*i+1] = hexd[b[i]&0x0f]
	}
	return string(out)
}
