package appstate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/paths"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/settings"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/vault"
)

// SyncStatus 同步批次的状态（快照帧携带，前端据此渲染进度与结果）。
type SyncStatus struct {
	Running bool     `json:"running"`
	Total   int      `json:"total"`   // 本批应同步文件数
	Done    int      `json:"done"`    // 已处理（成功+失败）
	Current string   `json:"current"` // 正在同步的相对路径
	Synced  int      `json:"synced"`  // 成功上传
	Failed  int      `json:"failed"`  // 失败条目
	Errors  []string `json:"errors"`  // 失败明细（限前 50 条，防帧体积膨胀）
}

// syncState 兼容别名（state.go 字段类型名）。
type syncState = SyncStatus

// maxSyncErrors 错误明细条数上限。
const maxSyncErrors = 50

// ErrSyncDirUnset 未设置本地同步目录时返回。
var ErrSyncDirUnset = errors.New("请先在设置中指定本地同步目录")

// StartSync 启动本地目录 → 云端单向增量同步（对照 app.py _on_sync_folder）。
//
// 计划（目录扫描 + 三态对比）在调用方 goroutine 同步完成并返回本批任务数；
// 上传批次转后台 goroutine 执行，进度经状态帧携带。锁库时批次被取消。
// 已在同步中返回 ErrBusy；无待同步项时直接返回 0（不置 Running）。
func (s *State) StartSync(parent context.Context) (int, error) {
	conn, err := s.requireConn()
	if err != nil {
		return 0, err
	}
	localDir := trimSpace(s.cfg.Store.Get(settings.KeySyncLocalDir, ""))
	if localDir == "" {
		return 0, ErrSyncDirUnset
	}
	// 预检：目录被删除/不可读时给友好错误，而不是让 Plan 报裸系统路径
	if st, statErr := os.Stat(localDir); statErr != nil {
		return 0, fmt.Errorf("同步目录不可用：%s", localDir)
	} else if !st.IsDir() {
		return 0, fmt.Errorf("同步目录不是文件夹：%s", localDir)
	}

	// 先抢占 Running 标记再执行 Plan，消除双请求并发进入 Plan 的 TOCTOU 竞态。
	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	if s.syncRun.Running {
		s.mu.Unlock()
		cancel()
		return 0, ErrBusy
	}
	if s.syncCancel != nil {
		s.syncCancel()
	}
	s.syncCancel = cancel
	s.syncRun = SyncStatus{Running: true}
	s.mu.Unlock()

	resetRunning := func() {
		s.mu.Lock()
		if s.syncCancel != nil {
			s.syncCancel()
			s.syncCancel = nil
		}
		s.syncRun.Running = false
		s.mu.Unlock()
	}

	// 计划：目录扫描与三态对比（本地 IO，可接受在绑定 goroutine 同步执行）
	plan, err := conn.engine.Plan(ctx, localDir)
	if err != nil {
		resetRunning()
		return 0, err
	}
	total := plan.PendingCount()
	if total == 0 {
		resetRunning()
		return 0, nil // 无待同步项，不产生批次
	}

	s.mu.Lock()
	s.syncRun = SyncStatus{Running: true, Total: total}
	s.mu.Unlock()

	go s.runSyncBatch(ctx, conn, localDir, plan)
	return total, nil
}

// runSyncBatch 执行上传批次：逐项加密上传（自动逐层建目录），成功后更新
// 同步索引；被取消/锁库时中断并保留失败计数。状态变化写入 State 供帧读取。
func (s *State) runSyncBatch(ctx context.Context, conn *connState, localDir string, plan *vault.SyncPlan) {
	start := time.Now()
	var (
		success = map[string]vault.FileState{}
		status  SyncStatus
	)
	status.Running = true
	status.Total = plan.PendingCount()

	update := func() {
		// 深拷贝 Errors 切片再写入 s.syncRun，避免与并发 Snapshot 序列化竞态
		snap := status
		snap.Done = snap.Synced + snap.Failed
		if len(status.Errors) > 0 {
			snap.Errors = append([]string(nil), status.Errors...)
		}
		s.mu.Lock()
		s.syncRun = snap
		s.mu.Unlock()
	}

	createdDirs := map[string]bool{}
	for _, item := range append(append([]vault.SyncItem{}, plan.New...), plan.Changed...) {
		if ctx.Err() != nil {
			break // 锁库/取消：剩余条目保持未同步，下次批处理自然接管
		}
		status.Current = item.RelPath
		update()

		remote, rErr := conn.engine.RemotePath(item.RelPath)
		if rErr == nil {
			if dir := parentRemote(remote); dir != "" && !createdDirs[dir] {
				// WebDAV/百度要求父目录先存在，否则上传直接报 409/不存在
				if mErr := conn.backend.Mkdir(ctx, dir); mErr != nil {
					rErr = mErr
				} else {
					createdDirs[dir] = true
				}
			}
		}
		if rErr == nil {
			rErr = s.syncUploadOne(ctx, conn, item.LocalPath, remote)
		}
		if rErr != nil {
			status.Failed++
			if len(status.Errors) < maxSyncErrors {
				status.Errors = append(status.Errors, item.RelPath+": "+rErr.Error())
			}
			s.cfg.Log.Warn("同步失败", "rel", item.RelPath, "err", rErr)
			update()
			continue
		}
		// 文件名加密开启时每次生成新随机文件名：新副本传完后清理旧副本防重复累积
		if item.OldRemote != "" && item.OldRemote != remote {
			_ = conn.backend.Delete(ctx, item.OldRemote)
			invalidateCaches(conn, item.OldRemote)
		}
		success[item.RelPath] = vault.FileState{Size: item.Size, Mtime: item.Mtime, Remote: remote}
		status.Synced++
		update()
	}

	// 合并上传成功条目并整体重写索引（索引损坏自愈语义在 engine 内）。
	// 取消/锁库（ctx.Err()!=nil）时不写回：会话已失效必然失败，且本批被
	// 打断，成功集不完整——留给下轮批处理以「已同步」状态续接
	if len(success) > 0 && ctx.Err() == nil {
		if err := conn.engine.UpdateIndex(ctx, success); err != nil {
			s.cfg.Log.Error("同步索引更新失败", "err", err)
		}
	}

	s.mu.Lock()
	if s.syncCancel != nil {
		s.syncCancel()
		s.syncCancel = nil
	}
	status.Running = false
	status.Current = ""
	finalSnap := status
	finalSnap.Done = finalSnap.Synced + finalSnap.Failed
	if len(status.Errors) > 0 {
		finalSnap.Errors = append([]string(nil), status.Errors...)
	}
	s.syncRun = finalSnap
	s.mu.Unlock()

	s.cfg.Log.Info("同步批次结束",
		"synced", status.Synced, "failed", status.Failed,
		"elapsed", time.Since(start).Round(time.Millisecond).String())
}

// syncUploadOne 单个文件同步上传：加密到临时文件后走分块上传。
func (s *State) syncUploadOne(ctx context.Context, conn *connState, local, remote string) error {
	dir, ok := paths.TempDir(true)
	if !ok {
		return errors.New("临时目录不可用")
	}
	return s.uploadFileVia(ctx, conn, local, remote, dir, nil)
}
