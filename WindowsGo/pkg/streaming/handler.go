package streaming

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/cryptox"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/pipeline"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/protocol"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/storage"
)

// errContainerShort 表示解密窗口取到的密文不足（远端容器被截断/覆盖），
// 与后端故障区分开：前者确定无法继续，后者可能瞬时。
var errContainerShort = errors.New("streaming: 远端密文不足，容器不完整或已损坏")

// setCommonHeaders 输出代理共用响应头（媒体链路与主服务同源，不再输出历史跨域 CORS 头）。
func setCommonHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
}

// route 是代理入口：只认 GET/HEAD 与 /s/、/t/ 两种端点形态。
func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	// 全部响应（含错误）统一带公共头，先于任何分支设置
	setCommonHeaders(w.Header())
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	// 用 EscapedPath 切分：display-name 可能含中文/空格（Path 已解码，
	// 用它切会把解码后的 / 与真实分隔符混在一起），token 纯 hex，
	// 两种编码态下一致。
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	kindStr, tail, ok := strings.Cut(rest, "/")
	if !ok {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	token := tail
	if i := strings.IndexByte(token, '/'); i >= 0 {
		token = token[:i]
	}
	if len(token) != tokenHexLen {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	// 使用 Lookup 按值拷贝 Entry（含 32B 密钥副本），消除与并发 Revoke 清零的竞态；
	// 请求结束时清零本地副本里的派生密钥。
	e, found := s.reg.Lookup(token)
	if !found {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	defer e.dispose()
	switch {
	case kindStr == routeStream && e.Kind == KindStream:
		s.serveStream(w, r, &e)
	case kindStr == routeThumb && e.Kind == KindThumb:
		s.serveThumb(w, r, &e)
	case kindStr == routeDownload && e.Kind == KindDownload:
		s.serveDownload(w, r, &e)
	case kindStr == routeZip && e.Kind == KindZip:
		s.serveZip(w, r, &e)
	default:
		// 端点与令牌类型不匹配（拿流令牌打 /t/ 等）
		writeError(w, http.StatusNotFound, "not found")
	}
}

// entryETag 基于远端路径、密文大小与容器头（Salt/IV）派生强 ETag。
// 文件内容覆盖上传时 IV 必然变化，ETag 自动失效，满足 RFC 9110 If-Range 与 iOS AVFoundation 校验。
func entryETag(e *Entry) string {
	h := sha256.New()
	h.Write([]byte(e.RemotePath))
	h.Write([]byte{0})
	h.Write([]byte(strconv.FormatInt(e.CipherSize, 10)))
	if e.Header != nil {
		h.Write(e.Header.Salt)
		h.Write(e.Header.IV)
	}
	return `"` + hex.EncodeToString(h.Sum(nil)[:12]) + `"`
}

// ifRangeMatches 按 RFC 9110 §13.1.5 校验 If-Range 请求头（强 ETag 精确相等才允许走 Range）。
// 无 If-Range 头返回 true；不匹配返回 false（调用方须忽略 Range 回退 200 全量）。
func ifRangeMatches(header, etag string) bool {
	v := strings.TrimSpace(header)
	if v == "" {
		return true
	}
	return v == etag
}

// isExplicitBoundedRange 判断 Range 请求头是否为带显式结束偏移的有界范围（bytes=start-end）。
func isExplicitBoundedRange(header string) bool {
	m := rangeRe.FindStringSubmatch(header)
	return m != nil && m[1] != "" && m[2] != ""
}

// serveThumb 输出缩略图端点：注册时注入的 JPEG 一次写出（5-15KB，
// 无流式必要）。
func (s *Server) serveThumb(w http.ResponseWriter, r *http.Request, e *Entry) {
	h := w.Header()
	h.Set("Content-Type", e.ContentType)
	h.Set("Content-Length", strconv.Itoa(len(e.Payload)))
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	// 客户端中断忽略（缩略图短，正常不会发生）
	_, _ = w.Write(e.Payload)
}

// serveStream 处理媒体流的 GET/HEAD。
//
// 状态码语义对齐 proxy_server.py:180-245：
//
//	HEAD            → 200 + Content-Length=明文总量（播放器探时长用）
//	空文件          → 206 + Content-Range: bytes 0-0/0
//	Range 越界      → 416 + Content-Range: bytes */total（不回退整文件）
//	带 Range        → 206 + 明文段（受 MaxResponseBytes 截断，播放器按 Content-Range 续请）
//	无 Range        → 200 + 全量（仍按 256KiB 窗口边解边发，内存有界）：
//	                  <img>/fetch 整读/PDFium 这类客户端**不会**发 Range，若按旧行为
//	                  对无 Range 请求也回 206 截断段，超过 2MiB 的图片会被当成完整响应
//	                  解码 —— 底部数据缺失，表现为「图被截了一部分」（实测 2.4MB PNG）。
//	后端故障        → 首窗口前 502；头已发后断流（见下）
//
// 与 Python 的差异（有意）：Python 先全量下载解密再一次性响应，任何失败
// 都可回 502；Go 逐 256KiB 窗口边解边发（WriteChunk），只有首窗口失败时
// 响应头尚未发出、可以改写状态码，中途窗口失败只能断流 —— 播放器感知
// Content-Length 不足会自动重试整个 Range，语义与 502 等价。
func (s *Server) serveStream(w http.ResponseWriter, r *http.Request, e *Entry) {
	hl := e.Header.CipherOffset()
	total := pipeline.PlaintextTotal(hl, e.CipherSize)

	h := w.Header()
	etag := entryETag(e)
	h.Set("Accept-Ranges", "bytes")
	h.Set("ETag", etag)
	// 内联渲染只放行纯媒体/文档白名单（安全模型见 StreamContentType）；
	// 白名单外的扩展名（.html/.svg/.xml 与所有未知类型）一律按附件下载，
	// 否则密库里的文件会在应用源上被当页面执行 = 存储型 XSS。
	cType, inline := StreamContentType(e.DisplayName)
	h.Set("Content-Type", cType)
	if !inline {
		h.Set("Content-Disposition", contentDisposition(e.DisplayName))
	}
	h.Set("Cache-Control", "no-store")

	if r.Method == http.MethodHead {
		h.Set("Content-Length", strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusOK)
		return
	}

	rangeHeader := r.Header.Get("Range")
	// RFC 9110 §13.1.5：If-Range 不匹配强 ETag 时必须忽略 Range 退回 200 全量
	if rangeHeader != "" && !ifRangeMatches(r.Header.Get("If-Range"), etag) {
		rangeHeader = ""
	}

	rng, hasRange, ok := parseRange(rangeHeader, total)
	// 空文件按 RFC 9110 规范响应（与 serveDownload 对齐）：
	// 无有效 bytes= Range 返回 200 + Content-Length: 0；带 bytes= Range 返回 416 + Content-Range: bytes */0。
	if total <= 0 {
		if hasRange {
			writeError(w, http.StatusRequestedRangeNotSatisfiable, "",
				"Content-Range", "bytes */0")
			return
		}
		h.Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}
	if !ok {
		writeError(w, http.StatusRequestedRangeNotSatisfiable, "",
			"Content-Range", "bytes */"+strconv.FormatInt(total, 10))
		return
	}
	// 截断只作用于带有效 bytes= Range 的播放器请求：开口区间（bytes=0-）沿用 MaxResponseBytes(2MiB)，
	// 显式有界区间（bytes=start-end）放宽至 MaxBoundedRangeBytes(4MiB) 降低高延迟移动网络 RTT；
	// 非 bytes= 头（如 items=1-5）按 RFC 9110 忽略，回 200 全量而不截断。
	end := rng.End
	if hasRange {
		capBytes := int64(MaxResponseBytes)
		if isExplicitBoundedRange(rangeHeader) {
			capBytes = int64(MaxBoundedRangeBytes)
		}
		end = min(rng.End, rng.Start+capBytes-1)
	}

	ctr, err := cryptox.NewCTR(e.Key[:], e.Header.IV)
	if err != nil {
		// 密钥/IV 非法在注册时不可能发生；防御性兜底
		writeError(w, http.StatusBadGateway, "backend error")
		return
	}

	// 首窗口按 WriteChunk（256KiB）拉取，压低首字节延迟并避免播放器探测即断流浪费流量；
	// 取到首窗口后才发响应头（否则可回 502），后续按 UpstreamReadChunk（2MiB）合批拉取。
	statusCode := http.StatusOK
	contentRange := ""
	if hasRange {
		statusCode = http.StatusPartialContent
		contentRange = fmt.Sprintf("bytes %d-%d/%d", rng.Start, end, total)
	}
	if !s.streamPlainRange(w, r, e, rng.Start, end, ctr, statusCode, contentRange, true) {
		return
	}
	// 带 Range 的顺序播放完成后后台预读下一段 2MiB；视频封面抽帧（?noprefetch=1）跳过预读省流量。
	if hasRange && end < total-1 && r.URL.Query().Get("noprefetch") != "1" {
		s.schedulePrefetch(e, end+1, total)
	}
}

// streamPlainRange 以「首窗口 256KiB 低延迟 + 后续 2MiB 合批拉取」方式解密写出明文区间 [start, end]。
// writeCache=true 时写回本地密文缓存（/s/）；false 时仅读穿缓存不写回（/d/）。
// 返回 true 表示全部字节成功写出；返回 false 表示出错或客户端提前断开。
func (s *Server) streamPlainRange(
	w http.ResponseWriter, r *http.Request, e *Entry,
	start, end int64, ctr *cryptox.CTR,
	statusCode int, contentRange string, writeCache bool,
) bool {
	firstEnd := min(start+WriteChunk-1, end)
	raw, cr, err := s.fetchCipherBatch(r.Context(), e, start, firstEnd, writeCache)
	if err != nil {
		writeError(w, http.StatusBadGateway, "backend error")
		return false
	}
	h := w.Header()
	h.Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	if contentRange != "" {
		h.Set("Content-Range", contentRange)
	}
	w.WriteHeader(statusCode)
	if !decryptAndWriteBatch(w, raw, cr.FirstBlock, start, firstEnd, ctr) {
		return false
	}

	// 后续批次按 UpstreamReadChunk（2MiB）向远端拉取，减少 WAN/网盘 RTT 放大，
	// 解密写出仍严格按 WriteChunk（256KiB）切分并逐段清零，保证明文驻留内存有界。
	pos := firstEnd + 1
	for pos <= end {
		batchEnd := min(pos+UpstreamReadChunk-1, end)
		raw, cr, err := s.fetchCipherBatch(r.Context(), e, pos, batchEnd, writeCache)
		if err != nil {
			return false
		}
		if !decryptAndWriteBatch(w, raw, cr.FirstBlock, pos, batchEnd, ctr) {
			return false
		}
		pos = batchEnd + 1
	}
	return true
}

// decryptAndWriteBatch 把一整批密文 raw 按 WriteChunk（256KiB，16B 对齐）逐段就地解密、
// 截取落在 [batchStart, batchEnd] 内的有效明文写出 + Flush，并立即清零该段内存。
// 客户端提前断开时未处理的后续密文段不再解密，立刻返回 false。
func decryptAndWriteBatch(
	w http.ResponseWriter, raw []byte, firstBlock int64,
	batchStart, batchEnd int64, ctr *cryptox.CTR,
) bool {
	basePlain := firstBlock * int64(protocol.BlockSize)
	totalLen := int64(len(raw))
	for off := int64(0); off < totalLen; off += WriteChunk {
		chunkEnd := min(off+WriteChunk, totalLen)
		slice := raw[off:chunkEnd]
		blockIdx := uint64(firstBlock) + uint64(off/int64(protocol.BlockSize))
		ctr.XORAt(slice, slice, blockIdx)

		slicePlainStart := basePlain + off
		slicePlainEnd := basePlain + chunkEnd - 1
		lo := max(batchStart, slicePlainStart) - slicePlainStart
		hi := min(batchEnd, slicePlainEnd) - slicePlainStart + 1
		if lo < hi {
			if !writeScrubbed(w, slice, slice[lo:hi]) {
				return false
			}
		} else {
			Scrub(slice)
		}
	}
	return true
}

// schedulePrefetch 在后台预读下一段 2MiB 密文写入本地分块缓存（仅 /s/ 使用）。
// 非阻塞：已缓存、同段正在预读、并发槽已满或代理已关闭时均静默跳过。
func (s *Server) schedulePrefetch(e *Entry, nextStart, total int64) {
	if s.cc == nil || s.backend == nil || s.prefetchCtx == nil || s.prefetchCtx.Err() != nil {
		return
	}
	if nextStart >= total {
		return
	}
	nextEnd := min(nextStart+MaxResponseBytes-1, total-1)
	cr := pipeline.PlaintextToCipher(e.Header.CipherOffset(), nextStart, nextEnd+1)
	if cr.CtEnd > e.CipherSize {
		cr.CtEnd = e.CipherSize
	}
	if cr.CtEnd <= cr.CtStart {
		return
	}
	// 内存元信息快判：已覆盖则零 I/O 直接跳过
	if s.cc.Has(e.RemotePath, e.CipherSize, cr.CtStart, cr.CtEnd-1) {
		return
	}
	key := fmt.Sprintf("%s@%d", e.RemotePath, cr.CtStart)
	s.prefetchMu.Lock()
	if _, busy := s.prefetchActive[key]; busy {
		s.prefetchMu.Unlock()
		return
	}
	select {
	case s.prefetchSem <- struct{}{}:
		s.prefetchActive[key] = struct{}{}
	default:
		s.prefetchMu.Unlock()
		return
	}
	s.prefetchMu.Unlock()

	token := e.Token
	remotePath := e.RemotePath
	displayName := e.DisplayName
	cipherSize := e.CipherSize
	ctStart, ctEnd := cr.CtStart, cr.CtEnd-1

	go func() {
		defer func() {
			<-s.prefetchSem
			s.prefetchMu.Lock()
			delete(s.prefetchActive, key)
			s.prefetchMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(s.prefetchCtx, prefetchTimeout)
		defer cancel()
		raw, err := s.backend.DownloadRange(ctx, remotePath, ctStart, ctEnd)
		if err != nil || len(raw) == 0 {
			return
		}
		// 写回缓存前二次确认令牌仍存活：若预读在途期间文件被同尺寸覆盖（触发 RevokeRemote），
		// 绝不把旧版本密文复活写回刚失效的缓存槽位。
		if s.reg.Get(token) == nil {
			return
		}
		s.cc.Put(remotePath, displayName, cipherSize, ctStart, raw)
	}()
}

// cdAttrChars 是 RFC 5987 的 attr-char 集合（filename* 值里可直出的 ASCII），
// 除此之外的字节（含空格、%、引号与所有非 ASCII）都必须百分号编码。
const cdAttrChars = "!#$&+-.^_`|~"

// hexUpper 用于百分号编码的大写十六进制（RFC 5987 示例风格）。
const hexUpper = "0123456789ABCDEF"

// contentDisposition 构造下载响应的 Content-Disposition 值。
//
// 威胁模型与编码依据：传统 filename="..." 是 ASCII/latin-1 字段，直接拼
// 非 ASCII 展示名会乱码，且名中的引号/换行可注入或拆分响应头。因此：
//   - filename 提供纯 ASCII 回退名：非 ASCII 与危险字节（引号、反斜杠、
//     控制字符、DEL）一律替换为 '_'，老客户端拿到安全可显示的名字；
//   - filename* 按 RFC 5987 以 UTF-8 百分号编码携带原名，现代浏览器
//     优先解析它，中文原名得以完整保留。
func contentDisposition(name string) string {
	fallback := make([]byte, 0, len(name))
	enc := make([]byte, 0, len(name)*3) // 上限：全量三字节百分号编码
	for i := 0; i < len(name); i++ {
		c := name[i]
		// filename* 分支：attr-char 直出，其余 %XX
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			strings.IndexByte(cdAttrChars, c) >= 0:
			enc = append(enc, c)
		default:
			enc = append(enc, '%', hexUpper[c>>4], hexUpper[c&0x0f])
		}
		// filename 回退分支：可打印 ASCII（去引号/反斜杠）直出，其余 '_'
		if c >= 0x20 && c < 0x7f && c != '"' && c != '\\' {
			fallback = append(fallback, c)
		} else {
			fallback = append(fallback, '_')
		}
	}
	return `attachment; filename="` + string(fallback) + `"; filename*=UTF-8''` + string(enc)
}

// serveDownload 输出下载端点：全文件或断点续传 Range 流式解密 + Content-Disposition:
// attachment（浏览器触发保存而非播放）。GET 触发下载；HEAD 返回长度。
//
// 与 serveStream 的区别：
//   - 不受 MaxResponseBytes 截断（完整下载与断点续传 Range 一次流到底）；
//   - 读穿本地分块缓存但不写回（writeCache=false），防止大文件下载驱逐常看视频缓存。
func (s *Server) serveDownload(w http.ResponseWriter, r *http.Request, e *Entry) {
	hl := e.Header.CipherOffset()
	total := pipeline.PlaintextTotal(hl, e.CipherSize)

	h := w.Header()
	etag := entryETag(e)
	h.Set("Accept-Ranges", "bytes")
	h.Set("ETag", etag)
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", contentDisposition(e.DisplayName))
	h.Set("Cache-Control", "no-store")

	if r.Method == http.MethodHead {
		h.Set("Content-Length", strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	rangeHeader := r.Header.Get("Range")
	if rangeHeader != "" && !ifRangeMatches(r.Header.Get("If-Range"), etag) {
		rangeHeader = ""
	}
	rng, hasRange, ok := parseRange(rangeHeader, total)
	if total <= 0 {
		if hasRange {
			writeError(w, http.StatusRequestedRangeNotSatisfiable, "",
				"Content-Range", "bytes */0")
			return
		}
		// 空文件：下载得到 0 字节文件（浏览器端正常）
		h.Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}
	if !ok {
		writeError(w, http.StatusRequestedRangeNotSatisfiable, "",
			"Content-Range", "bytes */"+strconv.FormatInt(total, 10))
		return
	}

	ctr, err := cryptox.NewCTR(e.Key[:], e.Header.IV)
	if err != nil {
		writeError(w, http.StatusBadGateway, "backend error")
		return
	}

	statusCode := http.StatusOK
	contentRange := ""
	if hasRange {
		statusCode = http.StatusPartialContent
		contentRange = fmt.Sprintf("bytes %d-%d/%d", rng.Start, rng.End, total)
	}
	s.streamPlainRange(w, r, e, rng.Start, rng.End, ctr, statusCode, contentRange, false)
}

// fetchCipherBatch 拉取明文区间 [pos, batchEnd]（含两端）对应的 16B 对齐密文批次。
func (s *Server) fetchCipherBatch(
	ctx context.Context, e *Entry, pos, batchEnd int64, writeCache bool,
) ([]byte, pipeline.CipherRange, error) {
	cr := pipeline.PlaintextToCipher(e.Header.CipherOffset(), pos, batchEnd+1)
	// 密文终点 clamp 到文件尾（尾块可能不满 16 字节）
	if cr.CtEnd > e.CipherSize {
		cr.CtEnd = e.CipherSize
	}
	if cr.CtEnd <= cr.CtStart {
		return nil, pipeline.CipherRange{}, errContainerShort
	}
	raw, err := s.readCipher(ctx, e, cr.CtStart, cr.CtEnd-1, writeCache)
	if err != nil {
		return nil, pipeline.CipherRange{}, err
	}
	if int64(len(raw)) != cr.CtEnd-cr.CtStart {
		// 下载不足：远端被截断/覆盖（注册时的大小已失效）
		return nil, pipeline.CipherRange{}, errContainerShort
	}
	from := pos % int64(protocol.BlockSize)
	need := batchEnd - pos + 1
	if int64(len(raw))-from < need {
		return nil, pipeline.CipherRange{}, errContainerShort
	}
	return raw, cr, nil
}

// readCipher 取密文区间 [start, end]（含两端），优先走本地分块缓存；
// 未命中时预分配定长切片经 storage.ReadRangeInto 直读（消除 Parted 分卷拼接 append 扩容，
// 同时维持 memguard.go 非 sync.Pool 的明文安全边界）。
// writeCache=false 时仅读穿缓存、未命中拉取后不回填缓存（/d/ 避免大下载污染缓存配额）。
func (s *Server) readCipher(ctx context.Context, e *Entry, start, end int64, writeCache bool) ([]byte, error) {
	if s.cc != nil {
		if data, ok := s.cc.Fetch(e.RemotePath, e.CipherSize, start, end); ok {
			return data, nil
		}
	}
	want := end - start + 1
	if want <= 0 {
		return nil, nil
	}
	buf := make([]byte, want)
	n, err := storage.ReadRangeInto(ctx, s.backend, e.RemotePath, start, end, buf)
	if err != nil {
		return nil, err
	}
	raw := buf[:n]
	if writeCache && s.cc != nil && len(raw) > 0 {
		s.cc.Put(e.RemotePath, e.DisplayName, e.CipherSize, start, raw)
	}
	return raw, nil
}

// writeScrubbed 写出明文段并清零缓冲，返回 false 表示客户端已断开
// （播放器 seek/切文件属常态，静默退出，Python 同语义）。
//
// net/http 的 Write 返回后不再引用该切片，因此清零是安全的；
// 每窗口显式 Flush 压低首字节延迟（Go 的 ResponseWriter 默认会攒缓冲）。
func writeScrubbed(w http.ResponseWriter, ct, part []byte) bool {
	if _, err := w.Write(part); err != nil {
		Scrub(ct)
		return false
	}
	Scrub(ct)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return true
}

// writeError 发送错误响应：Content-Type/长度与 Python _send_bytes 一致
// （application/octet-stream + Accept-Ranges，proxy_server.py:136-152）。
// extra 形如 ["Content-Range", "bytes */123"]，按对加入响应头。
func writeError(w http.ResponseWriter, status int, body string, extra ...string) {
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	for i := 0; i+1 < len(extra); i += 2 {
		h.Set(extra[i], extra[i+1])
	}
	w.WriteHeader(status)
	if body != "" {
		_, _ = w.Write([]byte(body))
	}
}
