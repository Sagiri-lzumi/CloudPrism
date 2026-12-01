package appstate

import (
	"encoding/hex"
	"os"
	"path/filepath"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cache"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/paths"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/settings"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/streaming"
)

// 本文件收敛「缓存根目录解析 + 分块缓存装配 + 缓存查询/清理」。
//
// 独立成文件的原因：缓存位置是本项目的**红线**（绝不写系统盘位置），
// 把所有与位置相关的判断集中在一处，便于审计与回归。

// CacheInfo 是缓存运行时信息（设置页展示用）。
type CacheInfo struct {
	Dir     string `json:"dir"`     // 实际生效的缓存根目录
	Scope   string `json:"scope"`   // 当前密库的作用域目录（未连接为空）
	ChunkMB int    `json:"chunkMb"` // 生效的分块大小（MB）
	LimitMB int    `json:"limitMb"` // 容量上限（MB）
	Bytes   int64  `json:"bytes"`   // 已占用字节
	Entries int    `json:"entries"` // 条目数
	Enabled bool   `json:"enabled"` // 分块缓存是否可用
}

// resolveCacheRoot 解析生效的缓存根目录。
//
// 取值顺序：用户配置（cache/path）→ 程序目录旁 data/cache。
// 用户配置若落在系统目录（%TEMP% / %APPDATA% / Program Files 等）则拒绝
// 并回退默认值——这是「缓存绝不写 C 盘系统位置」红线的技术落地。
//
// 返回的 root 恒为非空（最坏情况退回默认值），ok 表示该目录确实可用
// （已确保存在）。ok=false 时调用方应关闭缓存而不是另找位置。
func (s *State) resolveCacheRoot() (root string, ok bool) {
	root = s.cfg.Store.Get(settings.KeyCachePath, "")
	if root != "" {
		if why := paths.ForbiddenCacheDir(root); why != "" {
			s.logWarn("缓存目录被拒绝，回退程序目录旁默认位置", "path", root, "reason", why)
			root = ""
		}
	}
	if root == "" {
		root = paths.DefaultCacheDir()
	}
	dir, ok := paths.EnsureCacheDir(root)
	if !ok {
		return dir, false
	}
	return dir, true
}

// openMediaCache 按当前设置构造分块缓存；失败返回 nil。
//
// 返回 nil 是**合法且安全**的降级：读取链路会退回「直连远端」模式，
// 只是不缓存，功能与正确性完全不受影响。
func (s *State) openMediaCache(conn *connState) *cache.Store {
	root, ok := s.resolveCacheRoot()
	if !ok {
		s.logWarn("缓存目录不可用，本次连接已关闭大文件分块缓存", "path", root)
		return nil
	}
	// 作用域把后端、密库位置与密库 ID 一起纳入哈希：不同密库（哪怕同名、
	// 同路径重建）的缓存物理隔离，杜绝互相命中导致解密错乱。
	meta := conn.getMeta()
	scope := cache.BuildScope(vaultDisplayName(meta),
		conn.kind, conn.addr, conn.vaultPath, hex.EncodeToString(meta.VaultID))

	cc, err := cache.Open(cache.Options{
		Root:    root,
		Scope:   scope,
		ChunkMB: s.cfg.Store.Int(settings.KeyCacheChunkMB, cache.DefaultChunkMB),
		LimitMB: s.cfg.Store.Int(settings.KeyCacheLimitMB, 512),
		Log:     s.cfg.Log,
	})
	if err != nil {
		s.logWarn("打开分块缓存失败，本次连接已关闭该功能", "err", err)
		return nil
	}
	return cc
}

// thumbCacheDirFor 返回指定密库作用域隔离的缩略图缓存目录（<缓存根>/thumbs/<scope>），
// 防止多个密库下相同远端相对路径（如 /1.jpg）在公共 thumbs/ 目录中互相覆盖碰撞。
func (s *State) thumbCacheDirFor(conn *connState) string {
	base := s.thumbCacheDir()
	meta := conn.getMeta()
	if conn == nil || meta == nil {
		return base
	}
	scope := cache.BuildScope(vaultDisplayName(meta),
		conn.kind, conn.addr, conn.vaultPath, hex.EncodeToString(meta.VaultID))
	return filepath.Join(base, scope)
}

