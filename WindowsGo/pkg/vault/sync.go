package vault

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cryptox"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/paths"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/protocol"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/session"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
)

// 增量同步引擎（首期：本地 → 云端单向增量）。
//
// 核心思路与 Python 端一致（对照 core/sync_engine.py）：
//   - 索引文件 .cloudprism_index 存放于密库根（或子目录密库位置），
//     内容为 JSON {相对路径: {size, mtime, uploaded_at}}，整体加密为
//     .cpenc 容器上传——文件名加密开或关均可按固定文件名定位索引；
//   - Plan() 对比本地文件 size+mtime 与索引：新文件/已变更/未变三态；
//   - UpdateIndex() 在传输完成后安全覆盖重写索引（storage.OverwriteSmall）。
//
// 首期边界（与 Python 端完全一致）：仅单向增量；本地删除不传播到云端；
// 云端冲突检测留给双向同步期；索引缺失或格式损坏视为空索引，瞬态网络故障则阻断覆盖写。

// MTIME_TOLERANCE 是 mtime 比较容差（秒）：文件系统时间戳精度差异
// 不视为变更。对照 sync_engine.py:35。
const MTIME_TOLERANCE = 1.0

// IndexEntry 是索引中单个文件的记录（JSON 结构固定，见包注释）。
// Remote 为可选字段（兼容老索引）：记录文件名加密时该逻辑路径对应的远端对象，
// 文件变更重新同步时可清理旧密文副本，防止云端无限累积同名重复文件。
type IndexEntry struct {
	Size       int64   `json:"size"`
	Mtime      float64 `json:"mtime"`
	UploadedAt float64 `json:"uploaded_at"`
	Remote     string  `json:"remote,omitempty"`
}

// SyncItem 是本地文件的三态计划条目。
type SyncItem struct {
	RelPath   string  // 相对本地同步目录（/ 分隔）
	LocalPath string  // 本地绝对路径
	Size      int64   // stat 快照
	Mtime     float64 // 秒级浮点（含小数，与 Python st_mtime 同精度）
	OldRemote string  // 若上次同步已记录远端路径，供变更覆盖时清理或复用
}

// SyncPlan 是一次同步计划：本地目录与索引对比的三态结果。
type SyncPlan struct {
	LocalDir  string
	New       []SyncItem // 索引中不存在
	Changed   []SyncItem // size/mtime 变化
	Unchanged []SyncItem // 与索引一致
}

// PendingCount 返回需要同步上传的文件数。对照 SyncPlan.pending_count。
func (p *SyncPlan) PendingCount() int {
	return len(p.New) + len(p.Changed)
}

// errIndexCorrupt 标记远端同步索引容器或 JSON 损坏（与瞬态网络故障区分，允许安全自愈为空索引）。
var errIndexCorrupt = errors.New("vault: 同步索引容器损坏")

// SyncEngine 是本地目录 → 云端密库的单向增量同步引擎。
type SyncEngine struct {
	sess        *session.Session
	backend     storage.Backend
	vaultPath   string // 密库位置（空=后端根目录；否则为子目录名，无首尾斜杠）
	filenameEnc bool   // 密库是否开启文件名加密
	nameSalt    []byte // 文件名加密密钥盐（= 密库元信息 salt）
	indexMu     sync.Mutex
}

// NewSyncEngine 构造同步引擎。filename_enc 为 True 时 nameSalt 必传
// （对应密库元信息的 salt），否则文件名加密产物不可复原。
func NewSyncEngine(sess *session.Session, backend storage.Backend, vaultPath string, filenameEnc bool, nameSalt []byte) *SyncEngine {
	return &SyncEngine{
		sess:        sess,
		backend:     backend,
		vaultPath:   strings.Trim(vaultPath, "/"),
		filenameEnc: filenameEnc,
		nameSalt:    nameSalt,
	}
}

// ---------------------------------------------------------------------------
// 路径处理
// ---------------------------------------------------------------------------

