package bind

import (
	"context"
	"strings"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/appstate"
)

// Files 是文件浏览域的绑定：目录列表/新建/重命名/删除/导出。
//
// 薄适配原则同 Vault；条目一律以 appstate.FileEntry.Remote（完整后端
// 相对路径）回传操作，前端不拼路径。
type Files struct {
	st  *appstate.State
	ctx *ContextHolder
}

// NewFiles 构造文件浏览域绑定。
func NewFiles(st *appstate.State, ctx *ContextHolder) *Files {
	return &Files{st: st, ctx: ctx}
}

// List 列目录；remote 为空串表示密库根。用户主动浏览时续期自动锁空闲计时。
func (f *Files) List(remote string) ([]appstate.FileEntry, error) {
	f.st.Activity()
	entries, err := f.st.ListDir(f.ctx.Context(), remote)
	if err != nil {
		return nil, Wrap(err)
	}
	return entries, nil
}

// ListSilent 后台静默刷新目录：不续期自动锁计时，防止页面定时刷新导致自动锁永远失效。
func (f *Files) ListSilent(remote string) ([]appstate.FileEntry, error) {
	entries, err := f.st.ListDir(f.ctx.Context(), remote)
	if err != nil {
		return nil, Wrap(err)
	}
	return entries, nil
}

// ListCtx 支持透传 HTTP 请求取消信号的列目录入口，前端断开或切换目录时立即中止后端拉取。
func (f *Files) ListCtx(ctx context.Context, remote string, silent bool) ([]appstate.FileEntry, error) {
	if !silent {
		f.st.Activity()
	}
	entries, err := f.st.ListDir(ctx, remote)
	if err != nil {
		return nil, Wrap(err)
	}
	return entries, nil
}

// NewFolder 在 parentRemote 下新建目录（空串 = 密库根）。
func (f *Files) NewFolder(parentRemote, displayName string) error {
	f.st.Activity()
	if err := f.st.NewFolder(f.ctx.Context(), parentRemote, displayName); err != nil {
		return Wrap(err)
	}
	return nil
}

// Rename 重命名远端条目（文件或目录；改名后令牌/缩略图缓存自动失效）。
func (f *Files) Rename(remote, newDisplay string) error {
	f.st.Activity()
	if err := f.st.RenameRemote(f.ctx.Context(), remote, newDisplay); err != nil {
		return Wrap(err)
	}
	return nil
}

// Delete 批量删除远端条目（含目录时递归），返回**入队的删除任务数**。
//
// 注意这是「已受理」而不是「已删完」：删除在传输队列里异步执行，进度与
// 成败要去看传输页的任务列表（用户 2026-09-27 的要求：删除也要在传输中
// 可见，否则不知道删好没删好）。前端据此给出「已开始删除 N 项」而不是
// 「已删除 N 项」。
func (f *Files) Delete(remotes []string) (int, error) {
	f.st.Activity()
	n, err := f.st.DeleteRemotes(f.ctx.Context(), remotes)
	if err != nil {
		return 0, Wrap(err)
	}
	return n, nil
}

// Export 解密导出单个远端条目到 dir，返回落盘路径。
//
// dir 由前端选定（网页版目录选择器 → /api/fs/dirs 列目录），本层不再弹原生
// 对话框：IFileOpenDialog 以 owner=0 弹出、没有属主窗口，会跑到浏览器窗口
// 后面，用户看到的是「后台莫名跳出个框」。
func (f *Files) Export(remote, dir string) (string, error) {
	f.st.Activity()
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", &ApiError{Code: CodeInternal, Message: "未指定导出位置"}
	}
	path, err := f.st.ExportRemote(f.ctx.Context(), remote, dir)
	if err != nil {
		return "", Wrap(err)
	}
	return path, nil
}
