package appstate

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cryptox"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/session"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/settings"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/streaming"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/thumb"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/transfer"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/vault"
)

// 网络操作超时：绑定调用运行在后台 goroutine，后端僵死不能悬挂无限久。
const opTimeout = 60 * time.Second

// OpenRequest 是密库向导 / 快速连接 / 连接其他密库的统一入参。
//
// Kind=local 用 LocalDir；kind=webdav 用 URL/User/Pass；kind=baidu 无独立
// 参数——后端由 data/baidu.json 授权凭证定位（storage.Build 读凭证，未授权
// 返回 IsBaiduUnauthorized，上层引导先去向导完成授权）。
type OpenRequest struct {
	Kind           string `json:"kind"`
	LocalDir       string `json:"localDir"`
	URL            string `json:"url"`
	User           string `json:"user"`
	Pass           string `json:"pass"`
	MasterPassword string `json:"masterPassword"`
	// RecoveryCode 连接模式可空：忘记主密码时凭恢复码开库（向导页可见）
	RecoveryCode string `json:"recoveryCode"`
	FilenameEnc  bool   `json:"filenameEnc"`
	VaultName    string `json:"vaultName"`
	VaultPath    string `json:"vaultPath"` // 子目录密库位置（"" = 根）
	Create       bool   `json:"create"`
}

// OpenVaultResult 打开/新建结果。
type OpenVaultResult struct {
	// Code 新建成功时的恢复码（仅展示一次，不落盘）；连接成功为空。
	Code string `json:"code"`
}

