package thumb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cryptox"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/protocol"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/session"
)

// 磁盘缓存文件扩展名与 GCM 载荷布局（对照 thumbnail.py:105-115）：
// 文件 = nonce(12) + tag(16) + 密文；文件名 = <sha256hex>.cthumb。
const (
	cacheExt            = ".cthumb"
	nonceLen            = 12
	gcmTagLen           = 16
	defaultMaxMem       = 200             // 内存 LRU 上限（对照 thumbnail.py:53）
	defaultMaxDiskBytes = 64 << 20        // 单密库缩略图磁盘缓存默认上限 64 MiB，防无限增长
	defaultNegTTL       = 5 * time.Minute // 不可解码/超限图负缓存时长，防列表反复重下
	defaultMaxNeg       = 512             // 负缓存条目上限
	maxConcurrentFetch  = 6               // 缩略图远端拉取并发上限，避免突发打满带宽
)

// negEntry 记录某远端路径的失败负缓存（仅缓存格式/超限等确定性失败，不缓存网络故障）。
type negEntry struct {
	err   string
	until time.Time
}

// thumbFlight 用于同键并发缩略图请求的单飞合并。
type thumbFlight struct {
	done chan struct{}
	data []byte
	err  error
}

// cacheSalt 磁盘缓存密钥派生用固定盐（密钥本体来自会话主密码，盐不敏感；
// 与 Python _CACHE_SALT = sha256("cloudprism-thumb-cache")[:16] 逐字节一致）。
var cacheSalt = func() []byte {
	sum := sha256.Sum256([]byte("cloudprism-thumb-cache"))
	return sum[:16]
}()

// Cache 是缩略图两级缓存（内存 LRU + 加密磁盘），与一次会话绑定。
//
// 锁库后应丢弃实例（密钥随会话销毁）；并发安全，可被多个列表请求共享。
// 磁盘读写失败一律静默（缓存是性能优化而非正确性依赖），对照
// thumbnail.py:108-131 的吞异常语义。
type Cache struct {
	sess *session.Session
	dir  string

	mu           sync.Mutex
	key          []byte // 惰性派生（PBKDF2 较重）
	clearGen     uint64 // 失效/清空代际：防单飞在途拉取在删图/清缓存后回写陈旧缩略图
	maxDiskBytes int64  // 磁盘缩略图配额上限（字节，<=0 表示不限）
	writesSince  int    // 节流触发磁盘淘汰计数，避免每次落盘全扫目录
	mem          map[string][]byte
	paths        map[string]string       // key -> remotePath（支持目录重命名/删除按前缀失效）
	order        []string                // LRU 顺序（队尾最新）
	failed       map[string]negEntry     // 失败负缓存（key=KeyFor(remote)）
	inflight     map[string]*thumbFlight // 并发去重单飞表
	sem          chan struct{}           // 远端拉取并发闸门
}

// NewCache 构造缓存；dir 为磁盘缓存目录（上层传 data/cache/thumbs/<scope>）。
func NewCache(sess *session.Session, dir string) *Cache {
	return &Cache{
		sess:         sess,
		dir:          dir,
		maxDiskBytes: defaultMaxDiskBytes,
		mem:          make(map[string][]byte, defaultMaxMem),
		paths:        make(map[string]string, defaultMaxMem),
		order:        make([]string, 0, defaultMaxMem),
		failed:       make(map[string]negEntry),
		inflight:     make(map[string]*thumbFlight),
		sem:          make(chan struct{}, maxConcurrentFetch),
	}
}

// SetMaxDiskBytes 设置磁盘缩略图缓存配额（字节）并按需触发 LRU 淘汰。
func (c *Cache) SetMaxDiskBytes(limit int64) {
	c.mu.Lock()
	c.maxDiskBytes = limit
	c.mu.Unlock()
	if limit > 0 {
		c.enforceDiskLimit()
	}
}

// DiskStats 统计当前作用域缩略图目录中 .cthumb 加密文件的总字节数与条目数。
func (c *Cache) DiskStats() (totalBytes int64, entries int) {
	c.mu.Lock()
	dir := c.dir
	c.mu.Unlock()
	if dir == "" {
		return 0, 0
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), cacheExt) {
			continue
		}
		if info, err := e.Info(); err == nil {
			totalBytes += info.Size()
			entries++
		}
	}
	return totalBytes, entries
}