// remoteJoin 把密库内相对路径拼上子目录密库前缀。
func (e *SyncEngine) remoteJoin(relRemote string) string {
	if e.vaultPath != "" {
		return e.vaultPath + "/" + relRemote
	}
	return relRemote
}

// encName 文件名加密开启时加密单个路径段。
//
// isFile=false（目录段）走**确定性**加密，与 appstate.encryptName 同口径：
// 同步与手动上传必须为同一逻辑目录给出同一个密文名，否则两边会各建一棵树。
// 目录段用随机 nonce 还会让「改过一个文件后再次同步」把整条路径指到新位置，
// 云端于是越积越多同名目录（v1.01 及更早的真实缺陷）。
func (e *SyncEngine) encName(name string, isFile bool) (string, error) {
	if !e.filenameEnc {
		return name, nil
	}
	key, err := e.sess.DeriveKey(e.nameSalt)
	if err != nil {
		return "", err
	}
	defer clear(key[:])
	if isFile {
		return cryptox.EncryptFilename(name, key[:])
	}
	return cryptox.EncryptDirName(name, key[:])
}

// RemotePath 本地相对路径 → 后端加密容器路径。
//
// 逐段处理文件名加密（目录段同样加密，路径结构对外不可见），
// 末段追加 .cpenc 扩展名。目录段确定性、文件名随机（理由见 encName）。
// 对照 sync_engine.py:96-104
func (e *SyncEngine) RemotePath(relPath string) (string, error) {
	segs := strings.Split(strings.ReplaceAll(relPath, "\\", "/"), "/")
	parts := make([]string, 0, len(segs))
	for _, s := range segs {
		if s == "" {
			continue
		}
		if s == "." || s == ".." {
			return "", fmt.Errorf("vault: 相对路径含非法越界段：%q", relPath)
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return "", errors.New("vault: 空相对路径无法生成远程路径")
	}
	enc := make([]string, 0, len(parts))
	for i, s := range parts {
		isLeaf := i == len(parts)-1
		// 明文密库下拦截与系统元数据同名的目录段（大小写不敏感），防止产生界面不可见且不可删的幽灵目录
		if !isLeaf && !e.filenameEnc &&
			(strings.EqualFold(s, protocol.VaultMarkerName) || strings.EqualFold(s, protocol.SyncIndexName)) {
			return "", fmt.Errorf("vault: 目录名命中系统保留名称，已拒绝同步：%s", s)
		}
		name, err := e.encName(s, isLeaf)
		if err != nil {
			return "", err
		}
		enc = append(enc, name)
	}
	enc[len(enc)-1] += protocol.FileExtension
	return e.remoteJoin(strings.Join(enc, "/")), nil
}

// indexRemotePath 索引文件的后端路径（固定名，不参与文件名加密）。
func (e *SyncEngine) indexRemotePath() string {
	return e.remoteJoin(protocol.SyncIndexName)
}

// ---------------------------------------------------------------------------
// .cpenc 容器的整文件字节加解密（小文件专用）
// ---------------------------------------------------------------------------
//
// 同步索引通常只有几十 KB，不值得走 pkg/pipeline 的分段并行管线；
// 这里直接整块内存处理。**边界声明**：只允许小文件走这两个函数，
// 大文件的加密/解密一律交给传输管线（pipeline 按 1MiB 对齐分段，
// 见 pkg/pipeline 的 ShardAlign 注释）。

// encryptWhole 把明文整体加密为 .cpenc 容器字节（随机 salt/iv）。
//
// 产物结构与 Python 端 Encryptor.encrypt_to_bytes（encryptor.py:249-281）
// 逐字节一致：header 在前、AES-CTR 密文在后，明文长度 == 密文长度。
func (e *SyncEngine) encryptWhole(payload []byte) ([]byte, error) {
	salt := make([]byte, protocol.SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("vault: 随机数源失败: %w", err)
	}
	iv := make([]byte, protocol.IVLen)
	if _, err := rand.Read(iv); err != nil {
		return nil, fmt.Errorf("vault: 随机数源失败: %w", err)
	}
	key, err := e.sess.DeriveKey(salt)
	if err != nil {
		return nil, err
	}
	defer clear(key[:])
	header, err := cryptox.Build(salt, iv, 0x00, protocol.Version)
	if err != nil {
		return nil, err
	}
	ctr, err := cryptox.NewCTR(key[:], iv)
	if err != nil {
		return nil, err
	}
	ciphertext := make([]byte, len(payload))
	ctr.XORAt(ciphertext, payload, 0) // 从头开始，blockIdx 0
	return append(header, ciphertext...), nil
}

// decryptWholeFile 整读远程 .cpenc 容器并解密为明文。
// 格式/头部损坏包装 errIndexCorrupt（允许自愈），网络与后端错误原样透出阻断盲覆。
func (e *SyncEngine) decryptWholeFile(ctx context.Context, remotePath string) ([]byte, error) {
	size, err := e.backend.GetSize(ctx, remotePath)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, err
		}
		// WebDAV 等后端 HEAD 404 按约定归为 ErrBackend、不存在判定走 Exists；
		// 仅当 Exists 明确返回 (false, nil) 时折叠为 ErrNotFound（修复 WebDAV 首次同步建索引必败），
		// 鉴权/网络等故障时 Exists 返回错误，仍原样透出阻断盲覆。
		if exists, exErr := e.backend.Exists(ctx, remotePath); exErr == nil && !exists {
			return nil, fmt.Errorf("%w: %s", storage.ErrNotFound, remotePath)
		}
		return nil, err
	}
	if size <= 0 {
		return nil, fmt.Errorf("%w: 空密文文件", errIndexCorrupt)
	}
	ct, err := e.backend.DownloadRange(ctx, remotePath, 0, size-1)
	if err != nil {
		return nil, err
	}
	header, err := cryptox.ParseBytes(ct)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errIndexCorrupt, err)
	}
	if len(header.Salt) != protocol.SaltLen {
		return nil, fmt.Errorf("%w: 文件头盐长度异常（%d）", errIndexCorrupt, len(header.Salt))
	}
	offset := int64(header.HeaderLength)
	if size <= offset || int64(len(ct)) <= offset || int64(len(ct)) < size {
		return nil, fmt.Errorf("%w: 远端密文长度不足或小于文件头", errIndexCorrupt)
	}
	key, err := e.sess.DeriveKey(header.Salt)
	if err != nil {
		return nil, err
	}
	defer clear(key[:])
	ctr, err := cryptox.NewCTR(key[:], header.IV)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, int64(len(ct))-offset)
	ctr.XORAt(plain, ct[offset:], 0)
	return plain, nil
}