// OpenVault 新建或连接密库并装载为当前连接（同步阻塞，绑定 goroutine 中执行）。
//
// 编排（对照 app.py 向导回调链）：防爆破限流 → 构造后端 → 建/开库（PBKDF2 秒级派生，
// 阶段文案经 progress 回调发事件）→ 换入新连接 → 记住最近记录 → 续传探测。
// 已处于连接态时先锁旧连接，保证任意时刻至多一个连接上下文。
//
// 进度约定：本文件只发 EventOpProgress 阶段文案；busy 复位收口在前端
// store.ts（调用方 finally endOp + 快照 connected 兜底），不补发终态事件。
func (s *State) OpenVault(ctx context.Context, req OpenRequest) (OpenVaultResult, error) {
	if s.unlockLim != nil {
		// 建库同样消耗 2×200000 轮 PBKDF2，统一受并发槽限流防 CPU DoS；仅开库校验受失败退避约束
		var (
			release func()
			lerr    error
		)
		if req.Create {
			release, lerr = s.unlockLim.acquireSlot(ctx)
		} else {
			release, lerr = s.unlockLim.acquire(ctx)
		}
		if lerr != nil {
			return OpenVaultResult{}, lerr
		}
		defer release()
	}
	// 在长耗时 PBKDF2/后端往返前采样锁库代次；期间若发生 LockVault 或其它切库则中止装配
	startLockSeq := s.currentLockSeq()

	prog := func(msg string) { s.emit(EventOpProgress, msg) }
	prog("正在连接存储位置…")

	backend, err := storage.Build(storage.Params{
		Kind:       req.Kind,
		LocalDir:   req.LocalDir,
		WebDAVURL:  req.URL,
		WebDAVUser: req.User,
		WebDAVPass: req.Pass,
		// 百度凭证存储随 State 装配（data/baidu.json，DPAPI 加密）；
		// nil 时 Build 报「未授权」，向导应引导先完成授权。
		BaiduStore: s.baiduCred,
	})
	if err != nil {
		return OpenVaultResult{}, err
	}

	// 云端分卷：超过分卷尺寸的文件在远端拆成 <名>.cpenc.part-1…N 多个对象，
	// 由装饰器把分卷折叠回「一个逻辑文件」的语义。挂在这一层之后，加密管线、
	// 流式代理、目录列表、下载/删除/改名全都不需要知道分卷的存在。
	backend = storage.NewParted(backend, int64(s.chunkBytes()))

	// 真实网络往返都要兜超时：backend 实现接受 ctx，统一截断。
	vaultPath, err := cleanSubPath(req.VaultPath)
	if err != nil {
		return OpenVaultResult{}, fmt.Errorf("密库路径非法: %w", err)
	}
	req.VaultPath = vaultPath

	opCtx, cancel := contextWithTimeout(ctx, opTimeout)
	defer cancel()

	mgr := vault.NewManager(backend)
	var (
		meta           *cryptox.VaultMetadata
		code           string
		masterPassword = req.MasterPassword
	)
	if req.Create {
		prog("正在生成密库（恢复码，密钥派生约需数秒）…")
		var err error
		meta, code, err = mgr.CreateWithRecovery(
			opCtx, req.MasterPassword, req.FilenameEnc,
			strings.TrimSpace(req.VaultName), req.VaultPath, prog,
		)
		if err != nil {
			return OpenVaultResult{}, err
		}
	} else if recovery := strings.TrimSpace(req.RecoveryCode); recovery != "" {
		// 忘记主密码：凭恢复码开库（还原的主密码仅驻内存，不落盘/不回传）
		prog("正在凭恢复码开库（约需数秒）…")
		var err error
		meta, masterPassword, err = mgr.OpenWithRecovery(opCtx, recovery, req.VaultPath, prog)
		if s.unlockLim != nil {
			s.unlockLim.record(err, isVaultAuthErr)
		}
		if err != nil {
			return OpenVaultResult{}, err
		}
	} else {
		prog("正在校验主密码（密钥派生约需数秒）…")
		var err error
		meta, err = mgr.Open(opCtx, req.MasterPassword, req.VaultPath, prog)
		if s.unlockLim != nil {
			s.unlockLim.record(err, isVaultAuthErr)
		}
		if err != nil {
			return OpenVaultResult{}, err
		}
	}

	sess := session.New(masterPassword)
	label, addr, kind := storage.Describe(backend)
	conn := &connState{
		sess:      sess,
		backend:   backend,
		meta:      meta,
		vaultPath: trimSlash(req.VaultPath),
		label:     label,
		addr:      addr,
		kind:      kind,
		connected: time.Now(),
	}
	if err := s.applyConnection(conn, startLockSeq, nil); err != nil {
		sess.Close()
		return OpenVaultResult{}, err
	}
	s.rememberCurrentVault(conn, req.User)
	// 不补发「连接成功」：前端以快照 connected + 调用方 finally 收尾（见本文件顶部约定）
	return OpenVaultResult{Code: code}, nil
}

