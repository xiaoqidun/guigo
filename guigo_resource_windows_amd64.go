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
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows资源请求流块尺寸、STA时间片预算、STA内联小请求体上限、默认纯内存流直出上限及分级缓冲池规格
const (
	requestBodyChunkSize     = 4 << 20
	requestCopyChunkSize     = 1 << 20
	requestBodySTATimeSlice  = 2 * time.Millisecond
	requestBodyPoolMaxBytes  = 16 << 20
	windowsMemStreamLimit    = 4 << 20
	inlineRequestBodyLimit   = 256 << 10
	memStreamTierSmallSize   = 256 << 10
	memStreamTierMediumSize  = 2 << 20
	memStreamTierLargeSize   = 8 << 20
	memStreamTierSmallItems  = 8
	memStreamTierMediumItems = 4
	memStreamTierLargeItems  = 2
	memStreamPoolMaxBytes    = 24 << 20
)

// 池化拷贝缓冲、有界请求预读缓冲池、分级内存流缓冲池、响应头编码缓冲、预缓存状态文本与协议头UTF16名称表
var (
	requestCopyPool = sync.Pool{
		New: func() any {
			b := make([]byte, requestCopyChunkSize)
			return &b
		},
	}
	requestBodyPool = newMemStreamBufferPool(
		requestBodyPoolMaxBytes,
		memStreamTierSpec{size: 256 << 10, maxItems: 8},
		memStreamTierSpec{size: 1 << 20, maxItems: 4},
		memStreamTierSpec{size: requestBodyChunkSize, maxItems: 4},
	)
	smallBodyPool = sync.Pool{
		New: func() any {
			b := make([]byte, inlineRequestBodyLimit)
			return &b
		},
	}
	memStreamPool = newMemStreamBufferPool(
		memStreamPoolMaxBytes,
		memStreamTierSpec{size: memStreamTierSmallSize, maxItems: memStreamTierSmallItems},
		memStreamTierSpec{size: memStreamTierMediumSize, maxItems: memStreamTierMediumItems},
		memStreamTierSpec{size: memStreamTierLargeSize, maxItems: memStreamTierLargeItems},
	)
	headerBufPool = sync.Pool{
		New: func() any {
			b := &bytes.Buffer{}
			b.Grow(512)
			return b
		},
	}
	wideEmpty                 = wide("")
	wideStatusTexts           [600]*uint16
	wideHeaderRange           = wide("Range")
	wideHeaderIfNoneMatch     = wide("If-None-Match")
	wideHeaderIfModifiedSince = wide("If-Modified-Since")
	wideHeaderOrigin          = wide("Origin")
	wideHeaderReferer         = wide("Referer")
	wideHeaderSecFetchMode    = wide("Sec-Fetch-Mode")
	wideHeaderSecFetchDest    = wide("Sec-Fetch-Dest")
	wideHeaderSecFetchSite    = wide("Sec-Fetch-Site")
	wideHeaderAccept          = wide("Accept")
	wideHeaderAcceptEncoding  = wide("Accept-Encoding")
	wideHeaderContentLength   = wide("Content-Length")
	wideHeaderUserAgent       = wide("User-Agent")
	wideHeaderToken           = wide("X-Guigo-Token")
	wideHeaderID              = wide("X-Guigo-Id")
	wideHeaderName            = wide("X-Guigo-Name")
	wideHeaderRaw             = wide("X-Guigo-Raw")
	wideHeaderFormat          = wide("X-Guigo-Format")
	wideHeaderLength          = wide("X-Guigo-Length")
	wideHeaderContentType     = wide("Content-Type")
)

// fastResourceHeaders 保存Windows同步快路径按需懒加载的原生请求与请求头COM接口
type fastResourceHeaders struct {
	request      *comObject
	headers      *comObject
	headersReady bool
}

// resourceRequest 保存异步资源请求、所属线程请求流及单请求取消状态
type resourceRequest struct {
	deferral  *comObject
	body      *requestBody
	cancel    context.CancelFunc
	delivered bool
}

// requestBodySlot 保存STA双缓冲预读的单个缓冲槽状态
type requestBodySlot struct {
	bufPtr *[]byte
	tier   int
	data   []byte
	pos    int
	err    error
	ready  bool
}

// requestBody 优先通过敏捷封送移交MTA后台直读，不可敏捷流采用4MiB双缓冲预读与非抢占式时间片STA派发
type requestBody struct {
	mu            sync.Mutex
	closed        atomic.Bool
	window        *nativeWindow
	mta           *mtaPool
	ctx           context.Context
	object        *comObject
	agile         bool
	agileRefs     atomic.Int32
	agileMu       sync.Mutex
	agileRef      *comObject
	marshalStream *comObject
	mtaStream     *comObject
	remaining     int64
	slots         [2]requestBodySlot
	readIdx       int
	inflight      bool
	eof           bool
	notify        chan struct{}
}

// pooledReader 使用1MiB池化缓冲批量预读大请求体，减少小片段多次切STA
type pooledReader struct {
	r      io.Reader
	bufPtr *[]byte
	buf    []byte
	pos    int
	end    int
}

// streamReader 在所属COM线程读取原生IStream
type streamReader struct {
	object *comObject
}

// resourceWriter 将响应延迟写入1MiB内存优先的共享存储，或通过ServeStream直通免落盘
type resourceWriter struct {
	ctx        context.Context
	method     string
	temporary  *temporaryDirectory
	mta        *mtaPool
	header     http.Header
	status     int
	noBody     bool
	spool      *responseSpool
	direct     io.ReadSeekCloser
	directSize int64
	err        error
}

// memStreamTierSpec 定义单个分级内存流缓冲档位的块尺寸与最大驻留条目数
type memStreamTierSpec struct {
	size     int
	maxItems int
}

// memStreamTier 保存单个尺寸档位的有界复用缓冲栈
type memStreamTier struct {
	mu       sync.Mutex
	size     int
	maxItems int
	bufs     []*[]byte
}

// memStreamBufferPool 提供按尺寸分级且带档位条目与总字节上限的内存流复用缓冲池
type memStreamBufferPool struct {
	tiers      []memStreamTier
	maxSize    int64
	maxBytes   int64
	totalBytes atomic.Int64
}

// init 预缓存标准HTTP状态码对应的UTF16只读文本指针表
func init() {
	for code := 200; code < len(wideStatusTexts); code++ {
		if text := http.StatusText(code); text != "" {
			wideStatusTexts[code] = wide(text)
		}
	}
}

// newMemStreamBufferPool 创建按尺寸升序分级的有界内存流复用缓冲池
// 入参: maxBytes 池允许保留的总字节上限, specs 按尺寸升序排列的各档位规格
// 返回: *memStreamBufferPool 分级缓冲池
func newMemStreamBufferPool(maxBytes int64, specs ...memStreamTierSpec) *memStreamBufferPool {
	tiers := make([]memStreamTier, len(specs))
	var maxSize int64
	for i, spec := range specs {
		tiers[i] = memStreamTier{
			size:     spec.size,
			maxItems: spec.maxItems,
			bufs:     make([]*[]byte, 0, spec.maxItems),
		}
		if int64(spec.size) > maxSize {
			maxSize = int64(spec.size)
		}
	}
	return &memStreamBufferPool{
		tiers:    tiers,
		maxSize:  maxSize,
		maxBytes: maxBytes,
	}
}

// wideStatusText 查表返回状态码对应的预缓存UTF16文本指针
// 入参: status 已规范化状态码
// 返回: *uint16 UTF16状态文本指针
func wideStatusText(status int) *uint16 {
	if status >= 0 && status < len(wideStatusTexts) && wideStatusTexts[status] != nil {
		return wideStatusTexts[status]
	}
	return wideEmpty
}

