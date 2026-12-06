package streaming

import (
	"regexp"
	"strconv"
)

// ByteRange 是明文字节区间（含两端），语义对齐
// proxy_server.py:44-66 的 parse_range_header 返回值。
type ByteRange struct {
	Start int64 // 明文起始偏移（含）
	End   int64 // 明文结束偏移（含）
}

// rangeRe 匹配 "bytes=start-end"（两端均可省略）：
// Python 用 re.search 只取第一个匹配，无完整匹配时回退全文件，
// Go 用 FindStringSubmatch 语义一致。
var rangeRe = regexp.MustCompile(`bytes=(\d*)-(\d*)`)

// ParseRangeHeader 解析 HTTP Range 请求头为明文区间（含两端）。
//
// 返回 ok=false 表示区间非法（start 越界、start>end 或 bytes=- 空区间），调用方必须回
// 416 而不能回退整文件 —— 否则播放器的尾部探测（bytes=N-）会触发
// 全量下载（proxy_server.py:50-52 的注释同因）。
//
// 边界语义逐条对照 proxy_server.py:44-66：
//   - 无 Range 头 / 非 bytes= 单位 / total<=0 → 全文件 [0, max(total-1, 0)]
//   - end 省略（bytes=N-）→ 取到文件末尾
//   - end 超过总量 → 截断到 total-1
//   - start 越界（>= total）、start>end 或 bytes=- → ok=false（416）
func ParseRangeHeader(header string, total int64) (r ByteRange, ok bool) {
	r, _, ok = parseRange(header, total)
	return r, ok
}

// parseRange 在 ParseRangeHeader 基础上额外返回 ranged：
// 仅当客户端发送了可识别的 bytes= 范围时 ranged=true（应回 206）；
// 无 Range 头或非 bytes= 单位（如 items=1-5）时 ranged=false（按 RFC 9110 回 200 整文件而非截断 206）。
func parseRange(header string, total int64) (r ByteRange, ranged bool, ok bool) {
	if header == "" {
		return ByteRange{Start: 0, End: max(total-1, 0)}, false, true
	}
	m := rangeRe.FindStringSubmatch(header)
	if m == nil {
		// 非 bytes= 单位或格式不匹配（如 "items=1-5"）按 RFC 9110 忽略，回退 200 整文件
		return ByteRange{Start: 0, End: max(total-1, 0)}, false, true
	}
	if total <= 0 {
		return ByteRange{}, true, false
	}
	// bytes=- 两端皆空属于非法字节范围（416）
	if m[1] == "" && m[2] == "" {
		return ByteRange{}, true, false
	}
	// RFC 9110 suffix-byte-range（如 bytes=-500）：取文件末尾 N 字节。
	// MP4 播放器/Safari/ffprobe 常用尾段探测读取位于文件尾部的 moov 元数据。
	if m[1] == "" && m[2] != "" {
		suffix := parseDigits(m[2], -1)
		if suffix <= 0 {
			return ByteRange{}, true, false
		}
		if suffix >= total {
			return ByteRange{Start: 0, End: total - 1}, true, true
		}
		return ByteRange{Start: total - suffix, End: total - 1}, true, true
	}
	start, end := int64(0), total-1
	if m[1] != "" {
		start = parseDigits(m[1], total) // 超长数字按越界处理
	}
	if m[2] != "" {
		end = parseDigits(m[2], total-1)
	}
	if end > total-1 {
		end = total - 1
	}
	if start > end || start >= total {
		return ByteRange{}, true, false
	}
	return ByteRange{Start: start, End: end}, true, true
}

// parseDigits 解析 Range 头里的纯数字字段。
//
// Python 的 int() 是任意精度，Go 的 int64 会溢出 —— 溢出/非法时返回
// fallback（end 字段给 total-1 等效于 Python 的 min(end, total-1) 截断，
// start 字段给 total 使其落入 start>=total 的 416 分支）。
func parseDigits(s string, fallback int64) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fallback
	}
	return n
}

func max(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func min(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