// applyConnection 装载连接上下文：在 connOpMu 保护下先校验锁库代次与前驱连接未变化，
// 再锁旧连接、装配队列/代理/缓存/同步引擎，最后探测续传记录。返回错误时连接不生效。
func (s *State) applyConnection(conn *connState, expectedLockSeq int64, expectedPrev *connState) error {
	s.connOpMu.Lock()
	defer s.connOpMu.Unlock()

	s.mu.RLock()
	curSeq := s.lockSeq
	curConn := s.conn
	s.mu.RUnlock()
	if curSeq != expectedLockSeq {
		return ErrLocked
	}
	if expectedPrev != nil && curConn != expectedPrev {
		return ErrLocked
	}

	// 切库清场不广播 st:locked：仅静默清理旧连接资源，避免前端收到异步锁库事件把刚切入新库的界面强踢回密库页
	s.lockVaultLocked(false)

	conn.connCtx, conn.connCancel = context.WithCancel(context.Background())
	conn.createdDirs = make(map[string]bool)
	conn.retryEnc = make(map[int64]retryCipherEntry)

	meta := conn.getMeta()
	// 传输队列绑定：注入密库元信息盐，上传加密复用命中密钥缓存，并记录队列代际号供原子入队校验
	s.cfg.Queue.Bind(conn.sess, conn.backend, meta.Salt)
	conn.queueGen = s.cfg.Queue.Gen()
	// Runner 必须走 SetRunner（queue 锁内赋值）：applyConnection 与调度
	// goroutine 并发执行，直接写字段即数据竞争；SetRunner 在锁内写入
	// 并 kick，竞争窗口不再存在。
	s.cfg.Queue.SetRunner(s.makeRunner(conn))
	s.applyTransferPrefsLocked()

	// 大文件分块读缓存：必须先于代理装配 —— 代理构造后立刻 startProxy，
	// 缓存句柄要一并注入。装配失败返回 nil，读取链路自动退回直连远端。
	conn.mediaCache = s.openMediaCache(conn)

	// 流式解密代理：127.0.0.1 动态端口，仅本机可访问。
	// 启动失败只记日志不阻断连接（视频播放降级为导出后用系统播放器）。
	if err := s.startProxy(conn); err != nil {
		s.cfg.Log.Warn("流式代理启动失败", "err", err)
	}

	// 缩略图缓存：按密库作用域隔离目录，防止多密库同名路径在 thumbs/ 下互相碰撞。
	dir := s.thumbCacheDirFor(conn)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.cfg.Log.Warn("缩略图缓存目录不可用", "err", err)
	}
	conn.cache = thumb.NewCache(conn.sess, dir)
	conn.engine = vault.NewSyncEngine(
		conn.sess, conn.backend, conn.vaultPath,
		meta.FilenameEnc, meta.Salt,
	)

	s.mu.Lock()
	s.conn = conn
	s.resumeCount = len(s.matchingPendingRecordsLocked(conn))
	s.mu.Unlock()

	// 按当前设置同步缩略图磁盘配额与分块上限
	s.ApplyCachePrefs()

	// 自动锁按设置重启：applyConnection 只做装配，锁库 Lock() 会 stop 心跳，
	// 此处按用户保存的档位重新武装（新连接重新计时，>0 才启动）
	s.ApplyAutoLockIndex(s.cfg.Store.Int(settings.KeyAutoLockIndex, 0))

	s.cfg.Log.Info("密库已连接",
		"backend", conn.kind, "vaultPath", conn.vaultPath,
		"filenameEnc", meta.FilenameEnc)
	return nil
}

// startProxy 装配流式解密代理（不监听端口）。
//
// 分块读缓存经 SetChunkCache 注入（nil 表示不启用，代理退化为直连远端）。
//
// 代理不再自己起监听：媒体/缩略图/下载统一由 web 的同源路由
// （/s/ /t/ /d/）直接调用 conn.proxy.Handler()，经 State.StreamProxy
// 暴露给 web 层。好处有二：
//  1. 远端浏览器不会拿到 127.0.0.1 的绝对地址（局域网档的关键前提）；
//  2. 令牌与解密能力不落在额外端口上，与其余 API 共用同一道鉴权闸门。
func (s *State) startProxy(conn *connState) error {
	proxy := streaming.NewServer(conn.sess, conn.backend)
	proxy.SetChunkCache(conn.mediaCache)
	conn.proxy = proxy
	return nil
}

// rememberCurrentVault 把成功连接写入最近密库记录（仅连接参数，密码不落盘）。
// 对照 app.py _remember_current_vault。
func (s *State) rememberCurrentVault(conn *connState, webdavUser string) {
	rec := map[string]any{
		"backend_type": conn.kind,
		"label":        conn.label,
		"path":         conn.addr,
		"vault_name":   vaultDisplayName(conn.getMeta()),
		"vault_path":   conn.vaultPath,
	}
	if conn.kind == "webdav" {
		rec["webdav_user"] = webdavUser // 仅账号；密码绝不落盘
	}
	s.cfg.Store.RememberVault(rec)
	s.cfg.Store.Sync()
}

// LockVault 锁定密库：清会话与后端引用，中断传输，重置界面所需状态。
// 对照 app.py _lock_vault。幂等（未连接时为空操作）。
// 命名避开 Lock：State 同时持有 mu，业务方法叫 Lock 极易与
// sync.Mutex 惯用名混淆（误读为单纯取锁）。
func (s *State) LockVault() {
	s.connOpMu.Lock()
	defer s.connOpMu.Unlock()
	s.lockVaultLocked(true)
}

