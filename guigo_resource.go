// Copyright 2026-2027 肖其顿 (XIAO QI DUN)
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package guigo

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// maxMemStreamSize 限制纯内存原生流快路径处理的单响应字节上限
const maxMemStreamSize = 16 << 20

// unixEpochTime 标记用于过滤零值或Unix纪元修改时间的基准时间
var unixEpochTime = time.Unix(0, 0)

// StreamWriter 允许http.Handler直接移交可寻址只读流，避免复制缓冲或溢出临时文件
type StreamWriter interface {
	ServeStream(status int, stream io.ReadSeekCloser) error
}

// FastResourceRequest 表示原生UI线程同步快路径接收的只读资源请求，仅在FastResourceHandler单次调用期间有效
// Header按名称大小写不敏感定向查询单条原生请求头，避免全量枚举；单元测试可直接构造并设置Headers模拟请求头
type FastResourceRequest struct {
	Method  string
	URL     string
	Headers http.Header
	native  fastResourceHeaders
}

// fileHandler 标识由宿主选项自动创建的静态文件处理器及底层只读文件系统
type fileHandler struct {
	http.Handler
	fsys fs.FS
}

// parsedOrigin 保存预解析后的宿主来源字段，用于零分配同源判定
type parsedOrigin struct {
	prefix string
	scheme string
	host   string
	port   string
	valid  bool
}

