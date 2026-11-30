package appstate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/paths"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/pipeline"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/protocol"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/transfer"
)

// 本文件是传输任务的执行器与编排层（对照 transfer_worker.py）：
//
//   - bindTaskCallbacks：装配队列终态回调（New 时调用一次）——任务终态
//     即同步续传记录与横幅计数；进度与聚合不进回调，由状态帧按 10Hz 汇总
//     （差异清单 #7，避免逐任务 IPC 风暴）；
//   - makeRunner：按连接构造执行器（上传=加密→分块上传；下载=解密落盘；
//     删除=递归删除），Runner 在队列调度 goroutine 中执行；
//   - UploadPaths / DownloadFiles / DeleteRemotes：本地/远端路径展开成任务集合。
//
// 进度口径：Runner 只 report 0.0~1.0，队列负责映射到 Task 的
// DoneBytes（Task.TotalBytes 在 prepare 阶段已预统计）。

// bindTaskCallbacks 装配队列终态回调（进程生命周期一次）。
func (s *State) bindTaskCallbacks() {
	q := s.cfg.Queue
	q.OnTaskFinished = func(t *transfer.Task, success bool) {
		// 浏览器上传暂存明文回收策略：
		//   - 成功或已取消：立即回收暂存文件；
		//   - 失败（StateFailed）：暂留暂存文件以便用户在传输页点「重试」，
		//     在「清空已完成 / 取消全部 / 锁库 / 下次启动」时统一兜底清理。
		if t.Direction == transfer.DirUpload {
			st := t.Snapshot().State
			if success || st == transfer.StateCancelled {
				reapStagedUpload(t.LocalPath)
			}
		}
		s.persistPending() // 终态即落续传记录（锁库打断由 Lock 补拍）
		s.refreshResumeCount()
	}
}

// makeRunner 构造连接专属的任务执行器。conn 在任务入队前已锁定；
// 锁库 Clear 使在飞任务取消后不会再启动新任务，故闭包捕获安全。
func (s *State) makeRunner(conn *connState) transfer.Runner {
	return func(ctx context.Context, task *transfer.Task, report func(float64)) error {
		switch task.Direction {
		case transfer.DirDownload:
			return s.runDownloadTask(ctx, conn, task, report)
		case transfer.DirDelete:
			return s.runDeleteTask(ctx, conn, task)
		default:
			return s.runUploadTask(ctx, conn, task, report)
		}
	}
}

// runDeleteTask 删除执行：递归删掉 task.RemotePath（含密库前缀的完整路径）。
//
// 进度口径是**条目数**而非字节：目录的总字节要预遍历才知道，等于把工作量
// 翻倍，而用户真正想知道的是「还在删 / 删完了」以及「删掉多少项了」。
// 过程中 TotalItems 恒为 0（前端显示「已删除 N 项」），成功收尾时才补上
// 真实总数（此时 N:N 一定成立），界面随之变成「N / N 项」。
func (s *State) runDeleteTask(ctx context.Context, conn *connState, task *transfer.Task) error {
	done := 0
	err := deleteRemoteFull(ctx, conn, task.RemotePath, func() {
		done++
		s.cfg.Queue.ReportItems(task, done, -1) // -1 = 总数仍未知
	})
	if err != nil {
		return err
	}
	s.cfg.Queue.ReportItems(task, done, done) // 收尾补上总数
	return nil
}

// runDownloadTask 下载执行：整文件解密落盘（头解析/分片并行/进度在
// pipeline.Decryptor.DownloadAndDecrypt 内实现）。
func (s *State) runDownloadTask(ctx context.Context, conn *connState, task *transfer.Task, report func(float64)) error {
	opts := s.cfg.Queue.Options()
	dec := &pipeline.Decryptor{
		Sess:    conn.sess,
		Backend: conn.backend,
		Workers: opts.MaxWorkers,
	}
	return dec.DownloadAndDecrypt(ctx, task.RemotePath, task.LocalPath, report)
}

// runUploadTask 上传执行：加密到 data/tmp 临时文件，再分块上传远端。
func (s *State) runUploadTask(ctx context.Context, conn *connState, task *transfer.Task, report func(float64)) error {
	dir, ok := paths.TempDir(true)
	if !ok {
		return fmt.Errorf("无法创建自管临时目录 %s（拒绝回退系统临时目录）", dir)
	}
	return s.uploadFileVia(ctx, conn, task.LocalPath, task.RemotePath, dir, report)
}