// acquireHeaderBuf 从缓冲池取得已复位的响应头拼接缓冲
// 返回: *bytes.Buffer 字节缓冲
func acquireHeaderBuf() *bytes.Buffer {
	b := headerBufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

// releaseHeaderBuf 归还不超容量上限的响应头拼接缓冲
// 入参: b 字节缓冲
func releaseHeaderBuf(b *bytes.Buffer) {
	if b == nil || b.Cap() > 64<<10 {
		return
	}
	b.Reset()
	headerBufPool.Put(b)
}

// acquirePooledReader 包装大请求流以复用1MiB读缓冲减少跨线程往返
// 入参: r 底层请求流
// 返回: *pooledReader 池化预读包装器
func acquirePooledReader(r io.Reader) *pooledReader {
	bufPtr := requestCopyPool.Get().(*[]byte)
	return &pooledReader{r: r, bufPtr: bufPtr, buf: *bufPtr}
}

// normalizeHTTPStatus 规范化HTTP响应状态码
// 入参: status 原始状态码
// 返回: int 合法状态码
func normalizeHTTPStatus(status int) int {
	if status == 0 {
		return 200
	}
	if status < 200 || status > 599 {
		return 500
	}
	return status
}

// createMemStream 调用SHCreateMemStream将字节切片复制构造进程内纯内存IStream
// 入参: data 只读字节切片
// 返回: *comObject 原生IStream对象, error 创建错误
func createMemStream(data []byte) (*comObject, error) {
	if err := procSHCreateMemStream.Find(); err != nil {
		return nil, err
	}
	var ptr uintptr
	if len(data) > 0 {
		ptr = uintptr(unsafe.Pointer(&data[0]))
	}
	r, _, _ := syscall.SyscallN(procSHCreateMemStream.Addr(), ptr, uintptr(uint32(len(data))))
	runtime.KeepAlive(data)
	if r == 0 {
		return nil, errors.New("SHCreateMemStream failed")
	}
	return *(**comObject)(unsafe.Pointer(&r)), nil
}

// wideHTTPMethod 从以零结尾的UTF16指针零分配匹配常见HTTP方法常量，非常见方法回退标准转换
// 入参: p 以零结尾的UTF16指针
// 返回: string HTTP方法名
func wideHTTPMethod(p *uint16) string {
	if p == nil {
		return ""
	}
	at := func(i uintptr) uint16 {
		return *(*uint16)(unsafe.Add(unsafe.Pointer(p), i*2))
	}
	switch at(0) {
	case 'G':
		if at(1) == 'E' && at(2) == 'T' && at(3) == 0 {
			return http.MethodGet
		}
	case 'P':
		if at(1) == 'O' && at(2) == 'S' && at(3) == 'T' && at(4) == 0 {
			return http.MethodPost
		}
		if at(1) == 'U' && at(2) == 'T' && at(3) == 0 {
			return http.MethodPut
		}
		if at(1) == 'A' && at(2) == 'T' && at(3) == 'C' && at(4) == 'H' && at(5) == 0 {
			return http.MethodPatch
		}
	case 'H':
		if at(1) == 'E' && at(2) == 'A' && at(3) == 'D' && at(4) == 0 {
			return http.MethodHead
		}
	case 'O':
		if at(1) == 'P' && at(2) == 'T' && at(3) == 'I' && at(4) == 'O' && at(5) == 'N' && at(6) == 'S' && at(7) == 0 {
			return http.MethodOptions
		}
	case 'D':
		if at(1) == 'E' && at(2) == 'L' && at(3) == 'E' && at(4) == 'T' && at(5) == 'E' && at(6) == 0 {
			return http.MethodDelete
		}
	}
	return windows.UTF16PtrToString(p)
}

// comMethodString 读取并释放COM方法名字符串，常见HTTP方法零分配返回常量
// 入参: object 接口对象, index 方法索引
// 返回: string HTTP方法名, error 调用错误
func comMethodString(object *comObject, index int) (string, error) {
	var p *uint16
	if err := hresult(com1(object, index, uintptr(unsafe.Pointer(&p)))); err != nil {
		return "", err
	}
	if p == nil {
		return "", nil
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
	return wideHTTPMethod(p), nil
}

// lookupWideHeaderName 返回常见HTTP请求头对应的预缓存UTF16只读名称指针，未命中返回nil
// 入参: name 请求头名称
// 返回: *uint16 预缓存UTF16名称指针
func lookupWideHeaderName(name string) *uint16 {
	switch name {
	case "Range":
		return wideHeaderRange
	case "If-None-Match":
		return wideHeaderIfNoneMatch
	case "If-Modified-Since":
		return wideHeaderIfModifiedSince
	case "Origin":
		return wideHeaderOrigin
	case "Referer":
		return wideHeaderReferer
	case "Sec-Fetch-Mode":
		return wideHeaderSecFetchMode
	case "Sec-Fetch-Dest":
		return wideHeaderSecFetchDest
	case "Sec-Fetch-Site":
		return wideHeaderSecFetchSite
	case "Accept":
		return wideHeaderAccept
	case "Accept-Encoding":
		return wideHeaderAcceptEncoding
	case "Content-Type":
		return wideHeaderContentType
	case "Content-Length":
		return wideHeaderContentLength
	case "User-Agent":
		return wideHeaderUserAgent
	default:
		return nil
	}
}

// comRequestHeader 按名称直接查询单条WebView2请求头，避免整表枚举
// 入参: headers WebView2请求头集合接口, name UTF16头名称
// 返回: string 请求头值，不存在返回空字符串
func comRequestHeader(headers *comObject, name *uint16) string {
	var p *uint16
	if hresult(com2(headers, 3, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&p)))) != nil || p == nil {
		return ""
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
	return windows.UTF16PtrToString(p)
}

// writeResourceHeaders 将Resource的Header与扁平头直接序列化至目标缓冲，免分配http.Header映射
// 入参: dst 输出字节缓冲, res 响应资源, contentLength 待补齐长度，负值不补齐, omitLength 是否剔除Content-Length
func writeResourceHeaders(dst *bytes.Buffer, res *Resource, contentLength int64, omitLength bool) {
	hasCT, hasCC, hasETag, hasLength := false, false, false, false
	for key, values := range res.Header {
		if !validHeaderKey(key) {
			continue
		}
		isLength := strings.EqualFold(key, "Content-Length")
		if isLength && omitLength {
			continue
		}
		isCT := strings.EqualFold(key, "Content-Type")
		isCC := strings.EqualFold(key, "Cache-Control")
		isETag := strings.EqualFold(key, "ETag")
		for _, value := range values {
			if !validHeaderValue(value) {
				continue
			}
			if isLength {
				hasLength = true
			} else if isCT {
				hasCT = true
			} else if isCC {
				hasCC = true
			} else if isETag {
				hasETag = true
			}
			dst.WriteString(key)
			dst.WriteString(": ")
			dst.WriteString(value)
			dst.WriteString("\r\n")
		}
	}
	if res.RawHeaders != "" {
		iterateRawHeaders(res.RawHeaders, func(key, value string) {
			if headerHasValidKey(res.Header, key) {
				return
			}
			if strings.EqualFold(key, "Content-Length") {
				if omitLength {
					return
				}
				hasLength = true
			} else if strings.EqualFold(key, "Content-Type") {
				hasCT = true
			} else if strings.EqualFold(key, "Cache-Control") {
				hasCC = true
			} else if strings.EqualFold(key, "ETag") {
				hasETag = true
			}
			dst.WriteString(key)
			dst.WriteString(": ")
			dst.WriteString(value)
			dst.WriteString("\r\n")
		})
	}
	if !hasCT && res.ContentType != "" && validHeaderValue(res.ContentType) {
		dst.WriteString("Content-Type: ")
		dst.WriteString(res.ContentType)
		dst.WriteString("\r\n")
	}
	if !hasCC && res.CacheControl != "" && validHeaderValue(res.CacheControl) {
		dst.WriteString("Cache-Control: ")
		dst.WriteString(res.CacheControl)
		dst.WriteString("\r\n")
	}
	if !hasETag && res.ETag != "" && validHeaderValue(res.ETag) {
		dst.WriteString("ETag: ")
		dst.WriteString(res.ETag)
		dst.WriteString("\r\n")
	}
	if !omitLength && !hasLength && contentLength >= 0 {
		var numBuf [24]byte
		dst.WriteString("Content-Length: ")
		dst.Write(strconv.AppendInt(numBuf[:0], contentLength, 10))
		dst.WriteString("\r\n")
	}
}

// encodeResourceHeadersWide 序列化Resource响应头并直接转入池化UTF16缓冲，免中间字符串分配
// 入参: res 响应资源, contentLength 待补齐长度，负值不补齐, omitLength 是否剔除Content-Length
// 返回: *wideBuffer 池化UTF16缓冲，空头返回nil
func encodeResourceHeadersWide(res *Resource, contentLength int64, omitLength bool) *wideBuffer {
	buf := acquireHeaderBuf()
	writeResourceHeaders(buf, res, contentLength, omitLength)
	var hdrWide *wideBuffer
	if buf.Len() > 0 {
		hdrWide = acquireWideBytes(buf.Bytes())
	}
	releaseHeaderBuf(buf)
	return hdrWide
}

// formatResourceHeaders 序列化Resource响应头及扁平头为HTTP响应头文本
// 入参: res 响应资源, contentLength 待补齐长度，负值不补齐, omitLength 是否剔除Content-Length
// 返回: string HTTP响应头文本
func formatResourceHeaders(res *Resource, contentLength int64, omitLength bool) string {
	buf := acquireHeaderBuf()
	writeResourceHeaders(buf, res, contentLength, omitLength)
	text := buf.String()
	releaseHeaderBuf(buf)
	return text
}

// trustInlineStreamLength 判断IStream统计长度是否可信，避免Stat报零但X-Guigo-Length为正时跳过流读取
// 入参: statSize Stat返回的字节长度, rawLength 请求头X-Guigo-Length文本
// 返回: bool 是否可信任该统计长度走内联读取
func trustInlineStreamLength(statSize int64, rawLength string) bool {
	if statSize < 0 {
		return false
	}
	if statSize == 0 && rawLength != "" {
		if declared, err := strconv.ParseInt(rawLength, 10, 64); err == nil && declared > 0 {
			return false
		}
	}
	return true
}

// readInlineStream 在STA线程一次将不超过256KiB的原生请求流读入池化缓冲，读满即停不二次读EOF
// 入参: content 原生IStream对象, size 已知流长度
// 返回: *[]byte 池化缓冲指针, int 已读字节数, error 读取错误
func readInlineStream(content *comObject, size int64) (*[]byte, int, error) {
	if size <= 0 {
		return nil, 0, nil
	}
	bufPtr := smallBodyPool.Get().(*[]byte)
	buf := (*bufPtr)[:int(size)]
	total := 0
	sr := streamReader{object: content}
	for total < len(buf) {
		n, err := sr.Read(buf[total:])
		total += n
		if err == io.EOF {
			break
		}
		if err != nil {
			smallBodyPool.Put(bufPtr)
			return nil, 0, err
		}
	}
	return bufPtr, total, nil
}

// isAgileCOMObject 检测COM对象是否实现IAgileObject或自由线程封送器，确保跨套间调用不回弹STA
// 入参: obj 原生COM对象
// 返回: bool 是否真正敏捷可跨线程直读
func isAgileCOMObject(obj *comObject) bool {
	if obj == nil {
		return false
	}
	var agile *comObject
	if hresult(com2(obj, 0, uintptr(unsafe.Pointer(&iidAgileObject)), uintptr(unsafe.Pointer(&agile)))) == nil && agile != nil {
		release(agile)
		return true
	}
	var marshal *comObject
	if hresult(com2(obj, 0, uintptr(unsafe.Pointer(&iidMarshal)), uintptr(unsafe.Pointer(&marshal)))) == nil && marshal != nil {
		defer release(marshal)
		var clsid syscall.GUID
		hr := com6(marshal, 3, uintptr(unsafe.Pointer(&iidStream)), uintptr(unsafe.Pointer(obj)), 3, 0, 0, uintptr(unsafe.Pointer(&clsid)))
		if hresult(hr) == nil && clsid == clsidFreeThreadedMarshaler {
			return true
		}
	}
	return false
}

// marshalAgileStream 优先经RoGetAgileReference，失败时经CoMarshalInterThreadInterfaceInStream封送敏捷IStream
// 入参: content 原生IStream对象
// 返回: *comObject IAgileReference指针, *comObject 跨线程封送流, bool 是否封送成功
func marshalAgileStream(content *comObject) (*comObject, *comObject, bool) {
	if procRoGetAgileReference.Find() == nil {
		var agileRef *comObject
		hr, _, _ := procRoGetAgileReference.Call(0, uintptr(unsafe.Pointer(&iidStream)), uintptr(unsafe.Pointer(content)), uintptr(unsafe.Pointer(&agileRef)))
		if hresult(hr) == nil && agileRef != nil {
			return agileRef, nil, true
		}
	}
	if procCoMarshalInterThreadInterfaceInStream.Find() == nil && procCoGetInterfaceAndReleaseStream.Find() == nil {
		var marshalStream *comObject
		hr, _, _ := procCoMarshalInterThreadInterfaceInStream.Call(uintptr(unsafe.Pointer(&iidStream)), uintptr(unsafe.Pointer(content)), uintptr(unsafe.Pointer(&marshalStream)))
		if hresult(hr) == nil && marshalStream != nil {
			return nil, marshalStream, true
		}
	}
	return nil, nil, false
}

// newRequestBody 在STA构造请求体读取器，超256KiB且可敏捷封送的流移交MTA直读，否则走4MiB双缓冲STA预读
// 入参: n 所属窗口, ctx 请求上下文, content 原生IStream对象, contentLength 已知长度，未知传-1
// 返回: *requestBody 请求体读取器
func newRequestBody(n *nativeWindow, ctx context.Context, content *comObject, contentLength int64) *requestBody {
	if content == nil {
		return &requestBody{window: n, ctx: ctx, remaining: contentLength}
	}
	var mta *mtaPool
	if n != nil && n.app != nil {
		mta = n.app.mta
	}
	if mta != nil && (contentLength < 0 || contentLength > inlineRequestBodyLimit) && isAgileCOMObject(content) {
		if agileRef, marshalStream, ok := marshalAgileStream(content); ok {
			rb := &requestBody{
				window:        n,
				mta:           mta,
				ctx:           ctx,
				agile:         true,
				agileRef:      agileRef,
				marshalStream: marshalStream,
				remaining:     contentLength,
			}
			rb.agileRefs.Store(1)
			return rb
		}
	}
	com0(content, 1)
	return &requestBody{
		window:    n,
		ctx:       ctx,
		object:    content,
		remaining: contentLength,
	}
}

// writeHeadersWithLength 将安全HTTP响应头写入目标缓冲并按需补齐或剔除Content-Length
// 入参: dst 输出字节缓冲, headers 响应头集合, contentLength 待补齐长度，负值不补齐, omitLength 是否剔除Content-Length
func writeHeadersWithLength(dst *bytes.Buffer, headers http.Header, contentLength int64, omitLength bool) {
	hasLength := false
	for key, values := range headers {
		if !validHeaderKey(key) {
			continue
		}
		isLength := strings.EqualFold(key, "Content-Length")
		if isLength && omitLength {
			continue
		}
		for _, value := range values {
			if !validHeaderValue(value) {
				continue
			}
			if isLength {
				hasLength = true
			}
			dst.WriteString(key)
			dst.WriteString(": ")
			dst.WriteString(value)
			dst.WriteString("\r\n")
		}
	}
	if !omitLength && !hasLength && contentLength >= 0 {
		var numBuf [24]byte
		dst.WriteString("Content-Length: ")
		dst.Write(strconv.AppendInt(numBuf[:0], contentLength, 10))
		dst.WriteString("\r\n")
	}
}

// encodeHeadersWide 序列化HTTP响应头并直接转入池化UTF16缓冲，免中间字符串分配
// 入参: headers 响应头集合
// 返回: *wideBuffer 池化UTF16缓冲，空头返回nil
func encodeHeadersWide(headers http.Header) *wideBuffer {
	if len(headers) == 0 {
		return nil
	}
	buf := acquireHeaderBuf()
	writeHeadersWithLength(buf, headers, -1, false)
	var hdrWide *wideBuffer
	if buf.Len() > 0 {
		hdrWide = acquireWideBytes(buf.Bytes())
	}
	releaseHeaderBuf(buf)
	return hdrWide
}

// formatHeadersWithLength 复用池化缓冲序列化安全的HTTP响应头文本，并按需补齐或剔除Content-Length
// 入参: headers 响应头集合, contentLength 待补齐长度，负值不补齐, omitLength 是否剔除Content-Length
// 返回: string HTTP响应头文本
func formatHeadersWithLength(headers http.Header, contentLength int64, omitLength bool) string {
	buf := acquireHeaderBuf()
	writeHeadersWithLength(buf, headers, contentLength, omitLength)
	text := buf.String()
	releaseHeaderBuf(buf)
	return text
}

// active 判断当前同步快路径请求是否绑定原生WebView2请求句柄
// 返回: bool 是否绑定原生请求
func (h *fastResourceHeaders) active() bool {
	return h.request != nil || h.headers != nil
}

// header 懒获取WebView2请求头集合并按名称定向调用GetHeader，避免全量GetIterator枚举
// 入参: name 请求头名称
// 返回: string 请求头值，未命中返回空字符串
func (h *fastResourceHeaders) header(name string) string {
	if !h.headersReady {
		h.headersReady = true
		if h.request != nil {
			var raw *comObject
			if hresult(com1(h.request, 9, uintptr(unsafe.Pointer(&raw)))) == nil {
				h.headers = raw
			}
		}
	}
	if h.headers == nil {
		return ""
	}
	if wideName := lookupWideHeaderName(name); wideName != nil {
		return comRequestHeader(h.headers, wideName)
	}
	wb := acquireWideString(name)
	value := comRequestHeader(h.headers, &wb.data[0])
	runtime.KeepAlive(wb)
	releaseWideBuffer(wb)
	return value
}

// close 释放懒获取的WebView2请求头COM引用并清空原生句柄
func (h *fastResourceHeaders) close() {
	release(h.headers)
	h.headers = nil
	h.request = nil
	h.headersReady = false
}

// setContext 并发安全地更新请求体关联的取消上下文
// 入参: ctx 新取消上下文
func (r *requestBody) setContext(ctx context.Context) {
	r.mu.Lock()
	r.ctx = ctx
	r.mu.Unlock()
}

// getContext 并发安全地读取请求体当前取消上下文
// 返回: context.Context 当前上下文
func (r *requestBody) getContext() context.Context {
	r.mu.Lock()
	ctx := r.ctx
	r.mu.Unlock()
	return ctx
}

// notifyLocked 非阻塞唤醒等待STA双缓冲槽就绪的消费者
func (r *requestBody) notifyLocked() {
	if r.notify != nil {
		select {
		case r.notify <- struct{}{}:
		default:
		}
	}
}

// releaseSlotLocked 归还单个双缓冲槽持有的池化缓冲并重置槽位
// 入参: idx 槽位下标
func (r *requestBody) releaseSlotLocked(idx int) {
	slot := &r.slots[idx]
	if slot.bufPtr != nil {
		requestBodyPool.release(slot.tier, slot.bufPtr)
	}
	*slot = requestBodySlot{}
}

// allocPrefetchBufferLocked 按剩余长度估算档位借出不超过4MiB的预读缓冲
// 返回: *[]byte 池化缓冲指针, int 档位下标, int 本次读块上限
func (r *requestBody) allocPrefetchBufferLocked() (*[]byte, int, int) {
	want := int64(requestBodyChunkSize)
	if r.remaining > 0 {
		want = min(r.remaining, int64(requestBodyChunkSize))
	} else if r.remaining == 0 {
		want = 256 << 10
	}
	bufPtr, tier := requestBodyPool.acquire(want)
	if bufPtr == nil {
		b := make([]byte, int(want))
		return &b, -1, int(want)
	}
	return bufPtr, tier, min(len(*bufPtr), int(want))
}

// dispatchSTASlot 向窗口STA队列尾异步派发单次非抢占式时间片读块任务
// 入参: slotIdx 目标缓冲槽下标, bufPtr 预读缓冲指针, tier 缓冲池档位, limit 本次读块字节上限
func (r *requestBody) dispatchSTASlot(slotIdx int, bufPtr *[]byte, tier int, limit int) {
	discard := func() {
		requestBodyPool.release(tier, bufPtr)
		r.mu.Lock()
		r.inflight = false
		r.eof = true
		if !r.slots[slotIdx].ready {
			r.slots[slotIdx] = requestBodySlot{err: ErrClosed, ready: true}
		}
		r.notifyLocked()
		r.mu.Unlock()
	}
	if r.window == nil {
		discard()
		return
	}
	if err := r.window.enqueueCleanup(func() {
		r.readSTASlot(slotIdx, bufPtr, tier, limit)
	}, discard); err != nil {
		requestBodyPool.release(tier, bufPtr)
		r.mu.Lock()
		r.inflight = false
		r.eof = true
		if !r.slots[slotIdx].ready {
			r.slots[slotIdx] = requestBodySlot{err: err, ready: true}
		}
		r.notifyLocked()
		r.mu.Unlock()
	}
}

// readSTASlot 在STA单次时间片内最多读取limit字节至目标双缓冲槽，完成后非抢占式异步派发另一空闲槽
// 入参: slotIdx 目标缓冲槽下标, bufPtr 预读缓冲指针, tier 缓冲池档位, limit 本次读块字节上限
func (r *requestBody) readSTASlot(slotIdx int, bufPtr *[]byte, tier int, limit int) {
	ctx := r.getContext()
	if r.closed.Load() || r.object == nil {
		requestBodyPool.release(tier, bufPtr)
		r.mu.Lock()
		r.inflight = false
		r.eof = true
		if !r.slots[slotIdx].ready {
			r.slots[slotIdx] = requestBodySlot{err: io.ErrClosedPipe, ready: true}
		}
		r.notifyLocked()
		r.mu.Unlock()
		return
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			requestBodyPool.release(tier, bufPtr)
			r.mu.Lock()
			r.inflight = false
			r.eof = true
			if !r.slots[slotIdx].ready {
				r.slots[slotIdx] = requestBodySlot{err: err, ready: true}
			}
			r.notifyLocked()
			r.mu.Unlock()
			return
		}
	}
	buf := (*bufPtr)[:limit]
	sr := streamReader{object: r.object}
	sliceEnd := time.Now().Add(requestBodySTATimeSlice)
	n := 0
	var readErr error
	for n < limit {
		k, err := sr.Read(buf[n:limit])
		n += k
		if err != nil {
			readErr = err
			break
		}
		if n > 0 && time.Now().After(sliceEnd) {
			break
		}
	}
	var nextSlot int
	var nextBuf *[]byte
	var nextTier, nextLimit int
	scheduleNext := false
	r.mu.Lock()
	r.inflight = false
	if r.closed.Load() {
		r.eof = true
		r.notifyLocked()
		r.mu.Unlock()
		requestBodyPool.release(tier, bufPtr)
		return
	}
	if r.remaining > 0 {
		r.remaining = max(int64(0), r.remaining-int64(n))
	}
	if readErr != nil {
		r.eof = true
	}
	if n == 0 {
		requestBodyPool.release(tier, bufPtr)
		r.slots[slotIdx] = requestBodySlot{err: readErr, ready: true}
	} else {
		r.slots[slotIdx] = requestBodySlot{
			bufPtr: bufPtr,
			tier:   tier,
			data:   buf[:n],
			err:    readErr,
			ready:  true,
		}
	}
	other := slotIdx ^ 1
	if !r.eof && !r.slots[other].ready && r.slots[other].bufPtr == nil && (ctx == nil || ctx.Err() == nil) {
		r.inflight = true
		nextSlot = other
		nextBuf, nextTier, nextLimit = r.allocPrefetchBufferLocked()
		scheduleNext = true
	}
	r.notifyLocked()
	r.mu.Unlock()
	if scheduleNext {
		r.dispatchSTASlot(nextSlot, nextBuf, nextTier, nextLimit)
	}
}

