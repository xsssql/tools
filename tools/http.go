package tools

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/net/http2"
)

// http请求 全局资源池
var (
	transportPool sync.Map // key: proxy|ignoreCert
	clientPool    sync.Map // key: transportKey|timeout
)

// DNS Cache Resolver
var defaultResolver = &net.Resolver{
	PreferGo: true,
}

// HttpRequest 定义请求参数
type HttpRequest struct {
	URL              string `json:"url" yaml:"url"`                           // 请求的URL
	Method           string `json:"method" yaml:"method"`                     // GET/POST/PUT...
	PostData         []byte `json:"postData" yaml:"postData"`                 // POST数据，GET时填nil或[]byte("")
	Cookie           string `json:"cookie" yaml:"cookie"`                     // 请求Cookie
	Headers          string `json:"headers" yaml:"headers"`                   // 多行协议头
	AllowRedirects   bool   `json:"allowRedirects" yaml:"allowRedirects"`     // 是否允许重定向
	Proxy            string `json:"proxy" yaml:"proxy"`                       // 代理地址
	Timeout          int    `json:"timeout" yaml:"timeout"`                   // 超时秒数
	MaxResponseSize  int64  `json:"maxResponseSize" yaml:"maxResponseSize"`   // 最大返回数据长度，0表示默认200MB
	IgnoreCertErrors bool   `json:"ignoreCertErrors" yaml:"ignoreCertErrors"` // 是否忽略自签证书错误
}

// HttpResponse 封装返回的内容
type HttpResponse struct {
	StatusCode int                 `json:"statusCode" yaml:"statusCode"`           // 状态码 200、302、301
	Proto      string              `json:"proto" yaml:"proto"`                     // 协议版本，如 HTTP/1.1
	Status     string              `json:"status" yaml:"status"`                   // 状态文本，如 "200 OK" 或 "302 Found"
	Headers    map[string][]string `json:"headers" yaml:"headers"`                 // 原始响应头
	HeadersMap map[string]string   `json:"headersMap" yaml:"headersMap"`           // 原始响应头 快速获取返回协议头如HeadersMap["Set-Cookie"]
	Cookie     string              `json:"cookie" yaml:"cookie"`                   // 返回的响应协议头
	StatusLine string              `json:"statusLine" yaml:"statusLine"`           // 返回的第一行数据 HTTP/1.1 200 OK
	RawHeaders string              `json:"rawHeaders" yaml:"rawHeaders"`           // 格式化的头部文本
	Body       []byte              `json:"body" yaml:"body"`                       // 响应体
	CostTime   int64               `json:"requestDuration" yaml:"requestDuration"` // 请求总耗时，单位为毫秒 (ms)
}

// Transport Key
func transportKey(proxy string, ignoreCert bool) string {
	return proxy + "|" + strconv.FormatBool(ignoreCert)
}

// 获取 Transport
func getTransport(proxyGo string, ignoreCertErrors bool) (*http.Transport, error) {
	key := transportKey(proxyGo, ignoreCertErrors)

	if v, ok := transportPool.Load(key); ok {
		return v.(*http.Transport), nil
	}

	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Resolver:  defaultResolver,
	}

	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          1000,
		MaxIdleConnsPerHost:   100,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: ignoreCertErrors,
		},
	}

	if proxyGo != "" {
		proxyURL, err := url.Parse(proxyGo)
		if err != nil {
			return nil, err
		}
		tr.Proxy = http.ProxyURL(proxyURL)
	}

	if err := http2.ConfigureTransport(tr); err != nil {
		return nil, err
	}

	actual, _ := transportPool.LoadOrStore(key, tr)
	return actual.(*http.Transport), nil
}

// http.Client 池
func getClient(tr *http.Transport, timeout int, allowRedirects bool) *http.Client {
	key := fmt.Sprintf("%p|%d|%v", tr, timeout, allowRedirects)

	if v, ok := clientPool.Load(key); ok {
		return v.(*http.Client)
	}

	client := &http.Client{
		Transport: tr,
		Timeout:   time.Duration(timeout) * time.Second,
	}

	if !allowRedirects {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}

	actual, _ := clientPool.LoadOrStore(key, client)
	return actual.(*http.Client)
}