// ServeStream 将可寻址只读流直通提交给响应写入器，底层不支持直通时自动回退为标准写入并关闭流
// 入参: w HTTP响应写入器, status 响应状态码，零值默认200, stream 可寻址只读流，所有权移交给宿主关闭
// 返回: error 定位或传输错误
func ServeStream(w http.ResponseWriter, status int, stream io.ReadSeekCloser) error {
	if sw, ok := w.(StreamWriter); ok {
		return sw.ServeStream(status, stream)
	}
	if status == 0 {
		status = http.StatusOK
	}
	if !statusAllowsBody(status) {
		if stream != nil {
			_ = stream.Close()
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(status)
		return nil
	}
	if stream == nil {
		return errors.New("missing resource body")
	}
	defer stream.Close()
	size, err := stream.Seek(0, io.SeekEnd)
	if err == nil {
		_, err = stream.Seek(0, io.SeekStart)
	}
	if err != nil || size < 0 {
		if err == nil {
			err = errors.New("invalid resource stream")
		}
		return err
	}
	if w.Header().Get("Content-Length") == "" {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(status)
	_, err = io.Copy(w, stream)
	return err
}

// invokeFastResourceHandler 调用同步快路径资源处理器、释放原生请求头引用并隔离业务异常
// 入参: fn 快路径处理器, req 同步快路径资源请求
// 返回: *Resource 资源响应, bool 是否命中, error 处理器异常
func invokeFastResourceHandler(fn func(*FastResourceRequest) (*Resource, bool), req *FastResourceRequest) (res *Resource, hit bool, err error) {
	defer func() {
		req.close()
		if v := recover(); v != nil {
			err = fmt.Errorf("resource handler panic: %v", v)
		}
	}()
	res, hit = fn(req)
	return res, hit, nil
}

// isCallLocalURL 零分配判断同源地址是否直接命中/__guigo/call并提取可选id查询参数
// 入参: origin 预解析宿主来源, raw 同源地址
// 返回: bool 是否直接命中/__guigo/call, string 查询参数id
func isCallLocalURL(origin parsedOrigin, raw string) (bool, string) {
	if len(origin.prefix) == 0 || len(raw) <= len(origin.prefix) || raw[:len(origin.prefix)] != origin.prefix {
		return false, ""
	}
	rest := raw[len(origin.prefix):]
	if frag := strings.IndexByte(rest, '#'); frag >= 0 {
		rest = rest[:frag]
	}
	pathPart := rest
	query := ""
	if q := strings.IndexByte(rest, '?'); q >= 0 {
		pathPart = rest[:q]
		query = rest[q+1:]
	}
	if pathPart != "/__guigo/call" {
		return false, ""
	}
	if query == "" {
		return true, ""
	}
	for query != "" {
		part := query
		if amp := strings.IndexByte(query, '&'); amp >= 0 {
			part = query[:amp]
			query = query[amp+1:]
		} else {
			query = ""
		}
		if eq := strings.IndexByte(part, '='); eq >= 0 && part[:eq] == "id" {
			val := part[eq+1:]
			if strings.IndexAny(val, "%+") >= 0 {
				if unescaped, err := url.QueryUnescape(val); err == nil {
					return true, unescaped
				}
			}
			return true, val
		}
	}
	return true, ""
}

// resourcePartsInfo 统计多段只读切片的总长度、非空分片数量及唯一非空分片
// 入参: parts 多段字节切片
// 返回: int64 总字节数, int 非空分片数, []byte 首个非空分片
func resourcePartsInfo(parts [][]byte) (int64, int, []byte) {
	var total int64
	nonEmpty := 0
	var single []byte
	for _, part := range parts {
		if len(part) == 0 {
			continue
		}
		total += int64(len(part))
		nonEmpty++
		if nonEmpty == 1 {
			single = part
		}
	}
	return total, nonEmpty, single
}

// validHeaderKey 校验HTTP响应头键名不含非法空白、冒号或控制字符
// 入参: key 头键名
// 返回: bool 是否合法
func validHeaderKey(key string) bool {
	return key != "" && !strings.ContainsAny(key, " \t\r\n:\x00")
}

// validHeaderValue 校验HTTP响应头值不含换行或空字符
// 入参: value 头值
// 返回: bool 是否合法
func validHeaderValue(value string) bool {
	return !strings.ContainsAny(value, "\r\n\x00")
}

// headerHasValidKey 大小写不敏感判断响应头映射中是否包含指定键的合法值
// 入参: h 响应头映射, key 目标头键名
// 返回: bool 是否存在合法同名头值
func headerHasValidKey(h http.Header, key string) bool {
	if len(h) == 0 {
		return false
	}
	for k, values := range h {
		if !validHeaderKey(k) || !strings.EqualFold(k, key) {
			continue
		}
		for _, v := range values {
			if validHeaderValue(v) {
				return true
			}
		}
	}
	return false
}

// iterateRawHeaders 逐行解析扁平RawHeaders文本并回调合法键值对
// 入参: raw 原始头文本, fn 键值回调
func iterateRawHeaders(raw string, fn func(key, value string)) {
	for raw != "" {
		line := raw
		if idx := strings.IndexByte(raw, '\n'); idx >= 0 {
			line = raw[:idx]
			raw = raw[idx+1:]
		} else {
			raw = ""
		}
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		value := strings.TrimLeft(line[colon+1:], " \t")
		if validHeaderKey(key) && validHeaderValue(value) {
			fn(key, value)
		}
	}
}

// isReservedLocalURL 零分配判断同源地址路径是否命中宿主保留前缀/__guigo/
// 入参: origin 预解析宿主来源, raw 同源地址
// 返回: bool 是否属于保留前缀
func isReservedLocalURL(origin parsedOrigin, raw string) bool {
	if len(origin.prefix) > 0 && len(raw) >= len(origin.prefix) && raw[:len(origin.prefix)] == origin.prefix {
		rest := raw[len(origin.prefix):]
		if len(rest) == 0 || rest[0] != '/' {
			return false
		}
		if end := strings.IndexAny(rest, "?#"); end >= 0 {
			rest = rest[:end]
		}
		if strings.IndexByte(rest, '%') < 0 && !strings.Contains(rest, "/.") && !strings.Contains(rest, "//") {
			return rest == "/__guigo" || strings.HasPrefix(rest, "/__guigo/")
		}
		unescaped, err := url.PathUnescape(rest)
		if err != nil {
			return true
		}
		return isReservedPath(unescaped)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return true
	}
	return isReservedPath(u.Path)
}

// statusAllowsBody 判断HTTP状态码是否允许携带响应体
// 入参: status HTTP状态码
// 返回: bool 是否允许响应体
func statusAllowsBody(status int) bool {
	return !(status >= 100 && status <= 199 || status == http.StatusNoContent || status == http.StatusNotModified)
}

// tryServeFSStream 对无条件头且支持寻址的静态文件系统普通文件直接走直通流，避免经由缓冲复制或落盘
// 入参: sw 流式响应写入器, hw 标准响应写入器, r HTTP请求, fsys 只读文件系统
// 返回: bool 是否已由直通路径完成响应
func tryServeFSStream(sw StreamWriter, hw http.ResponseWriter, r *http.Request, fsys fs.FS) bool {
	if fsys == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	if r.Header.Get("Range") != "" || r.Header.Get("If-Range") != "" ||
		r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "" ||
		r.Header.Get("If-Modified-Since") != "" || r.Header.Get("If-Unmodified-Since") != "" {
		return false
	}
	upath := r.URL.Path
	if !strings.HasPrefix(upath, "/") {
		return false
	}
	cleaned := path.Clean(upath)
	name := strings.TrimPrefix(cleaned, "/")
	if name == "" {
		name = "index.html"
	} else if strings.HasSuffix(upath, "/") {
		name += "/index.html"
	}
	if !fs.ValidPath(name) {
		return false
	}
	file, err := fsys.Open(name)
	if err != nil {
		return false
	}
	info, err := file.Stat()
	if err != nil || info.IsDir() {
		_ = file.Close()
		return false
	}
	stream, ok := file.(io.ReadSeekCloser)
	if !ok {
		_ = file.Close()
		return false
	}
	header := hw.Header()
	var ctype string
	needType := false
	if _, hasType := header["Content-Type"]; !hasType {
		ctype = mime.TypeByExtension(filepath.Ext(name))
		if ctype == "" {
			var sniff [512]byte
			n, _ := io.ReadFull(stream, sniff[:])
			ctype = http.DetectContentType(sniff[:n])
			if _, seekErr := stream.Seek(0, io.SeekStart); seekErr != nil {
				_ = stream.Close()
				return false
			}
		}
		needType = true
	}
	var lastMod string
	if modTime := info.ModTime(); !modTime.IsZero() && !modTime.Equal(unixEpochTime) {
		lastMod = modTime.UTC().Format(http.TimeFormat)
	}
	prevLastMod, hadLastMod := header["Last-Modified"]
	prevRanges, hadRanges := header["Accept-Ranges"]
	prevLength, hadLength := header["Content-Length"]
	if needType {
		header.Set("Content-Type", ctype)
	}
	if lastMod != "" {
		header.Set("Last-Modified", lastMod)
	}
	header.Set("Accept-Ranges", "bytes")
	header.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	if err := sw.ServeStream(http.StatusOK, stream); err != nil {
		if needType {
			delete(header, "Content-Type")
		}
		if lastMod != "" {
			if hadLastMod {
				header["Last-Modified"] = prevLastMod
			} else {
				delete(header, "Last-Modified")
			}
		}
		if hadRanges {
			header["Accept-Ranges"] = prevRanges
		} else {
			delete(header, "Accept-Ranges")
		}
		if hadLength {
			header["Content-Length"] = prevLength
		} else {
			delete(header, "Content-Length")
		}
		return false
	}
	return true
}

// isReservedPath 判断请求路径是否命中宿主保留前缀/__guigo/
// 入参: raw 原始路径
// 返回: bool 是否属于保留前缀
func isReservedPath(raw string) bool {
	clean := path.Clean("/" + strings.TrimPrefix(raw, "/"))
	return clean == "/__guigo" || strings.HasPrefix(clean, "/__guigo/")
}

// normalizedPort 归一化常见协议的默认端口，便于精确比较同源地址
// 入参: scheme 协议名称, port 原始端口字符串
// 返回: string 归一化后的端口
func normalizedPort(scheme, port string) string {
	if port != "" {
		return port
	}
	if strings.EqualFold(scheme, "https") {
		return "443"
	}
	if strings.EqualFold(scheme, "http") {
		return "80"
	}
	return ""
}

// isHexByte 判断字节是否为合法十六进制字符
// 入参: c 待检字节
// 返回: bool 是否为十六进制字符
func isHexByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// validURLTail 校验URL路径、查询与片段部分不含控制字符且百分号转义合法
// 入参: tail URL尾部切片
// 返回: bool 是否合法
func validURLTail(tail string) bool {
	inQuery := false
	for i := 0; i < len(tail); i++ {
		c := tail[i]
		if c >= 0x20 && c < 0x7f && c != '%' && c != '?' && c != '#' {
			continue
		}
		if c < 0x20 || c == 0x7f {
			return false
		}
		if c == '?' {
			inQuery = true
		} else if c == '#' {
			inQuery = false
		} else if c == '%' && !inQuery {
			if i+2 >= len(tail) || !isHexByte(tail[i+1]) || !isHexByte(tail[i+2]) {
				return false
			}
			i += 2
		}
	}
	return true
}

// parseOriginSlow 在遇到含百分号编码主机名等罕见地址时回退标准库解析
// 入参: raw 原始地址
// 返回: parsedOrigin 解析结果
func parseOriginSlow(raw string) parsedOrigin {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.User != nil || u.Opaque != "" {
		return parsedOrigin{}
	}
	host := u.Hostname()
	if host == "" {
		return parsedOrigin{}
	}
	return parsedOrigin{
		scheme: u.Scheme,
		host:   host,
		port:   normalizedPort(u.Scheme, u.Port()),
		valid:  true,
	}
}

// parseOrigin 零分配解析标准协议与主机来源
// 入参: raw 原始地址
// 返回: parsedOrigin 解析结果
func parseOrigin(raw string) parsedOrigin {
	if len(raw) == 0 {
		return parsedOrigin{}
	}
	c0 := raw[0]
	if !(c0 >= 'a' && c0 <= 'z' || c0 >= 'A' && c0 <= 'Z') {
		return parsedOrigin{}
	}
	colon := -1
	for i := 1; i < len(raw); i++ {
		c := raw[i]
		if c == ':' {
			colon = i
			break
		}
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.') {
			return parsedOrigin{}
		}
	}
	if colon < 1 || colon+2 >= len(raw) || raw[colon+1] != '/' || raw[colon+2] != '/' {
		return parsedOrigin{}
	}
	scheme := raw[:colon]
	authStart := colon + 3
	authEnd := len(raw)
	hasPercent := false
	for i := authStart; i < len(raw); i++ {
		c := raw[i]
		if c == '/' || c == '?' || c == '#' {
			authEnd = i
			break
		}
		if c < 0x20 || c == 0x7f || c == '@' || c == ' ' || c == '\\' {
			return parsedOrigin{}
		}
		if c == '%' {
			hasPercent = true
		}
	}
	if hasPercent {
		return parseOriginSlow(raw)
	}
	if authEnd < len(raw) && !validURLTail(raw[authEnd:]) {
		return parsedOrigin{}
	}
	authority := raw[authStart:authEnd]
	if len(authority) == 0 {
		return parsedOrigin{}
	}
	var host, port string
	if authority[0] == '[' {
		closeIdx := strings.IndexByte(authority, ']')
		if closeIdx <= 1 {
			return parsedOrigin{}
		}
		host = authority[1:closeIdx]
		rest := authority[closeIdx+1:]
		if len(rest) > 0 {
			if rest[0] != ':' {
				return parsedOrigin{}
			}
			port = rest[1:]
		}
	} else {
		portColon := strings.LastIndexByte(authority, ':')
		if portColon >= 0 {
			host = authority[:portColon]
			port = authority[portColon+1:]
		} else {
			host = authority
		}
		if len(host) == 0 || strings.IndexAny(host, ":[]") >= 0 {
			return parsedOrigin{}
		}
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return parsedOrigin{}
		}
	}
	return parsedOrigin{
		prefix: raw[:authEnd],
		scheme: scheme,
		host:   host,
		port:   normalizedPort(scheme, port),
		valid:  true,
	}
}