// ---------------------------------------------------------------------------
// 索引读写
// ---------------------------------------------------------------------------

// loadIndexStrict 读取并解密同步索引：
//   - 索引不存在（storage.ErrNotFound）或容器/JSON 损坏（errIndexCorrupt）→ 返回空索引 nil 错（自愈）；
//   - 瞬态后端/网络/取消错误 → 原样返回错误，防止 UpdateIndex 盲目用仅含本批文件的新索引抹空历史。
func (e *SyncEngine) loadIndexStrict(ctx context.Context) (map[string]IndexEntry, error) {
	plain, err := e.decryptWholeFile(ctx, e.indexRemotePath())
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) || errors.Is(err, errIndexCorrupt) {
			return map[string]IndexEntry{}, nil
		}
		return nil, err
	}
	var idx map[string]IndexEntry
	if err := json.Unmarshal(plain, &idx); err != nil {
		return map[string]IndexEntry{}, nil
	}
	if idx == nil {
		return map[string]IndexEntry{}, nil
	}
	return idx, nil
}

// LoadIndex 读取并解密索引；缺失、损坏或读取异常时回退空索引（供外部只读探测兼容）。
func (e *SyncEngine) LoadIndex(ctx context.Context) map[string]IndexEntry {
	idx, err := e.loadIndexStrict(ctx)
	if err != nil {
		return map[string]IndexEntry{}
	}
	return idx
}

