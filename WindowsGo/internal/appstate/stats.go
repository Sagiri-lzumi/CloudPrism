package appstate

import (
	"context"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
)

// RequestStats 后台递归遍历当前后端，统计云端占用总字节与文件数。
//
// seq 竞态防护（对照 app.py _start_stats_worker）：
//   - 上一轮遍历未结束时再触发直接跳过（压后端与 UI 回填抖动）；
//   - 锁库/切库时 statsSeq 递增，在飞结果回来后因序号过期被丢弃。
//
// 结果写入 State 并由快照帧携带，前端订阅「统计完成」无需单独事件。
func (s *State) RequestStats(ctx context.Context) {
	s.mu.Lock()
	conn := s.conn
	if conn == nil || s.statsRunning {
		s.mu.Unlock()
		return
	}
	backend := conn.backend
	rootPath := trimSlash(conn.vaultPath)
	if s.statsCancel != nil {
		s.statsCancel()
	}
	statsCtx, cancel := context.WithCancel(ctx)
	s.statsSeq++
	seq := s.statsSeq
	s.statsCancel = cancel
	s.statsRunning = true
	s.statsDone = false
	s.statsFailed = false
	s.mu.Unlock()

	go func() {
		defer cancel()
		defer func() {
			if rec := recover(); rec != nil && s.cfg.Log != nil {
				s.cfg.Log.Error("云端占用统计协程异常恢复", "panic", rec)
			}
		}()
		total, files, err := walkStats(statsCtx, backend, rootPath)
		s.mu.Lock()
		defer s.mu.Unlock()
		if seq != s.statsSeq {
			// 期间已锁库或发起新一轮统计：直接作废，绝不可清掉新轮次的 statsRunning
			return
		}
		s.statsRunning = false
		s.statsCancel = nil
		if err != nil {
			s.statsFailed = true
			if s.cfg.Log != nil {
				s.cfg.Log.Warn("云端占用统计失败", "err", err)
			}
			return
		}
		s.statsDone = true
		s.statsTotal = total
		s.statsFiles = files
		s.statsFinished = time.Now()
	}()
}

// walkStats 从当前密库根路径（子目录密库为 vaultPath，根密库为 ""）起递归遍历累计总字节与文件数。
func walkStats(ctx context.Context, backend storage.Backend, root string) (total int64, files int64, err error) {
	var stack []string
	stack = append(stack, root)
	for len(stack) > 0 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return total, files, ctxErr
		}
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, listErr := backend.ListDir(ctx, cur)
		if listErr != nil {
			// 根目录都列不出说明后端异常/鉴权失败，应向上报错而非静默显示 0 字节
			if cur == root {
				return 0, 0, listErr
			}
			continue // 单个子目录瞬态缺失不拖累整体
		}
		for _, e := range entries {
			if e.IsDir {
				stack = append(stack, joinRemote(cur, e.Name))
				continue
			}
			// 协议保留文件（.cloudprism_vault / .cloudprism_index）不计入用户文件统计
			if cur == root && isReservedVaultEntry(e.Name) {
				continue
			}
			total += e.Size
			files++
		}
	}
	return total, files, nil
}

// joinRemote 拼远端相对路径（根目录时不加分隔符）。
func joinRemote(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}
