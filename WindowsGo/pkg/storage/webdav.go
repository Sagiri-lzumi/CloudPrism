package storage

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// WebDAV 是 WebDAV 存储后端：PROPFIND 列目录、GET Range 下载、分块 PUT 上传。
//
// 全程手写 HTTP（不用 gowebdav 等现成库），因为库普遍不支持带 Content-Range
// 的分块 PUT —— 而断点续传语义依赖它（见 UploadChunked）。这也让状态码容错
// 可以逐字对齐 Python 端。
//
// 对照参考实现 webdav_backend.py
type WebDAV struct {
	baseURL string // 已去尾斜杠的 WebDAV 根地址
	user    string // Basic 认证用户名（可为空 = 匿名）
	pass    string // Basic 认证密码
	client  *http.Client
}

// 编译期断言。
var (
	_ Backend       = (*WebDAV)(nil)
	_ RangeUploader = (*WebDAV)(nil)
)

// sharedTransport 是所有 WebDAV 后端共用的 HTTP 传输层。
//
// 参数对应 Python requests.Session 底层 urllib3 的常用配置。DisableCompression
// 关掉 Go 的透明 gzip：密文几乎不可压缩，压缩纯属浪费 CPU；且部分服务器对
// 带 Content-Range 的请求会在压缩时忽略 Range 返回整文件（200 回退分支
// 就是为这类服务器准备的，没必要主动制造它们）。
var sharedTransport = &http.Transport{
	DialContext: (&net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	TLSHandshakeTimeout:   15 * time.Second,
	ExpectContinueTimeout: 2 * time.Second,
	ResponseHeaderTimeout: 60 * time.Second,
	MaxIdleConnsPerHost:   8, // 与 Python 契约测试对齐的保守值
	IdleConnTimeout:       90 * time.Second,
	DisableCompression:    true,
}

// NewWebDAV 构造 WebDAV 后端。
//
// baseURL 可以是「含用户路径段的根」（Nextcloud/ownCloud 的
// /remote.php/dav/files/<user>、坚果云 https://dav.jianguoyun.com/dav），
// 后端不做任何 WebDAV 能力探测 —— 那属于连接测试的职责。
func NewWebDAV(baseURL, user, pass string) (*WebDAV, error) {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: WebDAV 地址为空", ErrBackend)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: WebDAV 地址无法解析: %v", ErrBackend, err)
	}
	redacted := u.Redacted()
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%w: WebDAV 地址 %q 必须为 http(s)://", ErrBackend, redacted)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%w: WebDAV 地址 %q 缺少主机名", ErrBackend, redacted)
	}
	// 若用户在 URL 中内嵌了 user:pass@，拆入凭据字段并从 baseURL 剥离，
	// 防止明文密码通过 BaseURL()/Describe()/MOVE Destination 泄漏至设置文件与 SSE 快照。
	if u.User != nil {
		if user == "" {
			user = u.User.Username()
			if p, ok := u.User.Password(); ok {
				pass = p
			}
		}
		u.User = nil
		trimmed = u.String()
	}
	baseHost := u.Host
	client := &http.Client{
		Transport: sharedTransport,
		// 仅允许同主机安全重定向（如目录补尾斜杠或 http→https 升级），
		// 拦截跨主机 SSRF（含跳转 127.0.0.1 其它端口）以及 https→http 降级明文透传 Basic Auth。
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("WebDAV 重定向次数过多")
			}
			prev := via[len(via)-1].URL
			next := req.URL
			if !strings.EqualFold(next.Scheme, "http") && !strings.EqualFold(next.Scheme, "https") {
				return fmt.Errorf("拒绝非法协议重定向: %s", next.Scheme)
			}
			if strings.EqualFold(prev.Scheme, "https") && !strings.EqualFold(next.Scheme, "https") {
				return fmt.Errorf("拒绝 HTTPS 降级重定向至 %s", next.Redacted())
			}
			if !strings.EqualFold(next.Host, baseHost) {
				return fmt.Errorf("拒绝跨主机重定向至 %s", next.Host)
			}
			return nil
		},
	}

	return &WebDAV{
		baseURL: strings.TrimRight(trimmed, "/"),
		user:    user,
		pass:    pass,
		client:  client,
	}, nil
}

