package appstate

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/paths"
)

// StagedUploadDirPrefix 是浏览器上传暂存目录的名字前缀。
//
// web 层用 os.MkdirTemp(tmpBase, StagedUploadDirPrefix) 建目录，本包据此
// 辨认「这个本地文件是暂存副本、任务用完必须删」。两侧共用同一常量而不是
// 各写一份字面量，避免前缀被改一处后清理逻辑静默失效（表现为暂存明文
// 永久留在 data/tmp 里）。
const StagedUploadDirPrefix = "cp-upload-"

// maxStageDepth 是向上回溯目录的深度上限，防御异常深路径造成的长循环。
const maxStageDepth = 64

// reapStagedUpload 回收浏览器上传的暂存明文：删掉文件本身，并逐级向上
// 清理因此变空的目录，直到并包含暂存根目录。
//
// 为什么必须由任务终态触发而不能在 HTTP handler 里删：入队是异步的，
// handler 返回时任务往往还没开始读本地文件。早期实现在 handler 里
// `defer os.RemoveAll(stageDir)`，导致大文件或队列繁忙时上传报
// 「系统找不到指定的文件」——小文件只是靠竞态侥幸通过。
//
// 非暂存路径（例如下载任务落盘的用户文件、本地上传的原始文件）一律不动：
// 判据是路径中是否含有 StagedUploadDirPrefix 目录段。
func reapStagedUpload(local string) {
	if local == "" || !isStagedUploadPath(local) {
		return
	}
	_ = os.Remove(local)

	tmpRoot, _ := paths.TempDir(false)
	if tmpRoot == "" {
		return
	}
	absTmp, err := filepath.Abs(filepath.Clean(tmpRoot))
	if err != nil {
		return
	}
	absLocal, err := filepath.Abs(filepath.Clean(local))
	if err != nil {
		return
	}
	rel, err := filepath.Rel(absTmp, absLocal)
	if err != nil {
		return
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 2 || !strings.HasPrefix(parts[0], StagedUploadDirPrefix) {
		return
	}
	// 精确锚定一级暂存根目录，避免用户上传内层同名 cp-upload-* 目录提前终止回收
	stageRoot := filepath.Join(absTmp, parts[0])

	dir := filepath.Dir(absLocal)
	for depth := 0; depth < maxStageDepth; depth++ {
		if samePath(dir, absTmp) {
			return // 绝不删除自管临时根目录本身
		}
		if !isDirEmpty(dir) {
			// 同批还有别的文件在传（或暂存里还有残留）：留给它们收尾
			return
		}
		if err := os.Remove(dir); err != nil {
			return
		}
		if samePath(dir, stageRoot) {
			return // 暂存根已回收，收工
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
}

// samePath 比较两个已清洗路径是否指向同一位置（Windows 大小写不敏感）。
func samePath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// isStagedUploadPath 严格判断路径是否位于自管 data/tmp 下的 cp-upload-* 暂存目录内。
// 必须同时满足：位于 paths.TempDir(false) 子树内 + 第一级子目录以 cp-upload- 开头，
// 绝不误删用户本机磁盘上恰好命名为 cp-upload-* 的真实源文件目录。
func isStagedUploadPath(local string) bool {
	if strings.TrimSpace(local) == "" {
		return false
	}
	tmpRoot, _ := paths.TempDir(false)
	if tmpRoot == "" {
		return false
	}
	absLocal, err := filepath.Abs(filepath.Clean(local))
	if err != nil {
		return false
	}
	absTmp, err := filepath.Abs(filepath.Clean(tmpRoot))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absTmp, absLocal)
	if err != nil {
		return false
	}
	// Windows 路径大小写不敏感；Rel 跨盘或回退 ".." 均视为不在暂存根目录内
	if runtime.GOOS == "windows" {
		if !strings.HasPrefix(strings.ToLower(absLocal), strings.ToLower(absTmp)+string(filepath.Separator)) {
			return false
		}
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	// 首段目录名必须以 cp-upload- 开头，且目标必须是该暂存目录下的文件（至少两段）
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 2 {
		return false
	}
	return strings.HasPrefix(parts[0], StagedUploadDirPrefix)
}

// CleanStaleTempFiles 启动时清扫 data/tmp/ 下历史崩溃残留的暂存上传目录与
// 未收尾临时加密文件（单实例互斥体已确保此刻没有同目录的其他进程在用它们）。
func CleanStaleTempFiles(tmpDir string) {
	if tmpDir == "" {
		return
	}
	ents, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}
	for _, ent := range ents {
		name := ent.Name()
		if strings.HasPrefix(name, StagedUploadDirPrefix) ||
			strings.HasPrefix(name, "cloudprism-") {
			_ = os.RemoveAll(filepath.Join(tmpDir, name))
		}
	}
}

// isDirEmpty 判断目录是否为空（不存在也视为"空"，便于回收流程继续向上）。
func isDirEmpty(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return true
	}
	defer f.Close()
	// 只取一个条目即可判断是否为空；目录下条目多时不会全量读入
	names, err := f.Readdirnames(1)
	return err != nil || len(names) == 0
}