// releaseAgileRef 递减敏捷流引用计数并在归零时于MTA安全释放封送对象
// 入参: async 是否在后台异步投递释放以避免阻塞STA主线程
func (r *requestBody) releaseAgileRef(async bool) {
	refs, decremented := releaseRefPositive(&r.agileRefs)
	if !decremented || refs != 0 {
		return
	}
	cleanup := func() error {
		r.agileMu.Lock()
		mtaStream := r.mtaStream
		agileRef := r.agileRef
		marshalStream := r.marshalStream
		r.mtaStream = nil
		r.agileRef = nil
		r.marshalStream = nil
		r.agileMu.Unlock()
		release(mtaStream)
		release(agileRef)
		if marshalStream != nil {
			if procCoReleaseMarshalData.Find() == nil {
				procCoReleaseMarshalData.Call(uintptr(unsafe.Pointer(marshalStream)))
			}
			release(marshalStream)
		}
		return nil
	}
	runRelease := func() {
		if r.mta != nil && !r.mta.closing.Load() {
			if r.mta.submit(mtaTask{fn: cleanup}) == nil {
				return
			}
		}
		_ = cleanup()
	}
	if async {
		go runRelease()
		return
	}
	runRelease()
}

// readAgile 在MTA后台线程池直接解析并读取敏捷IStream，全程零STA阻塞
// 入参: b 输出缓冲区
// 返回: int 读取字节数, error 读取错误
func (r *requestBody) readAgile(b []byte) (int, error) {
	ctx := r.getContext()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
	if r.closed.Load() || addRefPositive(&r.agileRefs) == 0 {
		return 0, io.ErrClosedPipe
	}
	defer r.releaseAgileRef(false)
	r.agileMu.Lock()
	defer r.agileMu.Unlock()
	buffer := b[:min(len(b), requestBodyChunkSize)]
	var count int
	err := r.mta.submit(mtaTask{fn: func() error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if r.closed.Load() {
			return io.ErrClosedPipe
		}
		if r.mtaStream == nil {
			if r.agileRef != nil {
				if err := hresult(com2(r.agileRef, 3, uintptr(unsafe.Pointer(&iidStream)), uintptr(unsafe.Pointer(&r.mtaStream)))); err != nil {
					return err
				}
			} else if r.marshalStream != nil {
				stm := r.marshalStream
				r.marshalStream = nil
				hr, _, _ := procCoGetInterfaceAndReleaseStream.Call(uintptr(unsafe.Pointer(stm)), uintptr(unsafe.Pointer(&iidStream)), uintptr(unsafe.Pointer(&r.mtaStream)))
				if err := hresult(hr); err != nil {
					return err
				}
			}
		}
		if r.mtaStream == nil {
			return io.ErrClosedPipe
		}
		var readErr error
		count, readErr = (streamReader{r.mtaStream}).Read(buffer)
		return readErr
	}})
	return count, err
}

