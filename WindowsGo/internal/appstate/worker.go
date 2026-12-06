package appstate

import (
	"context"
	"errors"
	"fmt"
	"os"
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
		snap := t.Snapshot()
		if success {
			s.bumpDirSeq()
		}
		// 浏览器上传暂存明文回收策略：
		//   - 成功或已取消：立即回收暂存文件及同会话重试加密容器；
		//   - 失败（StateFailed）：暂留暂存文件与已加密容器以便用户在传输页点「重试」，
		//     在「清空已完成 / 取消全部 / 锁库 / 下次启动」时统一兜底清理。
		if snap.Direction == transfer.DirUpload {
			if success || snap.State == transfer.StateCancelled {
				reapStagedUpload(snap.LocalPath)
				s.mu.RLock()
				conn := s.conn
				s.mu.RUnlock()
				if conn != nil {
					conn.removeRetryEnc(snap.ID)
				}
			}
		}
		// 删除任务不进入续传记录，跳过无意义的设置文件落盘
		if !transfer.IsDirDelete(snap.Direction) {
			s.persistPending() // 终态即落续传检查点（不驱动当次会话的恢复横幅）
		}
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
// 仅在顶层完成后统一执行一次缓存失效：删单文件精准失效单路径，删目录仅清一次
// 前缀与缩略图缓存（避免在深层目录递归里对每级子目录重复全清缩略图缓存）。
func (s *State) runDeleteTask(ctx context.Context, conn *connState, task *transfer.Task) error {
	done := 0
	isDir, err := deleteRemoteFull(ctx, conn, task.RemotePath, func() {
		done++
		s.cfg.Queue.ReportItems(task, done, -1) // -1 = 总数仍未知
	})
	if done > 0 {
		if isDir {
			invalidateCachesDir(conn, task.RemotePath)
		} else {
			invalidateCaches(conn, task.RemotePath)
		}
	}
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

// getRetryEnc 查询同会话失败任务留存的已加密暂存容器（校验源文件未变动且临时文件仍在）。
func (c *connState) getRetryEnc(id int64, srcSize, srcMtimeNS int64) (retryCipherEntry, bool) {
	if c == nil {
		return retryCipherEntry{}, false
	}
	c.retryMu.Lock()
	ent, ok := c.retryEnc[id]
	c.retryMu.Unlock()
	if !ok || ent.cipherPath == "" || ent.srcSize != srcSize || ent.srcMtimeNS != srcMtimeNS {
		return retryCipherEntry{}, false
	}
	if st, err := os.Stat(ent.cipherPath); err != nil || st.IsDir() {
		return retryCipherEntry{}, false
	}
	return ent, true
}

func (c *connState) setRetryEnc(id int64, ent retryCipherEntry) {
	if c == nil {
		return
	}
	c.retryMu.Lock()
	if c.retryEnc == nil {
		c.retryEnc = make(map[int64]retryCipherEntry)
	}
	if old, ok := c.retryEnc[id]; ok && old.cipherPath != "" && old.cipherPath != ent.cipherPath {
		_ = os.Remove(old.cipherPath)
	}
	c.retryEnc[id] = ent
	c.retryMu.Unlock()
}

func (c *connState) removeRetryEnc(id int64) {
	if c == nil {
		return
	}
	c.retryMu.Lock()
	ent, ok := c.retryEnc[id]
	if ok {
		delete(c.retryEnc, id)
	}
	c.retryMu.Unlock()
	if ok && ent.cipherPath != "" {
		_ = os.Remove(ent.cipherPath)
	}
}

func (c *connState) clearAllRetryEnc() {
	if c == nil {
		return
	}
	c.retryMu.Lock()
	old := c.retryEnc
	c.retryEnc = nil
	c.retryMu.Unlock()
	for _, ent := range old {
		if ent.cipherPath != "" {
			_ = os.Remove(ent.cipherPath)
		}
	}
}

// ensureUploadParentDirs 懒建上传目标的各级远端父目录（带每连接缓存防重复 Mkdir），
// 使深层目录树不再受 UploadPaths 60s 同步 HTTP 超时制约。
func (s *State) ensureUploadParentDirs(ctx context.Context, conn *connState, fullDir string) error {
	fullDir = trimSlash(fullDir)
	if fullDir == "" {
		return nil
	}
	conn.dirMu.Lock()
	if conn.createdDirs != nil && conn.createdDirs[fullDir] {
		conn.dirMu.Unlock()
		return nil
	}
	conn.dirMu.Unlock()

	parts := strings.Split(fullDir, "/")
	cur := ""
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		cur = joinRemote(cur, seg)
		conn.dirMu.Lock()
		done := conn.createdDirs != nil && conn.createdDirs[cur]
		conn.dirMu.Unlock()
		if done {
			continue
		}
		if err := conn.backend.Mkdir(ctx, cur); err != nil {
			return err
		}
		conn.dirMu.Lock()
		if conn.createdDirs == nil {
			conn.createdDirs = make(map[string]bool)
		}
		conn.createdDirs[cur] = true
		conn.dirMu.Unlock()
	}
	return nil
}

// runUploadTask 上传执行：懒建父目录 → 加密（同会话失败重试复用已加密容器与 IV）→
// 安全覆盖上传（已存在目标先传临时名再原子替换，失败不损毁云端旧文件）。
func (s *State) runUploadTask(ctx context.Context, conn *connState, task *transfer.Task, report func(float64)) error {
	dir, ok := paths.TempDir(true)
	if !ok {
		return fmt.Errorf("无法创建自管临时目录 %s（拒绝回退系统临时目录）", dir)
	}
	if err := s.ensureUploadParentDirs(ctx, conn, parentRemote(task.RemotePath)); err != nil {
		return err
	}
	srcInfo, err := os.Stat(task.LocalPath)
	if err != nil {
		return err
	}
	srcSize := srcInfo.Size()
	srcMtime := srcInfo.ModTime().UnixNano()

	opts := s.cfg.Queue.Options()
	ent, reused := conn.getRetryEnc(task.ID, srcSize, srcMtime)
	if !reused {
		tmp, cerr := os.CreateTemp(dir, "cloudprism-upload-*.cpenc")
		if cerr != nil {
			return cerr
		}
		tmpName := tmp.Name()
		enc := &pipeline.Encryptor{
			Sess:    conn.sess,
			Workers: opts.MaxWorkers,
			Salt:    conn.getMeta().Salt, // 复用密库元信息盐，命中密钥缓存
		}
		if _, eerr := enc.EncryptFile(ctx, task.LocalPath, tmp, nil); eerr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return eerr
		}
		if cerr := tmp.Close(); cerr != nil {
			_ = os.Remove(tmpName)
			return cerr
		}
		// 判断远端是否已存在同名文件：已存在走临时目标安全覆盖，保护旧版本不被半途断网删毁
		tmpRemote := ""
		if exists, eerr := conn.backend.Exists(ctx, task.RemotePath); eerr == nil && exists {
			tmpRemote = task.RemotePath + overwriteTmpSuffix
		} else if eerr != nil && !errors.Is(eerr, storage.ErrNotFound) {
			_ = os.Remove(tmpName)
			return eerr
		}
		ent = retryCipherEntry{
			cipherPath: tmpName,
			tmpRemote:  tmpRemote,
			srcSize:    srcSize,
			srcMtimeNS: srcMtime,
		}
		conn.setRetryEnc(task.ID, ent)
	}

	target := task.RemotePath
	if ent.tmpRemote != "" {
		target = ent.tmpRemote
	}
	if !reused {
		// 首次上传新密文容器（无论直传最终路径还是安全覆盖临时路径 .cp-tmp.cpenc）前，
		// 必须清理远端可能残留的同名旧对象/分卷（例如上次覆盖崩溃留下的不同 IV 临时密文）。
		if err := s.prepareOverwrite(ctx, conn, ent.cipherPath, target); err != nil {
			return err
		}
	}
	if err := conn.backend.UploadChunked(ctx, ent.cipherPath, target, opts.Chunk, report); err != nil {
		if ctx.Err() != nil {
			conn.removeRetryEnc(task.ID)
			if ent.tmpRemote != "" {
				// 取消时尽力清理临时目标，保留原文件完整
				_ = conn.backend.Delete(context.Background(), ent.tmpRemote)
			}
		}
		return err
	}
	if ent.tmpRemote != "" {
		if err := s.commitSafeOverwrite(ctx, conn, ent.tmpRemote, task.RemotePath); err != nil {
			return err
		}
	}
	conn.removeRetryEnc(task.ID)
	invalidateCaches(conn, task.RemotePath)
	return nil
}