// uploadFileVia 单文件上传管线（传输与文件夹同步共用）：
// 加密阶段无进度回调（本地加密显著快于上传，Python 端同样只在分块上传
// 阶段报进度），上传阶段转发分块进度。
func (s *State) uploadFileVia(ctx context.Context, conn *connState, local, remote, tmpDir string, report func(float64)) error {
	tmp, err := os.CreateTemp(tmpDir, "cloudprism-upload-*.cpenc")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // 密文临时文件用完即删

	opts := s.cfg.Queue.Options()
	enc := &pipeline.Encryptor{
		Sess:    conn.sess,
		Workers: opts.MaxWorkers,
		Salt:    conn.getMeta().Salt, // 复用密库元信息盐，命中密钥缓存
	}
	if _, err := enc.EncryptFile(ctx, local, tmp, nil); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := s.prepareOverwrite(ctx, conn, tmpName, remote); err != nil {
		return err
	}
	if err := conn.backend.UploadChunked(ctx, tmpName, remote, opts.Chunk, report); err != nil {
		return err
	}
	// 远端内容已变，派生缓存（分块读 + 缩略图）必须同步失效：它们的键是
	// 远端路径，同尺寸覆盖既不换路径也不换大小，留着就会继续吐旧内容。
	invalidateCaches(conn, remote)
	return nil
}

// prepareOverwrite 清理远端已有对象或残余分卷，杜绝新随机 IV 与旧密文拼接毁档。
//
// uploadFileVia 每次执行都用全新的随机 IV 重新加密整份容器：
//   - 若远端已有半成品（失败重试）或变长旧文件（普通覆盖/同步覆盖），
//     后端 UploadChunked 的按大小续传逻辑会跳过已存在前缀（或保留满尺寸的
//     .part-1 旧 IV），再把新 IV 的后续密文拼上去，造成 100% 静默数据损坏；
//   - 若远端大小恰好相等，UploadChunked 还会把覆盖当成已传完直接 no-op。
//
// 因此只要远端存在同路径对象（无论大小是否相等，含分卷集合），必须先彻底
// 删除再上传本次完整新容器。
func (s *State) prepareOverwrite(ctx context.Context, conn *connState, _ string, remote string) error {
	exists, err := conn.backend.Exists(ctx, remote)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	}
	if !exists {
		return nil
	}
	if err := conn.backend.Delete(ctx, remote); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	return nil
}

// enqueueTasks 任务入队并落续传记录。持 s.mu.RLock 校验连接未变且在同锁内走队列代际
// 原子入队（统一锁序 State.mu → Queue.mu），彻底消除锁库/切库与入队之间的 TOCTOU 竞态。
func (s *State) enqueueTasks(conn *connState, tasks []*transfer.Task) error {
	if len(tasks) == 0 {
		return nil
	}
	s.mu.RLock()
	ok := s.conn == conn && s.cfg.Queue.EnqueueForGen(conn.queueGen, tasks)
	s.mu.RUnlock()
	if !ok {
		return ErrLocked
	}
	s.persistPending()
	s.refreshResumeCount()
	return nil
}