// lockVaultLocked 在持有 connOpMu 的前提下执行完整锁库清场。
// emitEvent=true 表示显式/自动锁库并广播 st:locked；false 表示切库前静默清场。
func (s *State) lockVaultLocked(emitEvent bool) {
	s.mu.Lock()
	conn := s.conn
	s.conn = nil
	s.lockSeq++ // 即使未连接也递增代次，使并发 PBKDF2 中的解锁请求在装配前感知锁库
	// 统计全量复位（作废在飞结果 + 中断在飞遍历 + 清掉旧数字，切库不带上一库的占用）
	s.statsSeq++
	if s.statsCancel != nil {
		s.statsCancel()
		s.statsCancel = nil
	}
	s.statsRunning = false
	s.statsDone = false
	s.statsTotal = 0
	s.statsFiles = 0
	s.statsFailed = false
	s.syncSeq++
	s.syncRun = syncState{} // 同步状态复位
	if s.syncCancel != nil {
		s.syncCancel() // 中断在飞同步批次（goroutine 内部检查 ctx 与 syncSeq）
		s.syncCancel = nil
	}
	s.autoLockMin = 0
	s.resumeCount = 0
	s.mu.Unlock()

	// 停止自动锁心跳
	s.stopAutoLock()

	if conn == nil {
		return
	}

	// 顺序红线：
	//  1. 立即取消会话级 connCtx（打断 ExportRemote / ThumbURL / MediaURL 等在途操作）；
	//  2. 先按明确归属 conn 持久化未完成及失败可续传任务（续传记录）；
	//  3. 记录全部暂存上传路径后调用 Queue.ClearAndWait 等待在飞 worker 退出释放句柄；
	//  4. 清理失败重试加密容器与暂存上传明文文件，防泄漏。
	if conn.connCancel != nil {
		conn.connCancel()
	}
	s.persistPendingFor(conn)
	var stagedPaths []string
	for _, t := range s.cfg.Queue.AllTasks() {
		if t.Direction == transfer.DirUpload {
			stagedPaths = append(stagedPaths, t.LocalPath)
		}
	}
	s.cfg.Queue.ClearAndWait(1500 * time.Millisecond)
	conn.clearAllRetryEnc()
	for _, p := range stagedPaths {
		reapStagedUpload(p)
	}

	if conn.proxy != nil {
		_ = conn.proxy.Close()
	}
	if conn.cache != nil {
		conn.cache.Close() // 清零内存中的缩略图派生密钥
	}
	if conn.mediaCache != nil {
		// 落盘元信息后再丢弃：已下载的块在下次连接时继续可用
		_ = conn.mediaCache.Close()
	}
	conn.sess.Close() // 清零主密码与派生密钥

	s.cfg.Log.Info("密库已锁定")
	if emitEvent {
		s.emit(EventLocked, nil)
	}
}

// ---------------------------------------------------------------------------
// 最近密库记录（引导页/密库信息页）
// ---------------------------------------------------------------------------

// RecentVaults 返回最近密库记录列表（最新在前）。
func (s *State) RecentVaults() []map[string]any {
	return s.cfg.Store.JSONList(settings.KeyRecentVaults)
}

// ForgetRecent 移除一条最近密库记录（仅删记录，不影响云端数据）。
func (s *State) ForgetRecent(key string) error {
	s.cfg.Store.ForgetVault(key)
	return s.cfg.Store.Sync()
}

// ListOtherVaults 扫描当前后端上除已连接密库外的其它密库位置。
// 对照 app.py _update_vault_info_page 的 other vaults 段。
func (s *State) ListOtherVaults(ctx context.Context) ([]string, error) {
	conn, err := s.requireConn()
	if err != nil {
		return nil, err
	}
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, opTimeout)
	defer cancel()
	vaults, err := vault.NewManager(conn.backend).ListVaults(opCtx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(vaults))
	for _, v := range vaults {
		if v.Path != conn.vaultPath {
			out = append(out, v.Path) // "" = 根目录密库
		}
	}
	return out, nil
}