// externalURL 限制外部浏览器可接受的地址，过滤空白、引号及控制字符
// 入参: raw 外部地址
// 返回: bool 是否允许打开
func externalURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n\x00\"'<>`") {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Hostname() == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")
}

// resourceAddress 将资源路径限制在指定宿主来源
// 入参: origin 宿主来源, path 资源路径
// 返回: string 宿主资源地址
func resourceAddress(origin, path string) string {
	base, err := url.Parse(origin)
	if err != nil || base.Scheme == "" || base.Host == "" || base.User != nil {
		return ""
	}
	u, err := url.Parse(path)
	if err != nil {
		return origin + "/"
	}
	u.Scheme = base.Scheme
	u.Host = base.Host
	u.User = nil
	u.Opaque = ""
	if !strings.HasPrefix(u.Path, "/") {
		u.Path = "/" + u.Path
	}
	return u.String()
}

// match 判断目标地址是否与预解析来源同源，支持零分配前缀快路径与大小写端口归一化
// 入参: raw 待比较地址
// 返回: bool 是否同源
func (o parsedOrigin) match(raw string) bool {
	if !o.valid {
		return false
	}
	if len(o.prefix) > 0 && len(raw) >= len(o.prefix) && raw[:len(o.prefix)] == o.prefix {
		if len(raw) == len(o.prefix) {
			return true
		}
		next := raw[len(o.prefix)]
		if next == '/' || next == '?' || next == '#' {
			return validURLTail(raw[len(o.prefix):])
		}
	}
	target := parseOrigin(raw)
	if !target.valid {
		return false
	}
	return target.port == o.port && strings.EqualFold(target.scheme, o.scheme) && strings.EqualFold(target.host, o.host)
}

// Header 按名称大小写不敏感定向查询单条请求头，未命中或请求已结束时返回空字符串
// 入参: name 请求头名称
// 返回: string 请求头值
func (r *FastResourceRequest) Header(name string) string {
	if r == nil || name == "" || strings.IndexByte(name, 0) >= 0 {
		return ""
	}
	if r.native.active() {
		return r.native.header(name)
	}
	if len(r.Headers) == 0 {
		return ""
	}
	if value := r.Headers.Get(name); value != "" {
		return value
	}
	for key, values := range r.Headers {
		if len(values) > 0 && strings.EqualFold(key, name) {
			return values[0]
		}
	}
	return ""
}

// close 释放同步快路径请求持有的原生请求头句柄，防止回调外误用失效指针
func (r *FastResourceRequest) close() {
	if r != nil {
		r.native.close()
	}
}