// Read 优先在MTA后台线程直读敏捷流，不可敏捷流从4MiB双缓冲预读槽消费并异步接力预读
// 入参: b 输出缓冲区
// 返回: int 读取字节数, error 读取错误
func (r *requestBody) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if r.agile {
		return r.readAgile(b)
	}
	for {
		var dispatchSlot int
		var dispatchBuf *[]byte
		var dispatchTier, dispatchLimit int
		needDispatch := false
		r.mu.Lock()
		ctx := r.ctx
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				r.mu.Unlock()
				return 0, err
			}
		}
		if r.notify == nil {
			r.notify = make(chan struct{}, 1)
		}
		idx := r.readIdx
		slot := &r.slots[idx]
		if slot.ready {
			if slot.pos < len(slot.data) {
				n := copy(b, slot.data[slot.pos:])
				slot.pos += n
				if slot.pos >= len(slot.data) {
					slotErr := slot.err
					r.releaseSlotLocked(idx)
					r.readIdx = idx ^ 1
					if !r.eof && !r.inflight && !r.closed.Load() && !r.slots[idx].ready {
						r.inflight = true
						dispatchSlot = idx
						dispatchBuf, dispatchTier, dispatchLimit = r.allocPrefetchBufferLocked()
						needDispatch = true
					}
					r.mu.Unlock()
					if needDispatch {
						r.dispatchSTASlot(dispatchSlot, dispatchBuf, dispatchTier, dispatchLimit)
					}
					if slotErr != nil && slotErr != io.EOF {
						return n, slotErr
					}
					return n, nil
				}
				r.mu.Unlock()
				return n, nil
			}
			slotErr := slot.err
			r.releaseSlotLocked(idx)
			r.mu.Unlock()
			if slotErr == nil {
				return 0, io.EOF
			}
			return 0, slotErr
		}
		if r.closed.Load() {
			r.mu.Unlock()
			return 0, io.ErrClosedPipe
		}
		if !r.inflight {
			if r.eof {
				r.mu.Unlock()
				return 0, io.EOF
			}
			r.inflight = true
			dispatchSlot = idx
			dispatchBuf, dispatchTier, dispatchLimit = r.allocPrefetchBufferLocked()
			needDispatch = true
		}
		notify := r.notify
		r.mu.Unlock()
		if needDispatch {
			r.dispatchSTASlot(dispatchSlot, dispatchBuf, dispatchTier, dispatchLimit)
		}
		if ctx != nil {
			select {
			case <-notify:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		} else {
			<-notify
		}
	}
}

// WriteTo 分块传输请求内容
// 入参: w 输出目标
// 返回: int64 写入字节数, error 传输错误
func (r *requestBody) WriteTo(w io.Writer) (int64, error) {
	bufPtr := requestCopyPool.Get().(*[]byte)
	defer requestCopyPool.Put(bufPtr)
	return io.CopyBuffer(struct{ io.Writer }{w}, struct{ io.Reader }{r}, *bufPtr)
}

// closeFromSTA 在STA线程完成请求时非阻塞清理请求流与双缓冲槽，避免重复enqueue或阻塞主线程
func (r *requestBody) closeFromSTA() {
	first := r.closed.CompareAndSwap(false, true)
	if r.agile {
		if first {
			r.releaseAgileRef(true)
		}
		return
	}
	r.mu.Lock()
	r.eof = true
	if r.slots[0].ready {
		r.releaseSlotLocked(0)
	}
	if r.slots[1].ready {
		r.releaseSlotLocked(1)
	}
	r.notifyLocked()
	r.mu.Unlock()
	release(r.object)
	r.object = nil
}

// Close 释放请求流与预读缓冲，已释放时直接返回避免冗余enqueue
// 返回: error 关闭错误
func (r *requestBody) Close() error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	if r.agile {
		r.releaseAgileRef(false)
		return nil
	}
	r.mu.Lock()
	r.eof = true
	if r.slots[0].ready {
		r.releaseSlotLocked(0)
	}
	if r.slots[1].ready {
		r.releaseSlotLocked(1)
	}
	r.notifyLocked()
	r.mu.Unlock()
	if r.window == nil {
		return nil
	}
	return r.window.enqueue(func() {
		release(r.object)
		r.object = nil
	})
}

// Read 优先从池化缓冲返回已预读字节，大块读取直接直通底层流
// 入参: dst 输出缓冲区
// 返回: int 读取字节数, error 读取错误
func (p *pooledReader) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if p.pos < p.end {
		n := copy(dst, p.buf[p.pos:p.end])
		p.pos += n
		return n, nil
	}
	if len(dst) >= len(p.buf) {
		return p.r.Read(dst)
	}
	n, err := p.r.Read(p.buf)
	if n > 0 {
		copied := copy(dst, p.buf[:n])
		p.pos = copied
		p.end = n
		if copied == n {
			return copied, err
		}
		return copied, nil
	}
	return 0, err
}

// release 将池化预读缓冲归还对象池
func (p *pooledReader) release() {
	if p.bufPtr != nil {
		requestCopyPool.Put(p.bufPtr)
		p.bufPtr = nil
		p.buf = nil
	}
}

// Read 读取原生流并传播HRESULT
// 入参: b 输出缓冲区
// 返回: int 读取字节数, error 读取错误
func (s streamReader) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	var read uint32
	hr := com3(s.object, 3, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(&read)))
	runtime.KeepAlive(b)
	if err := hresult(hr); err != nil {
		return int(read), err
	}
	if read == 0 {
		return 0, io.EOF
	}
	return int(read), nil
}

