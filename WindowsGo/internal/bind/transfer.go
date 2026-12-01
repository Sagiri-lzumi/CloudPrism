package bind

import (
	"context"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/appstate"
)

// Transfer 是传输域的绑定：上传/下载/任务管理/系统对话框。
//
// 任务进度不在此轮询：活动传输的任务明细随 10Hz 状态帧（st:frame）
// 推送，Tasks 只服务页面初始化与下拉刷新。
type Transfer struct {
	st  *appstate.State
	ctx *ContextHolder
}

// NewTransfer 构造传输域绑定。
func NewTransfer(st *appstate.State, ctx *ContextHolder) *Transfer {
	return &Transfer{st: st, ctx: ctx}
}

// Upload 上传本地文件/目录到远端目录（入队后异步执行）。
func (t *Transfer) Upload(localPaths []string, remoteDir string) error {
	t.st.Activity()
	if err := t.st.UploadPaths(t.ctx.Context(), localPaths, remoteDir); err != nil {
		return Wrap(err)
	}
	return nil
}

// Tasks 当前全部传输任务明细。
func (t *Transfer) Tasks() []appstate.TaskView {
	return t.st.Tasks()
}

// Retry 重试单个失败任务（相同目标重新入队）。
func (t *Transfer) Retry(id int64) error {
	t.st.Activity()
	if err := t.st.RetryTask(id); err != nil {
		return Wrap(err)
	}
	return nil
}

// UploadWithIDs 上传本地文件/目录到远端目录，返回入队任务 ID 列表供前端精准绑定占位。
func (t *Transfer) UploadWithIDs(localPaths []string, remoteDir string) ([]int64, error) {
	t.st.Activity()
	ids, err := t.st.UploadPathsWithIDs(t.ctx.Context(), localPaths, remoteDir)
	if err != nil {
		return nil, Wrap(err)
	}
	return ids, nil
}

// Cancel 取消单个等待中或进行中的任务。
func (t *Transfer) Cancel(id int64) error {
	t.st.Activity()
	t.st.CancelTask(id)
	return nil
}

// CancelAll 取消全部在飞/等待任务（已完成的保留供清理）。
func (t *Transfer) CancelAll() error {
	t.st.Activity()
	t.st.CancelAll()
	return nil
}

// ClearFinished 清空已完成/已取消任务（失败任务需先 Retry 或经此移除）。
func (t *Transfer) ClearFinished() error {
	t.st.Activity()
	t.st.ClearFinished()
	return nil
}

// DownloadZipURLCtx 为多个远端文件签发流式无压缩 ZIP 下载相对地址（/d-zip/...）。
func (t *Transfer) DownloadZipURLCtx(ctx context.Context, items []appstate.ZipTarget, archiveName string) (string, error) {
	t.st.Activity()
	u, err := t.st.DownloadZipURL(ctx, items, archiveName)
	if err != nil {
		return "", Wrap(err)
	}
	return u, nil
}
