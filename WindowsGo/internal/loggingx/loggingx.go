// Package loggingx 提供应用日志设施：文件轮转输出 + 敏感值脱敏。
//
// 对应 Python 端 logging + faulthandler crash.log 的职责（差异清单 ④）：
//   - 轮转：单文件上限 2MB，保留 2 份旧文件（盘上共 3 份），防止日志无限增长；
//   - 脱敏：主密码 / 令牌 / 恢复码等敏感属性值一律打 ****，
//     避免「密码错误重试」类日志把用户秘密写进明文文件；
//   - 降级：data/ 不可写时日志写进 io.Discard，绝不让日志故障拖垮启动。
package loggingx

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// 轮转参数。
const (
	// MaxSize 单文件字节上限。
	MaxSize = 2 << 20
	// Keep 盘上保留的旧文件份数（不含当前文件）。
	Keep = 2
	// FileName 日志文件名（轮转产物为 FileName.1 / FileName.2）。
	FileName = "cloudprism.log"
)

// sensitiveKeys 属性键命中任一子串（大小写不敏感）即整体打码。
var sensitiveKeys = []string{
	"password", "passwd", "token", "secret",
	"recovery", "master", "credential",
}

// New 在 dataDir/logs/ 下构造应用日志器，返回 (logger, 关闭函数)。
//
// 目录创建或文件打开失败时降级为静默日志器（写 Discard），调用方无需
// 感知失败——便携目录不可写属于「降级不崩溃」范畴。关闭函数在进程退出
// 前调用以释放文件句柄；降级路径返回的关闭函数为空操作。
func New(dataDir string) (*slog.Logger, func()) {
	opts := &slog.HandlerOptions{Level: slog.LevelInfo}
	dir := filepath.Join(dataDir, "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return slog.New(slog.NewTextHandler(io.Discard, opts)), func() {}
	}
	w, err := newRotator(filepath.Join(dir, FileName), MaxSize, Keep)
	if err != nil {
		return slog.New(slog.NewTextHandler(io.Discard, opts)), func() {}
	}
	return slog.New(&redactHandler{Handler: slog.NewTextHandler(w, opts)}), func() { _ = w.Close() }
}

// ---------------------------------------------------------------------------
// 脱敏 handler
// ---------------------------------------------------------------------------

// redactHandler 包装底层 handler：Handle 前遍历记录属性，命中敏感键名
// 的属性值替换为固定掩码。不修改原记录（slog 约定记录不可变），而是
// 复制出一份清洗后的新记录再下传。
type redactHandler struct {
	slog.Handler
}

// Handle 清洗记录消息与属性后交给被包装 handler。
func (h *redactHandler) Handle(ctx context.Context, r slog.Record) error {
	msg := sensitiveQueryRe.ReplaceAllString(r.Message, "${1}****")
	clean := slog.NewRecord(r.Time, r.Level, msg, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		clean.AddAttrs(redact(a))
		return true
	})
	return h.Handler.Handle(ctx, clean)
}

// WithAttrs 逐项脱敏后再下传。
//
// 必须重写：本类型**嵌入** slog.Handler，不重写时该方法会直接透传到底层
// handler —— 于是 logger.With("token", x) 绑定的属性完全绕过 Handle 里的
// 脱敏（脱敏只看 Handle 收到的 Attrs），"只要用 With 就不打码" 是条隐蔽的
// 泄密缝。WithGroup 同理。
func (h *redactHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, 0, len(attrs))
	for _, a := range attrs {
		clean = append(clean, redact(a))
	}
	return &redactHandler{Handler: h.Handler.WithAttrs(clean)}
}

// WithGroup 保持包装层，避免组内属性回落到未脱敏的底层 handler。
func (h *redactHandler) WithGroup(name string) slog.Handler {
	return &redactHandler{Handler: h.Handler.WithGroup(name)}
}