// ConnectOtherVault 连接当前后端上的另一个密库（复用后端，仅需目标库主密码）。
// 对照 app.py _on_connect_other_vault。
func (s *State) ConnectOtherVault(ctx context.Context, vaultPath, masterPassword string) error {
	if s.unlockLim != nil {
		release, lerr := s.unlockLim.acquire(ctx)
		if lerr != nil {
			return lerr
		}
		defer release()
	}
	vaultPath, verr := cleanSubPath(vaultPath)
	if verr != nil {
		return fmt.Errorf("密库路径非法: %w", verr)
	}
	conn, err := s.requireConn()
	if err != nil {
		return err
	}
	startLockSeq := s.currentLockSeq()
	backend := conn.backend
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, opTimeout)
	defer cancel()

	mgr := vault.NewManager(backend)
	meta, err := mgr.Open(opCtx, masterPassword, vaultPath, func(msg string) {
		s.emit(EventOpProgress, msg)
	})
	if s.unlockLim != nil {
		s.unlockLim.record(err, isVaultAuthErr)
	}
	if err != nil {
		return err
	}
	sess := session.New(masterPassword)
	label, addr, kind := storage.Describe(backend)
	newConn := &connState{
		sess: sess, backend: backend, meta: meta,
		vaultPath: trimSlash(vaultPath), label: label, addr: addr,
		kind: kind, connected: time.Now(),
	}
	if err := s.applyConnection(newConn, startLockSeq, conn); err != nil {
		sess.Close()
		return err
	}
	// 复用既有记录的账号字段补记
	user := s.webdavUserOf(backend)
	s.rememberCurrentVault(newConn, user)
	return nil
}

