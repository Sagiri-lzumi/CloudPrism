package appstate

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/vault"
)

// unlockLimiter 限制主密码 / 恢复码解锁的并发度与连续失败指数退避，
// 防止远程攻击者并发触发 20 万轮 PBKDF2 耗尽 CPU 或暴力撞库。
type unlockLimiter struct {
	sem chan struct{}

	mu         sync.Mutex
	fails      int
	blockedTil time.Time
}

const (
	maxUnlockConcurrent = 2
	unlockBackoffAfter  = 3
	maxUnlockBackoff    = 30 * time.Second
)

func newUnlockLimiter() *unlockLimiter {
	return &unlockLimiter{sem: make(chan struct{}, maxUnlockConcurrent)}
}

// acquire 检查退避窗口并占用一个并发槽；释放槽位由返回的 release 函数负责。
func (l *unlockLimiter) acquire(ctx context.Context) (func(), error) {
	l.mu.Lock()
	rem := time.Until(l.blockedTil)
	l.mu.Unlock()
	if rem > 0 {
		secs := int(rem.Round(time.Second).Seconds())
		if secs < 1 {
			secs = 1
		}
		return nil, fmt.Errorf("%w：密码尝试过于频繁，请 %d 秒后再试", ErrBusy, secs)
	}
	select {
	case l.sem <- struct{}{}:
		return func() { <-l.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// acquireSlot 仅占用 PBKDF2 并发槽位（不触发密码错误退避窗口），用于新建密库等高开销派生限流。
func (l *unlockLimiter) acquireSlot(ctx context.Context) (func(), error) {
	select {
	case l.sem <- struct{}{}:
		return func() { <-l.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// record 根据本次解锁结果更新退避状态（成功立即清零；密码/恢复码错误递增退避）。
func (l *unlockLimiter) record(err error, isAuthFailure func(error) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil {
		l.fails = 0
		l.blockedTil = time.Time{}
		return
	}
	if !isAuthFailure(err) {
		return
	}
	l.fails++
	if l.fails >= unlockBackoffAfter {
		shift := l.fails - unlockBackoffAfter
		if shift > 4 {
			shift = 4
		}
		d := (2 * time.Second) << uint(shift)
		if d > maxUnlockBackoff {
			d = maxUnlockBackoff
		}
		l.blockedTil = time.Now().Add(d)
	}
}

func isVaultAuthErr(err error) bool {
	return errors.Is(err, vault.ErrBadPassword) || errors.Is(err, vault.ErrBadRecovery)
}