// UploadPaths 上传本地路径（文件或目录；目录递归展开）到远端目录。
//
// 展开在调用方 goroutine 同步完成（本地 walk，快）：目录先幂等 Mkdir，
// 随后构造任务整体入队。远端文件名按加密配置变换，目录结构保留明文
// 逻辑名（对照 app.py _upload_paths / _expand_dir_tasks）。
//
// 这是**唯一的两条上传通路共用的终点**：浏览器 multipart 那条先落暂存目录
// 再把暂存根交进来，直读那条直接把用户选的绝对路径交进来。展开规则同源于
// expandLocalPaths，两条通路保留目录结构的行为因此必然一致。
func (s *State) UploadPaths(ctx context.Context, localPaths []string, remoteDir string) error {
	conn, err := s.requireConn()
	if err != nil {
		return err
	}
	cleanRemoteDir, err := cleanSubPath(remoteDir)
	if err != nil {
		return fmt.Errorf("上传目标目录非法: %w", err)
	}
	remoteDir = cleanRemoteDir

	// maxFiles=0：真正入队不截断（清单预览才需要上限）。
	files, dirs, _, err := expandLocalPaths(localPaths, 0)
	if err != nil {
		return err
	}

	opCtx, cancel := contextWithTimeout(ctx, opTimeout)
	defer cancel()

	// ---- 目录解析：逻辑目录 → **唯一**密文目录 ----
	//
	// 目录名加密自 v1.02 起是确定性的（同一逻辑目录恒得同一密文名），所以
	// Mkdir 建出的目录与文件父目录段天然一致。但历史密库里的目录名是随机加密
	// 的——同一个逻辑目录可能已有多个密文名并存（正是「上传一个文件夹生成多个
	// 文件夹」的残留），因此建目录前先看一眼远端：**已有解密后同名的目录就复用**，
	// 而不是再造一个新的。这样重传会落回既有那棵树，而不是越传越裂。
	//
	// 列目录按父路径缓存，每个父目录只 ListDir 一次（走 ListDir 是为了拿到
	// 已解密的展示名，顺带复用它「解不开就回退密文名」的容错）。
	dirCache := map[string]string{ // 逻辑相对路径 → 密文相对路径
		"": "", // remoteDir 自身
	}
	childDirs := map[string]map[string]string{} // 密文父路径 → (明文名 → 密文名)

	var resolveDir func(rel string) (string, error)
	resolveDir = func(rel string) (string, error) {
		if enc, ok := dirCache[rel]; ok {
			return enc, nil
		}
		parentRel, name := splitRelTail(rel)
		// 明文库下拦截与系统元数据同名的目录（大小写不敏感），防止产生界面不可见、不可删除的幽灵目录
		if meta := conn.getMeta(); (meta == nil || !meta.FilenameEnc) &&
			(strings.EqualFold(name, protocol.VaultMarkerName) || strings.EqualFold(name, protocol.SyncIndexName)) {
			return "", fmt.Errorf("目录名命中系统保留名称: %s", name)
		}
		parentEnc, err := resolveDir(parentRel)
		if err != nil {
			return "", err
		}
		parentRemote := joinRemote(trimSlash(remoteDir), parentEnc)

		idx, ok := childDirs[parentRemote]
		if !ok {
			idx = s.listChildDirs(opCtx, conn, parentRemote)
			childDirs[parentRemote] = idx
		}
		nameEnc, existing := idx[name]
		if !existing {
			nameEnc, err = s.encryptName(conn, name, false)
			if err != nil {
				return "", err
			}
			idx[name] = nameEnc
		}
		enc := joinRemote(parentEnc, nameEnc)
		// 远端目录先建（幂等；空目录不产生任务，与 Python 行为一致）。
		// 命中既有目录时这一次 Mkdir 是纯幂等操作——Local/WebDAV/百度三后端
		// 都把它当成功，无需先探测存在性。
		if mErr := conn.backend.Mkdir(opCtx, joinRemote(conn.vaultPath, joinRemote(trimSlash(remoteDir), enc))); mErr != nil {
			return "", mErr
		}
		dirCache[rel] = enc
		return enc, nil
	}

	for _, d := range dirs {
		if _, err := resolveDir(d); err != nil {
			return err
		}
	}

	tasks := make([]*transfer.Task, 0, len(files))
	for _, f := range files {
		// 父目录先用同一个解析器落地（保证与 Mkdir 用的是同一个密文名），
		// 末段文件名再单独加密一次并加 .cpenc
		parentRel, base := splitRelTail(f.rel)
		parentEnc, err := resolveDir(parentRel)
		if err != nil {
			return err
		}
		leaf, err := s.encryptName(conn, base, true)
		if err != nil {
			return err
		}
		// 与 Mkdir/下载一致：先拼 vaultPath 前缀（子库密库时上传目标在库内）。
		// 自底向上拼，避开 parentEnc 为空串（文件直接落在 remoteDir 下）时
		// joinRemote 会多出一个尾斜杠。
		remote := joinRemote(conn.vaultPath,
			joinRemote(trimSlash(remoteDir), joinRemote(parentEnc, leaf)))
		t := transfer.NewTask(f.local, remote, transfer.DirUpload)
		t.RemoteDir = trimSlash(remoteDir) // UI 目录 remote（根=空串）：前端刷新判定用
		t.DisplayName = base
		// 携带本地源快照：续传/锁库补拍后按 size+mtime 校验源未变（对照
		// Python _make_upload_task 的 expected_size/expected_mtime）
		if st, sErr := os.Stat(f.local); sErr == nil {
			size := st.Size()
			mtime := float64(st.ModTime().UnixNano()) / 1e9
			t.ExpectedSize = &size
			t.ExpectedMtime = &mtime
		}
		tasks = append(tasks, t)
	}
	return s.enqueueTasks(conn, tasks)
}

// splitRelTail 把逻辑相对路径拆成（父逻辑路径, 末段）。
// 根级条目（如 "a.txt"）的父路径是空串，与 UploadPaths 的基准语义一致。
func splitRelTail(rel string) (parent, base string) {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[:i], rel[i+1:]
	}
	return "", rel
}

// listChildDirs 列出 parentRemote（密库内相对路径，不含 vaultPath）下的子目录，
// 返回「解密后的展示名 → 实际密文目录名」。
//
// 注意：s.ListDir 内部会自动拼 conn.vaultPath，此处严禁再次拼 vaultPath，
// 否则子目录密库会列出 vaultPath/vaultPath/... 导致历史目录复用失效。
func (s *State) listChildDirs(ctx context.Context, _ *connState, parentRemote string) map[string]string {
	out := map[string]string{}
	entries, err := s.ListDir(ctx, parentRemote)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !e.IsDir {
			continue
		}
		if _, dup := out[e.Display]; dup {
			continue
		}
		out[e.Display] = e.Name
	}
	return out
}