// commitSafeOverwrite 将已完整上传的临时远端对象替换到最终路径；
// 若后端 Rename 不支持覆盖已存在目标（如百度网盘 errno=-8），回退为先删旧后改名。
func (s *State) commitSafeOverwrite(ctx context.Context, conn *connState, tmpRemote, finalRemote string) error {
	if err := conn.backend.Rename(ctx, tmpRemote, finalRemote); err == nil {
		return nil
	}
	if err := conn.backend.Delete(ctx, finalRemote); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if err := conn.backend.Rename(ctx, tmpRemote, finalRemote); err != nil {
		return err
	}
	return nil
}

// uploadFileVia 单文件上传管线（供文件夹同步批次使用）：
// 对已存在目标采用安全临时名上传再替换，避免中途断网损失云端旧版本。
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
	exists, err := conn.backend.Exists(ctx, remote)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if exists {
		tmpRemote := remote + overwriteTmpSuffix
		if err := s.prepareOverwrite(ctx, conn, tmpName, tmpRemote); err != nil {
			return err
		}
		if err := conn.backend.UploadChunked(ctx, tmpName, tmpRemote, opts.Chunk, report); err != nil {
			_ = conn.backend.Delete(context.Background(), tmpRemote)
			return err
		}
		if err := s.commitSafeOverwrite(ctx, conn, tmpRemote, remote); err != nil {
			return err
		}
	} else {
		if err := conn.backend.UploadChunked(ctx, tmpName, remote, opts.Chunk, report); err != nil {
			return err
		}
	}
	// 远端内容已变，派生缓存（分块读 + 缩略图）必须同步失效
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