// BaseURL 返回规范化后的 WebDAV 根地址（供连接信息展示与测试断言）。
func (b *WebDAV) BaseURL() string { return b.baseURL }

// ---------------------------------------------------------------------------
// 内部工具
// ---------------------------------------------------------------------------

// quoteSegment 对路径段做百分号编码，语义与 Python 的
// urllib.parse.quote(seg) 一致：保留字母数字与 "-._~"（RFC 3986
// unreserved）**以及 '/'**（quote 的默认 safe 集合），其余字节一律编码为
// %HH（大写十六进制，UTF-8 逐字节）。
//
// 为什么不用 url.PathEscape：它按 RFC 保留 "sub-delims"（: @ & = + $ 等），
// 与 Python quote 不一致。目录条目名是密文 Base32（纯字母数字）时无差异，
// 但自建目录若含 '@' 之类字符，两端会对同一路径发出不同 URL —— 语义等价，
// 但对拍测试与「两端 URL 一致」的断言会假失败。
func quoteSegment(seg string) string {
	const hexDigits = "0123456789ABCDEF"
	var sb strings.Builder
	sb.Grow(len(seg))
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '.' || c == '_' || c == '~' || c == '/' {
			sb.WriteByte(c)
			continue
		}
		sb.WriteByte('%')
		sb.WriteByte(hexDigits[c>>4])
		sb.WriteByte(hexDigits[c&0x0F])
	}
	return sb.String()
}

// remoteURLChecked 把相对路径校验并拼成完整请求 URL，拒绝 ../. 逃逸；allowRoot=false 同时拒绝根目录。
func (b *WebDAV) remoteURLChecked(path string, allowRoot bool) (string, error) {
	segs, err := validateRemoteRelPath(path, allowRoot)
	if err != nil {
		return "", err
	}
	if len(segs) == 0 {
		return b.baseURL + "/", nil
	}
	for i, s := range segs {
		segs[i] = quoteSegment(s)
	}
	return b.baseURL + "/" + strings.Join(segs, "/"), nil
}

// maxPropfindBytes 限制单次 PROPFIND 响应流的最大读取量（64 MiB），防止恶意服务端 OOM。
const maxPropfindBytes = 64 << 20

// countingLimitReader 在 LimitReader 之上记录是否触及上限，便于流式 XML 解码识别超限截断。
type countingLimitReader struct {
	r        io.Reader
	limit    int64
	read     int64
	exceeded bool
}

func (c *countingLimitReader) Read(p []byte) (int, error) {
	if c.read > c.limit {
		c.exceeded = true
		return 0, io.EOF
	}
	rem := (c.limit + 1) - c.read
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := c.r.Read(p)
	c.read += int64(n)
	if c.read > c.limit {
		c.exceeded = true
		return n, io.EOF
	}
	return n, err
}

// newRequest 构造带认证与取消信号的请求。
func (b *WebDAV) newRequest(ctx context.Context, method, rawURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, fmt.Errorf("%w: 构造 %s 请求 %s 失败: %v", ErrBackend, method, redactURLString(rawURL), err)
	}
	if b.user != "" {
		req.SetBasicAuth(b.user, b.pass)
	}
	return req, nil
}

// statusErr 包装非预期 HTTP 状态码为 ErrBackend（自动脱敏 URL 凭据）。
func statusErr(method, rawURL string, code int) error {
	return fmt.Errorf("%w: %s %s 失败：HTTP %d", ErrBackend, method, redactURLString(rawURL), code)
}

// ---------------------------------------------------------------------------
// Backend 实现
// ---------------------------------------------------------------------------

// davResponse 等结构只为流式解析 PROPFIND 的单个 <response> 子树服务；
// 用 DecodeElement 逐元素解码，**不给整个 multistatus 建树** ——
// 目录极大（密库根下上千条目）时这是实打实的内存差异。
type davResponse struct {
	Href     string      `xml:"DAV: href"`
	Propstat davPropstat `xml:"DAV: propstat"`
}