// ApplyCachePrefs 热更新当前连接的媒体分块缓存与缩略图磁盘配额，无需重连密库。
func (s *State) ApplyCachePrefs() {
	s.mu.RLock()
	conn := s.conn
	s.mu.RUnlock()
	if conn == nil {
		return
	}
	chunkMB := s.cfg.Store.Int(settings.KeyCacheChunkMB, cache.DefaultChunkMB)
	limitMB := s.cfg.Store.Int(settings.KeyCacheLimitMB, 512)
	if conn.mediaCache != nil {
		conn.mediaCache.SetLimits(chunkMB, limitMB)
	}
	if conn.cache != nil {
		// 缩略图配额取总缓存上限的 1/4（下限 32MiB、上限 256MiB），防止缩略图无上限膨胀
		thumbMB := limitMB / 4
		if thumbMB < 32 {
			thumbMB = 32
		}
		if thumbMB > 256 {
			thumbMB = 256
		}
		conn.cache.SetMaxDiskBytes(int64(thumbMB) << 20)
	}
}

// thumbCacheDir 返回缩略图加密缓存目录（<缓存根>/thumbs）。
// 与分块缓存共用同一个可配置根目录；不可用时退回 data/thumb-cache，绝不碰系统临时目录。
func (s *State) thumbCacheDir() string {
	if root, ok := s.resolveCacheRoot(); ok {
		return paths.ThumbCacheDir(root)
	}
	return filepath.Join(paths.DataDir(), "thumb-cache")
}

// dirDiskUsage 递归汇总目录下普通文件的字节数与数量（用于跨密库缓存与缩略图盘缓统计）。
func dirDiskUsage(root string) (bytes int64, entries int) {
	if root == "" {
		return 0, 0
	}
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			bytes += info.Size()
			entries++
		}
		return nil
	})
	return bytes, entries
}

// CacheInfo 汇总缓存状态（设置页「缓存」分组展示，包含媒体分块缓存与缩略图磁盘缓存占用）。
func (s *State) CacheInfo() CacheInfo {
	root, usable := s.resolveCacheRoot()
	info := CacheInfo{
		Dir:     root,
		ChunkMB: s.cfg.Store.Int(settings.KeyCacheChunkMB, cache.DefaultChunkMB),
		LimitMB: s.cfg.Store.Int(settings.KeyCacheLimitMB, 512),
		Enabled: usable,
	}
	if conn, err := s.requireConn(); err == nil {
		if conn.mediaCache != nil {
			info.Enabled = true
			// 展示当前连接实际生效的缓存根目录，避免设置页改路径未重连时出现「新目录 + 旧统计」混用
			info.Dir = conn.mediaCache.RootDir()
			info.Scope = conn.mediaCache.ScopeDir()
			info.Bytes, info.Entries = conn.mediaCache.Stats()
			info.ChunkMB = int(conn.mediaCache.ChunkSize() >> 20)
		}
		if conn.cache != nil {
			tb, te := conn.cache.DiskStats()
			info.Bytes += tb
			info.Entries += te
		}
		// 计入同缓存根下其他历史密库的作用域占用，防止设置页低估真实磁盘占用
		if info.Dir != "" {
			curScope := filepath.Clean(info.Scope)
			mediaRoot := paths.MediaCacheDir(info.Dir)
			if ents, rerr := os.ReadDir(mediaRoot); rerr == nil {
				for _, ent := range ents {
					if !ent.IsDir() {
						continue
					}
					d := filepath.Join(mediaRoot, ent.Name())
					if curScope != "" && filepath.Clean(d) == curScope {
						continue
					}
					if _, serr := os.Stat(filepath.Join(d, ".meta", "scope.json")); serr != nil {
						continue
					}
					ob, oe := dirDiskUsage(d)
					info.Bytes += ob
					info.Entries += oe
				}
			}
			curThumb := filepath.Clean(s.thumbCacheDirFor(conn))
			thumbRoot := paths.ThumbCacheDir(info.Dir)
			if ents, rerr := os.ReadDir(thumbRoot); rerr == nil {
				for _, ent := range ents {
					if !ent.IsDir() {
						continue
					}
					d := filepath.Join(thumbRoot, ent.Name())
					if filepath.Clean(d) == curThumb {
						continue
					}
					tb, te := dirDiskUsage(d)
					info.Bytes += tb
					info.Entries += te
				}
			}
		}
		return info
	}
	// 未连接态同样统计该缓存根下已落盘的带标记媒体缓存与缩略图缓存
	if usable {
		tb, te := dirDiskUsage(paths.ThumbCacheDir(root))
		info.Bytes += tb
		info.Entries += te
		media := paths.MediaCacheDir(root)
		if ents, rerr := os.ReadDir(media); rerr == nil {
			for _, ent := range ents {
				if !ent.IsDir() {
					continue
				}
				d := filepath.Join(media, ent.Name())
				if _, serr := os.Stat(filepath.Join(d, ".meta", "scope.json")); serr != nil {
					continue
				}
				mb, me := dirDiskUsage(d)
				info.Bytes += mb
				info.Entries += me
			}
		}
	}
	return info
}