// newEmptyResponse 创建一个空的响应结构体
func newEmptyResponse() *HttpResponse {
	return &HttpResponse{
		StatusCode: 0,
		Proto:      "",
		Status:     "",
		Headers:    make(map[string][]string),
		StatusLine: "",
		RawHeaders: "",
		Body:       []byte{},
	}
}

// HttpUrl HTTP请求网页函数，支持HTTP2/HTTP1.1，下载文件默认最大支持200M
//
// 参数:
//
//	urlStr          请求的URL地址
//	method          请求模式，如 GET、POST、PUT 等
//	postData        请求的POST数据，如果为空或GET请求填写 []byte("")
//	cookieGo        请求的Cookie，优先级高于请求协议头里面的Cookie 如 _ga_0XM0LYXGC8=GS2.1.s1755523341$o1$g1
//	headersTextGo   请求的协议头，多行请使用换行隔开
//	allowRedirects  是否重定向，重定向填写 true
//	proxyGo         代理地址，如 http://127.0.0.1:8080 或 socks5://127.0.0.1:8080
//	timeout         最大超时时间（秒）
//	MaxResponseSize 下载最大返回包长度，如果填写 0，则最大返回长度为 200MB
//	ignoreCertErrors 是否忽略证书错误 true=忽略 false=不忽略
//
// 返回:
//
//	error           请求错误，nil 表示请求成功
//	*HttpResponse   响应结构体，始终返回有效对象
func HttpUrl(
	urlStr string,
	method string,
	postData []byte,
	cookieGo string,
	headersTextGo string,
	allowRedirects bool,
	proxyGo string,
	timeout int,
	MaxResponseSize int64,
	ignoreCertErrors bool,
) (error, *HttpResponse) {

	// 在函数最开始记录启动时间
	startTime := time.Now()

	respObj := &HttpResponse{
		Headers: make(http.Header),
		Body:    []byte{},
	}

	//  定义一个辅助闭包函数，在返回前统一计算并注入耗时
	// 这样不用在每一个 return 语句里手动写一堆重复的计算代码
	setCostTime := func() {
		respObj.CostTime = time.Since(startTime).Milliseconds()
	}

	if MaxResponseSize <= 0 {
		MaxResponseSize = 200 * 1024 * 1024
	}
	if postData == nil {
		postData = []byte{}
	}

	tr, err := getTransport(proxyGo, ignoreCertErrors)
	if err != nil {
		setCostTime() //  出错返回前记录耗时
		return err, respObj
	}

	client := getClient(tr, timeout, allowRedirects)

	req, err := http.NewRequest(method, urlStr, bytes.NewReader(postData))
	if err != nil {
		setCostTime() //  出错返回前记录耗时
		return err, respObj
	}

	headers, headerCookie := parseHeaders(headersTextGo)
	for k, v := range headers {
		for _, vv := range v {
			// ★ Host 是 Go net/http 的特例：req.Header 里的 "Host" 键在发送请求时
			//   会被【直接忽略】（wire 上的 Host 头由 req.Host 字段或 URL host 决定）。
			//   因此必须在这里拦截，把它写入 req.Host 才能真正覆盖 Host 请求头。
			//   典型场景：OpenAPI 网关按 Host 路由（如 openapi.easyops-only.com），
			//   实际连接的是内网 IP，不带该 Host 头网关直接返回 502。
			if strings.EqualFold(k, "Host") {
				req.Host = vv // 取第一个值
				continue      // 不再放进 Header map（放进去也不会发送，且会污染响应头处理）
			}
			req.Header.Add(k, vv)
		}
	}

	cookieMap := mergeCookiesToMap(headerCookie, cookieGo)

	for name, value := range cookieMap {
		req.AddCookie(&http.Cookie{
			Name:  name,
			Value: value,
		})
	}

	resp, err := client.Do(req)
	if err != nil {
		setCostTime() //  出错返回前记录耗时
		return err, respObj
	}
	defer resp.Body.Close()

	// 限制响应大小
	limit := &io.LimitedReader{R: resp.Body, N: MaxResponseSize + 1}
	body, err := io.ReadAll(limit)
	if err != nil && !errors.Is(err, io.EOF) {
		// 读取失败，返回部分响应信息
		respObj.StatusCode = resp.StatusCode
		respObj.Status = resp.Status
		respObj.Proto = resp.Proto
		respObj.HeadersMap, respObj.Cookie = buildHeadersMap(resp.Header) // 新增
		respObj.Headers = resp.Header
		respObj.Body = body
		respObj.StatusLine = fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status)
		respObj.RawHeaders = formatHeaders(resp.Header)
		setCostTime() //  出错返回前记录耗时
		return fmt.Errorf("error: reading body: %s", err), respObj
	}

	if limit.N <= 0 {
		// 超过大小限制
		body = body[:MaxResponseSize]
		respObj.StatusCode = resp.StatusCode
		respObj.Status = resp.Status
		respObj.Proto = resp.Proto
		respObj.HeadersMap, respObj.Cookie = buildHeadersMap(resp.Header) // 新增
		respObj.Headers = resp.Header
		respObj.Body = body
		respObj.StatusLine = fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status)
		respObj.RawHeaders = formatHeaders(resp.Header)
		setCostTime() //  出错返回前记录耗时
		return fmt.Errorf("error: response exceeds max size"), respObj
	}

	// ========================================================================
	// 修复：自动解压缩并清理Content-Encoding响应头
	// ========================================================================
	encoding := resp.Header.Get("Content-Encoding")
	var decompressErr error

	switch encoding {
	case "gzip":
		r, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			decompressErr = fmt.Errorf("gzip reader: %s", err)
		} else {
			defer r.Close()
			body, err = io.ReadAll(r)
			if err != nil {
				decompressErr = fmt.Errorf("gzip read: %s", err)
				body = []byte{} // 解压失败，清空body
			} else {
				// 解压成功，删除Content-Encoding头
				resp.Header.Del("Content-Encoding")
			}
		}

	case "deflate":
		r, err := zlib.NewReader(bytes.NewReader(body))
		if err != nil {
			decompressErr = fmt.Errorf("deflate reader: %s", err)
		} else {
			defer r.Close()
			body, err = io.ReadAll(r)
			if err != nil {
				decompressErr = fmt.Errorf("deflate read: %s", err)
				body = []byte{}
			} else {
				// 解压成功，删除Content-Encoding头
				resp.Header.Del("Content-Encoding")
			}
		}

	case "br":
		r := brotli.NewReader(bytes.NewReader(body))
		body, err = io.ReadAll(r)
		if err != nil {
			decompressErr = fmt.Errorf("brotli read: %s", err)
			body = []byte{}
		} else {
			// 解压成功，删除Content-Encoding头
			resp.Header.Del("Content-Encoding")
		}

	case "zstd":
		dec, err := zstd.NewReader(bytes.NewReader(body))
		if err != nil {
			decompressErr = fmt.Errorf("zstd reader: %s", err)
		} else {
			defer dec.Close()
			body, err = io.ReadAll(dec)
			if err != nil {
				decompressErr = fmt.Errorf("zstd read: %s", err)
				body = []byte{}
			} else {
				// 解压成功，删除Content-Encoding头
				resp.Header.Del("Content-Encoding")
			}
		}
	}

	// 填充响应对象
	respObj.StatusCode = resp.StatusCode
	respObj.Status = resp.Status
	respObj.Proto = resp.Proto
	respObj.HeadersMap, respObj.Cookie = buildHeadersMap(resp.Header) // 新增
	respObj.Headers = resp.Header                                     // 这里已经是清理过Content-Encoding的头
	respObj.Body = body
	respObj.StatusLine = fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status)
	respObj.RawHeaders = formatHeaders(resp.Header) // 格式化后的头也不会包含Content-Encoding

	setCostTime() // 正常成功返回前，记录最终的总耗时
	// 如果解压失败，返回错误但仍返回响应对象
	if decompressErr != nil {
		return fmt.Errorf("error: decompression failed: %s", decompressErr), respObj
	}

	return nil, respObj
}

