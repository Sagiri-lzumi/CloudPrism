package storage

import (
	"context"
	"io"
	"net/url"
	"sync"
	"time"
)

// idleIOTimeout 是单次 HTTP 响应体读取或请求体写入的无进展空闲超时阈值：
// 只要连接仍在持续收发字节就会喂狗续期（支持慢网大文件传输）；一旦休眠唤醒或
// 移动网络黑洞导致连接连续 45 秒零字节进展，立刻取消请求释放工作槽位并允许重试。
var idleIOTimeout = 45 * time.Second

// newIdleWatchdog 派生带空闲看门狗的子上下文。
// 每次 IO 有正字节进展调用 feed() 重置计时器；结束时必须调用 stop() 释放定时器。
func newIdleWatchdog(parent context.Context, idle time.Duration) (ctx context.Context, feed func(), stop func()) {
	if parent == nil {
		parent = context.Background()
	}
	if idle <= 0 {
		return parent, func() {}, func() {}
	}
	cctx, cancel := context.WithCancel(parent)
	var mu sync.Mutex
	stopped := false
	timer := time.AfterFunc(idle, cancel)

	feed = func() {
		mu.Lock()
		if !stopped {
			timer.Reset(idle)
		}
		mu.Unlock()
	}
	stop = func() {
		mu.Lock()
		if !stopped {
			stopped = true
			timer.Stop()
		}
		mu.Unlock()
		cancel()
	}
	return cctx, feed, stop
}

// watchdogReader 包装 io.Reader：每次读出字节喂狗，并按字节/时间节流上报累计读取字节数。
type watchdogReader struct {
	r        io.Reader
	feed     func()
	onBytes  func(int64)
	sent     int64
	lastSent int64
	lastAt   time.Time
}

func newWatchdogReader(r io.Reader, feed func(), onBytes func(int64)) *watchdogReader {
	return &watchdogReader{r: r, feed: feed, onBytes: onBytes}
}

func (w *watchdogReader) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	if n > 0 {
		if w.feed != nil {
			w.feed()
		}
		w.sent += int64(n)
		if w.onBytes != nil {
			now := time.Now()
			if w.sent-w.lastSent >= 64<<10 || now.Sub(w.lastAt) >= 80*time.Millisecond {
				w.lastSent = w.sent
				w.lastAt = now
				w.onBytes(w.sent)
			}
		}
	}
	return n, err
}

// redactURLString 脱敏 URL 中的内嵌认证凭据（如 https://user:pass@host），
// 避免错误信息或日志泄露明文账号密码。
func redactURLString(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Redacted()
}
