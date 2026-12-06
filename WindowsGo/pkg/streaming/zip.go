package streaming

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cryptox"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/pipeline"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/protocol"
)

// maxZipEntries 单次流式打包下载的成员文件数上限，防极端批量误操作打爆后端往返。
const maxZipEntries = 500

// ZipSource 描述流式打包下载的单个待打包远端文件。
type ZipSource struct {
	RemotePath  string
	DisplayName string
}

// RegisterZip 为一批远端加密文件注册流式无压缩（Store）ZIP 下载端点（/d-zip/{token}/{name}）。
//
// 设计意图：手机浏览器（尤其是 iOS Safari 与 Android Chrome）在跨 await 循环触发多次
// <a download> 时会因丢失用户手势激活态而被拦截；通过后端流式 Store 打包，手机端多选下载
// 变为单次用户手势触发的单文件下载，零额外临时磁盘、低 CPU 占用且内存恒有界（256KiB 窗口）。
func (s *Server) RegisterZip(ctx context.Context, archiveName string, sources []ZipSource) (*Entry, error) {
	if s.sess == nil || s.backend == nil {
		return nil, errors.New("streaming: 代理未绑定 Session/Backend")
	}
	if len(sources) == 0 {
		return nil, errors.New("未选择可打包下载的文件")
	}
	if len(sources) > maxZipEntries {
		return nil, fmt.Errorf("单次打包下载最多支持 %d 个文件", maxZipEntries)
	}

	name := strings.TrimSpace(archiveName)
	if name == "" {
		name = "CloudPrism-打包下载.zip"
	}
	if !strings.HasSuffix(strings.ToLower(name), ".zip") {
		name += ".zip"
	}

	items := make([]ZipItem, 0, len(sources))
	seenName := make(map[string]bool, len(sources))
	scrubAll := func() {
		for i := range items {
			Scrub(items[i].Key[:])
		}
	}

	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			scrubAll()
			return nil, err
		}
		head, err := s.backend.DownloadRange(ctx, src.RemotePath, 0, headFetchLen-1)
		if err != nil {
			scrubAll()
			return nil, classifyBackendErr(err, "读取打包文件头失败")
		}
		header, err := cryptox.ParseBytes(head)
		if err != nil {
			scrubAll()
			return nil, fmt.Errorf("%w: %v", ErrNotVaultFile, err)
		}
		size, err := s.backend.GetSize(ctx, src.RemotePath)
		if err != nil {
			scrubAll()
			return nil, classifyBackendErr(err, "读取打包文件大小失败")
		}
		if size < header.CipherOffset() {
			scrubAll()
			return nil, fmt.Errorf("%w: 文件大小 %d 小于文件头", ErrNotVaultFile, size)
		}
		key, err := s.sess.DeriveKey(header.Salt)
		if err != nil {
			scrubAll()
			return nil, fmt.Errorf("streaming: 派生打包密钥失败: %w", err)
		}
		memberName := uniqueZipMemberName(src.DisplayName, seenName)
		items = append(items, ZipItem{
			RemotePath:  src.RemotePath,
			DisplayName: memberName,
			Header:      header,
			CipherSize:  size,
			Key:         key,
		})
	}

	token, err := newToken()
	if err != nil {
		scrubAll()
		return nil, fmt.Errorf("streaming: 生成打包令牌失败: %w", err)
	}
	// RemotePath 使用唯一 token 占位，使每次批量打包条目在 Registry 中独立存在
	return s.reg.Add(&Entry{
		Kind:        KindZip,
		Token:       token,
		RemotePath:  "zip:" + token,
		DisplayName: name,
		ZipItems:    items,
		Created:     time.Now(),
	})
}

