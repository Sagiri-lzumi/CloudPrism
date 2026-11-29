package bind

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/appstate"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/platform/win"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
)

// Baidu 是百度网盘授权域的薄绑定：独立于 Vault 域以遵守单域 ≤ 12 方法的分层约束。
// oob 授权码模式，凭证经 DPAPI 加密落盘 data/baidu.json。
type Baidu struct {
	st  *appstate.State
	ctx *ContextHolder
}

// NewBaidu 构造百度授权域绑定。
func NewBaidu(st *appstate.State, ctx *ContextHolder) *Baidu {
	return &Baidu{st: st, ctx: ctx}
}

// BaiduAuthInfo 百度授权状态摘要（前端向导/设置页渲染用；AppKey 掩码防误抄）。
type BaiduAuthInfo struct {
	Authorized bool   `json:"authorized"`
	AppKey     string `json:"appKey"`
	AppID      string `json:"appId"`
}

// Status 查询是否已完成百度授权（Load 损坏/缺失一律视为未授权）。
func (b *Baidu) Status() BaiduAuthInfo {
	store := b.st.BaiduCreds()
	if store == nil {
		return BaiduAuthInfo{}
	}
	d := store.Load()
	if d == nil || d.AccessToken == "" {
		return BaiduAuthInfo{}
	}
	return BaiduAuthInfo{
		Authorized: true,
		AppKey:     maskBaiduKey(d.AppKey),
		AppID:      maskBaiduKey(d.AppID),
	}
}

// AuthURL 校验凭证后打开系统浏览器进入百度授权页，返回授权地址。
func (b *Baidu) AuthURL(appID, appKey string) (string, error) {
	b.st.Activity()
	appKey = strings.TrimSpace(appKey)
	if appKey == "" {
		return "", Wrap(errors.New("请先填写 AppKey（必填）"))
	}
	u := storage.BaiduAuthURL(appKey, strings.TrimSpace(appID))
	_ = win.OpenURL(u) // 打开失败不阻断：返回 URL 供前端复制兜底
	return u, nil
}

// SaveAuth 用 oob 授权码换 token 并加密落盘（四凭证 + code 一次提交）。
func (b *Baidu) SaveAuth(appID, appKey, secretKey, signKey, code string) error {
	b.st.Activity()
	appKey, secretKey, code = strings.TrimSpace(appKey), strings.TrimSpace(secretKey), strings.TrimSpace(code)
	if appKey == "" || secretKey == "" {
		return Wrap(errors.New("请填写 AppKey 与 SecretKey"))
	}
	if code == "" {
		return Wrap(errors.New("请粘贴授权页展示的 code"))
	}
	store := b.st.BaiduCreds()
	if store == nil {
		return Wrap(errors.New("百度凭证存储未装配"))
	}
	ctx, cancel := context.WithTimeout(b.ctx.Context(), 60*time.Second)
	defer cancel()
	cred, err := storage.ExchangeBaiduToken(ctx, appKey, secretKey, code)
	if err != nil {
		return Wrap(err)
	}
	cred.AppID, cred.SignKey = strings.TrimSpace(appID), strings.TrimSpace(signKey)
	if err := store.Save(cred); err != nil {
		return Wrap(err)
	}
	return nil
}

// ClearAuth 清除本地百度授权记录（仅删本地凭证，不影响百度云端数据）。
func (b *Baidu) ClearAuth() error {
	b.st.Activity()
	store := b.st.BaiduCreds()
	if store == nil {
		return Wrap(errors.New("百度凭证存储未装配"))
	}
	store.Clear()
	return nil
}

// maskBaiduKey 掩码展示敏感键：超过 4 位只留前 4 位。
func maskBaiduKey(s string) string {
	if len(s) <= 4 {
		return s
	}
	return s[:4] + "…"
}
