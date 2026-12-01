package bind

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/appstate"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/secret"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/settings"
)

// NicRule 描述单张网卡的访问开关与独立监听端口。
// Enabled=true 时该网卡 IP 按 Port（0 表示跟随主回环端口）对外监听；
// Enabled=false 时不监听且访问闸门拒绝该网卡，实现「放行 WireGuard、屏蔽 192 WiFi」等精细管控。
type NicRule struct {
	Iface   string `json:"iface"`
	Enabled bool   `json:"enabled"`
	Port    int    `json:"port"`
}

// Lan 负责远端访问令牌（DPAPI 加密落盘 + 内存缓存）与逐网卡监听规则的持久化。
//
// 职责边界：本域只管配置与令牌存取，不碰网卡枚举与 TCP 监听（由 internal/web.netManager
// 统一执行动态网卡扫描、监听器热重载与访问闸门同步）。
type Lan struct {
	st  *appstate.State
	tok *secret.File

	tokMu     sync.RWMutex
	cachedTok string
}

// NewLan 构造网络配置与令牌存储绑定；tok 为令牌文件读写器（由装配层注入 DPAPI 保护器）。
func NewLan(st *appstate.State, tok *secret.File) *Lan {
	return &Lan{st: st, tok: tok}
}

// Token 返回当前远端访问令牌；优先命中内存缓存（避免 5s 网卡对账反复触发 DPAPI 读盘），
// 不存在或文件损坏时自动生成并落盘（幂等）。
func (l *Lan) Token() (string, error) {
	if l.tok == nil {
		return "", errors.New("访问令牌存储未装配")
	}
	l.tokMu.RLock()
	if l.cachedTok != "" {
		v := l.cachedTok
		l.tokMu.RUnlock()
		return v, nil
	}
	l.tokMu.RUnlock()

	l.tokMu.Lock()
	defer l.tokMu.Unlock()
	if l.cachedTok != "" {
		return l.cachedTok, nil
	}
	if v, ok := l.tok.Load(); ok && v != "" {
		l.cachedTok = v
		return v, nil
	}
	return l.rotateLocked()
}

// Rotate 重新生成访问令牌并落盘，同时更新内存缓存，返回新令牌。
// 旧令牌立即失效，所有已授权远端设备需凭新令牌重新验证。
func (l *Lan) Rotate() (string, error) {
	if l.tok == nil {
		return "", errors.New("访问令牌存储未装配")
	}
	l.tokMu.Lock()
	defer l.tokMu.Unlock()
	return l.rotateLocked()
}

func (l *Lan) rotateLocked() (string, error) {
	tok, err := secret.NewToken()
	if err != nil {
		return "", wrapSync(fmt.Errorf("生成访问令牌失败: %w", err))
	}
	if err := l.tok.Save(tok); err != nil {
		return "", wrapSync(fmt.Errorf("保存访问令牌失败: %w", err))
	}
	l.cachedTok = tok
	return tok, nil
}

// Rules 读取已保存的逐网卡监听规则（缺失或损坏返回空切片，按网卡名去重）。
func (l *Lan) Rules() []NicRule {
	raw := strings.TrimSpace(l.st.Store().Get(settings.KeyNetRules, ""))
	if raw == "" {
		return nil
	}
	var list []NicRule
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil
	}
	return sanitizeNicRules(list)
}

// SaveRules 校验并持久化逐网卡监听规则。端口须为 0（跟随主端口）或 1..65535。
func (l *Lan) SaveRules(rules []NicRule) error {
	for _, r := range rules {
		if r.Port < 0 || r.Port > 65535 {
			return Wrap(fmt.Errorf("网卡 %s 的端口 %d 超出 1-65535 范围", r.Iface, r.Port))
		}
	}
	clean := sanitizeNicRules(rules)
	buf, err := json.Marshal(clean)
	if err != nil {
		return Wrap(err)
	}
	store := l.st.Store()
	store.Set(settings.KeyNetRules, string(buf))
	return wrapSync(store.Sync())
}

// ExtraHosts 读取运行期动态配置的额外放行 Host 列表（如路由器 NAT 端口映射或自定义域名）。
func (l *Lan) ExtraHosts() []string {
	raw := strings.TrimSpace(l.st.Store().Get(settings.KeyNetExtraHosts, ""))
	if raw == "" {
		return nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil
	}
	return sanitizeExtraHosts(list)
}

// SaveExtraHosts 清洗并持久化运行期额外放行 Host 列表（支持热重载，无需重启程序）。
func (l *Lan) SaveExtraHosts(hosts []string) error {
	clean := sanitizeExtraHosts(hosts)
	buf, err := json.Marshal(clean)
	if err != nil {
		return Wrap(err)
	}
	store := l.st.Store()
	store.Set(settings.KeyNetExtraHosts, string(buf))
	return wrapSync(store.Sync())
}

// sanitizeExtraHosts 归一化额外 Host 列表：去空白、小写、剥协议前缀与尾部斜杠、去重。
func sanitizeExtraHosts(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, raw := range in {
		h := strings.ToLower(strings.TrimSpace(raw))
		h = strings.TrimPrefix(h, "http://")
		h = strings.TrimPrefix(h, "https://")
		if idx := strings.IndexByte(h, '/'); idx >= 0 {
			h = h[:idx]
		}
		h = strings.TrimSpace(h)
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

// sanitizeNicRules 清洗空网卡名与重复项（后写覆盖先写），保留配置顺序。
func sanitizeNicRules(in []NicRule) []NicRule {
	out := make([]NicRule, 0, len(in))
	idx := map[string]int{}
	for _, r := range in {
		name := strings.TrimSpace(r.Iface)
		if name == "" {
			continue
		}
		r.Iface = name
		if pos, ok := idx[name]; ok {
			out[pos] = r
			continue
		}
		idx[name] = len(out)
		out = append(out, r)
	}
	return out
}