// buildHeadersMap 构建快速访问的响应头Map
// Set-Cookie 特殊处理：只保留有效的 key=value 对，合并为分号分隔
// 其他多值头部：合并为逗号分隔
func buildHeadersMap(headers http.Header) (map[string]string, string) {
	m := make(map[string]string)

	for k, vals := range headers {
		if strings.EqualFold(k, "Set-Cookie") {
			// Set-Cookie 特殊处理
			var validPairs []string
			for _, line := range vals {
				// Set-Cookie 每行格式: name=value; Path=/; HttpOnly; ...
				// 只取第一个分号前的 name=value 部分
				parts := strings.SplitN(line, ";", 2)
				pair := strings.TrimSpace(parts[0])
				// 必须包含 = 且 = 两侧都有内容
				eqIdx := strings.Index(pair, "=")
				if eqIdx <= 0 || eqIdx == len(pair)-1 {
					continue // 丢弃：没有等号、key为空、value为空
				}
				validPairs = append(validPairs, pair)
			}
			if len(validPairs) > 0 {
				m["Set-Cookie"] = strings.Join(validPairs, "; ")
			}
		} else {
			// 其他头部：多值逗号合并
			m[k] = strings.Join(vals, ", ")
		}
	}

	cookie := m["Set-Cookie"]
	return m, cookie
}