// DownloadFiles 下载远端条目（文件或目录；目录递归展开，本地保留明文
// 目录结构）到本地目录。重名文件自动序号化且同批预占位防并发互盖，
// 文件名/目录名经清洗防目录穿越。
func (s *State) DownloadFiles(ctx context.Context, entries []FileEntry, localDir string) error {
	conn, err := s.requireConn()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		return err
	}

	reserved := map[string]struct{}{}
	reserveUnique := func(basePath string) string {
		cand := basePath
		ext := filepath.Ext(basePath)
		stem := strings.TrimSuffix(basePath, ext)
		for n := 1; n < 10000; n++ {
			low := strings.ToLower(cand)
			_, taken := reserved[low]
			_, statErr := os.Stat(cand)
			if !taken && os.IsNotExist(statErr) {
				reserved[low] = struct{}{}
				return cand
			}
			cand = fmt.Sprintf("%s (%d)%s", stem, n, ext)
		}
		reserved[strings.ToLower(cand)] = struct{}{}
		return cand
	}

	var (
		tasks []*transfer.Task
		walk  func(fe FileEntry, destDir string) error
	)
	walk = func(fe FileEntry, destDir string) error {
		cleanRemote, cerr := cleanSubPath(fe.Remote)
		if cerr != nil || cleanRemote == "" {
			return fmt.Errorf("下载目标路径非法: %q", fe.Remote)
		}
		fe.Remote = cleanRemote
		safeName := sanitizeLocalSegment(fe.Display)
		if fe.IsDir {
			// 递归展开：目录名解密清洗后作为本地子目录名，先建目录防写盘报父目录不存在
			subDir := filepath.Join(destDir, safeName)
			if err := os.MkdirAll(subDir, 0o755); err != nil {
				return err
			}
			sub, lErr := s.ListDir(ctx, fe.Remote)
			if lErr != nil {
				return lErr
			}
			for _, child := range sub {
				if wErr := walk(child, subDir); wErr != nil {
					return wErr
				}
			}
			return nil
		}
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			return err
		}
		dest := reserveUnique(filepath.Join(destDir, safeName))
		t := transfer.NewTask(dest, joinRemote(conn.vaultPath, trimSlash(fe.Remote)), transfer.DirDownload)
		t.DisplayName = safeName
		tasks = append(tasks, t)
		return nil
	}
	for _, fe := range entries {
		if wErr := walk(fe, localDir); wErr != nil {
			return wErr
		}
	}
	return s.enqueueTasks(conn, tasks)
}

// Tasks 返回队列任务全量快照（供前端传输页渲染；绑定层无状态缓存）。
func (s *State) Tasks() []TaskView {
	raw := s.cfg.Queue.AllTasks()
	out := make([]TaskView, 0, len(raw))
	for _, t := range raw {
		snap := t.Snapshot() // 锁内拷贝，避免与进度更新竞争
		out = append(out, TaskView{
			ID:          snap.ID,
			DisplayName: snap.DisplayName,
			Direction:   snap.Direction,
			State:       snap.State,
			Progress:    snap.Progress,
			TotalBytes:  snap.TotalBytes,
			DoneBytes:   snap.DoneBytes,
			DoneItems:   snap.DoneItems,
			TotalItems:  snap.TotalItems,
			ErrorMsg:    snap.ErrorMsg,
			RemotePath:  snap.RemotePath,
			RemoteDir:   snap.RemoteDir,
			LocalPath:   snap.LocalPath,
		})
	}
	return out
}

// RetryTask 手动重试失败/取消的任务（按任务 ID 定位；已被回收的任务幂等忽略）。
func (s *State) RetryTask(id int64) error {
	q := s.cfg.Queue
	t := q.FindByID(id)
	if t == nil {
		return nil // 任务已被清除/回收：幂等忽略
	}
	q.Retry(t)
	return nil
}

// CancelAll 取消全部进行中/等待中的任务（运行中任务在分块边界停止）。
func (s *State) CancelAll() {
	s.cfg.Queue.CancelAll()
	s.persistPending()
	s.refreshResumeCount()
}

// ClearFinished 清空终态任务（done/failed/cancelled）的记录，并回收失败上传留存的暂存文件。
func (s *State) ClearFinished() {
	for _, t := range s.cfg.Queue.AllTasks() {
		snap := t.Snapshot()
		if snap.Direction == transfer.DirUpload &&
			(snap.State == transfer.StateDone || snap.State == transfer.StateFailed || snap.State == transfer.StateCancelled) {
			reapStagedUpload(snap.LocalPath)
		}
	}
	s.cfg.Queue.RemoveFinished()
	s.persistPending()
	s.refreshResumeCount()
}