// enforceDiskLimit 检查磁盘缩略图占用是否超出配额；超出时按 ModTime 最旧优先淘汰至 85% 水位。
func (c *Cache) enforceDiskLimit() {
	c.mu.Lock()
	dir := c.dir
	limit := c.maxDiskBytes
	c.mu.Unlock()
	if dir == "" || limit <= 0 {
		return
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type diskItem struct {
		path  string
		size  int64
		mtime time.Time
	}
	var items []diskItem
	var total int64
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), cacheExt) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		sz := info.Size()
		total += sz
		items = append(items, diskItem{
			path:  filepath.Join(dir, e.Name()),
			size:  sz,
			mtime: info.ModTime(),
		})
	}
	if total <= limit {
		return
	}
	// 按修改时间升序（最久未访问在前）淘汰至 85% 目标水位，减少频繁触发
	sort.Slice(items, func(i, j int) bool { return items[i].mtime.Before(items[j].mtime) })
	target := limit * 85 / 100
	for _, it := range items {
		if total <= target {
			break
		}
		if os.Remove(it.path) == nil {
			total -= it.size
		}
	}
}

// KeyFor 缓存键：远端路径的 sha256 十六进制（对照 thumbnail.py:67-70）。
func KeyFor(remotePath string) string {
	sum := sha256.Sum256([]byte(remotePath))
	return hex.EncodeToString(sum[:])
}

// Get 命中返回缩略图明文（内存优先，其次磁盘解密）；未命中返回 nil。
func (c *Cache) Get(remotePath string) []byte {
	key := KeyFor(remotePath)

	c.mu.Lock()
	if data, ok := c.mem[key]; ok {
		c.touchLocked(key)
		c.mu.Unlock()
		return data
	}
	c.mu.Unlock()

	data := c.readDisk(key)
	if data != nil {
		c.putMem(key, remotePath, data)
	}
	return data
}

// Put 写入两级缓存（磁盘为加密形态）；磁盘失败静默。
func (c *Cache) Put(remotePath string, data []byte) {
	key := KeyFor(remotePath)
	c.putMem(key, remotePath, data)
	c.writeDisk(key, data)
}

// putIfGen 仅当失效代际仍等于 gen 时写入两级缓存，防止删图/清缓存后在途单飞结果复活旧缩略图。
func (c *Cache) putIfGen(remotePath string, data []byte, gen uint64) {
	key := KeyFor(remotePath)
	c.mu.Lock()
	if c.clearGen != gen {
		c.mu.Unlock()
		return
	}
	c.putMemLocked(key, remotePath, data)
	c.mu.Unlock()
	c.writeDiskIfGen(key, data, gen, true)
}

// Remove 丢弃某个远端路径的缩略图缓存（内存 + 磁盘），幂等。
//
// 与分块读缓存同一理由：键只是远端路径本身，没有任何内容校验 ⇒ 远端对象被
// **同尺寸覆盖**（路径不变、大小不变）后，旧缩略图会被继续命中，界面显示的
// 是上一版画面。上传/重命名/删除成功后必须显式失效。
func (c *Cache) Remove(remotePath string) {
	key := KeyFor(remotePath)

	c.mu.Lock()
	c.clearGen++
	delete(c.mem, key)
	delete(c.paths, key)
	delete(c.failed, key)
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.mu.Unlock()

	_ = os.Remove(filepath.Join(c.dir, key+cacheExt))
}