// webdavUserOf 从最近记录取与当前地址精确匹配的 WebDAV 账号（改连其他密库时保留账号栏位）。
func (s *State) webdavUserOf(backend storage.Backend) string {
	_, addr, kind := storage.Describe(backend)
	if kind != "webdav" {
		return ""
	}
	for _, r := range s.RecentVaults() {
		if bt, _ := r["backend_type"].(string); bt != "webdav" {
			continue
		}
		if p, _ := r["path"].(string); p != addr {
			continue
		}
		if str, _ := r["webdav_user"].(string); str != "" {
			return str
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// 续传记录
// ---------------------------------------------------------------------------

// pendingRecords 读未完成传输记录（锁内调用方保证不并发）。
func (s *State) pendingRecords() []map[string]any {
	return s.cfg.Store.JSONList(settings.KeyPendingTransfers)
}

// vaultScopeKey 返回密库唯一归属标识（后端类型 + 地址 + 密库路径 + VaultID），
// 用于隔离续传记录，防止切换密库后把 A 库的未完成任务误续传到 B 库。
func vaultScopeKey(conn *connState) string {
	meta := conn.getMeta()
	if conn == nil || meta == nil {
		return ""
	}
	return conn.kind + "|" + conn.addr + "|" + conn.vaultPath + "|" + hex.EncodeToString(meta.VaultID)
}

// matchingPendingRecordsLocked 筛选归属于 conn 的续传记录（兼容无 vault_scope 的旧记录）。
func (s *State) matchingPendingRecordsLocked(conn *connState) []map[string]any {
	all := s.pendingRecords()
	if conn == nil {
		return nil
	}
	scope := vaultScopeKey(conn)
	out := make([]map[string]any, 0, len(all))
	for _, rec := range all {
		rs := strOf(rec["vault_scope"])
		if rs == "" || rs == scope {
			out = append(out, rec)
		}
	}
	return out
}

// persistPending 把当前连接队列中的未完成任务快照落盘为续传记录。
func (s *State) persistPending() {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	s.persistPendingFor(conn)
}

// persistPendingFor 把队列未完成任务快照按归属密库落盘（锁库时 conn 已从 s.conn 摘出，
// 故显式传 conn 以保留 vault_scope 归属并执行 Store.Sync 确保重启不丢）。
// 持锁后核验 Queue.Gen() == conn.queueGen：若期间已锁库清场或切入新库，绝不覆盖旧库记录
// 或把新库在途任务打上旧库 vault_scope。
func (s *State) persistPendingFor(conn *connState) {
	if conn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Queue.Gen() != conn.queueGen {
		return
	}

	scope := vaultScopeKey(conn)
	if scope == "" {
		return
	}
	// 保留其他密库的续传记录，仅替换当前密库的未完成条目
	var records []map[string]any
	for _, rec := range s.pendingRecords() {
		rs := strOf(rec["vault_scope"])
		if rs != "" && rs != scope {
			records = append(records, rec)
		}
	}
	// 持久化 waiting / running / failed 的本机可续传任务（排除删除与即将回收的浏览器暂存文件），
	// 确保弱网失败任务锁库重启后仍保留续传入口，直至显式清空或上传成功。
	for _, t := range s.cfg.Queue.ResumableTasks() {
		if transfer.IsDirDelete(t.Direction) {
			continue
		}
		// 浏览器拖拽暂存文件在锁库时会被立刻清理，不能写进续传记录（否则重连必报文件不存在）
		if t.Direction == transfer.DirUpload && isStagedUploadPath(t.LocalPath) {
			continue
		}
		records = append(records, map[string]any{
			"local":       t.LocalPath,
			"remote":      t.RemotePath,
			"remote_dir":  t.RemoteDir,
			"name":        t.DisplayName,
			"direction":   t.Direction,
			"vault_scope": scope,
		})
	}
	s.cfg.Store.SetJSONList(settings.KeyPendingTransfers, records)
	_ = s.cfg.Store.Sync()
}

// ResumePending 把上次会话遗留的当前密库续传记录重建为任务重新入队（横幅按钮）。
func (s *State) ResumePending() (int, error) {
	s.mu.RLock()
	conn := s.conn
	if conn == nil {
		s.mu.RUnlock()
		return 0, ErrLocked
	}
	scope := vaultScopeKey(conn)
	all := s.pendingRecords()
	s.mu.RUnlock()

	var records []map[string]any
	for _, rec := range all {
		rs := strOf(rec["vault_scope"])
		if rs == "" || rs == scope {
			records = append(records, rec)
		}
	}
	if len(records) == 0 {
		return 0, ErrNoResume
	}

	var tasks []*transfer.Task
	for _, rec := range records {
		local := strOf(rec["local"])
		remote := strOf(rec["remote"])
		if local == "" || remote == "" {
			continue
		}
		direction := strOf(rec["direction"])
		if direction == "" {
			direction = transfer.DirUpload
		}
		if transfer.IsDirDelete(direction) {
			continue
		}
		var size int64
		if direction == transfer.DirUpload {
			st, err := os.Stat(local)
			if err != nil || !st.Mode().IsRegular() {
				continue // 本地源文件已不存在，无法续传（静默跳过）
			}
			size = st.Size()
		}
		name := strOf(rec["name"])
		if name == "" {
			name = filepath.Base(local)
		}
		task := transfer.NewTask(local, remote, direction)
		task.DisplayName = name
		task.RemoteDir = strOf(rec["remote_dir"])
		task.TotalBytes = size
		tasks = append(tasks, task)
	}

	// 先入队成功，再清零本次会话的恢复横幅计数（防止横幅常驻导致重复点击翻倍入队）；
	// 若并发锁库导致入队失败，绝不提前清空落盘续传记录。
	if len(tasks) > 0 {
		if err := s.enqueueTasks(conn, tasks); err != nil {
			return 0, err
		}
		s.mu.Lock()
		if s.conn == conn {
			s.resumeCount = 0
		}
		s.mu.Unlock()
		return len(tasks), nil
	}

	// 全部本地源文件均已失效：在持锁确认连接未变后清理当前密库的陈旧记录，保留其他密库记录
	s.mu.Lock()
	if s.conn != conn {
		s.mu.Unlock()
		return 0, ErrLocked
	}
	var others []map[string]any
	for _, rec := range s.pendingRecords() {
		rs := strOf(rec["vault_scope"])
		if rs != "" && rs != scope {
			others = append(others, rec)
		}
	}
	s.cfg.Store.SetJSONList(settings.KeyPendingTransfers, others)
	_ = s.cfg.Store.Sync()
	s.resumeCount = 0
	s.mu.Unlock()
	return 0, nil
}

// strOf map 值安全取字符串（数字/缺失一律空串，对齐 Python rec.get 语义）。
func strOf(v any) string {
	if str, ok := v.(string); ok {
		return str
	}
	return ""
}

// trimSlash 去除首尾斜杠（路径归一，Python strip("/") 对等）。
func trimSlash(p string) string {
	for len(p) > 0 && (p[0] == '/' || p[0] == '\\') {
		p = p[1:]
	}
	for len(p) > 0 && (p[len(p)-1] == '/' || p[len(p)-1] == '\\') {
		p = p[:len(p)-1]
	}
	return p
}

// ---------------------------------------------------------------------------
// 传输偏好下发（设置页保存后调用）
// ---------------------------------------------------------------------------

// chunkBytesByIndex 分卷尺寸档位索引 → 字节（对照 settings 键注释）。
//
// v1.02 起这一档同时是**云端分卷尺寸**：超过它的文件在远端拆成
// <名>.cpenc.part-1…N 多个对象。因此档位整体上移到 4/16/64/256 MB ——
// 老的 256KB/4MB 档对大文件意味着几千上万个对象（一次列目录就要几百 KB
// 报文），既拖慢列表也把网盘目录撑爆。小文件（≤ 档位）仍是一个对象。
var chunkBytesByIndex = [...]int{4 << 20, 16 << 20, 64 << 20, 256 << 20}

// DefaultChunkIndex 是未设置时的默认档（64 MB）。
const DefaultChunkIndex = 2

// chunkBytes 取生效的分卷尺寸（字节）。越界/未设置时回默认档。
func (s *State) chunkBytes() int {
	idx := s.cfg.Store.Int(settings.KeyChunkIndex, DefaultChunkIndex)
	if idx < 0 || idx >= len(chunkBytesByIndex) {
		idx = DefaultChunkIndex
	}
	return chunkBytesByIndex[idx]
}

// ApplyTransferPrefs 把设置里的传输参数下发到队列：分块大小、单任务
// 加密核数、并发任务数。设置页保存后由绑定层调用（连接态外调用无害，
// 队列常驻）。
func (s *State) ApplyTransferPrefs() {
	s.applyTransferPrefsLocked()
	s.applyPartSize()
}

// applyTransferPrefsLocked 实现见上；连接装配内部也调用一次。
func (s *State) applyTransferPrefsLocked() {
	store := s.cfg.Store
	q := s.cfg.Queue

	// 加密核数：0/未设置时按 CPU 数，上限 8（避免小核数机器过载）
	workers := store.Int(settings.KeyMaxCores, 0)
	if workers <= 0 {
		workers = runtime.NumCPU()
	}
	if workers > 8 {
		workers = 8
	}
	q.SetTransferOptions(s.chunkBytes(), workers)
	q.SetMaxConcurrent(store.Int(settings.KeyConcurrent, 2))
}

// applyPartSize 把当前档位同步给分卷装饰器（仅影响后续写入）。
//
// 必须与队列的分块尺寸同源：Parted 用「分块尺寸」当分卷尺寸，
// 两边不一致会让设置页显示的数字与实际落盘的分卷大小对不上。
func (s *State) applyPartSize() {
	s.mu.RLock()
	conn := s.conn
	s.mu.RUnlock()
	if conn == nil {
		return
	}
	if parted, ok := conn.backend.(*storage.Parted); ok {
		parted.SetPartSize(int64(s.chunkBytes()))
	}
}