// enqueueTasks 任务入队并落崩溃恢复检查点。
// 锁外预先补全 TotalBytes（绝不在持 s.mu.RLock 期间做批量 os.Stat 或调度 kick，
// 防止导入数千文件时因 RWMutex 写优先阻塞 10Hz Snapshot 与媒体流请求）；
// 锁内仅做连接与队列代际原子校验并追加队列切片，解锁后再触发调度。
func (s *State) enqueueTasks(conn *connState, tasks []*transfer.Task) error {
	if len(tasks) == 0 {
		return nil
	}
	transfer.PrepareTasks(tasks)
	s.mu.RLock()
	ok := s.conn == conn && s.cfg.Queue.EnqueueForGen(conn.queueGen, tasks)
	s.mu.RUnlock()
	if !ok {
		return ErrLocked
	}
	s.cfg.Queue.NotifyEnqueued()
	s.persistPendingFor(conn)
	return nil
}

// UploadPaths 上传本地路径（文件或目录；目录递归展开）到远端目录。
func (s *State) UploadPaths(ctx context.Context, localPaths []string, remoteDir string) error {
	_, err := s.UploadPathsWithIDs(ctx, localPaths, remoteDir)
	return err
}

// syncMkdirLimit 目录数在此阈值内时在入队期同步建树（保证少量目录与空目录立即可见）；
// 超过阈值时改由队列 worker 按路径缓存懒建树 + 后台补建空目录，彻底摆脱 60s HTTP 超时限制。
const syncMkdirLimit = 12