// RemovePrefix 丢弃指定目录前缀及其子路径的缩略图缓存（内存 + 对应磁盘文件）。
func (c *Cache) RemovePrefix(prefix string) {
	normPrefix := trimSlashStr(prefix)
	if normPrefix == "" {
		return
	}
	sub := normPrefix + "/"
	c.Remove(prefix)

	var keys []string
	c.mu.Lock()
	c.clearGen++
	for k, rp := range c.paths {
		norm := trimSlashStr(rp)
		if norm == normPrefix || (len(norm) > len(sub) && norm[:len(sub)] == sub) {
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		delete(c.mem, k)
		delete(c.paths, k)
		delete(c.failed, k)
		for i, okk := range c.order {
			if okk == k {
				c.order = append(c.order[:i], c.order[i+1:]...)
				break
			}
		}
	}
	dir := c.dir
	c.mu.Unlock()

	for _, k := range keys {
		_ = os.Remove(filepath.Join(dir, k+cacheExt))
	}
}

func trimSlashStr(s string) string {
	for len(s) > 0 && s[0] == '/' {
		s = s[1:]
	}
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

// Clear 清空内存 LRU、负缓存与磁盘上的全部缩略图缓存文件（设置页「清空缓存」调用）。
func (c *Cache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearGen++
	c.mem = make(map[string][]byte, defaultMaxMem)
	c.paths = make(map[string]string, defaultMaxMem)
	c.order = c.order[:0]
	c.failed = make(map[string]negEntry)
	if c.dir != "" {
		_ = os.RemoveAll(c.dir)
	}
}

// Close 锁库/切换密库时调用：原地清零内存中缓存的缩略图派生密钥并释放 LRU 与负缓存。
func (c *Cache) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearGen++
	if c.key != nil {
		clear(c.key)
		c.key = nil
	}
	c.mem = make(map[string][]byte)
	c.paths = make(map[string]string)
	c.order = nil
	c.failed = make(map[string]negEntry)
}

// isFailed 查询远端路径是否命中未过期的失败负缓存。
func (c *Cache) isFailed(remotePath string) (error, bool) {
	key := KeyFor(remotePath)
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.failed[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(ent.until) {
		delete(c.failed, key)
		return nil, false
	}
	return errors.New(ent.err), true
}

// markFailed 写入失败负缓存（达到上限时先清过期项，必要时重置以保持有界内存）。
func (c *Cache) markFailed(remotePath string, err error) {
	c.mu.Lock()
	gen := c.clearGen
	c.mu.Unlock()
	c.markFailedIfGen(remotePath, err, gen)
}

// markFailedIfGen 仅当失效代际仍匹配 gen 时写入负缓存，并同步清扫 c.paths 中的孤儿键。
func (c *Cache) markFailedIfGen(remotePath string, err error, gen uint64) {
	if err == nil {
		return
	}
	key := KeyFor(remotePath)
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clearGen != gen {
		return
	}
	if c.failed == nil {
		c.failed = make(map[string]negEntry)
	}
	if c.paths == nil {
		c.paths = make(map[string]string, defaultMaxMem)
	}
	if len(c.failed) >= defaultMaxNeg {
		for k, v := range c.failed {
			if now.After(v.until) {
				delete(c.failed, k)
				if _, inMem := c.mem[k]; !inMem {
					delete(c.paths, k)
				}
			}
		}
		if len(c.failed) >= defaultMaxNeg {
			// 重置负缓存时同步清理仅归属负缓存的 c.paths 孤儿条目，防止映射表无界增长
			for k := range c.failed {
				if _, inMem := c.mem[k]; !inMem {
					delete(c.paths, k)
				}
			}
			c.failed = make(map[string]negEntry)
		}
	}
	c.failed[key] = negEntry{err: err.Error(), until: now.Add(defaultNegTTL)}
	// 同时记录负缓存对应远端路径，供目录删除/重命名时 RemovePrefix 一并清除
	c.paths[key] = remotePath
}

// doSingleFlight 合并同一 remotePath 的并发缩略图生成请求，避免重复拉取与解码。
// 采样启动时的 clearGen 传给 fn，防止单飞途中发生删图/清缓存后仍回写陈旧缩略图。
func (c *Cache) doSingleFlight(ctx context.Context, remotePath string, fn func(gen uint64) ([]byte, error)) ([]byte, error) {
	key := KeyFor(remotePath)
	c.mu.Lock()
	if c.inflight == nil {
		c.inflight = make(map[string]*thumbFlight)
	}
	if fl, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-fl.done:
			return fl.data, fl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	gen := c.clearGen
	fl := &thumbFlight{done: make(chan struct{})}
	c.inflight[key] = fl
	c.mu.Unlock()

	data, err := fn(gen)
	fl.data = data
	fl.err = err
	c.mu.Lock()
	delete(c.inflight, key)
	c.mu.Unlock()
	close(fl.done)
	return data, err
}

// ---------------------------------------------------------------------------
// 内部实现
// ---------------------------------------------------------------------------

// touchLocked 把 key 移到 LRU 队尾（调用方须持有 mu）。
func (c *Cache) touchLocked(key string) {
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.order = append(c.order, key)
}

// putMem 写入内存 LRU 并裁剪到上限（对照 thumbnail.py:94-98）。
func (c *Cache) putMem(key, remotePath string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putMemLocked(key, remotePath, data)
}

func (c *Cache) putMemLocked(key, remotePath string, data []byte) {
	if c.paths == nil {
		c.paths = make(map[string]string, defaultMaxMem)
	}
	if _, exists := c.mem[key]; !exists {
		c.order = append(c.order, key)
	} else {
		c.touchLocked(key)
	}
	c.mem[key] = data
	c.paths[key] = remotePath
	for len(c.order) > defaultMaxMem {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.mem, oldest)
		if _, inNeg := c.failed[oldest]; !inNeg {
			delete(c.paths, oldest)
		}
	}
}

// deriveKey 惰性派生 GCM 缓存密钥并返回独立拷贝，防止与并发 Close() 清零 c.key 产生数据竞争。
func (c *Cache) deriveKey() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key == nil {
		raw, err := c.sess.DeriveKey(cacheSalt)
		if err != nil {
			return nil, err
		}
		c.key = make([]byte, protocol.KeyLen)
		copy(c.key, raw[:])
	}
	out := make([]byte, len(c.key))
	copy(out, c.key)
	return out, nil
}