type davPropstat struct {
	Status string  `xml:"DAV: status"`
	Prop   davProp `xml:"DAV: prop"`
}

type davProp struct {
	// 目录判定：resourcetype 存在且含 <collection/>。
	// 指针字段让「元素不存在」与「元素为空」可区分。
	ResourceType struct {
		Collection *struct{} `xml:"DAV: collection"`
	} `xml:"DAV: resourcetype"`
	ContentLength string `xml:"DAV: getcontentlength"`
}

// ListDir 用 PROPFIND Depth=1 列出目录下条目。
//
// 对照 webdav_backend.py:64-84。取**第一个** propstat（status 是否 200 不
// 检查）—— 与 Python 的 response.find 语义一致，真实服务器对存在路径只回
// 一个 200 propstat。
func (b *WebDAV) ListDir(ctx context.Context, path string) ([]Entry, error) {
	targetURL, err := b.remoteURLChecked(path, true)
	if err != nil {
		return nil, err
	}
	body := `<?xml version="1.0" encoding="utf-8"?>` +
		`<D:propfind xmlns:D="DAV:">` +
		`<D:prop><D:resourcetype/><D:getcontentlength/><D:displayname/></D:prop>` +
		`</D:propfind>`

	reqCtx, feed, stop := newIdleWatchdog(ctx, idleIOTimeout)
	defer stop()

	req, err := b.newRequest(reqCtx, "PROPFIND", targetURL, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml")

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: PROPFIND %s 失败: %v", ErrBackend, redactURLString(targetURL), err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 207 && resp.StatusCode != 200 {
		return nil, statusErr("PROPFIND", targetURL, resp.StatusCode)
	}

	// 直接流式送入 xml.NewDecoder（不整包 io.ReadAll + string 拷贝），同时施加 64 MiB 响应上限
	lr := &countingLimitReader{r: newWatchdogReader(resp.Body, feed, nil), limit: maxPropfindBytes}
	entries, err := b.parseMultistatus(lr, resp.Request.URL)
	if lr.exceeded {
		return nil, fmt.Errorf("%w: PROPFIND 响应体超过上限（%d MiB）", ErrBackend, maxPropfindBytes>>20)
	}
	return entries, err
}

// parseMultistatus 流式解析 PROPFIND 多状态响应。
//
// 条目筛选对照 webdav_backend.py:86-123；「跳过自身」的判定是**有意的修正**：
// Python 用「解码后的 href 以 quote(请求路径) 结尾」判断（quote/unquote 域
// 不一致，且对根请求 endswith("/") 恒假），真实 Nextcloud 会把请求路径本身
// 放进 multistatus —— 于是中文路径下列出自己、根下列出根。Go 端改为比较
// 解码后的完整路径相等，两种情形都正确，且不会误伤子目录（服务器 href 是
// 完整链，仅自身会整段相等）。
func (b *WebDAV) parseMultistatus(r io.Reader, self *url.URL) ([]Entry, error) {
	// 自身 href 的归一化形态：解码路径 + 去尾斜杠。self 是实际请求的 URL，
	// 服务器回显的自身条目 href 与它等价（可能带尾斜杠、全 URL 或纯路径）。
	selfPath := strings.TrimSuffix(self.Path, "/")

	dec := xml.NewDecoder(r)
	out := make([]Entry, 0)
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: PROPFIND 响应不是合法 XML: %v", ErrBackend, err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "response" {
			continue
		}

		var respItem davResponse
		if err := dec.DecodeElement(&respItem, &se); err != nil {
			return nil, fmt.Errorf("%w: PROPFIND 响应解析 <response> 失败: %v", ErrBackend, err)
		}
		if strings.TrimSpace(respItem.Href) == "" {
			continue
		}

		// href 可能是完整 URL、绝对路径或相对路径；取解码后的路径做归一化
		href := strings.TrimSpace(respItem.Href)
		hrefPath := href
		if u, perr := url.Parse(href); perr == nil && u.Path != "" {
			hrefPath = u.Path
		}
		hrefPath = strings.TrimSuffix(hrefPath, "/")

		// 跳过自身条目（多状态响应第一项通常是请求路径本身）
		if hrefPath == selfPath {
			continue
		}

		// 取最后一段作为名称（Python 同：rstrip("/").rsplit("/",1)[-1]）并过滤 ".", "..", 分隔符等非法名
		name := hrefPath
		if i := strings.LastIndex(name, "/"); i >= 0 {
			name = name[i+1:]
		}
		if !isSafeListingName(name) {
			continue
		}

		isDir := respItem.Propstat.Prop.ResourceType.Collection != nil
		var size int64
		if txt := strings.TrimSpace(respItem.Propstat.Prop.ContentLength); txt != "" {
			// Python 端 int() 解析失败会抛异常让上层崩；Go 端按 0 容错。
			// 服务器不回 getcontentlength 时 size=0 是正常形态。
			if n, perr := strconv.ParseInt(txt, 10, 64); perr == nil {
				size = n
			}
		}
		out = append(out, Entry{Name: name, IsDir: isDir, Size: size})
	}
	return out, nil
}

