package storage

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestIdleWatchdogCancelsOnStallAndFeedsOnProgress(t *testing.T) {
	ctx, feed, stop := newIdleWatchdog(context.Background(), 80*time.Millisecond)
	defer stop()

	// 持续喂狗 120ms，不应触发超时取消
	for i := 0; i < 4; i++ {
		time.Sleep(30 * time.Millisecond)
		feed()
		if ctx.Err() != nil {
			t.Fatalf("持续喂狗期间不应取消: %v", ctx.Err())
		}
	}
	// 停止喂狗超过 80ms，必须自动取消
	time.Sleep(130 * time.Millisecond)
	if ctx.Err() == nil {
		t.Fatal("长时间无字节进展时看门狗应自动取消上下文")
	}
}

func TestRedactURLStringAndBaiduRateLimitErrno(t *testing.T) {
	got := redactURLString("https://alice:supersecret@dav.example.com/dav/a.cpenc")
	if strings.Contains(got, "supersecret") {
		t.Fatalf("URL 脱敏后不应残留明文密码，实得 %q", got)
	}
	for _, code := range []int{31034, 31326, 31360, -62, 429} {
		if !isBaiduRateLimitErrno(code) {
			t.Errorf("百度频控码 %d 应被识别为可退避限流码", code)
		}
	}
	if isBaiduRateLimitErrno(0) || isBaiduRateLimitErrno(-9) {
		t.Error("普通状态码不应被误判为频控码")
	}
}