// normalizeCookieInput 去除cookieGo里面的cookie: 关键字
func normalizeCookieInput(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(s), "cookie:") {
		s = strings.TrimSpace(s[len("cookie:"):])
	}
	return s
}

// mergeCookiesToMap 将协议头里面已经有的Cookie和cookieGo 想通的进行合并,cookieGo 优先级最高
func mergeCookiesToMap(headerCookie, cookieGo string) map[string]string {
	m := make(map[string]string)

	parse := func(s string) {
		s = normalizeCookieInput(s)
		if s == "" {
			return
		}
		for _, p := range strings.Split(s, ";") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			kv := strings.SplitN(p, "=", 2)
			if len(kv) != 2 {
				continue
			}

			name := strings.TrimSpace(kv[0])
			value := strings.TrimSpace(kv[1])

			if name == "" {
				continue
			}

			m[name] = sanitizeCookieValue(value)
		}
	}

	parse(headerCookie)
	parse(cookieGo)

	return m
}

// sanitizeCookieValue 清洗Cookie值，移除控制字符
func sanitizeCookieValue(s string) string {
	var b strings.Builder
	for _, r := range s {
		// RFC + net/http 要求：不能有控制字符
		if r < 32 || r == 127 {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// parseHeaders Header 解析
func parseHeaders(text string) (http.Header, string) {
	h := make(http.Header)
	var cookie string

	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := scanner.Text()
		kv := strings.SplitN(line, ":", 2)
		if len(kv) != 2 {
			continue
		}
		key := strings.TrimSpace(kv[0])
		val := strings.TrimSpace(kv[1])

		if strings.EqualFold(key, "Cookie") {
			cookie = val
			continue
		}
		h.Add(key, val)
	}
	return h, cookie
}

// formatHeaders 格式化响应头
func formatHeaders(headers map[string][]string) string {
	rawHeaders := ""
	for k, vals := range headers {
		for _, v := range vals {
			rawHeaders += fmt.Sprintf("%s: %s\r\n", k, v)
		}
	}
	return rawHeaders
}

// HttpUrlStruct HTTP请求网络 使用结构体请求
func HttpUrlStruct(req *HttpRequest) (error, *HttpResponse) {
	if req == nil {
		return fmt.Errorf("error: req is nil"), newEmptyResponse()
	}

	// 对结构体参数做默认值处理
	if req.PostData == nil {
		req.PostData = []byte("")
	}
	if req.Headers == "" {
		req.Headers = ""
	}
	if req.Timeout <= 0 {
		req.Timeout = 30 // 默认超时30秒
	}
	if req.MaxResponseSize < 1 {
		req.MaxResponseSize = 200 * 1024 * 1024
	}

	// 直接调用原来的 HttpUrl 函数
	return HttpUrl(
		req.URL,
		req.Method,
		req.PostData,
		req.Cookie,
		req.Headers,
		req.AllowRedirects,
		req.Proxy,
		req.Timeout,
		req.MaxResponseSize,
		req.IgnoreCertErrors,
	)
}

// mergeCookies 旧版合并Cookie函数（保留兼容性）
func mergeCookies(headerCookie, cookieGo string) string {
	m := mergeCookiesToMap(headerCookie, cookieGo)

	var parts []string
	for name, value := range m {
		parts = append(parts, name+"="+value)
	}

	return strings.Join(parts, "; ")
}

// HttpUrlOld 旧版HTTP请求函数（保留作为参考）
func HttpUrlOld(
	urlStr string,
	method string,
	postData []byte,
	cookieGo string,
	headersTextGo string,
	allowRedirects bool,
	proxyGo string,
	timeout int,
	MaxResponseSize int64,
	ignoreCertErrors bool,
) (error, *HttpResponse) {
	// 初始化响应结构体，确保始终返回有效对象
	response := &HttpResponse{
		StatusCode: 0,
		Proto:      "",
		Status:     "",
		Headers:    make(http.Header),
		StatusLine: "",
		RawHeaders: "",
		Body:       []byte{},
	}

	// 设置最大返回包长度
	if MaxResponseSize < 1 {
		MaxResponseSize = 200 * 1024 * 1024
	}

	if postData == nil {
		postData = []byte("")
	}

	// 创建HTTP客户端
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: ignoreCertErrors},
	}
	if proxyGo != "" {
		proxyUrl, err := url.Parse(proxyGo)
		if err != nil {
			return fmt.Errorf("error: parsing proxy URL: %s", err), response
		}
		transport.Proxy = http.ProxyURL(proxyUrl)
	}

	// 启用HTTP/2支持
	if err := http2.ConfigureTransport(transport); err != nil {
		return fmt.Errorf("error: http2 configure: %s", err), response
	}

	client := &http.Client{
		Transport: transport,
		Timeout:   time.Duration(timeout) * time.Second,
	}

	// 创建请求
	req, err := http.NewRequest(method, urlStr, bytes.NewBuffer(postData))
	if err != nil {
		return fmt.Errorf("error: new request: %s", err), response
	}

	// 设置额外协议头
	scanner := bufio.NewScanner(strings.NewReader(headersTextGo))
	var headerCookie string
	for scanner.Scan() {
		line := scanner.Text()
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])

		if strings.EqualFold(key, "Cookie") {
			headerCookie = val
			continue
		}

		req.Header.Set(key, val)
	}

	// 合并并设置 Cookie
	mergedCookie := mergeCookies(headerCookie, cookieGo)
	if mergedCookie != "" {
		req.Header.Set("Cookie", mergedCookie)
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("error: parsing headers: %s", err), response
	}

	// 禁止重定向时，返回原始响应
	if !allowRedirects {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}

	// 发送请求
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("error: sending request: %s", err), response
	}
	defer resp.Body.Close()

	// 限制响应大小
	limitReader := &io.LimitedReader{R: resp.Body, N: MaxResponseSize + 1}
	body, err := io.ReadAll(limitReader)
	if err != nil && !errors.Is(err, io.EOF) {
		// 即使读取失败，也返回部分响应信息
		HeadersMap, CookieStr := buildHeadersMap(resp.Header) // 新增
		return fmt.Errorf("error: reading body: %s", err), &HttpResponse{
			StatusCode: resp.StatusCode,
			Proto:      resp.Proto,
			Status:     resp.Status,
			HeadersMap: HeadersMap,
			Cookie:     CookieStr,
			Headers:    resp.Header,
			StatusLine: fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status),
			RawHeaders: formatHeaders(resp.Header),
			Body:       body,
		}
	}
	if limitReader.N <= 0 {
		HeadersMap, CookieStr := buildHeadersMap(resp.Header) // 新增
		// 超过大小限制，但返回部分响应信息
		return fmt.Errorf("error: response exceeds max size"), &HttpResponse{
			StatusCode: resp.StatusCode,
			Proto:      resp.Proto,
			Status:     resp.Status,
			HeadersMap: HeadersMap,
			Cookie:     CookieStr,
			Headers:    resp.Header,
			StatusLine: fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status),
			RawHeaders: formatHeaders(resp.Header),
			Body:       body[:MaxResponseSize],
		}
	}

	// 解压缩（gzip/deflate/br/zstd）
	encoding := resp.Header.Get("Content-Encoding")
	HeadersMap, CookieStr := buildHeadersMap(resp.Header) // 新增
	switch encoding {
	case "gzip":
		r, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("error: gzip reader: %s", err), &HttpResponse{
				StatusCode: resp.StatusCode,
				Proto:      resp.Proto,
				Status:     resp.Status,
				HeadersMap: HeadersMap,
				Cookie:     CookieStr,
				Headers:    resp.Header,
				StatusLine: fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status),
				RawHeaders: formatHeaders(resp.Header),
				Body:       body,
			}
		}
		defer r.Close()
		body, err = io.ReadAll(r)
		if err != nil {

			return fmt.Errorf("error: gzip read: %s", err), &HttpResponse{
				StatusCode: resp.StatusCode,
				Proto:      resp.Proto,
				Status:     resp.Status,
				HeadersMap: HeadersMap,
				Cookie:     CookieStr,
				Headers:    resp.Header,
				StatusLine: fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status),
				RawHeaders: formatHeaders(resp.Header),
				Body:       []byte{},
			}
		}
	case "deflate":
		r, err := zlib.NewReader(bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("error: deflate reader: %s", err), &HttpResponse{
				StatusCode: resp.StatusCode,
				Proto:      resp.Proto,
				Status:     resp.Status,
				HeadersMap: HeadersMap,
				Cookie:     CookieStr,
				Headers:    resp.Header,
				StatusLine: fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status),
				RawHeaders: formatHeaders(resp.Header),
				Body:       body,
			}
		}
		defer r.Close()
		body, err = io.ReadAll(r)
		if err != nil {
			return fmt.Errorf("error: deflate read: %s", err), &HttpResponse{
				StatusCode: resp.StatusCode,
				Proto:      resp.Proto,
				Status:     resp.Status,
				HeadersMap: HeadersMap,
				Cookie:     CookieStr,
				Headers:    resp.Header,
				StatusLine: fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status),
				RawHeaders: formatHeaders(resp.Header),
				Body:       []byte{},
			}
		}
	case "br":
		r := brotli.NewReader(bytes.NewReader(body))
		body, err = io.ReadAll(r)
		if err != nil {
			return fmt.Errorf("error: brotli read: %s", err), &HttpResponse{
				StatusCode: resp.StatusCode,
				Proto:      resp.Proto,
				Status:     resp.Status,
				HeadersMap: HeadersMap,
				Cookie:     CookieStr,
				Headers:    resp.Header,
				StatusLine: fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status),
				RawHeaders: formatHeaders(resp.Header),
				Body:       []byte{},
			}
		}
	case "zstd":
		dec, err := zstd.NewReader(bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("error: zstd reader: %s", err), &HttpResponse{
				StatusCode: resp.StatusCode,
				Proto:      resp.Proto,
				Status:     resp.Status,
				HeadersMap: HeadersMap,
				Cookie:     CookieStr,
				Headers:    resp.Header,
				StatusLine: fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status),
				RawHeaders: formatHeaders(resp.Header),
				Body:       body,
			}
		}
		defer dec.Close()
		body, err = io.ReadAll(dec)
		if err != nil {
			return fmt.Errorf("error: zstd read: %s", err), &HttpResponse{
				StatusCode: resp.StatusCode,
				Proto:      resp.Proto,
				Status:     resp.Status,
				HeadersMap: HeadersMap,
				Cookie:     CookieStr,
				Headers:    resp.Header,
				StatusLine: fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status),
				RawHeaders: formatHeaders(resp.Header),
				Body:       []byte{},
			}
		}
	}

	// 构造 StatusLine
	statusLine := fmt.Sprintf("%s %s\r\n", resp.Proto, resp.Status)

	// 返回结构体
	return nil, &HttpResponse{
		StatusCode: resp.StatusCode,
		Proto:      resp.Proto,
		Status:     resp.Status,
		HeadersMap: HeadersMap,
		Cookie:     CookieStr,
		Headers:    resp.Header,
		StatusLine: statusLine,
		RawHeaders: formatHeaders(resp.Header),
		Body:       body,
	}
}

// ToHttpRequest 组装参数转换为结构体,返回 HttpRequest 结构体指针
func ToHttpRequest(
	urlStr string,
	method string,
	postData []byte,
	cookieGo string,
	headersTextGo string,
	allowRedirects bool,
	proxyGo string,
	timeout int,
	maxResponseSize int64,
	ignoreCertErrors bool,
) *HttpRequest {

	return &HttpRequest{
		URL:              urlStr,
		Method:           method,
		PostData:         postData,
		Cookie:           cookieGo,
		Headers:          headersTextGo,
		AllowRedirects:   allowRedirects,
		Proxy:            proxyGo,
		Timeout:          timeout,
		MaxResponseSize:  maxResponseSize,
		IgnoreCertErrors: ignoreCertErrors,
	}
}