// GetSize 用 HEAD 取文件大小。
//
// 对照 webdav_backend.py:125-132。状态码 ≥400 一律 ErrBackend（Python 是
// ConnectionError）—— 注意**不存在 ≠ ErrNotFound**：HEAD 的 404 无法与
// 其它失败区分语义（Python 同样把 404 归 ConnectionError），且上层对
// 不存在的判定走 Exists。
func (b *WebDAV) GetSize(ctx context.Context, path string) (int64, error) {
	targetURL, err := b.remoteURLChecked(path, true)
	if err != nil {
		return 0, err
	}
	req, err := b.newRequest(ctx, http.MethodHead, targetURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%w: HEAD %s 失败: %v", ErrBackend, redactURLString(targetURL), err)
	}
	resp.Body.Close()

	if resp.StatusCode >= 400 {
		return 0, statusErr("HEAD", targetURL, resp.StatusCode)
	}
	// Content-Length 缺失/非数字 → 0（Python int(cl) if cl else 0）
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		if n, perr := strconv.ParseInt(cl, 10, 64); perr == nil {
			return n, nil
		}
	}
	return 0, nil
}

// Head 与 GetSize 同义（断点续传基准）。对照 webdav_backend.py:216-218。
func (b *WebDAV) Head(ctx context.Context, path string) (int64, error) {
	return b.GetSize(ctx, path)
}

// DownloadRange 用 GET Range 取密文段。
//
// 状态码分支逐字对照 webdav_backend.py:134-159：
//   - 404        → ErrNotFound（与网络故障区分，供上层回真 404）
//   - 206        → 原样返回响应体
//   - 200        → 服务器不支持 Range、返回整文件：本地切出 [start, end]，
//     长度不足必须报错 —— 否则调用方按请求偏移取密文会**错位解密**
//     （症状是「下载成功但解密出乱码」）。
func (b *WebDAV) DownloadRange(ctx context.Context, path string, start, end int64) ([]byte, error) {
	if start < 0 || end < start {
		return nil, fmt.Errorf("%w: [%d, %d]", ErrRange, start, end)
	}
	targetURL, err := b.remoteURLChecked(path, false)
	if err != nil {
		return nil, err
	}
	reqCtx, feed, stop := newIdleWatchdog(ctx, idleIOTimeout)
	defer stop()

	req, err := b.newRequest(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: GET Range %s 失败: %v", ErrBackend, redactURLString(targetURL), err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotFound:
		return nil, fmt.Errorf("%w: %s", ErrNotFound, path)
	case http.StatusPartialContent:
		data, err := io.ReadAll(newWatchdogReader(resp.Body, feed, nil))
		if err != nil {
			return nil, fmt.Errorf("%w: 读取 %s 响应失败: %v", ErrBackend, path, err)
		}
		return data, nil
	case http.StatusOK:
		if end == math.MaxInt64 {
			return nil, fmt.Errorf("%w: 200 回退结束偏移溢出: %d", ErrRange, end)
		}
		// **性能修正（对照 Python 的有意差异）**：Python 端 r.content 会把
		// 不支持 Range 的服务器整文件（可达 GB 级）全部载入内存，只为切出
		// 一段。Go 端只读到 end+1 字节即止 —— 结果语义完全一致
		// （长度不足照样报错），内存占用从 O(文件) 降到 O(请求段)。
		need := end + 1
		data, err := io.ReadAll(newWatchdogReader(io.LimitReader(resp.Body, need), feed, nil))
		if err != nil {
			return nil, fmt.Errorf("%w: 读取 %s 响应失败: %v", ErrBackend, path, err)
		}
		if int64(len(data)) != need {
			// 从偏移 0 起读且服务端明确完整返回了短文件（定长或分块传输完整收尾，
			// 如 51B 空 .cpenc 容器读 0..63 文件头）时视为正常全量返回，拒绝 HTTP/1.0 未知长度截断流
			complete := (resp.ContentLength >= 0 && int64(len(data)) == resp.ContentLength) ||
				(resp.ContentLength < 0 && len(resp.TransferEncoding) > 0)
			if start == 0 && len(data) > 0 && complete {
				return data, nil
			}
			return nil, fmt.Errorf("%w: %s 的 200 整文件回退切片不足：需 %d 字节，实际 %d 字节",
				ErrBackend, path, need, len(data))
		}
		// len(data) == end+1 时 data[start:] 恰长 end-start+1
		return data[start:], nil
	default:
		return nil, statusErr("GET", targetURL, resp.StatusCode)
	}
}