// FileState 是 UpdateIndex 入参的单文件最新状态（来自传输成功回调）。
type FileState struct {
	Size   int64
	Mtime  float64
	Remote string // 可选：本次上传落位的远端路径
}

// UpdateIndex 合并上传成功的条目并安全覆盖重写索引。
// 遇瞬态网络/后端读错直接报错返回，绝不以空索引为基底覆盖抹掉历史同步记录。
func (e *SyncEngine) UpdateIndex(ctx context.Context, entries map[string]FileState) error {
	e.indexMu.Lock()
	defer e.indexMu.Unlock()

	index, err := e.loadIndexStrict(ctx)
	if err != nil {
		return fmt.Errorf("vault: 读取既有同步索引失败（中止覆盖以防丢失历史）: %w", err)
	}
	now := float64(time.Now().UnixNano()) / 1e9
	for rel, st := range entries {
		entry := IndexEntry{Size: st.Size, Mtime: st.Mtime, UploadedAt: now, Remote: st.Remote}
		if entry.Remote == "" {
			if prev, ok := index[rel]; ok {
				entry.Remote = prev.Remote
			}
		}
		index[rel] = entry
	}

	// ensure_ascii=False 等价输出 + 不转义 HTML（路径可能含 < > &）
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(index); err != nil {
		return err
	}
	payload := []byte(buf.String())

	encrypted, err := e.encryptWhole(payload)
	if err != nil {
		return err
	}

	dir, ok := paths.TempDir(true)
	if !ok {
		return fmt.Errorf("vault: 无法创建自管临时目录 %s（拒绝回退系统临时目录）", dir)
	}
	tmp, err := os.CreateTemp(dir, "cloudprism-*.cpenc")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(encrypted); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	return storage.OverwriteSmall(ctx, e.backend, tmp.Name(), e.indexRemotePath())
}

// ---------------------------------------------------------------------------
// 计划与任务
// ---------------------------------------------------------------------------

// Plan 扫描本地目录，对比索引生成三态同步计划。
//
// 判定规则（对照 sync_engine.py:182-220）：
//   - 索引无该相对路径 → new
//   - size 相同且 |mtime 差| ≤ 容差 → unchanged
//   - 其余 → changed
//
// 扫描期间单个文件 stat 失败（被删除/权限）→ 跳过该文件，不整体失败。
func (e *SyncEngine) Plan(ctx context.Context, localDir string) (*SyncPlan, error) {
	absDir, err := filepath.Abs(localDir)
	if err != nil {
		return nil, err
	}
	index := e.LoadIndex(ctx)
	plan := &SyncPlan{LocalDir: absDir}

	err = filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if walkErr != nil {
			return nil // 单目录遍历失败跳过（对齐 Python 容错精神）
		}
		if d.IsDir() {
			return nil
		}
		st, err := os.Stat(path)
		if err != nil {
			return nil // 扫描期间被删除等
		}
		rel, err := filepath.Rel(absDir, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		mtime := float64(st.ModTime().UnixNano()) / 1e9
		item := SyncItem{RelPath: rel, LocalPath: path, Size: st.Size(), Mtime: mtime}

		old, ok := index[rel]
		switch {
		case !ok:
			plan.New = append(plan.New, item)
		case old.Size == st.Size() && absDiff(old.Mtime, mtime) <= MTIME_TOLERANCE:
			item.OldRemote = old.Remote
			plan.Unchanged = append(plan.Unchanged, item)
		default:
			item.OldRemote = old.Remote
			plan.Changed = append(plan.Changed, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// absDiff 浮点绝对值（math.Abs 导入过重，手写对等快路径）。
func absDiff(a, b float64) float64 {
	if a >= b {
		return a - b
	}
	return b - a
}