// Header 返回响应头
// 返回: http.Header 响应头
func (w *resourceWriter) Header() http.Header {
	return w.header
}

// WriteHeader 设置响应状态码并对无体状态或HEAD请求禁止写入响应体
// 入参: status 响应状态码
func (w *resourceWriter) WriteHeader(status int) {
	if w.status == 0 {
		rawStatus := status
		if rawStatus == 0 {
			rawStatus = http.StatusOK
		}
		if !statusAllowsBody(rawStatus) {
			w.noBody = true
			w.header.Del("Content-Length")
		} else if w.method == http.MethodHead {
			w.noBody = true
		}
		w.status = normalizeHTTPStatus(rawStatus)
	}
}

// ServeStream 直接移交可寻址只读流给原生响应流，避免大响应复制缓冲或落盘临时文件
// 入参: status 响应状态码, stream 可寻址只读流
// 返回: error 定位或状态错误
func (w *resourceWriter) ServeStream(status int, stream io.ReadSeekCloser) error {
	if w.spool != nil || w.direct != nil || w.status != 0 {
		if stream != nil {
			_ = stream.Close()
		}
		return errors.New("response already started")
	}
	if status == 0 {
		status = http.StatusOK
	}
	if !statusAllowsBody(status) {
		if stream != nil {
			_ = stream.Close()
		}
		w.header.Del("Content-Length")
		w.noBody = true
		w.status = normalizeHTTPStatus(status)
		return nil
	}
	normalized := normalizeHTTPStatus(status)
	if stream == nil {
		return errors.New("missing resource body")
	}
	size, err := stream.Seek(0, io.SeekEnd)
	if err != nil || size < 0 {
		_ = stream.Close()
		if err == nil {
			err = errors.New("invalid resource stream")
		}
		return err
	}
	if w.header.Get("Content-Length") == "" {
		w.header.Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.status = normalized
	if w.method == http.MethodHead {
		_ = stream.Close()
		w.noBody = true
		return nil
	}
	w.direct = stream
	w.directSize = size
	return nil
}

// Write 写入响应内容
// 入参: b 响应数据
// 返回: int 写入字节数, error 写入错误
func (w *resourceWriter) Write(b []byte) (int, error) {
	if w.direct != nil {
		return 0, errors.New("response already streaming")
	}
	if w.status == 0 {
		if w.header.Get("Content-Type") == "" {
			w.header.Set("Content-Type", http.DetectContentType(b))
		}
		w.WriteHeader(200)
	}
	if w.noBody {
		return 0, http.ErrBodyNotAllowed
	}
	if w.spool == nil {
		w.spool = newResponseSpool(w.ctx, w.temporary, w.mta)
	}
	n, err := w.spool.Write(b)
	if err != nil {
		w.err = err
	}
	return n, err
}

// acquire 申请不小于size字节的分级复用缓冲，超出最高档位返回nil与-1
// 入参: size 所需最小字节数
// 返回: *[]byte 缓冲切片指针, int 所属档位下标
func (p *memStreamBufferPool) acquire(size int64) (*[]byte, int) {
	if size <= 0 || size > p.maxSize {
		return nil, -1
	}
	for i := range p.tiers {
		tier := &p.tiers[i]
		if size > int64(tier.size) {
			continue
		}
		tier.mu.Lock()
		if n := len(tier.bufs); n > 0 {
			bufPtr := tier.bufs[n-1]
			tier.bufs[n-1] = nil
			tier.bufs = tier.bufs[:n-1]
			p.totalBytes.Add(-int64(tier.size))
			tier.mu.Unlock()
			return bufPtr, i
		}
		tier.mu.Unlock()
		b := make([]byte, tier.size)
		return &b, i
	}
	return nil, -1
}

// release 归还分级复用缓冲，超出档位条目上限或总字节上限时丢弃防长驻内存膨胀
// 入参: tierIdx 所属档位下标, bufPtr 缓冲切片指针
func (p *memStreamBufferPool) release(tierIdx int, bufPtr *[]byte) {
	if bufPtr == nil || tierIdx < 0 || tierIdx >= len(p.tiers) {
		return
	}
	tier := &p.tiers[tierIdx]
	if cap(*bufPtr) < tier.size || tier.maxItems <= 0 {
		return
	}
	delta := int64(tier.size)
	for {
		cur := p.totalBytes.Load()
		if cur+delta > p.maxBytes {
			return
		}
		if p.totalBytes.CompareAndSwap(cur, cur+delta) {
			break
		}
	}
	tier.mu.Lock()
	if len(tier.bufs) >= tier.maxItems {
		tier.mu.Unlock()
		p.totalBytes.Add(-delta)
		return
	}
	*bufPtr = (*bufPtr)[:tier.size]
	tier.bufs = append(tier.bufs, bufPtr)
	tier.mu.Unlock()
}

// callResourceMeta 校验凭据后按协议元信息执行调用，复用池化缓冲零复制构造Resource
// 入参: calls 页面调用队列, meta 调用协议元信息, inlineBytes 已内联请求体字节, body 流式请求体, hasBody 是否携带请求体
// 返回: *Resource 调用响应, error 请求错误
func (n *nativeWindow) callResourceMeta(calls *callQueue, meta callRequestMeta, inlineBytes []byte, body io.Reader, hasBody bool) (*Resource, error) {
	if subtle.ConstantTimeCompare([]byte(meta.token), []byte(n.bridgeToken)) != 1 {
		return &Resource{StatusCode: 403, Bytes: []byte{}}, nil
	}
	if meta.method != http.MethodPost {
		return &Resource{StatusCode: http.StatusMethodNotAllowed, Bytes: []byte{}}, nil
	}
	if calls == nil {
		return &Resource{StatusCode: http.StatusGone, Bytes: []byte{}}, nil
	}
	call, size, jsonBody, rawMode, status, replyErr := resolveCallMeta(calls, meta, hasBody)
	if replyErr != nil {
		jb, data, _ := marshalReplyBuffer(*replyErr)
		if rawMode {
			return &Resource{
				StatusCode:   http.StatusInternalServerError,
				ContentType:  "application/json",
				CacheControl: "no-store",
				RawHeaders:   "X-Guigo-Error: 1\r\n",
				Bytes:        data,
				onDone:       func() { releaseJSONBuffer(jb) },
			}, nil
		}
		return &Resource{
			StatusCode:   http.StatusOK,
			ContentType:  "application/json",
			CacheControl: "no-store",
			Bytes:        data,
			onDone:       func() { releaseJSONBuffer(jb) },
		}, nil
	}
	if status != 0 {
		return &Resource{StatusCode: status, Bytes: []byte{}}, nil
	}
	if rb, ok := body.(*requestBody); ok {
		rb.setContext(call.ctx)
	} else if pr, ok := body.(*pooledReader); ok {
		if rb, ok := pr.r.(*requestBody); ok {
			rb.setContext(call.ctx)
		}
	}
	outcome := calls.runCallData(call, n.options.Bindings, body, inlineBytes, size, jsonBody, rawMode)
	if rawMode {
		return buildCallRawResource(outcome), nil
	}
	jb, data, ok := marshalReplyBuffer(outcome.reply)
	var onFail func()
	if outcome.reply.NeedAck {
		if !ok {
			calls.finish(call)
		} else {
			onFail = func() { calls.finish(call) }
		}
	}
	return &Resource{
		StatusCode:   http.StatusOK,
		ContentType:  "application/json",
		CacheControl: "no-store",
		Bytes:        data,
		onDone:       func() { releaseJSONBuffer(jb) },
		onFail:       onFail,
	}, nil
}

// callResource 校验凭据后执行二进制调用或callRaw原始直出调用并直接返回纯内存响应
// 入参: calls 页面调用队列, r 资源请求
// 返回: *Resource 调用响应, error 请求错误
func (n *nativeWindow) callResource(calls *callQueue, r *http.Request) (*Resource, error) {
	return n.callResourceMeta(calls, callMetaFromRequest(r), nil, r.Body, r.Body != nil)
}

// fastMemStreamLimit 返回当前窗口允许直接经SHCreateMemStream交付的纯内存响应字节上限
// 返回: int64 字节上限
func (n *nativeWindow) fastMemStreamLimit() int64 {
	if n.options.MaxFastMemoryStreamBytes > 0 {
		return min(int64(n.options.MaxFastMemoryStreamBytes), int64(^uint32(0)))
	}
	return windowsMemStreamLimit
}

// tryRespondFast 在STA线程同步完成不超过阈值的纯内存、多段或无体资源响应，跳过Deferral与Goroutine调度
// 入参: args 请求参数, method 请求方法, res 同步命中资源
// 返回: bool 是否已同步完成响应
func (n *nativeWindow) tryRespondFast(args *comObject, method string, res *Resource) bool {
	limit := n.fastMemStreamLimit()
	rawStatus := res.StatusCode
	if rawStatus == 0 {
		rawStatus = http.StatusOK
	}
	status := normalizeHTTPStatus(rawStatus)
	if !statusAllowsBody(rawStatus) {
		if res.Body != nil {
			_ = res.Body.Close()
		}
		hdrWide := encodeResourceHeadersWide(res, -1, true)
		ok := n.setResponseWide(args, nil, status, hdrWide)
		releaseWideBuffer(hdrWide)
		if !ok {
			invokeDiscard(res.onFail)
		}
		invokeDiscard(res.onDone)
		return true
	}
	if res.Bytes != nil {
		if int64(len(res.Bytes)) > limit {
			return false
		}
		if res.Body != nil {
			_ = res.Body.Close()
		}
		hdrWide := encodeResourceHeadersWide(res, int64(len(res.Bytes)), false)
		if method == http.MethodHead {
			ok := n.setResponseWide(args, nil, status, hdrWide)
			releaseWideBuffer(hdrWide)
			if !ok {
				invokeDiscard(res.onFail)
			}
			invokeDiscard(res.onDone)
			return true
		}
		stream, err := createMemStream(res.Bytes)
		invokeDiscard(res.onDone)
		if err != nil {
			releaseWideBuffer(hdrWide)
			invokeDiscard(res.onFail)
			n.reportError(err)
			n.setResponse(args, nil, 500, "")
			return true
		}
		defer release(stream)
		ok := n.setResponseWide(args, stream, status, hdrWide)
		releaseWideBuffer(hdrWide)
		if !ok {
			invokeDiscard(res.onFail)
		}
		return true
	}
	if res.Parts != nil {
		total, nonEmpty, single := resourcePartsInfo(res.Parts)
		if res.Body != nil {
			_ = res.Body.Close()
		}
		hdrWide := encodeResourceHeadersWide(res, total, false)
		if method == http.MethodHead {
			ok := n.setResponseWide(args, nil, status, hdrWide)
			releaseWideBuffer(hdrWide)
			if !ok {
				invokeDiscard(res.onFail)
			}
			invokeDiscard(res.onDone)
			return true
		}
		var stream *comObject
		var err error
		if total == 0 {
			stream, err = createMemStream(nil)
			invokeDiscard(res.onDone)
		} else if nonEmpty == 1 && total <= 64<<10 {
			stream, err = createMemStream(single)
			invokeDiscard(res.onDone)
		} else {
			var pool *mtaPool
			if n.app != nil {
				pool = n.app.mta
			}
			if nonEmpty == 1 {
				stream, err = newImmutableNativeStreamDirect(pool, single, nil, total, nil, res.onDone)
			} else {
				stream, err = newImmutableNativeStreamDirect(pool, nil, res.Parts, total, nil, res.onDone)
			}
		}
		if err != nil {
			releaseWideBuffer(hdrWide)
			invokeDiscard(res.onFail)
			n.reportError(err)
			n.setResponse(args, nil, 500, "")
			return true
		}
		defer release(stream)
		ok := n.setResponseWide(args, stream, status, hdrWide)
		releaseWideBuffer(hdrWide)
		if !ok {
			invokeDiscard(res.onFail)
		}
		return true
	}
	if res.Body == nil {
		invokeDiscard(res.onDone)
		invokeDiscard(res.onFail)
		n.reportError(errors.New("missing resource body"))
		n.setResponse(args, nil, 500, "")
		return true
	}
	return false
}

// deliverResource 异步交付Resource对象，小体走SHCreateMemStream，大Bytes与多段Parts走零拷贝只读IStream
// 入参: args 请求参数, req HTTP请求, reqCancel 请求取消函数, resource 响应资源
// 返回: bool 取消函数所有权是否已转交responseSpool
func (n *nativeWindow) deliverResource(args *comObject, req *http.Request, reqCancel context.CancelFunc, resource *Resource) bool {
	return n.deliverResourceMethod(args, req.Method, req.Context(), reqCancel, resource)
}

// deliverResourceMethod 按请求方法与上下文异步交付Resource，大Bytes与多段Parts零拷贝直出
// 入参: args 请求参数, method HTTP方法, reqCtx 请求上下文, reqCancel 请求取消函数, resource 响应资源
// 返回: bool 取消函数所有权是否已转交原生流
func (n *nativeWindow) deliverResourceMethod(args *comObject, method string, reqCtx context.Context, reqCancel context.CancelFunc, resource *Resource) bool {
	limit := n.fastMemStreamLimit()
	rawStatus := resource.StatusCode
	if rawStatus == 0 {
		rawStatus = http.StatusOK
	}
	status := normalizeHTTPStatus(rawStatus)
	if !statusAllowsBody(rawStatus) {
		if resource.Body != nil {
			_ = resource.Body.Close()
		}
		hdrWide := encodeResourceHeadersWide(resource, -1, true)
		invokeDiscard(resource.onDone)
		n.deliverNativeStreamWide(args, nil, status, hdrWide, resource.onFail)
		return false
	}
	if resource.Bytes != nil {
		if resource.Body != nil {
			_ = resource.Body.Close()
		}
		hdrWide := encodeResourceHeadersWide(resource, int64(len(resource.Bytes)), false)
		if method == http.MethodHead {
			invokeDiscard(resource.onDone)
			n.deliverNativeStreamWide(args, nil, status, hdrWide, resource.onFail)
			return false
		}
		if int64(len(resource.Bytes)) <= limit {
			stream, err := createMemStream(resource.Bytes)
			invokeDiscard(resource.onDone)
			if err != nil {
				releaseWideBuffer(hdrWide)
				invokeDiscard(resource.onFail)
				if reqCtx.Err() == nil {
					n.reportError(err)
				}
				_ = n.enqueue(func() {
					n.respond(args, nil, 500, "")
					n.finishResource(args)
				})
				return false
			}
			n.deliverNativeStreamWide(args, stream, status, hdrWide, resource.onFail)
			return false
		}
		n.deliverImmutableWide(args, resource.Bytes, nil, int64(len(resource.Bytes)), status, hdrWide, reqCancel, resource.onDone, resource.onFail)
		return true
	}
	if resource.Parts != nil {
		if resource.Body != nil {
			_ = resource.Body.Close()
		}
		total, nonEmpty, single := resourcePartsInfo(resource.Parts)
		hdrWide := encodeResourceHeadersWide(resource, total, false)
		if method == http.MethodHead {
			invokeDiscard(resource.onDone)
			n.deliverNativeStreamWide(args, nil, status, hdrWide, resource.onFail)
			return false
		}
		if total == 0 || (nonEmpty == 1 && total <= 64<<10) {
			var data []byte
			if total > 0 {
				data = single
			}
			stream, err := createMemStream(data)
			invokeDiscard(resource.onDone)
			if err != nil {
				releaseWideBuffer(hdrWide)
				invokeDiscard(resource.onFail)
				if reqCtx.Err() == nil {
					n.reportError(err)
				}
				_ = n.enqueue(func() {
					n.respond(args, nil, 500, "")
					n.finishResource(args)
				})
				return false
			}
			n.deliverNativeStreamWide(args, stream, status, hdrWide, resource.onFail)
			return false
		}
		if nonEmpty == 1 {
			n.deliverImmutableWide(args, single, nil, total, status, hdrWide, reqCancel, resource.onDone, resource.onFail)
		} else {
			n.deliverImmutableWide(args, nil, resource.Parts, total, status, hdrWide, reqCancel, resource.onDone, resource.onFail)
		}
		return true
	}
	if resource.Body == nil {
		invokeDiscard(resource.onDone)
		invokeDiscard(resource.onFail)
		if reqCtx.Err() == nil {
			n.reportError(errors.New("missing resource body"))
		}
		_ = n.enqueue(func() {
			n.respond(args, nil, 500, "")
			n.finishResource(args)
		})
		return false
	}
	size, e := resource.Body.Seek(0, io.SeekEnd)
	if e != nil || size < 0 {
		_ = resource.Body.Close()
		invokeDiscard(resource.onDone)
		invokeDiscard(resource.onFail)
		if reqCtx.Err() == nil {
			if e != nil {
				n.reportError(e)
			} else {
				n.reportError(errors.New("invalid resource stream"))
			}
		}
		_ = n.enqueue(func() {
			n.respond(args, nil, 500, "")
			n.finishResource(args)
		})
		return false
	}
	hdrWide := encodeResourceHeadersWide(resource, size, false)
	if method == http.MethodHead {
		_ = resource.Body.Close()
		invokeDiscard(resource.onDone)
		n.deliverNativeStreamWide(args, nil, status, hdrWide, resource.onFail)
		return false
	}
	direct := &responseSpool{file: resource.Body, size: size, immutable: true, complete: true, refs: 1, cancel: reqCancel, pool: n.app.mta, onDone: resource.onDone}
	defer direct.drop()
	n.deliverWithFailWide(args, direct, status, hdrWide, resource.onFail)
	return true
}

// resourceCallFast 在STA快速直查/__guigo/call协议头并在小请求体时一次内联读入池化缓冲，跳过http.Request与Header迭代器
// 入参: args 请求参数, request WebView2请求对象, method HTTP方法, queryID 查询参数id
func (n *nativeWindow) resourceCallFast(args, request *comObject, method, queryID string) {
	var rawHeaders *comObject
	var token string
	if hresult(com1(request, 9, uintptr(unsafe.Pointer(&rawHeaders)))) == nil && rawHeaders != nil {
		defer release(rawHeaders)
		token = comRequestHeader(rawHeaders, wideHeaderToken)
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(n.bridgeToken)) != 1 {
		n.setResponse(args, nil, 403, "")
		return
	}
	if method != http.MethodPost {
		n.setResponse(args, nil, http.StatusMethodNotAllowed, "")
		return
	}
	calls := n.calls
	if calls == nil {
		n.setResponse(args, nil, http.StatusGone, "")
		return
	}
	meta := callRequestMeta{
		method:        method,
		token:         token,
		queryID:       queryID,
		contentLength: -1,
	}
	if rawHeaders != nil {
		meta.id = comRequestHeader(rawHeaders, wideHeaderID)
		meta.rawName = comRequestHeader(rawHeaders, wideHeaderName)
		meta.rawMode = comRequestHeader(rawHeaders, wideHeaderRaw) == "1"
		meta.format = comRequestHeader(rawHeaders, wideHeaderFormat)
		meta.rawLength = comRequestHeader(rawHeaders, wideHeaderLength)
		meta.contentType = comRequestHeader(rawHeaders, wideHeaderContentType)
	}
	var content *comObject
	if err := hresult(com1(request, 7, uintptr(unsafe.Pointer(&content)))); err != nil {
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	defer release(content)
	parentContext := n.pageCtx
	if parentContext == nil {
		parentContext = n.ctx
	}
	reqCtx, reqCancel := context.WithCancel(parentContext)
	var inlineBufPtr *[]byte
	var inlineBytes []byte
	var body *requestBody
	hasBody := content != nil
	if content != nil {
		var stat streamStat
		if hresult(com2(content, 12, uintptr(unsafe.Pointer(&stat)), 1)) == nil && trustInlineStreamLength(int64(stat.Size), meta.rawLength) {
			meta.contentLength = int64(stat.Size)
		}
		if meta.contentLength >= 0 && meta.contentLength <= inlineRequestBodyLimit {
			bufPtr, count, readErr := readInlineStream(content, meta.contentLength)
			if readErr != nil {
				reqCancel()
				n.reportError(readErr)
				n.setResponse(args, nil, 500, "")
				return
			}
			inlineBufPtr = bufPtr
			if count > 0 {
				inlineBytes = (*bufPtr)[:count]
			} else {
				inlineBytes = []byte{}
			}
		} else {
			body = newRequestBody(n, reqCtx, content, meta.contentLength)
		}
	}
	var deferral *comObject
	if err := hresult(com1(args, 6, uintptr(unsafe.Pointer(&deferral)))); err != nil {
		if body != nil {
			body.closeFromSTA()
		}
		if inlineBufPtr != nil {
			smallBodyPool.Put(inlineBufPtr)
		}
		reqCancel()
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	com0(args, 1)
	if n.resources == nil {
		n.resources = make(map[*comObject]resourceRequest)
	}
	n.resources[args] = resourceRequest{deferral: deferral, body: body, cancel: reqCancel}
	go func() {
		cancelTransferred := false
		defer func() {
			if !cancelTransferred {
				reqCancel()
			}
		}()
		if inlineBufPtr != nil {
			defer smallBodyPool.Put(inlineBufPtr)
		}
		var reader io.Reader
		if body != nil {
			defer body.Close()
			if body.agile {
				pr := acquirePooledReader(body)
				defer pr.release()
				reader = pr
			} else {
				reader = body
			}
		}
		var resource *Resource
		var handlerErr error
		func() {
			defer func() {
				if v := recover(); v != nil {
					handlerErr = fmt.Errorf("resource handler panic: %v", v)
				}
			}()
			resource, handlerErr = n.callResourceMeta(calls, meta, inlineBytes, reader, hasBody)
		}()
		if handlerErr != nil {
			if resource != nil {
				if resource.Body != nil {
					_ = resource.Body.Close()
				}
				invokeDiscard(resource.onDone)
				invokeDiscard(resource.onFail)
			}
			if reqCtx.Err() == nil {
				n.reportError(handlerErr)
			}
			_ = n.enqueue(func() {
				n.respond(args, nil, 500, "")
				n.finishResource(args)
			})
			return
		}
		if resource != nil {
			cancelTransferred = n.deliverResourceMethod(args, method, reqCtx, reqCancel, resource)
			return
		}
		_ = n.enqueue(func() {
			n.respond(args, nil, 500, "")
			n.finishResource(args)
		})
	}()
}

// resourcePreloaded 对FastResourceHandler命中但超出直出阈值或携带流体的资源跳过request.Content与http.Request直接交付零拷贝IStream
// 入参: args 请求参数, method HTTP方法, res 已命中的资源
func (n *nativeWindow) resourcePreloaded(args *comObject, method string, res *Resource) {
	var deferral *comObject
	if err := hresult(com1(args, 6, uintptr(unsafe.Pointer(&deferral)))); err != nil {
		if res.Body != nil {
			_ = res.Body.Close()
		}
		invokeDiscard(res.onDone)
		invokeDiscard(res.onFail)
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	parentContext := n.pageCtx
	if parentContext == nil {
		parentContext = n.ctx
	}
	reqCtx, reqCancel := context.WithCancel(parentContext)
	com0(args, 1)
	if n.resources == nil {
		n.resources = make(map[*comObject]resourceRequest)
	}
	n.resources[args] = resourceRequest{deferral: deferral, cancel: reqCancel}
	go func() {
		cancelTransferred := false
		defer func() {
			if !cancelTransferred {
				reqCancel()
			}
		}()
		cancelTransferred = n.deliverResourceMethod(args, method, reqCtx, reqCancel, res)
	}()
}

// resource 拦截请求，优先执行同源校验、/__guigo/call快速分支与FastResourceHandler同步快路径，未命中时移交后台Goroutine
// 入参: args 资源请求参数
func (n *nativeWindow) resource(args *comObject) {
	var request *comObject
	if err := hresult(com1(args, 3, uintptr(unsafe.Pointer(&request)))); err != nil {
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	defer release(request)
	uri, err := comString(request, 3)
	if err != nil {
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	method, err := comMethodString(request, 5)
	if err != nil {
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	if !localURL(uri) {
		n.setResponse(args, nil, 403, "")
		return
	}
	if isCall, queryID := isCallLocalURL(parsedResourceOrigin, uri); isCall {
		n.resourceCallFast(args, request, method, queryID)
		return
	}
	if n.options.FastResourceHandler != nil && (method == http.MethodGet || method == http.MethodHead) && !isReservedLocalURL(parsedResourceOrigin, uri) {
		fastReq := FastResourceRequest{
			Method: method,
			URL:    uri,
			native: fastResourceHeaders{request: request},
		}
		res, hit, fastErr := invokeFastResourceHandler(n.options.FastResourceHandler, &fastReq)
		if fastErr != nil {
			if res != nil && res.Body != nil {
				_ = res.Body.Close()
			}
			n.reportError(fastErr)
			n.setResponse(args, nil, 500, "")
			return
		}
		if hit && res != nil {
			if n.tryRespondFast(args, method, res) {
				return
			}
			n.resourcePreloaded(args, method, res)
			return
		}
	}
	var content *comObject
	if err := hresult(com1(request, 7, uintptr(unsafe.Pointer(&content)))); err != nil {
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	defer release(content)
	parentContext := n.pageCtx
	calls := n.calls
	if parentContext == nil {
		parentContext = n.ctx
	}
	reqCtx, reqCancel := context.WithCancel(parentContext)
	var body *requestBody
	var input io.Reader
	var bodyLength int64 = -1
	if content != nil {
		var stat streamStat
		if hresult(com2(content, 12, uintptr(unsafe.Pointer(&stat)), 1)) == nil && int64(stat.Size) >= 0 {
			bodyLength = int64(stat.Size)
		}
		body = newRequestBody(n, reqCtx, content, bodyLength)
		input = body
	}
	req, err := http.NewRequestWithContext(reqCtx, method, uri, input)
	if err != nil {
		if body != nil {
			body.closeFromSTA()
		}
		reqCancel()
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	req.RequestURI = req.URL.RequestURI()
	if body != nil {
		req.ContentLength = bodyLength
	}
	var headers, iterator *comObject
	if hresult(com1(request, 9, uintptr(unsafe.Pointer(&headers)))) == nil && headers != nil {
		if hresult(com1(headers, 8, uintptr(unsafe.Pointer(&iterator)))) == nil && iterator != nil {
			var has int32
			if hresult(com1(iterator, 4, uintptr(unsafe.Pointer(&has)))) == nil {
				for has != 0 {
					var key, value *uint16
					if hresult(com2(iterator, 3, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&value)))) != nil {
						break
					}
					req.Header.Add(windows.UTF16PtrToString(key), windows.UTF16PtrToString(value))
					procCoTaskMemFree.Call(uintptr(unsafe.Pointer(key)))
					procCoTaskMemFree.Call(uintptr(unsafe.Pointer(value)))
					has = 0
					if hresult(com1(iterator, 5, uintptr(unsafe.Pointer(&has)))) != nil {
						break
					}
				}
			}
			release(iterator)
		}
		release(headers)
	}
	var deferral *comObject
	if err := hresult(com1(args, 6, uintptr(unsafe.Pointer(&deferral)))); err != nil {
		if body != nil {
			body.closeFromSTA()
		}
		reqCancel()
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	com0(args, 1)
	if n.resources == nil {
		n.resources = make(map[*comObject]resourceRequest)
	}
	n.resources[args] = resourceRequest{deferral: deferral, body: body, cancel: reqCancel}
	go func() {
		cancelTransferred := false
		defer func() {
			if !cancelTransferred {
				reqCancel()
			}
		}()
		if body != nil {
			defer body.Close()
		}
		if isReservedPath(req.URL.Path) && req.URL.Path != "/__guigo/call" {
			_ = n.enqueue(func() {
				n.respond(args, nil, 404, "")
				n.finishResource(args)
			})
			return
		}
		if n.options.ResourceHandler != nil || req.URL.Path == "/__guigo/call" {
			var resource *Resource
			var handlerErr error
			func() {
				defer func() {
					if v := recover(); v != nil {
						handlerErr = fmt.Errorf("resource handler panic: %v", v)
					}
				}()
				if req.URL.Path == "/__guigo/call" {
					resource, handlerErr = n.callResource(calls, req)
				} else {
					resource, handlerErr = n.options.ResourceHandler(req)
				}
			}()
			if handlerErr != nil {
				if resource != nil {
					if resource.Body != nil {
						_ = resource.Body.Close()
					}
					invokeDiscard(resource.onDone)
					invokeDiscard(resource.onFail)
				}
				if req.Context().Err() == nil {
					n.reportError(handlerErr)
				}
				_ = n.enqueue(func() {
					n.respond(args, nil, 500, "")
					n.finishResource(args)
				})
				return
			}
			if resource != nil {
				cancelTransferred = n.deliverResource(args, req, reqCancel, resource)
				return
			}
		}
		w := &resourceWriter{ctx: req.Context(), method: req.Method, temporary: &n.temporary, mta: n.app.mta, header: make(http.Header)}
		func() {
			defer func() {
				if v := recover(); v != nil {
					w.err = fmt.Errorf("resource handler panic: %v", v)
				}
			}()
			if fh, ok := n.options.Handler.(fileHandler); ok {
				if strings.HasSuffix(req.URL.Path, "/index.html") {
					req.URL.Path = strings.TrimSuffix(req.URL.Path, "index.html")
					req.URL.RawPath = ""
				}
				if tryServeFSStream(w, w, req, fh.fsys) {
					return
				}
			}
			n.options.Handler.ServeHTTP(w, req)
		}()
		if w.err != nil {
			if w.direct != nil {
				_ = w.direct.Close()
			}
			if w.spool != nil {
				w.spool.finish(w.err)
				w.spool.drop()
			}
			if !errors.Is(w.err, os.ErrClosed) && req.Context().Err() == nil {
				n.reportError(w.err)
			}
			_ = n.enqueue(func() {
				n.respond(args, nil, 500, "")
				n.finishResource(args)
			})
			return
		}
		if w.direct != nil {
			hdrWide := encodeHeadersWide(w.header)
			if req.Method == http.MethodHead {
				_ = w.direct.Close()
				n.deliverNativeStreamWide(args, nil, w.status, hdrWide, nil)
				return
			}
			if w.directSize <= min(n.fastMemStreamLimit(), memStreamTierLargeSize) {
				var data []byte
				var bufPtr *[]byte
				tier := -1
				if w.directSize > 0 {
					bufPtr, tier = memStreamPool.acquire(w.directSize)
					data = (*bufPtr)[:int(w.directSize)]
				}
				_, readErr := w.direct.Seek(0, io.SeekStart)
				if readErr == nil && len(data) > 0 {
					_, readErr = io.ReadFull(w.direct, data)
				}
				_ = w.direct.Close()
				if readErr == nil {
					stream, streamErr := createMemStream(data)
					memStreamPool.release(tier, bufPtr)
					if streamErr == nil {
						n.deliverNativeStreamWide(args, stream, w.status, hdrWide, nil)
						return
					}
					releaseWideBuffer(hdrWide)
					if req.Context().Err() == nil {
						n.reportError(streamErr)
					}
					_ = n.enqueue(func() {
						n.respond(args, nil, 500, "")
						n.finishResource(args)
					})
					return
				}
				memStreamPool.release(tier, bufPtr)
				releaseWideBuffer(hdrWide)
				if req.Context().Err() == nil {
					n.reportError(readErr)
				}
				_ = n.enqueue(func() {
					n.respond(args, nil, 500, "")
					n.finishResource(args)
				})
				return
			}
			direct := &responseSpool{file: w.direct, size: w.directSize, immutable: true, complete: true, refs: 1, cancel: reqCancel, pool: n.app.mta}
			cancelTransferred = true
			defer direct.drop()
			n.deliverWithFailWide(args, direct, w.status, hdrWide, nil)
			return
		}
		w.WriteHeader(200)
		hdrWide := encodeHeadersWide(w.header)
		if w.spool == nil {
			if req.Method == http.MethodHead || w.noBody {
				n.deliverNativeStreamWide(args, nil, w.status, hdrWide, nil)
				return
			}
			stream, streamErr := createMemStream(nil)
			if streamErr == nil {
				n.deliverNativeStreamWide(args, stream, w.status, hdrWide, nil)
				return
			}
			empty := &responseSpool{immutable: true, complete: true, refs: 1, cancel: reqCancel, pool: n.app.mta}
			cancelTransferred = true
			defer empty.drop()
			n.deliverWithFailWide(args, empty, w.status, hdrWide, nil)
			return
		}
		defer w.spool.drop()
		w.spool.finish(nil)
		if req.Method == http.MethodHead {
			n.deliverNativeStreamWide(args, nil, w.status, hdrWide, nil)
			return
		}
		if w.spool.file == nil && int64(len(w.spool.memory)) <= n.fastMemStreamLimit() {
			stream, streamErr := createMemStream(w.spool.memory)
			if streamErr == nil {
				n.deliverNativeStreamWide(args, stream, w.status, hdrWide, nil)
				return
			}
		}
		w.spool.mu.Lock()
		w.spool.cancel = reqCancel
		w.spool.mu.Unlock()
		cancelTransferred = true
		n.deliverWithFailWide(args, w.spool, w.status, hdrWide, nil)
	}()
}

// deliverNativeStreamWide 将已就绪原生流及后台预编码UTF16响应头投递到STA线程，失败时执行清理回调
// 入参: args 请求参数, stream 原生流, status 状态码, hdrWide 池化UTF16响应头缓冲, onFail 失败释放回调
func (n *nativeWindow) deliverNativeStreamWide(args, stream *comObject, status int, hdrWide *wideBuffer, onFail func()) {
	if n.isClosed() {
		release(stream)
		releaseWideBuffer(hdrWide)
		invokeDiscard(onFail)
		return
	}
	status = normalizeHTTPStatus(status)
	if err := n.enqueueCleanup(func() {
		defer release(stream)
		defer releaseWideBuffer(hdrWide)
		entry, ok := n.resources[args]
		if !ok {
			invokeDiscard(onFail)
			return
		}
		entry.delivered = true
		n.resources[args] = entry
		defer n.finishResource(args)
		if !n.setResponseWide(args, stream, status, hdrWide) {
			invokeDiscard(onFail)
		}
	}, func() {
		release(stream)
		releaseWideBuffer(hdrWide)
		invokeDiscard(onFail)
	}); err != nil {
		release(stream)
		releaseWideBuffer(hdrWide)
		invokeDiscard(onFail)
	}
}

// deliverNativeStream 将已就绪的纯内存或空原生流投递到STA线程响应请求，失败时执行清理回调
// 入参: args 请求参数, stream 原生流, status 状态码, headerText 已格式化响应头, onFail 失败释放回调
func (n *nativeWindow) deliverNativeStream(args, stream *comObject, status int, headerText string, onFail func()) {
	var hdrWide *wideBuffer
	if headerText != "" {
		hdrWide = acquireWideString(headerText)
	}
	n.deliverNativeStreamWide(args, stream, status, hdrWide, onFail)
}

// deliverImmutableWide 将不可变单块或多段只读切片零拷贝封装为无spool锁MTA原生流交付WebView2
// 入参: args 请求参数, mem 单块只读切片, parts 多段只读切片, size 总字节数, status 状态码, hdrWide 池化UTF16响应头缓冲, reqCancel 请求取消函数, onDone 流释放后回调, onFail 投递失败回调
func (n *nativeWindow) deliverImmutableWide(args *comObject, mem []byte, parts [][]byte, size int64, status int, hdrWide *wideBuffer, reqCancel context.CancelFunc, onDone, onFail func()) {
	if n.isClosed() {
		releaseWideBuffer(hdrWide)
		if reqCancel != nil {
			reqCancel()
		}
		invokeDiscard(onDone)
		invokeDiscard(onFail)
		return
	}
	stream, err := newImmutableNativeStream(n.app.mta, mem, parts, size, reqCancel, onDone)
	if err != nil {
		releaseWideBuffer(hdrWide)
		invokeDiscard(onFail)
		if n.ctx.Err() == nil {
			n.reportError(err)
		}
		_ = n.enqueue(func() {
			n.respond(args, nil, 500, "")
			n.finishResource(args)
		})
		return
	}
	n.deliverNativeStreamWide(args, stream, status, hdrWide, onFail)
}

// deliverWithFailWide 把完整可读资源通过MTA原生流和预编码UTF16响应头交给WebView2，不在内存复制整个响应
// 入参: args 请求参数, spool 响应存储, status 状态码, hdrWide 池化UTF16响应头缓冲, onFail 失败释放回调
func (n *nativeWindow) deliverWithFailWide(args *comObject, spool *responseSpool, status int, hdrWide *wideBuffer, onFail func()) {
	if n.isClosed() {
		releaseWideBuffer(hdrWide)
		invokeDiscard(onFail)
		return
	}
	stream, err := spool.native(0)
	if err != nil {
		releaseWideBuffer(hdrWide)
		invokeDiscard(onFail)
		if n.ctx.Err() == nil {
			n.reportError(err)
		}
		_ = n.enqueue(func() {
			n.respond(args, nil, 500, "")
			n.finishResource(args)
		})
		return
	}
	n.deliverNativeStreamWide(args, stream, status, hdrWide, onFail)
}

// finishResource 完成原生异步资源请求并在未交付原生流时取消请求上下文
// 入参: args 请求参数
func (n *nativeWindow) finishResource(args *comObject) {
	if request, ok := n.resources[args]; ok {
		delete(n.resources, args)
		if !request.delivered && request.cancel != nil {
			request.cancel()
		}
		if request.body != nil {
			request.body.closeFromSTA()
		}
		com0(request.deferral, 3)
		release(request.deferral)
		release(args)
	}
}

// setResponseWide 使用预缓存状态文本与已编码UTF16响应头缓冲写入单次WebView2资源响应
// 入参: args 请求参数, stream 响应流, status 状态码, headers 池化UTF16响应头缓冲
// 返回: bool 是否成功交付原生响应
func (n *nativeWindow) setResponseWide(args, stream *comObject, status int, headers *wideBuffer) bool {
	env := n.env()
	if env == nil {
		return false
	}
	status = normalizeHTTPStatus(status)
	hdrPtr := wideEmpty
	if headers != nil && len(headers.data) > 0 {
		hdrPtr = &headers.data[0]
	}
	var response *comObject
	hr := com5(env, 4, uintptr(unsafe.Pointer(stream)), uintptr(status), uintptr(unsafe.Pointer(wideStatusText(status))), uintptr(unsafe.Pointer(hdrPtr)), uintptr(unsafe.Pointer(&response)))
	runtime.KeepAlive(headers)
	if err := hresult(hr); err != nil {
		if n.ctx.Err() == nil {
			n.reportError(err)
		}
		return false
	}
	defer release(response)
	if err := hresult(com1(args, 5, uintptr(unsafe.Pointer(response)))); err != nil {
		if n.ctx.Err() == nil {
			n.reportError(err)
		}
		return false
	}
	return true
}

// setResponse 为单次WebView2资源请求写入原生响应，使用预缓存状态文本与池化UTF16头缓冲
// 入参: args 请求参数, stream 响应流, status 状态码, headers 响应头文本
// 返回: bool 是否成功交付原生响应
func (n *nativeWindow) setResponse(args, stream *comObject, status int, headers string) bool {
	if headers == "" {
		return n.setResponseWide(args, stream, status, nil)
	}
	hdrBuf := acquireWideString(headers)
	ok := n.setResponseWide(args, stream, status, hdrBuf)
	releaseWideBuffer(hdrBuf)
	return ok
}

// respond 创建WebView2资源响应
// 入参: args 请求参数, stream 响应流, status 状态码, headers 响应头文本
// 返回: bool 是否成功交付原生响应
func (n *nativeWindow) respond(args, stream *comObject, status int, headers string) bool {
	if _, ok := n.resources[args]; !ok {
		return false
	}
	return n.setResponse(args, stream, status, headers)
}
