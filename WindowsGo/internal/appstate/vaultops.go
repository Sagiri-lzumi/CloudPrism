package appstate

// 密库级操作（密库信息页 / 设置页入口）：重命名、恢复码生成——对照
// app.py _on_rename_vault 与 _on_generate_recovery_code。两者都需重加密
// Marker（秒级派生）并在成功后同步连接上下文与最近记录。
//
// 凭恢复码开库在 connect.go OpenVault 编排（向导连接模式可空恢复码字段），
// 本文件只收口「连接态内」的密库管理动作。

import (
	"context"
	"errors"
	"strings"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/vault"
)

// RenameCurrentVault 修改当前密库名称：重加密 Marker 并覆盖上传（名称随
// 密库文件跨设备保存）。失败时连接上下文不变（对照 Python：异常分支仅弹窗）。
func (s *State) RenameCurrentVault(ctx context.Context, newName string) error {
	conn, err := s.requireConn()
	if err != nil {
		return err
	}
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return errors.New("名称不能为空")
	}
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, opTimeout)
	defer cancel()

	// 重命名需用主密码重加密 Marker：取自会话（密码仅驻内存，不落盘）
	meta, err := vault.NewManager(conn.backend).Rename(
		opCtx, conn.sess.MasterPassword(), newName, conn.vaultPath,
	)
	if err != nil {
		return err
	}

	// 换入新 meta 前先核验当前仍处于同一连接，避免慢操作期间锁库/切库后篡改旧连接或污染最近记录
	s.mu.Lock()
	if s.conn != conn {
		s.mu.Unlock()
		return ErrLocked
	}
	conn.setMeta(meta)
	s.mu.Unlock()
	s.rememberCurrentVault(conn, s.webdavUserOf(conn.backend))
	return nil
}

// RegenerateRecoveryCode 生成/更换恢复码：主密码确认身份后重加密 Marker，
// 返回 4 字符分组的展示码（XXXX-XXXX-…）。新码生效即旧码失效。
// 对照 app.py _on_generate_recovery_code 与 init_wizard 的展示对话框。
func (s *State) RegenerateRecoveryCode(ctx context.Context, masterPassword string) (string, error) {
	// 接入统一解锁限流器：防止远端高频触发 20 万轮 PBKDF2 消耗 CPU 或爆破主密码
	if s.unlockLim != nil {
		release, lerr := s.unlockLim.acquire(ctx)
		if lerr != nil {
			return "", lerr
		}
		defer release()
	}
	conn, err := s.requireConn()
	if err != nil {
		return "", err
	}
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, opTimeout)
	defer cancel()

	mgr := vault.NewManager(conn.backend)
	code, meta, err := mgr.GenerateRecoveryCode(opCtx, masterPassword, conn.vaultPath,
		func(msg string) { s.emit(EventOpProgress, msg) },
	)
	if s.unlockLim != nil {
		s.unlockLim.record(err, isVaultAuthErr)
	}
	if err != nil {
		return "", err // 主密码不符 → ErrBadPassword，绑定层映射文案
	}

	// 标记密库已带恢复码前核验连接未被锁库/切换，防止数据竞争与回写旧连接
	s.mu.Lock()
	if s.conn != conn {
		s.mu.Unlock()
		return "", ErrLocked
	}
	conn.setMeta(meta)
	s.mu.Unlock()
	return vault.FormatRecoveryCode(code), nil
}
