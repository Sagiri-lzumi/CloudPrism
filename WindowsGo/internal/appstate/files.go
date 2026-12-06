package appstate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cryptox"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/pipeline"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/protocol"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/streaming"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/thumb"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/transfer"
)

// thumbOpTimeout 是缩略图单次服务端拉取与生成的硬超时（25s），
// 避免弱网/休眠切换期间长时挂起占满缩略图并发池（maxConcurrentFetch = 6）。
const thumbOpTimeout = 25 * time.Second

// overwriteTmpSuffix 是安全覆盖上传期间远端临时暂存对象的后缀：
// 仍以 .cpenc 结尾以便 Parted 透明分卷与 Rename，但在 ListDir 与统计中对用户不可见。
const overwriteTmpSuffix = ".cp-tmp" + protocol.FileExtension

// FileEntry 是目录列表条目（前端直接展示与操作）。
//
// Name 为后端原始名（文件名加密开启时为密文，文件带 .cpenc 后缀）；
// Display 为解密后的展示名（解密失败回退原名，与 Python 目录树同规则）；
// Remote 为可直接回传操作的完整后端相对路径（含子目录密库根前缀）。
type FileEntry struct {
	Name    string `json:"name"`
	Display string `json:"display"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	Remote  string `json:"remote"`
}

// cleanSubPath 清洗并校验密库内相对路径（空串合法，代表根）：
// 拒绝反斜杠、控制字符、驱动器盘符冒号以及 "." / ".." 穿越段，防止逃出当前密库根。
func cleanSubPath(p string) (string, error) {
	raw := strings.TrimSpace(p)
	if raw == "" {
		return "", nil
	}
	if strings.ContainsRune(raw, '\\') {
		return "", errors.New("路径不得包含反斜杠")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("路径包含非法控制字符")
		}
	}
	trimmed := strings.Trim(raw, "/")
	if trimmed == "" {
		return "", nil
	}
	parts := strings.Split(trimmed, "/")
	out := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		if seg == "." || seg == ".." || strings.ContainsRune(seg, ':') {
			return "", errors.New("路径包含非法段（禁止 . / .. 或盘符）")
		}
		out = append(out, seg)
	}
	return strings.Join(out, "/"), nil
}

// isReservedVaultEntry 判断路径是否命中系统内部元数据文件（密库 Marker 或同步索引），
// 禁止经文件重命名/删除接口破坏密库完整性；大小写不敏感匹配以防御 Windows/NTFS 大小写折叠绕过。
func isReservedVaultEntry(remote string) bool {
	if remote == "" {
		return false
	}
	base := remote
	if i := strings.LastIndex(remote, "/"); i >= 0 {
		base = remote[i+1:]
	}
	return strings.EqualFold(base, protocol.VaultMarkerName) || strings.EqualFold(base, protocol.SyncIndexName)
}

// ListDir 列出目录条目：过滤系统内部文件（密库 Marker 与同步索引），
// 解密展示名并按「目录在前、展示名升序」排序（对照 dir_tree_model.py
// 的过滤与排序规则）。remote 为空串表示密库根目录。
func (s *State) ListDir(ctx context.Context, remote string) ([]FileEntry, error) {
	conn, err := s.requireConn()
	if err != nil {
		return nil, err
	}
	cleanRemote, err := cleanSubPath(remote)
	if err != nil {
		return nil, err
	}
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, opTimeout)
	defer cancel()

	// 子目录密库：UI 传入的 remote 以密库根为基准，拼上 vault 前缀
	full := conn.vaultPath
	if cleanRemote != "" {
		full = joinRemote(conn.vaultPath, cleanRemote)
	}

	entries, err := conn.backend.ListDir(opCtx, full)
	if err != nil {
		return nil, err
	}
	out := make([]FileEntry, 0, len(entries))
	for _, e := range entries {
		if strings.EqualFold(e.Name, protocol.VaultMarkerName) ||
			strings.EqualFold(e.Name, protocol.SyncIndexName) ||
			strings.HasSuffix(e.Name, overwriteTmpSuffix) {
			continue // 系统内部文件及覆盖上传临时对象不上界面
		}
		fe := FileEntry{
			Name:   e.Name,
			IsDir:  e.IsDir,
			Size:   e.Size, // 密文大小（与 Python 端展示一致）
			Remote: joinRemote(cleanRemote, e.Name),
		}
		if e.IsDir {
			fe.Display = s.decryptName(conn, e.Name)
		} else if strings.HasSuffix(e.Name, protocol.FileExtension) {
			base := strings.TrimSuffix(e.Name, protocol.FileExtension)
			fe.Display = s.decryptName(conn, base)
		} else {
			fe.Display = e.Name // 非加密容器（异常残留）原样展示
		}
		out = append(out, fe)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir // 目录在前
		}
		return out[i].Display < out[j].Display
	})
	return out, nil
}

// decryptName 解密单段名称（文件名加密开启时）；失败回退原名。
// 对照 dir_tree_model.display_name 的容错语义。
func (s *State) decryptName(conn *connState, enc string) string {
	meta := conn.getMeta()
	if meta == nil || !meta.FilenameEnc {
		return enc
	}
	key, err := s.deriveKey(conn)
	if err != nil {
		return enc
	}
	plain, err := cryptox.DecryptFilename(enc, key[:])
	if err != nil || plain == "" {
		return enc // 密钥不符或未加密名：回退原名
	}
	return plain
}

// deriveKey 取文件名加解密密钥（命中 Session 密钥缓存）。
func (s *State) deriveKey(conn *connState) ([protocol.KeyLen]byte, error) {
	return conn.sess.DeriveKey(conn.getMeta().Salt)
}

// encryptName 加密单段名称（文件名加密开启时），并视 isFile 追加扩展名。
//
// isFile=false 即**目录段**，走确定性加密（cryptox.EncryptDirName）：
// 同一逻辑目录名恒得同一密文名，Mkdir 才真正幂等。用随机 nonce 加密目录名是
// v1.01 及更早的真实缺陷 —— 同一目录在一次上传里被加密多次（Mkdir 一次、
// 每个文件的父目录段各一次），于是云端炸出一堆「解密后同名」的目录，
// 用户看到的就是「上传一个文件夹却生成多个文件夹」。
//
// 文件段仍用随机 nonce（同名文件在云端不应暴露「内容相同」），
// 且文件本来只在一个地方加密一次，不需要确定性。
func (s *State) encryptName(conn *connState, plain string, isFile bool) (string, error) {
	name := plain
	if meta := conn.getMeta(); meta != nil && meta.FilenameEnc {
		key, err := s.deriveKey(conn)
		if err != nil {
			return "", err
		}
		var enc string
		if isFile {
			enc, err = cryptox.EncryptFilename(plain, key[:])
		} else {
			enc, err = cryptox.EncryptDirName(plain, key[:])
		}
		if err != nil {
			return "", err
		}
		name = enc
	}
	if isFile {
		name += protocol.FileExtension
	}
	return name, nil
}

// hasIllegalNameChar 判断单段文件夹/文件名是否含路径分隔符、冒号或控制字符
// （与 cleanSubPath 保持一致，防止明文库建出后被 cleanSubPath 永久锁死）。
func hasIllegalNameChar(name string) bool {
	if strings.ContainsAny(name, "/\\:") {
		return true
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// NewFolder 在父目录下创建文件夹（显示名 → 加密后端名）。
func (s *State) NewFolder(ctx context.Context, parentRemote, displayName string) error {
	conn, err := s.requireConn()
	if err != nil {
		return err
	}
	cleanParent, err := cleanSubPath(parentRemote)
	if err != nil {
		return err
	}
	displayName = strings.TrimSpace(displayName)
	if displayName == "" || displayName == "." || displayName == ".." ||
		hasIllegalNameChar(displayName) ||
		strings.EqualFold(displayName, protocol.VaultMarkerName) ||
		strings.EqualFold(displayName, protocol.SyncIndexName) {
		return errors.New("文件夹名非法或包含禁止字符")
	}
	enc, err := s.encryptName(conn, displayName, false)
	if err != nil {
		return err
	}
	remote := joinRemote(cleanParent, enc)
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, opTimeout)
	defer cancel()
	if err := conn.backend.Mkdir(opCtx, joinRemote(conn.vaultPath, remote)); err != nil {
		return err
	}
	s.bumpDirSeq()
	return nil
}

// RenameRemote 重命名文件/目录（remote 为完整远端路径；文件须带 .cpenc）。
func (s *State) RenameRemote(ctx context.Context, remote, newDisplay string) error {
	conn, err := s.requireConn()
	if err != nil {
		return err
	}
	cleanRemote, err := cleanSubPath(remote)
	if err != nil || cleanRemote == "" {
		return errors.New("目标路径非法")
	}
	if isReservedVaultEntry(cleanRemote) {
		return errors.New("禁止重命名密库系统文件")
	}
	newDisplay = strings.TrimSpace(newDisplay)
	if newDisplay == "" || newDisplay == "." || newDisplay == ".." ||
		hasIllegalNameChar(newDisplay) ||
		strings.EqualFold(newDisplay, protocol.VaultMarkerName) ||
		strings.EqualFold(newDisplay, protocol.SyncIndexName) {
		return errors.New("名称非法或包含禁止字符")
	}
	isFile := strings.HasSuffix(cleanRemote, protocol.FileExtension)
	enc, err := s.encryptName(conn, newDisplay, isFile)
	if err != nil {
		return err
	}
	dir := ""
	if idx := strings.LastIndex(cleanRemote, "/"); idx >= 0 {
		dir = cleanRemote[:idx]
	}
	dest := joinRemote(dir, enc)
	if dest == cleanRemote {
		return nil // 名字未变
	}
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, opTimeout)
	defer cancel()
	oldFull := joinRemote(conn.vaultPath, cleanRemote)
	newFull := joinRemote(conn.vaultPath, dest)
	if err := conn.backend.Rename(opCtx, oldFull, newFull); err != nil {
		return err
	}
	// 单文件改名精准失效旧/新两条路径；目录改名按前缀失效并清磁盘缩略图缓存。
	if isFile {
		invalidateCaches(conn, oldFull, newFull)
	} else {
		invalidateCachesDir(conn, oldFull, newFull)
	}
	s.bumpDirSeq()
	return nil
}

// DeleteRemotes 把一批远端条目转成**删除任务**入队，返回入队任务数。
//
// 为什么是入队而不是同步删（用户 2026-09-27 的原话：「我删东西，不知道删除
// 好了没有」）：同步接口在整棵目录删完之前不给任何信号，大目录要等几十秒，
// 期间界面既无进度也无凭据。入队后删除与上传/下载共享同一套状态机与任务
// 列表，等待/进行/完成/失败/取消五种状态全部可见，还能取消与重试。
//
// 每**个选中项**一个任务（不是每个文件一个）：用户心智里的「一笔删除」就是
// 他勾的那几项；任务内部自行递归，条目数作为进度上报（见 runDeleteTask）。
// 所以 M 个文件的目录是 1 个任务，而不是 M 个任务刷屏。
func (s *State) DeleteRemotes(ctx context.Context, remotes []string) (int, error) {
	conn, err := s.requireConn()
	if err != nil {
		return 0, err
	}

	// 归一 + 排序 + 去重 + 丢掉被子项包含的项。
	//
	// 「丢掉被包含项」不是洁癖：多选里若同时选中 a 与 a/b，删完 a 之后 a/b
	// 已经不存在，第二个任务只会白跑一趟并报「找不到」—— 用户看到的是
	// 一条莫名其妙的失败任务。排序后祖先必然紧邻其后代之前，一趟前缀比较
	// 即可同时完成去重（child == parent）与包含判定（child 以 parent+"/" 开头）。
	cleaned := make([]string, 0, len(remotes))
	for _, r := range remotes {
		cr, cerr := cleanSubPath(r)
		if cerr != nil {
			return 0, cerr
		}
		if cr == "" {
			continue
		}
		if isReservedVaultEntry(cr) {
			return 0, errors.New("禁止删除密库系统文件")
		}
		cleaned = append(cleaned, cr)
	}
	sort.Strings(cleaned)
	roots := cleaned[:0]
	for _, r := range cleaned {
		if n := len(roots); n > 0 {
			if last := roots[n-1]; r == last || strings.HasPrefix(r, last+"/") {
				continue
			}
		}
		roots = append(roots, r)
	}
	if len(roots) == 0 {
		return 0, nil
	}

	tasks := make([]*transfer.Task, 0, len(roots))
	for _, r := range roots {
		// RemotePath 存**含密库前缀的完整路径**（与 UploadPaths/DownloadFiles
		// 的约定一致），执行器直接照用，不再二次拼前缀。
		t := transfer.NewTask("", joinRemote(conn.vaultPath, r), transfer.DirDelete)
		t.DisplayName = s.displayNameOf(conn, r)
		t.RemoteDir = parentRemote(r) // 前端按此判定「删的是不是当前浏览目录」
		tasks = append(tasks, t)
	}
	if err := s.enqueueTasks(conn, tasks); err != nil {
		return 0, err
	}
	return len(tasks), nil
}

// deleteRemoteFull 递归删除**完整远端路径**（含 vaultPath 前缀），返回是否为目录。
// 缓存失效由顶层 runDeleteTask 统一执行一次（单文件失效单路径，目录仅清一次前缀与缩略图缓存）。
func deleteRemoteFull(ctx context.Context, conn *connState, full string, onItem func()) (bool, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	entries, err := conn.backend.ListDir(ctx, full)
	if err != nil {
		// 列不出（非目录/不存在/后端故障）→ 按文件直接删，让后端裁决
		if derr := conn.backend.Delete(ctx, full); derr != nil {
			return false, derr
		}
		onItemDone(onItem)
		return false, nil
	}
	// 目录：先删内部条目再删自身。逐节点检查取消 —— 大目录递归可能跑很久，
	// 取消（CancelAll / 锁库 Clear）必须在条目边界就能生效。
	for _, e := range entries {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return true, ctxErr
		}
		// 防御恶意/畸形远端列表返回 ".", "..", 路径分隔符或 NUL 触发递归越界删除或死循环
		if e.Name == "" || e.Name == "." || e.Name == ".." || strings.ContainsAny(e.Name, "/\\\x00") {
			continue
		}
		if _, err := deleteRemoteFull(ctx, conn, joinRemote(full, e.Name), onItem); err != nil {
			return true, err
		}
	}
	if err := conn.backend.Delete(ctx, full); err != nil {
		return true, err
	}
	onItemDone(onItem)
	return true, nil
}

// onItemDone 回调的空安全包装。
func onItemDone(onItem func()) {
	if onItem != nil {
		onItem()
	}
}

// displayNameOf 取远端条目的解密展示名（只解末段；文件先去掉 .cpenc 后缀）。
//
// 判据与 ListDir 同源（后缀即文件）——不另做一次后端探测：目录名恰好以
// .cpenc 结尾属于病态情形，两处保持同一规则即可，不会自相矛盾。
func (s *State) displayNameOf(conn *connState, remote string) string {
	base := remote
	if i := strings.LastIndex(remote, "/"); i >= 0 {
		base = remote[i+1:]
	}
	if strings.HasSuffix(base, protocol.FileExtension) {
		return s.decryptName(conn, strings.TrimSuffix(base, protocol.FileExtension))
	}
	return s.decryptName(conn, base)
}

// parentRemote 取远端路径的父目录（根级条目返回空串）。
func parentRemote(remote string) string {
	if i := strings.LastIndex(remote, "/"); i >= 0 {
		return remote[:i]
	}
	return ""
}

// isWindowsReservedDevice 判断单段文件名是否命中 Windows DOS 保留设备名。
func isWindowsReservedDevice(name string) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(name), " .")
	if trimmed == "" {
		return false
	}
	stem, _, _ := strings.Cut(trimmed, ".")
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	}
	return false
}

// sanitizeLocalSegment 清洗解密后的单个文件名或目录名段，防止恶意密文名包含
// ".."、路径分隔符、控制字符、Windows 保留字符或 DOS 保留设备名导致落盘异常或路径穿越。
func sanitizeLocalSegment(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			b.WriteByte('_')
		case r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(strings.TrimRight(b.String(), ". "))
	if out == "" || out == "." || out == ".." {
		return "unnamed"
	}
	if isWindowsReservedDevice(out) {
		return "_" + out
	}
	return out
}

// ExportRemote 解密导出到本地目录（替代 Python drag-out；文件保留展示名，
// 已存在时自动追加序号）。返回落盘路径。目录入口由绑定层对话框选择。
func (s *State) ExportRemote(ctx context.Context, remote, localDir string) (string, error) {
	conn, err := s.requireConn()
	if err != nil {
		return "", err
	}
	cleanRemote, err := cleanSubPath(remote)
	if err != nil || cleanRemote == "" {
		return "", errors.New("目标路径非法")
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		return "", err
	}
	name := filepath.Base(cleanRemote)
	name = strings.TrimSuffix(name, protocol.FileExtension)
	display := sanitizeLocalSegment(s.decryptName(conn, name))
	dest := uniqueLocalPath(filepath.Join(localDir, display))
	opts := s.cfg.Queue.Options()
	// 合并会话级 connCtx：锁库或退出时立即中断大文件解密导出，防止后台继续落盘明文
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	dec := &pipeline.Decryptor{Sess: conn.sess, Backend: conn.backend, Workers: opts.MaxWorkers}
	err = dec.DownloadAndDecrypt(mctx, joinRemote(conn.vaultPath, cleanRemote), dest, nil)
	if err != nil {
		// 导出失败或被取消时清理截断的半成品明文，避免明文碎片残留在目标目录
		_ = os.Remove(dest)
	}
	return dest, err
}

// ---------------------------------------------------------------------------
// 预览端点（图片缩略图 / 媒体播放）
// ---------------------------------------------------------------------------

// 下列三个方法一律返回**相对路径**（形如 /s/<token>/<name>），由浏览器按
// 当前页面 origin 自行解析。
//
// 历史坑：早期这里拼的是代理自己的绝对地址 http://127.0.0.1:<动态端口>。
// 本机访问看不出问题，但局域网档下远端浏览器会去连**它自己**的 127.0.0.1，
// 导致预览/缩略图/下载全部失效。改为相对路径后，本机与远端走同一条
// 同源路由（web 的 /s/ /t/ /d/，直接复用 appstate 的代理处理器），
// 代理也就不需要独立监听端口——pkg/streaming 顶部「代理只监听 127.0.0.1、
// 不把令牌与解密能力暴露给局域网」的约束由此天然成立。

// ThumbURL 取远端图片的缩略图端点 URL（两级缓存 + 服务端缩放 JPEG）。
// 幂等：同一远程路径重复调用返回既有令牌（流式注册表按路径判重）。
// 生成失败返回错误，前端回退占位图标（对照 fetch_thumbnail 吞异常语义）。
func (s *State) ThumbURL(ctx context.Context, remote string) (string, error) {
	conn, err := s.requireConn()
	if err != nil {
		return "", err
	}
	if conn.proxy == nil {
		return "", errors.New("流式服务不可用（代理未启动）")
	}
	cleanRemote, err := cleanSubPath(remote)
	if err != nil || cleanRemote == "" {
		return "", errors.New("目标路径非法")
	}
	// 缓存键与注册键都用完整密文路径（含密库前缀），避免不同密库同名冲突
	full := joinRemote(conn.vaultPath, cleanRemote)
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, thumbOpTimeout)
	defer cancel()
	payload, err := thumb.Fetch(opCtx, conn.sess, conn.backend, full, conn.cache)
	if err != nil {
		return "", err
	}
	entry, err := conn.proxy.RegisterThumb(full, filepath.Base(cleanRemote), payload, "image/jpeg")
	if err != nil {
		return "", err
	}
	return entry.URLPath(), nil
}

// MediaURL 注册媒体流端点 URL（播放器 <video>/<audio> 直连）。
// 幂等语义与错误分类（404/非密文/后端故障）见 streaming.RegisterStream。
// displayName 为解密展示名 —— MIME 推断与 URL 可读性都依赖它。
func (s *State) MediaURL(ctx context.Context, remote, displayName string) (string, error) {
	conn, err := s.requireConn()
	if err != nil {
		return "", err
	}
	if conn.proxy == nil {
		return "", errors.New("流式服务不可用（代理未启动）")
	}
	cleanRemote, err := cleanSubPath(remote)
	if err != nil || cleanRemote == "" {
		return "", errors.New("目标路径非法")
	}
	full := joinRemote(conn.vaultPath, cleanRemote)
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, opTimeout)
	defer cancel()
	entry, err := conn.proxy.RegisterStream(opCtx, full, displayName)
	if err != nil {
		return "", err
	}
	return entry.URLPath(), nil
}

// DownloadURL 注册下载端点 URL（浏览器 <a download> 直连，服务端全文件
// 流式解密 + Content-Disposition: attachment）。幂等语义与错误分类同
// MediaURL；displayName 用于响应头的下载文件名。
func (s *State) DownloadURL(ctx context.Context, remote, displayName string) (string, error) {
	conn, err := s.requireConn()
	if err != nil {
		return "", err
	}
	if conn.proxy == nil {
		return "", errors.New("流式服务不可用（代理未启动）")
	}
	cleanRemote, err := cleanSubPath(remote)
	if err != nil || cleanRemote == "" {
		return "", errors.New("目标路径非法")
	}
	full := joinRemote(conn.vaultPath, cleanRemote)
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, opTimeout)
	defer cancel()
	entry, err := conn.proxy.RegisterDownload(opCtx, full, displayName)
	if err != nil {
		return "", err
	}
	return entry.URLPath(), nil
}

// ZipTarget 描述批量打包下载中的单个文件项。
type ZipTarget struct {
	Remote  string `json:"remote"`
	Display string `json:"display"`
}

// DownloadZipURL 为选中的多个远端文件签发流式 Store ZIP 下载地址（/d-zip/{token}/{name}），
// 供手机浏览器在单次用户手势内完成批量下载，规避连续 <a download> 拦截。
func (s *State) DownloadZipURL(ctx context.Context, items []ZipTarget, archiveName string) (string, error) {
	conn, err := s.requireConn()
	if err != nil {
		return "", err
	}
	if conn.proxy == nil {
		return "", errors.New("流式服务不可用（代理未启动）")
	}
	sources := make([]streaming.ZipSource, 0, len(items))
	for _, it := range items {
		cr, cerr := cleanSubPath(it.Remote)
		if cerr != nil || cr == "" {
			return "", errors.New("打包目标路径非法")
		}
		disp := strings.TrimSpace(it.Display)
		if disp == "" {
			disp = s.displayNameOf(conn, cr)
		}
		sources = append(sources, streaming.ZipSource{
			RemotePath:  joinRemote(conn.vaultPath, cr),
			DisplayName: disp,
		})
	}
	mctx, mcancel := mergeConnCtx(ctx, conn)
	defer mcancel()
	opCtx, cancel := contextWithTimeout(mctx, opTimeout)
	defer cancel()
	entry, err := conn.proxy.RegisterZip(opCtx, archiveName, sources)
	if err != nil {
		return "", err
	}
	return entry.URLPath(), nil
}

// RevokeMedia 撤销媒体/缩略图令牌（token 为端点 URL 的最后一段）。
// 播放器关闭时调用，释放注册表容量与派生密钥。
func (s *State) RevokeMedia(token string) {
	conn, err := s.requireConn()
	if err != nil || conn.proxy == nil {
		return
	}
	conn.proxy.Revoke(token)
}

// uniqueLocalPath 本地路径冲突自动序号化（a.txt → a (1).txt）。
func uniqueLocalPath(p string) string {
	if _, err := os.Stat(p); os.IsNotExist(err) {
		return p
	}
	ext := filepath.Ext(p)
	base := strings.TrimSuffix(p, ext)
	for i := 1; ; i++ {
		cand := base + " (" + strconv.Itoa(i) + ")" + ext
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			return cand
		}
	}
}
