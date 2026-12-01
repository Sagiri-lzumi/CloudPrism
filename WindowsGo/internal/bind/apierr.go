// Package bind 是 API 绑定层：域的薄适配 struct（Vault / Files / Transfer /
// Settings / Preview / LocalFS / Lan）把 internal/appstate 的错误映射为带 Code
// 的 ApiError 后抛出，**不写任何业务逻辑**。分层约束见 docs/ARCHITECTURE.md。
package bind

import (
	"context"
	"errors"
	"strings"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/appstate"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/streaming"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/vault"
)

// 错误码取值：前端 src/lib/api.ts 按 code 分支（幂等重试/文案分级），
// message 为可直接展示的中文（与 Python 端错误文案逐字对齐）。
const (
	CodeLocked       = "locked"         // 需先连接密库
	CodeBusy         = "busy"           // 上一轮独占操作未完成
	CodeNoResume     = "no-resume"      // 没有可续传任务
	CodeSyncDirUnset = "sync-dir-unset" // 未设置本地同步目录
	CodeBadPassword  = "bad-password"   // 主密码/恢复码身份校验失败
	CodeNoVault      = "no-vault"       // 目标位置不存在密库
	CodeVaultExists  = "vault-exists"   // 目标位置已有密库
	CodeBadRecovery  = "bad-recovery"   // 恢复码无效
	CodeNotFound     = "not-found"      // 远端路径不存在
	CodeNotDir       = "not-dir"        // 目标是文件而非目录
	CodeIsDir        = "is-dir"         // 目标是目录而非文件
	CodeRange        = "range"          // 非法字节范围（内部错误）
	CodeNotVaultFile = "not-vault-file" // 不是合法的加密容器
	CodeBackend      = "backend"        // 后端故障（可重试）
	CodeTimeout      = "timeout"        // 网络操作超时
	CodeInternal     = "internal"       // 其余未分类错误
)

// ApiError 是前端可见的结构化错误（code 分支 + message 展示）。
type ApiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error 实现 error 接口。服务端只把 err.Error() 字符串带给前端，
// 故 code 以 [code] 前缀编码进消息，api.ts 解包还原结构化字段。
func (e *ApiError) Error() string { return "[" + e.Code + "] " + e.Message }

// Wrap 把 core 层错误分类映射为 ApiError；nil 与已包装错误原样返回。
// 哨兵按最具体优先排列：storage.ErrNotFound 会同时被 vault/streaming
// 的包装错误裹住，errors.Is 在 unwrap 链上都能命中，顺序无歧义。
func Wrap(err error) error {
	if err == nil {
		return nil
	}
	var ae *ApiError
	if errors.As(err, &ae) {
		return err
	}
	code := CodeInternal
	switch {
	case errors.Is(err, appstate.ErrLocked):
		code = CodeLocked
	case errors.Is(err, appstate.ErrBusy):
		code = CodeBusy
	case errors.Is(err, appstate.ErrNoResume):
		code = CodeNoResume
	case errors.Is(err, appstate.ErrSyncDirUnset):
		code = CodeSyncDirUnset
	case errors.Is(err, vault.ErrBadPassword):
		code = CodeBadPassword
	case errors.Is(err, vault.ErrBadRecovery):
		code = CodeBadRecovery
	case errors.Is(err, vault.ErrNoVault):
		code = CodeNoVault
	case errors.Is(err, vault.ErrVaultExists):
		code = CodeVaultExists
	case errors.Is(err, storage.ErrNotFound):
		code = CodeNotFound
	case errors.Is(err, storage.ErrNotDir):
		code = CodeNotDir
	case errors.Is(err, storage.ErrIsDir):
		code = CodeIsDir
	case errors.Is(err, storage.ErrRange):
		code = CodeRange
	case errors.Is(err, streaming.ErrNotVaultFile):
		code = CodeNotVaultFile
	case errors.Is(err, storage.ErrBackend):
		code = CodeBackend
	case errors.Is(err, context.DeadlineExceeded):
		code = CodeTimeout
	}
	return &ApiError{Code: code, Message: friendlyMessage(code, err)}
}

// friendlyMessage 将底层英文/技术错误转换为面向个人用户的中文可操作提示；
// 对本仓已生成的明确中文业务文案原样保留。
func friendlyMessage(code string, err error) string {
	raw := err.Error()
	low := strings.ToLower(raw)

	switch {
	case code == CodeTimeout || errors.Is(err, context.DeadlineExceeded) || strings.Contains(low, "context deadline exceeded") || strings.Contains(low, "client.timeout"):
		return "网络请求超时，请检查网络连接或存储服务状态后重试"
	case errors.Is(err, context.Canceled) || strings.Contains(low, "context canceled"):
		return "操作已取消"
	case strings.Contains(raw, "HTTP 401") || strings.Contains(low, "unauthorized"):
		return "存储服务认证失败（HTTP 401），请核对账号、密码或重新授权"
	case strings.Contains(raw, "HTTP 403"):
		return "无权访问目标存储路径（HTTP 403），请检查账号目录权限"
	case strings.Contains(raw, "HTTP 404") && code == CodeBackend:
		return "远端路径不存在（HTTP 404），请核对存储地址或刷新目录"
	case strings.Contains(raw, "HTTP 413"):
		return "单个分卷体积超过存储服务器限制（HTTP 413），请在设置中调小分卷尺寸后重试"
	case strings.Contains(raw, "HTTP 429") || strings.Contains(raw, "errno=31034") || strings.Contains(raw, "errno=31326") || strings.Contains(raw, "errno=-62"):
		return "请求过于频繁，已被云端限流，请稍候片刻再重试"
	case strings.Contains(raw, "HTTP 507"):
		return "云端存储空间不足（HTTP 507），请清理空间后重试"
	case strings.Contains(raw, "HTTP 500") || strings.Contains(raw, "HTTP 502") || strings.Contains(raw, "HTTP 503") || strings.Contains(raw, "HTTP 504"):
		return "存储服务器暂时不可用（5xx），请稍后重试"
	case strings.Contains(raw, "errno=111") || (strings.Contains(low, "access_token") && strings.Contains(raw, "过期")):
		return "百度网盘授权已失效，请在向导或设置中重新授权"
	case strings.Contains(low, "no space left") || strings.Contains(low, "not enough space") || strings.Contains(low, "disk full"):
		return "本地磁盘空间不足，请清理磁盘空间或调整缓存目录后重试"
	case strings.Contains(low, "access is denied") || strings.Contains(low, "permission denied"):
		return "本地文件或目录访问权限不足，请检查权限或更换目录"
	case strings.Contains(low, "connection refused") || strings.Contains(low, "actively refused"):
		return "无法连接到存储服务器（连接被拒绝），请确认服务已启动且地址端口正确"
	case strings.Contains(low, "no such host") || strings.Contains(low, "lookup "):
		return "无法解析存储服务器域名，请检查网络或地址拼写"
	case strings.Contains(low, "tls:") || strings.Contains(low, "x509:"):
		return "HTTPS 证书校验失败，请检查服务器证书或系统时间是否正确"
	case strings.Contains(low, "connection reset") || strings.Contains(low, "forcibly closed") || strings.Contains(low, "unexpected eof"):
		return "网络连接中途断开，请检查网络稳定性后重试"
	}
	return raw
}
