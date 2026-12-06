package streaming

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cryptox"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/protocol"
)

// 令牌化解密代理的端点设计（参考实现的裸路径 GET 在浏览器下的升级）：
//
//	/s/{token}/{display-name}  视频/音频流端点（Range + 流式解密）
//	/t/{token}                 缩略图端点（绑定层用 pkg/thumb 生成 JPEG 后注入）
//	/d/{token}/{display-name}  下载端点（全文件流式解密 + Content-Disposition: attachment）
//
// token 是 32 位十六进制随机值（16 字节 crypto/rand），仅本机代理可见，
// 同时解决三个 Python 版遗留问题：
//  1. 密文路径不暴露（URL 里没有 vault 内路径）；
//  2. display-name 提供明文展示名，代理据此推断 Content-Type
//     （Chromium <video> 强依赖 MIME，Python 恒发 octet-stream 会黑屏）；
//  3. 注册时（而非每个 Range 请求时）完成文件头/大小/密钥的一次性获取与
//     缓存 —— handler 零后端往返，播放器高频续请不再打存储后端。
//
// 令牌生命周期由注册方管理：播放结束可 Revoke；锁库必须 RevokeAll
// （届时 key 与入口一并清除，密钥不留存）。
type Kind uint8

const (
	// KindStream 表示媒体流端点（/s/）。
	KindStream Kind = iota
	// KindThumb 表示缩略图端点（/t/）。
	KindThumb
	// KindDownload 表示下载端点（/d/）。
	KindDownload
	// KindZip 表示多文件流式打包下载端点（/d-zip/，Store 无压缩模式）。
	KindZip
)

func (k Kind) String() string {
	switch k {
	case KindThumb:
		return "thumb"
	case KindDownload:
		return "download"
	case KindZip:
		return "zip"
	}
	return "stream"
}

// ZipItem 是流式打包下载（KindZip）中的单个成员文件描述符。
type ZipItem struct {
	RemotePath  string
	DisplayName string
	Header      *cryptox.Header
	CipherSize  int64
	Key         [protocol.KeyLen]byte
}

// MaxEntries 是令牌注册表容量上限；触及上限时按 LastUsed LRU 淘汰最久未用条目。
const MaxEntries = 4096

// Entry 是注册表里的一条令牌记录。
//
// 所有字段在注册时填好、此后只读 —— handler 与并发请求共享同一 entry，
// 无写路径即无锁（Python 用 ProxyState._lock 保护 header/size 缓存，
// Go 把缓存收敛到 entry，锁只存在于注册表结构本身）。
type Entry struct {
	Kind        Kind
	Token       string                // 32 位十六进制
	RemotePath  string                // 后端相对路径（密文）
	DisplayName string                // 明文展示名（MIME 推断依据）
	Header      *cryptox.Header       // 已解析文件头（流端点）
	CipherSize  int64                 // 密文文件总字节
	Key         [protocol.KeyLen]byte // 派生密钥（流端点；Revoke 时清零）
	ZipItems    []ZipItem             // 仅 KindZip 使用：打包成员列表（Revoke 时逐项清零密钥）
	Payload     []byte                // 缩略图 JPEG（缩略图端点）
	ContentType string                // 缩略图 Content-Type
	Created     time.Time
	LastUsed    time.Time // 最近一次命中/访问时间，用于注册表满时 LRU 淘汰
	refs        int       // 服务端引用计数（受 Registry.mu 保护），防多标签/多设备互相吊销
}

// URLPath 返回本端点在代理上的相对 URL（不含 host 前缀）。
//
// display-name 参与路径只为可读性（复制链接/书签时知道内容是什么），
// 服务端按 token 找 entry，尾巴内容不参与任何判定，因此 URL 编码后
// 即便个别字符被客户端改写也不影响播放。
func (e *Entry) URLPath() string {
	switch e.Kind {
	case KindThumb:
		return "/t/" + e.Token
	case KindDownload:
		return "/d/" + e.Token + "/" + url.PathEscape(e.DisplayName)
	case KindZip:
		return "/d-zip/" + e.Token + "/" + url.PathEscape(e.DisplayName)
	}
	return "/s/" + e.Token + "/" + url.PathEscape(e.DisplayName)
}