// writeDisk 加密落盘；失败静默（内存缓存仍生效）。
func (c *Cache) writeDisk(key string, data []byte) {
	c.writeDiskIfGen(key, data, 0, false)
}

// writeDiskIfGen 在锁外完成 GCM 加密后，在持锁状态二次核对 clearGen 再原子落盘，
// 防止 Clear()/Remove() 并发清场时旧 singleflight 结果把 .cthumb 复活写回磁盘。
func (c *Cache) writeDiskIfGen(key string, data []byte, gen uint64, checkGen bool) {
	keyMaterial, err := c.deriveKey()
	if err != nil {
		return
	}
	defer clear(keyMaterial) // 用完即清临时派生密钥拷贝
	aead, err := cryptox.NewGCM12(keyMaterial)
	if err != nil {
		return
	}
	// 每次加密取全新随机 nonce（12 字节标准长度）
	nonce := make([]byte, nonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return
	}
	sealed := aead.Seal(nil, nonce, data, nil)
	blob := make([]byte, 0, nonceLen+gcmTagLen+len(data))
	blob = append(blob, nonce...)
	blob = append(blob, sealed...)

	c.mu.Lock()
	defer c.mu.Unlock()
	if checkGen && c.clearGen != gen {
		return
	}
	if c.dir == "" {
		return
	}
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(c.dir, key+cacheExt), blob, 0o600)
	c.writesSince++
	needEvict := c.maxDiskBytes > 0 && c.writesSince >= 20
	if needEvict {
		c.writesSince = 0
	}
	if needEvict {
		go c.enforceDiskLimit()
	}
}

// readDisk 读盘解密；损坏/篡改/缺失返回 nil（对照 thumbnail.py:119-131）。
func (c *Cache) readDisk(key string) []byte {
	fullPath := filepath.Join(c.dir, key+cacheExt)
	blob, err := os.ReadFile(fullPath)
	if err != nil {
		return nil
	}
	if len(blob) <= nonceLen+gcmTagLen {
		return nil
	}
	keyMaterial, err := c.deriveKey()
	if err != nil {
		return nil
	}
	defer clear(keyMaterial) // 用完即清临时派生密钥拷贝
	aead, err := cryptox.NewGCM12(keyMaterial)
	if err != nil {
		return nil
	}
	plain, err := aead.Open(nil, blob[:nonceLen], blob[nonceLen:], nil)
	if err != nil {
		return nil // tag 校验失败：缓存损坏或密钥不匹配
	}
	// 命中磁盘缩略图时惰性刷新 mtime（超过 1 小时才写一次），支撑磁盘 LRU 淘汰准确性
	if st, err := os.Stat(fullPath); err == nil && time.Since(st.ModTime()) > time.Hour {
		now := time.Now()
		_ = os.Chtimes(fullPath, now, now)
	}
	return plain
}