// invalidateCaches 丢弃若干远端路径上的派生状态：流注册（/s/ /t/ /d/ 的
// Entry）、媒体分块读缓存、缩略图缓存。
//
// 为什么必须由写路径显式失效 —— 三者都以远端路径为键、且都**没有内容校验**：
//   - 流 Entry 冻结了注册时刻的文件头（salt/iv）、派生密钥与密文大小，
//     覆盖后继续用旧 Entry 解密得到的是乱码（实测 4 字节覆盖后 /s/ 吐
//     `J1\xb6^`），Range 数学也失真；
//   - 分块读缓存以 (路径, 密文大小) 判命中，同尺寸覆盖两者都不变 ⇒ 继续吐
//     上一版内容；
//   - 缩略图缓存只以路径为键 ⇒ 显示上一版画面。
//
// 调用时机：上传成功、重命名（旧名 + 新名）、删除成功之后。
func invalidateCaches(conn *connState, remotes ...string) {
	if conn == nil {
		return
	}
	for _, r := range remotes {
		if r == "" {
			continue
		}
		if conn.proxy != nil {
			conn.proxy.RevokeRemote(r)
		}
		if conn.mediaCache != nil {
			conn.mediaCache.Invalidate(r)
		}
		if conn.cache != nil {
			conn.cache.Remove(r)
		}
	}
}

// invalidateCachesDir 按目录前缀失效该路径及其全部子项的流令牌、分块缓存，
// 并同步清空当前密库的缩略图缓存（磁盘缩略图以 sha256(remotePath).cthumb 命名，
// 重启后未加载到内存映射表的历史子项无法按前缀反查，目录改名或删除时清一次即可彻底防复活）。
func invalidateCachesDir(conn *connState, prefixes ...string) {
	if conn == nil {
		return
	}
	for _, p := range prefixes {
		if p == "" {
			continue
		}
		if conn.proxy != nil {
			conn.proxy.RevokePrefix(p)
		}
		if conn.mediaCache != nil {
			conn.mediaCache.InvalidatePrefix(p)
		}
	}
	if conn.cache != nil {
		conn.cache.Clear()
	}
}

// PurgeCache 清空本地缓存（当前密库与同缓存根下历史密库的带标记缓存、缩略图盘缓及缩略图代理令牌）。
func (s *State) PurgeCache() error {
	conn, err := s.requireConn()
	if err == nil {
		activeRoot := ""
		activeScope := ""
		if conn.mediaCache != nil {
			activeRoot = conn.mediaCache.RootDir()
			activeScope = filepath.Clean(conn.mediaCache.ScopeDir())
			if perr := conn.mediaCache.Purge(); perr != nil {
				return perr
			}
		}
		if conn.cache != nil {
			conn.cache.Clear()
		}
		if conn.proxy != nil {
			conn.proxy.RevokeKind(streaming.KindThumb)
		}
		// 同步清扫同缓存根下已断开的历史密库孤儿缓存（严格校验 .meta/scope.json 防误删用户目录）
		if activeRoot == "" {
			if r, ok := s.resolveCacheRoot(); ok {
				activeRoot = r
			}
		}
		if activeRoot != "" {
			s.purgeOtherScopes(activeRoot, activeScope, filepath.Clean(s.thumbCacheDirFor(conn)))
		}
		return nil
	}
	root, ok := s.resolveCacheRoot()
	if !ok {
		return nil
	}
	_ = os.RemoveAll(paths.ThumbCacheDir(root))
	s.purgeOtherScopes(root, "", "")
	return nil
}

// purgeOtherScopes 清理 root 下非活跃密库的带标记媒体缓存目录与历史缩略图子目录。
func (s *State) purgeOtherScopes(root, skipMediaScope, skipThumbDir string) {
	media := paths.MediaCacheDir(root)
	if ents, err := os.ReadDir(media); err == nil {
		for _, ent := range ents {
			if !ent.IsDir() {
				continue
			}
			dir := filepath.Join(media, ent.Name())
			if skipMediaScope != "" && filepath.Clean(dir) == skipMediaScope {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir, ".meta", "scope.json")); err != nil {
				continue // 无占用标记：不是本程序创建的目录，跳过
			}
			_ = os.RemoveAll(dir)
		}
	}
	thumbs := paths.ThumbCacheDir(root)
	if ents, err := os.ReadDir(thumbs); err == nil {
		for _, ent := range ents {
			if !ent.IsDir() {
				continue
			}
			dir := filepath.Join(thumbs, ent.Name())
			if skipThumbDir != "" && filepath.Clean(dir) == skipThumbDir {
				continue
			}
			_ = os.RemoveAll(dir)
		}
	}
}

// logWarn 带 nil 校验的告警日志（Config.Log 在测试中可能缺省）。
func (s *State) logWarn(msg string, args ...any) {
	if s.cfg.Log != nil {
		s.cfg.Log.Warn(msg, args...)
	}
}