// UploadChunked 分块 PUT 上传本地文件，支持断点续传。
//
// 对照 webdav_backend.py:161-214。续传语义：先 HEAD 远端已有大小，从该偏移
// 开始分块 PUT，每块带 `Content-Range: bytes pos-end/total`。**续传依赖
// 服务器支持 Content-Range 分块 PUT**（WebDAV 扩展，非 RFC 4918 核心）——
// 不支持的服务器会整块替换，Python 端同样不探测，这是两端共同的协议前提。
//
// **有意的行为差异（与 Local 端同一修正）**：Python 在「远端已与本地等长」
// 时一个进度都不 yield，进度条停在 99%；Go 端保证末值恒为 1.0。
func (b *WebDAV) UploadChunked(
	ctx context.Context, local, remote string, chunk int, onProgress func(float64),
) error {
	emit := func(v float64) {
		if onProgress != nil {
			onProgress(v)
		}
	}
	if chunk <= 0 {
		chunk = DefaultChunk
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	f, err := os.Open(local)
	if err != nil {
		return notFoundOrBackend(err, local)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("%w: 读取本地源文件 %s 失败: %v", ErrBackend, local, err)
	}
	if fi.IsDir() {
		return fmt.Errorf("%w: 本地源不是文件：%s", ErrNotFound, local)
	}
	total := fi.Size()
	url, err := b.remoteURLChecked(remote, false)
	if err != nil {
		return err
	}

	// 断点续传基准：远端已存在大小；HEAD 失败（含 404）或远端比源大 → 从头
	offset, err := b.Head(ctx, remote)
	if err != nil || offset > total {
		offset = 0
	}

	// 远端已完整：无需任何请求。Python 在这里一个进度都不发，上层任务
	// 永不结束（进度永远停在 99%）；Go 端直接报完成。
	if total > 0 && offset >= total {
		emit(1.0)
		return nil
	}

	if total == 0 {
		// 空文件：单次 PUT 空内容，无 Content-Range（空文件无从谈偏移）
		req, err := b.newRequest(ctx, http.MethodPut, url, nil)
		if err != nil {
			return err
		}
		resp, err := b.client.Do(req)
		if err != nil {
			return fmt.Errorf("%w: PUT 空文件失败: %v", ErrBackend, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 204 {
			return statusErr("PUT", url, resp.StatusCode)
		}
		emit(1.0)
		return nil
	}

	// 逐分块以 io.SectionReader 直接从文件流式 PUT（零大内存缓冲分配，避免高 chunk 设置下
	// 多并发上传占用数百 MB 堆内存）；同时显式设置 ContentLength 与 GetBody 兼容不支持
	// chunked 传输编码的 WebDAV 服务端及连接复用的透明重试。
	pos := offset
	for pos < total {
		if err := ctx.Err(); err != nil { // 每个分块边界检查取消
			return err
		}
		partLen := min64(int64(chunk), total-pos)
		end := pos + partLen - 1
		partStart := pos
		// 单次 PUT 挂接空闲喂狗看门狗 + 字节级流式进度上报：即使单文件 <=64/256MiB
		// 整块 PUT，界面进度条也会每 64KiB 实时平滑推进；块末尾由服务端返回 2xx 后统一落定，
		// 避免小分块或末块尚未确认就重复上报相同进度值。
		reqCtx, feed, stop := newIdleWatchdog(ctx, idleIOTimeout)
		var lastReported int64
		onBytes := func(sent int64) {
			if sent >= partLen || sent-lastReported < 64<<10 {
				return
			}
			lastReported = sent
			v := float64(partStart+sent) / float64(total)
			if v >= 0.99 {
				v = 0.99
			}
			emit(v)
		}
		bodyReader := newWatchdogReader(io.NewSectionReader(f, partStart, partLen), feed, onBytes)
		req, rerr := b.newRequest(reqCtx, http.MethodPut, url, bodyReader)
		if rerr != nil {
			stop()
			return rerr
		}
		req.ContentLength = partLen
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(newWatchdogReader(io.NewSectionReader(f, partStart, partLen), feed, onBytes)), nil
		}
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", pos, end, total))
		resp, perr := b.client.Do(req)
		stop()
		if perr != nil {
			return fmt.Errorf("%w: PUT 分块 [%d-%d] 失败: %v", ErrBackend, pos, end, perr)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 && resp.StatusCode != 201 &&
			resp.StatusCode != 204 && resp.StatusCode != 308 {
			return statusErr("PUT", url, resp.StatusCode)
		}
		pos += partLen
		emit(float64(pos) / float64(total))
	}
	return nil
}

// UploadRange 把本地文件的 [off, off+length) 上传成一个独立对象（Parted 分卷用）。
//
// 与 UploadChunked 同一套分块 PUT 与续传口径，只是把窗口从「整个文件」收成
// 「本卷」：Content-Range 的分母是本卷长度（服务器据此续传这一卷），
// 读源位置整体平移 off。重启后续传时只补这一卷缺的部分，前面的卷不动。
func (b *WebDAV) UploadRange(
	ctx context.Context, local, remote string, off, length int64, onProgress func(float64),
) error {
	if off < 0 || length < 0 {
		return fmt.Errorf("%w: 分卷窗口 [%d,+%d) 非法", ErrRange, off, length)
	}
	emit := func(v float64) {
		if onProgress != nil {
			onProgress(v)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if length == 0 {
		emit(1.0)
		return nil
	}

	src, err := os.Open(local)
	if err != nil {
		return notFoundOrBackend(err, local)
	}
	defer src.Close()

	info, err := src.Stat()
	if err != nil {
		return fmt.Errorf("%w: 读取本地源文件 %s 失败: %v", ErrBackend, local, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%w: 本地源不是文件：%s", ErrNotFound, local)
	}
	if off > info.Size() {
		return fmt.Errorf("%w: 分卷起点 %d 超出源文件 %d 字节", ErrRange, off, info.Size())
	}
	length = min64(length, info.Size()-off) // 末卷按源文件长度夹一次

	url, err := b.remoteURLChecked(remote, false)
	if err != nil {
		return err
	}
	// 续传基准：本卷目标已存在的字节数
	var pos int64
	if head, herr := b.Head(ctx, remote); herr == nil && head <= length {
		pos = head
	}
	if pos >= length {
		emit(1.0)
		return nil
	}

	// 与 UploadChunked 同样走 SectionReader 流式 PUT，且按本卷剩余长度精确夹取 want，
	// 防止越界读入下一卷字节。
	for pos < length {
		if err := ctx.Err(); err != nil {
			return err
		}
		want := min64(int64(DefaultChunk), length-pos)
		end := pos + want - 1
		partOff := off + pos
		partPos := pos
		reqCtx, feed, stop := newIdleWatchdog(ctx, idleIOTimeout)
		var lastReported int64
		onBytes := func(sent int64) {
			if sent >= want || sent-lastReported < 64<<10 {
				return
			}
			lastReported = sent
			v := float64(partPos+sent) / float64(length)
			if v >= 0.99 {
				v = 0.99
			}
			emit(v)
		}
		req, rerr2 := b.newRequest(reqCtx, http.MethodPut, url,
			newWatchdogReader(io.NewSectionReader(src, partOff, want), feed, onBytes))
		if rerr2 != nil {
			stop()
			return rerr2
		}
		req.ContentLength = want
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(newWatchdogReader(io.NewSectionReader(src, partOff, want), feed, onBytes)), nil
		}
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", pos, end, length))
		resp, perr := b.client.Do(req)
		stop()
		if perr != nil {
			return fmt.Errorf("%w: PUT 分卷 [%d-%d] 失败: %v", ErrBackend, pos, end, perr)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 && resp.StatusCode != 201 &&
			resp.StatusCode != 204 && resp.StatusCode != 308 {
			return statusErr("PUT", url, resp.StatusCode)
		}
		pos += want
		emit(float64(pos) / float64(length))
	}
	return nil
}

// Mkdir 用 MKCOL 建目录。对照 webdav_backend.py:220-225。
// 405 = 已存在（幂等成功）：同步任务会重复 Mkdir，报错会让整批失败。
func (b *WebDAV) Mkdir(ctx context.Context, path string) error {
	url, err := b.remoteURLChecked(path, true)
	if err != nil {
		return err
	}
	req, err := b.newRequest(ctx, "MKCOL", url, nil)
	if err != nil {
		return err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: MKCOL %s 失败: %v", ErrBackend, redactURLString(url), err)
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case 200, 201, 405:
		return nil
	default:
		return statusErr("MKCOL", url, resp.StatusCode)
	}
}

// Rename 用 MOVE 重命名/移动。对照 webdav_backend.py:227-234。
// Destination 必须是与请求同源的完整 URL；Overwrite: T 允许覆盖已存在目标。
// 与 Local.resolveNonRoot 对齐：拒绝根目录与 ".." 越界路径。
func (b *WebDAV) Rename(ctx context.Context, old, new string) error {
	src, err := b.remoteURLChecked(old, false)
	if err != nil {
		return err
	}
	dst, err := b.remoteURLChecked(new, false)
	if err != nil {
		return err
	}
	req, err := b.newRequest(ctx, "MOVE", src, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Destination", dst)
	req.Header.Set("Overwrite", "T")

	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: MOVE %s 失败: %v", ErrBackend, redactURLString(src), err)
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case 200, 201, 204:
		return nil
	default:
		return statusErr("MOVE", src, resp.StatusCode)
	}
}

// Delete 用 DELETE 删除文件或目录。对照 webdav_backend.py:236-241。
// 404 = 已不存在（幂等成功）；禁止删除根目录本身或越界路径。
func (b *WebDAV) Delete(ctx context.Context, path string) error {
	url, err := b.remoteURLChecked(path, false)
	if err != nil {
		return err
	}
	req, err := b.newRequest(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: DELETE %s 失败: %v", ErrBackend, redactURLString(url), err)
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case 200, 204, 404:
		return nil
	default:
		return statusErr("DELETE", url, resp.StatusCode)
	}
}

// Exists 用 HEAD 判断存在性。
// 仅 404/410 视为「确实不存在」（返回 false, nil）；401/403/5xx 等鉴权或服务端故障
// 必须向上返回 ErrBackend，避免上层 downloadMarker 误报「无密库」或 Parted 删旧静默吞错。
func (b *WebDAV) Exists(ctx context.Context, path string) (bool, error) {
	url, err := b.remoteURLChecked(path, true)
	if err != nil {
		return false, err
	}
	req, err := b.newRequest(ctx, http.MethodHead, url, nil)
	if err != nil {
		return false, err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("%w: HEAD %s 失败: %v", ErrBackend, redactURLString(url), err)
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode < 400:
		return true, nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return false, nil
	default:
		return false, statusErr("HEAD", url, resp.StatusCode)
	}
}