// sensitiveQueryRe 兜底匹配任意字符串值（如 *url.Error 文本）中的敏感查询参数（含流媒体签名 mt）。
var sensitiveQueryRe = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|client_secret|token|mt|code|password|passwd|secret)=)([^&\s"']+)`)

// redact 判定属性是否需要打码（支持 KindGroup 递归与字符串值内敏感查询参数兜底清洗）。
//
// 键名按小写做子串匹配：调用方习惯各异（masterPassword / master_pw /
// password 等），子串匹配最稳；误伤风险极小（日志键名都由本仓代码控制）。
func redact(a slog.Attr) slog.Attr {
	k := strings.ToLower(a.Key)
	for _, s := range sensitiveKeys {
		if strings.Contains(k, s) {
			return slog.Attr{Key: a.Key, Value: slog.StringValue("****")}
		}
	}
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindGroup:
		gs := v.Group()
		clean := make([]slog.Attr, len(gs))
		for i, g := range gs {
			clean[i] = redact(g)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(clean...)}
	case slog.KindString:
		s := v.String()
		if replaced := sensitiveQueryRe.ReplaceAllString(s, "${1}****"); replaced != s {
			return slog.Attr{Key: a.Key, Value: slog.StringValue(replaced)}
		}
	case slog.KindAny:
		switch val := v.Any().(type) {
		case error:
			if val != nil {
				s := val.Error()
				if replaced := sensitiveQueryRe.ReplaceAllString(s, "${1}****"); replaced != s {
					return slog.Attr{Key: a.Key, Value: slog.StringValue(replaced)}
				}
			}
		case fmt.Stringer:
			if val != nil {
				s := val.String()
				if replaced := sensitiveQueryRe.ReplaceAllString(s, "${1}****"); replaced != s {
					return slog.Attr{Key: a.Key, Value: slog.StringValue(replaced)}
				}
			}
		}
	}
	return a
}

// ---------------------------------------------------------------------------
// 轮转 writer
// ---------------------------------------------------------------------------

// rotator 是写日志文件的 io.Writer：累计大小超过 max 时把旧文件顺延改名
// （.2 丢弃），当前文件重开。并发安全（slog 可能多 goroutine 调用）。
type rotator struct {
	mu   sync.Mutex
	path string // 当前日志文件完整路径
	keep int    // 保留旧文件份数
	max  int64  // 单文件字节上限
	file *os.File
	size int64 // 当前文件已写字节
}

// newRotator 打开（或创建）日志文件并构造轮转器。
func newRotator(path string, max int64, keep int) (*rotator, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &rotator{path: path, keep: keep, max: max, file: f, size: st.Size()}, nil
}

// Write 写日志；若追加将越过上限则先轮转再写。
func (r *rotator) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil {
		// 上次轮转异常曾关闭句柄：尝试重开自愈，避免后续日志永久静默丢失
		if err := r.reopenAppend(); err != nil {
			return 0, err
		}
	}
	if r.size > 0 && r.size+int64(len(p)) > r.max {
		if err := r.rotate(); err != nil {
			// 轮转失败（常见于 Windows 杀毒/编辑器短暂占用）：尽力重开原文件继续记录
			_ = r.reopenAppend()
			if r.file == nil {
				return 0, err
			}
		}
	}
	n, err := r.file.Write(p)
	r.size += int64(n)
	return n, err
}

// reopenAppend 以追加模式重开当前日志文件，恢复写入能力。
func (r *rotator) reopenAppend() error {
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	r.file = f
	r.size = st.Size()
	return nil
}

// rotate 顺延旧文件并重开当前文件：
//
//	base.keep-1 → 删除；base.i → base.(i+1)（倒序，避免覆盖）；base → base.1
//
// Windows 的 rename 不覆盖已存在目标，故每次改名先删目标（幂等无害）。
func (r *rotator) rotate() error {
	if r.file != nil {
		err := r.file.Close()
		r.file = nil
		if err != nil {
			return err
		}
	}
	for i := r.keep - 1; i >= 1; i-- {
		old := numberedPath(r.path, i)
		if _, err := os.Stat(old); err == nil {
			next := numberedPath(r.path, i+1)
			_ = os.Remove(next) // 目标已存在（keep 边界）先删除
			if err := os.Rename(old, next); err != nil {
				return err
			}
		}
	}
	first := numberedPath(r.path, 1)
	_ = os.Remove(first)
	if err := os.Rename(r.path, first); err != nil {
		return err
	}
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	r.file = f
	r.size = 0
	return nil
}

// numberedPath 计算第 n 份轮转文件的路径（n 从 1 起）。
func numberedPath(path string, n int) string {
	return path + "." + strconv.Itoa(n)
}

// Close 关闭当前日志文件。
func (r *rotator) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil {
		return nil
	}
	err := r.file.Close()
	r.file = nil
	return err
}

// ReadTail 读取 dataDir/logs/cloudprism.log 末尾最多 maxBytes 字节（日志文件写入时已全量脱敏），
// 供本机「设置 → 关于」界面查看诊断信息；返回 (内容, 日志文件路径, 错误)。
func ReadTail(dataDir string, maxBytes int) (string, string, error) {
	if maxBytes <= 0 || maxBytes > 256<<10 {
		maxBytes = 64 << 10
	}
	logPath := filepath.Join(dataDir, "logs", FileName)
	f, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", logPath, nil
		}
		return "", logPath, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", logPath, err
	}
	size := st.Size()
	start := int64(0)
	if size > int64(maxBytes) {
		start = size - int64(maxBytes)
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return "", logPath, err
	}
	buf, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)))
	if err != nil {
		return "", logPath, err
	}
	text := string(buf)
	// 从中间截断时跳过残缺首行，保持行对齐与 UTF-8 整洁
	if start > 0 {
		if idx := strings.IndexByte(text, '\n'); idx >= 0 && idx+1 < len(text) {
			text = text[idx+1:]
		}
	}
	return text, logPath, nil
}