// dispose 释放敏感内容：派生密钥清零（含 KindZip 全部成员密钥）。
// 调用方须持有注册表写锁或已把 entry 摘出。
func (e *Entry) dispose() {
	Scrub(e.Key[:])
	for i := range e.ZipItems {
		Scrub(e.ZipItems[i].Key[:])
	}
}

// newToken 生成 32 位十六进制随机令牌。
func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Registry 是令牌注册表（并发安全）。
//
// 同 (kind, 远端路径) 幂等：重复注册返回既有 entry（前端重复调用不会
// 堆积）。注意幂等建立在「注册后文件内容不变」的假设上 —— 若远端文件
// 被重新上传/覆盖，需先 Revoke 旧令牌再注册（注册会重新拉取文件头）。
type Registry struct {
	mu      sync.RWMutex
	byToken map[string]*Entry
	byKey   map[string]string // "kind\x00path" → token（幂等判重）
}

// NewRegistry 构造空注册表。
func NewRegistry() *Registry {
	return &Registry{
		byToken: make(map[string]*Entry),
		byKey:   make(map[string]string),
	}
}

// Add 注册新 entry 或返回同路径既有 entry。
//
// 幂等命中的 entry 与传入的 e 内容无关，调用方应直接使用返回值；
// 注册表达到上限 MaxEntries 时按 LastUsed LRU 淘汰最久未用的条目（并清零其密钥），
// 防止长期挂机后因客户端异常断连遗留令牌而整体不可用。
func (r *Registry) Add(e *Entry) (*Entry, error) {
	key := tokenKey(e.Kind, e.RemotePath)
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if tok, ok := r.byKey[key]; ok {
		existing := r.byToken[tok]
		existing.refs++
		existing.LastUsed = now
		// 丢弃新 entry 前清零其临时拷贝的派生密钥
		e.dispose()
		return existing, nil
	}
	if len(r.byToken) >= MaxEntries {
		r.evictOldestLocked()
	}
	if e.Created.IsZero() {
		e.Created = now
	}
	e.LastUsed = now
	e.refs = 1
	r.byToken[e.Token] = e
	r.byKey[key] = e.Token
	return e, nil
}

// evictOldestLocked 淘汰最久未使用的条目并清零密钥（调用方须持 r.mu 写锁）。
func (r *Registry) evictOldestLocked() {
	var oldestTok string
	var oldestAt time.Time
	for tok, e := range r.byToken {
		t := e.LastUsed
		if t.IsZero() {
			t = e.Created
		}
		if oldestTok == "" || t.Before(oldestAt) {
			oldestTok = tok
			oldestAt = t
		}
	}
	if oldestTok != "" {
		if e, ok := r.byToken[oldestTok]; ok {
			delete(r.byToken, oldestTok)
			delete(r.byKey, tokenKey(e.Kind, e.RemotePath))
			e.dispose()
		}
	}
}

// Get 按令牌查 entry；不存在返回 nil。
func (r *Registry) Get(token string) *Entry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.byToken[token]
}

// Lookup 持锁按值拷贝 entry 并刷新 LastUsed。
//
// 按值拷贝 [32]byte Key 消除与并发 Revoke/RevokeAll 调用 e.dispose() 清零
// 之间的数据竞争：调用方在构造完 CTR 密码器后应立即 Scrub 副本中的 Key。
func (r *Registry) Lookup(token string) (Entry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.byToken[token]
	if !ok {
		return Entry{}, false
	}
	e.LastUsed = time.Now()
	cp := *e
	if len(e.ZipItems) > 0 {
		// 深拷贝 ZipItems 切片，防止请求结束后 Scrub 副本密钥与并发请求/Revoke 竞争
		cp.ZipItems = make([]ZipItem, len(e.ZipItems))
		copy(cp.ZipItems, e.ZipItems)
	}
	return cp, true
}

// acquire 按 (kind, path) 幂等查找并递增引用计数；不存在返回 nil。
// 用于 RegisterStream/Thumb/Download 幂等快路径，使跨标签页/多设备共享同令牌时不会互相吊销。
func (r *Registry) acquire(kind Kind, path string) *Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	tok, ok := r.byKey[tokenKey(kind, path)]
	if !ok {
		return nil
	}
	e := r.byToken[tok]
	e.refs++
	e.LastUsed = time.Now()
	return e
}