// UploadPathsWithIDs 上传本地路径到远端目录，返回本次入队的全部任务 ID（供前端精准绑定占位）。
func (s *State) UploadPathsWithIDs(ctx context.Context, localPaths []string, remoteDir string) ([]int64, error) {
	conn, err := s.requireConn()
	if err != nil {
		return nil, err
	}
	cleanRemoteDir, err := cleanSubPath(remoteDir)
	if err != nil {
		return nil, fmt.Errorf("上传目标目录非法: %w", err)
	}
	remoteDir = cleanRemoteDir

	// maxFiles=0：真正入队不截断（清单预览才需要上限）。
	files, dirs, _, err := expandLocalPaths(localPaths, 0)
	if err != nil {
		return nil, err
	}

	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, opTimeout)
	defer cancel()

	lazyMkdir := len(dirs) > syncMkdirLimit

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

		var nameEnc string
		var existing bool
		// 小目录树对每一层查已有目录（复用历史随机 nonce 目录）；大目录树仅在顶层查一次，
		// 深层直接走确定性 EncryptDirName 本地计算，避免数百次串行 ListDir 撑爆 60s HTTP 超时。
		if !lazyMkdir || parentRel == "" {
			idx, ok := childDirs[parentRemote]
			if !ok {
				idx = s.listChildDirs(opCtx, conn, parentRemote)
				childDirs[parentRemote] = idx
			}
			nameEnc, existing = idx[name]
			if !existing {
				nameEnc, err = s.encryptName(conn, name, false)
				if err != nil {
					return "", err
				}
				idx[name] = nameEnc
			}
		} else {
			nameEnc, err = s.encryptName(conn, name, false)
			if err != nil {
				return "", err
			}
		}
		enc := joinRemote(parentEnc, nameEnc)
		fullDir := joinRemote(conn.vaultPath, joinRemote(trimSlash(remoteDir), enc))
		if !lazyMkdir {
			if mErr := conn.backend.Mkdir(opCtx, fullDir); mErr != nil {
				return "", mErr
			}
			conn.dirMu.Lock()
			if conn.createdDirs == nil {
				conn.createdDirs = make(map[string]bool)
			}
			conn.createdDirs[trimSlash(fullDir)] = true
			conn.dirMu.Unlock()
		}
		dirCache[rel] = enc
		return enc, nil
	}

	var deferredDirs []string
	for _, d := range dirs {
		enc, derr := resolveDir(d)
		if derr != nil {
			return nil, derr
		}
		if lazyMkdir {
			deferredDirs = append(deferredDirs, joinRemote(conn.vaultPath, joinRemote(trimSlash(remoteDir), enc)))
		}
	}

	tasks := make([]*transfer.Task, 0, len(files))
	ids := make([]int64, 0, len(files))
	for _, f := range files {
		parentRel, base := splitRelTail(f.rel)
		parentEnc, derr := resolveDir(parentRel)
		if derr != nil {
			return nil, derr
		}
		leaf, eerr := s.encryptName(conn, base, true)
		if eerr != nil {
			return nil, eerr
		}
		uiParentDir := joinRemote(trimSlash(remoteDir), parentEnc)
		remote := joinRemote(conn.vaultPath, joinRemote(uiParentDir, leaf))
		t := transfer.NewTask(f.local, remote, transfer.DirUpload)
		// 记录文件真实父目录（UI 相对密库根路径），使深层目录多端协同刷新更精准
		t.RemoteDir = uiParentDir
		t.DisplayName = base
		if st, sErr := os.Stat(f.local); sErr == nil {
			t.TotalBytes = st.Size()
		}
		tasks = append(tasks, t)
		ids = append(ids, t.ID)
	}
	if err := s.enqueueTasks(conn, tasks); err != nil {
		return nil, err
	}
	if len(dirs) > 0 && !lazyMkdir {
		s.bumpDirSeq()
	}
	if len(deferredDirs) > 0 {
		// 大目录树后台补建所有目录（含空目录），绑定会话 connCtx，锁库即中止
		bgCtx := conn.connCtx
		if bgCtx == nil {
			bgCtx = context.Background()
		}
		go func(list []string) {
			defer func() {
				if rec := recover(); rec != nil && s.cfg.Log != nil {
					s.cfg.Log.Error("后台目录建树异常恢复", "panic", rec)
				}
			}()
			createdAny := false
			for _, fd := range list {
				if bgCtx.Err() != nil {
					return
				}
				if err := s.ensureUploadParentDirs(bgCtx, conn, fd); err == nil {
					createdAny = true
				}
			}
			if createdAny {
				s.bumpDirSeq()
			}
		}(deferredDirs)
	}
	return ids, nil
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

// CancelTask 取消单个等待中或进行中的任务（清理其重试加密容器并更新续传记录）。
func (s *State) CancelTask(id int64) bool {
	ok := s.cfg.Queue.CancelTask(id)
	s.mu.RLock()
	conn := s.conn
	s.mu.RUnlock()
	if conn != nil {
		conn.removeRetryEnc(id)
	}
	s.persistPending()
	return ok
}

// CancelAll 取消全部进行中/等待中的任务（运行中任务在分块边界停止）。
func (s *State) CancelAll() {
	s.cfg.Queue.CancelAll()
	s.mu.RLock()
	conn := s.conn
	s.mu.RUnlock()
	if conn != nil {
		conn.clearAllRetryEnc()
	}
	s.persistPending()
}

// ClearFinished 清空终态任务（done/failed/cancelled）的记录，并回收失败上传留存的暂存文件与重试容器。
func (s *State) ClearFinished() {
	s.mu.RLock()
	conn := s.conn
	s.mu.RUnlock()
	for _, t := range s.cfg.Queue.AllTasks() {
		snap := t.Snapshot()
		if snap.Direction == transfer.DirUpload &&
			(snap.State == transfer.StateDone || snap.State == transfer.StateFailed || snap.State == transfer.StateCancelled) {
			reapStagedUpload(snap.LocalPath)
			if conn != nil {
				conn.removeRetryEnc(snap.ID)
			}
		}
	}
	s.cfg.Queue.RemoveFinished()
	s.persistPending()
}