// isWindowsReservedZipName 判断成员名是否命中 Windows DOS 保留设备名，避免用户在 Windows 解压失败。
func isWindowsReservedZipName(name string) bool {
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

// uniqueZipMemberName 清洗并去重 ZIP 成员文件名，杜绝 Zip Slip 路径穿越、保留设备名与同名覆盖。
func uniqueZipMemberName(raw string, seen map[string]bool) string {
	clean := strings.TrimSpace(raw)
	clean = strings.ReplaceAll(clean, "\\", "/")
	if idx := strings.LastIndex(clean, "/"); idx >= 0 {
		clean = clean[idx+1:]
	}
	clean = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			return '_'
		}
		return r
	}, clean)
	clean = strings.TrimRight(strings.TrimSpace(clean), ". ")
	if clean == "" || clean == "." || clean == ".." {
		clean = "file"
	}
	if isWindowsReservedZipName(clean) {
		clean = "_" + clean
	}
	key := strings.ToLower(clean)
	if !seen[key] {
		seen[key] = true
		return clean
	}
	ext := filepath.Ext(clean)
	stem := strings.TrimSuffix(clean, ext)
	for i := 1; ; i++ {
		cand := stem + " (" + strconv.Itoa(i) + ")" + ext
		ck := strings.ToLower(cand)
		if !seen[ck] {
			seen[ck] = true
			return cand
		}
	}
}

// serveZip 以 archive/zip 的 Store（无压缩）模式逐文件流式解密写出 ZIP 归档。
// 读穿分块缓存但不写回污染配额；每 256KiB 窗口写出后立即原地清零明文。
func (s *Server) serveZip(w http.ResponseWriter, r *http.Request, e *Entry) {
	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", contentDisposition(e.DisplayName))
	h.Set("Cache-Control", "no-store")

	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	w.WriteHeader(http.StatusOK)
	zw := zip.NewWriter(w)
	flusher, _ := w.(http.Flusher)
	// 已发送 200 OK（分块传输）后若中途失败，必须以 http.ErrAbortHandler 中止连接，
	// 防止 net/http 写出合法 0\r\n\r\n 结束块致浏览器把截断损坏的 ZIP 误判为「已下载完成」。
	completed := false
	defer func() {
		if !completed {
			panic(http.ErrAbortHandler)
		}
	}()

	for i := range e.ZipItems {
		if r.Context().Err() != nil {
			return
		}
		it := &e.ZipItems[i]
		fh := &zip.FileHeader{
			Name:     it.DisplayName,
			Method:   zip.Store, // 媒体/文档流式直写不压缩，省 CPU 且立刻输出首字节
			Modified: time.Now(),
		}
		mw, err := zw.CreateHeader(fh)
		if err != nil {
			return
		}
		total := pipeline.PlaintextTotal(it.Header.CipherOffset(), it.CipherSize)
		if total <= 0 {
			continue
		}
		ctr, err := cryptox.NewCTR(it.Key[:], it.Header.IV)
		if err != nil {
			return
		}
		itemEntry := &Entry{
			RemotePath:  it.RemotePath,
			DisplayName: it.DisplayName,
			Header:      it.Header,
			CipherSize:  it.CipherSize,
		}
		pos := int64(0)
		for pos < total {
			batchEnd := min(pos+UpstreamReadChunk-1, total-1)
			raw, cr, err := s.fetchCipherBatch(r.Context(), itemEntry, pos, batchEnd, false)
			if err != nil {
				return
			}
			basePlain := cr.FirstBlock * int64(protocol.BlockSize)
			totalLen := int64(len(raw))
			for off := int64(0); off < totalLen; off += WriteChunk {
				chunkEnd := min(off+WriteChunk, totalLen)
				slice := raw[off:chunkEnd]
				blockIdx := uint64(cr.FirstBlock) + uint64(off/int64(protocol.BlockSize))
				ctr.XORAt(slice, slice, blockIdx)

				slicePlainStart := basePlain + off
				slicePlainEnd := basePlain + chunkEnd - 1
				lo := max(pos, slicePlainStart) - slicePlainStart
				hi := min(batchEnd, slicePlainEnd) - slicePlainStart + 1
				if lo < hi {
					if _, werr := mw.Write(slice[lo:hi]); werr != nil {
						Scrub(slice)
						return
					}
				}
				Scrub(slice)
				if flusher != nil {
					flusher.Flush()
				}
			}
			pos = batchEnd + 1
		}
	}
	if err := zw.Close(); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
	completed = true
}