// Revoke 递减令牌引用计数；仅当最后一个持有者释放（refs <= 0）时才删除入口并清零密钥。
// 写路径覆盖与锁库仍走 RevokePath/RevokePrefix/RevokeAll 强制无条件清除。
func (r *Registry) Revoke(token string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.byToken[token]
	if !ok {
		return
	}
	e.refs--
	if e.refs > 0 {
		return
	}
	delete(r.byToken, token)
	delete(r.byKey, tokenKey(e.Kind, e.RemotePath))
	e.dispose()
}

// RevokeAll 清空注册表（锁库/切换后端时调用，密钥一并清除）。
func (r *Registry) RevokeAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.byToken {
		e.dispose()
	}
	r.byToken = make(map[string]*Entry)
	r.byKey = make(map[string]string)
}

// RevokePath 吊销某个远端路径上的全部条目（三种 Kind 一并扫），幂等。
//
// 幂等注册的假设是「注册后文件内容不变」：Entry 里冻结了注册时刻的文件头
// （salt/iv）、派生密钥与密文大小。远端文件被覆盖后这些全部失效 —— 继续
// 用旧 Entry 解密既不得到旧内容也不得到新内容，而是一串乱码（实测：4 字节
// 覆盖上传后 /s/ 吐出 `J1\xb6^`），Range 数学同样失真。写路径（上传/重命名/
// 删除）完成后必须调用，让下一次预览重新读头注册。
func (r *Registry) RevokePath(path string) {
	norm := strings.Trim(path, "/")
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, kind := range []Kind{KindStream, KindThumb, KindDownload} {
		key := tokenKey(kind, path)
		tok, ok := r.byKey[key]
		if !ok {
			continue
		}
		delete(r.byKey, key)
		if e, ok := r.byToken[tok]; ok {
			delete(r.byToken, tok)
			e.dispose()
		}
	}
	// KindZip 成员文件被覆盖/改名/删除时同步吊销对应打包令牌，避免复用旧头/旧密钥解密
	for tok, e := range r.byToken {
		if e.Kind != KindZip {
			continue
		}
		for i := range e.ZipItems {
			if strings.Trim(e.ZipItems[i].RemotePath, "/") == norm {
				delete(r.byToken, tok)
				delete(r.byKey, tokenKey(e.Kind, e.RemotePath))
				e.dispose()
				break
			}
		}
	}
}

// RevokePrefix 吊销指定路径及其全部子路径（prefix+"/"）上的全部流/缩略图/下载/打包令牌，
// 用于目录重命名或删除后清除子项的陈旧句柄与派生密钥。
func (r *Registry) RevokePrefix(prefix string) {
	norm := strings.Trim(prefix, "/")
	if norm == "" {
		return
	}
	sub := norm + "/"
	match := func(raw string) bool {
		p := strings.Trim(raw, "/")
		return p == norm || strings.HasPrefix(p, sub)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for tok, e := range r.byToken {
		hit := match(e.RemotePath)
		if !hit && e.Kind == KindZip {
			for i := range e.ZipItems {
				if match(e.ZipItems[i].RemotePath) {
					hit = true
					break
				}
			}
		}
		if hit {
			delete(r.byToken, tok)
			delete(r.byKey, tokenKey(e.Kind, e.RemotePath))
			e.dispose()
		}
	}
}

// RevokeKind 吊销指定类型的全部条目（例如清空缓存时同步吊销内存中的 KindThumb 令牌）。
func (r *Registry) RevokeKind(kind Kind) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for tok, e := range r.byToken {
		if e.Kind == kind {
			delete(r.byToken, tok)
			delete(r.byKey, tokenKey(e.Kind, e.RemotePath))
			e.dispose()
		}
	}
}

// Len 返回当前令牌数（测试与诊断用）。
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.byToken)
}

func tokenKey(k Kind, path string) string {
	return fmt.Sprintf("%d\x00%s", k, path)
}
