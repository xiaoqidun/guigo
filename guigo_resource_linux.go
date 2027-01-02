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

//go:build !android && (amd64 || arm64)

package guigo

import (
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
	"unsafe"

	"golang.org/x/sys/unix"
)

// linuxPipeCopySize 定义非内存管道响应拷贝使用的池化大缓冲尺寸
const linuxPipeCopySize = 256 << 10

// Linux请求头同步遍历目标、零拷贝固定内存句柄表、池化读写缓冲及预缓存零结尾C字符串表
var (
	linuxHeaderTarget http.Header
	linuxPinnedBytes  sync.Map
	linuxBytesSeq     atomic.Uintptr
	linuxPipeCopyPool = sync.Pool{
		New: func() any {
			b := make([]byte, linuxPipeCopySize)
			return &b
		},
	}
	linuxCStringPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 256)
			return &b
		},
	}
	cstrStatusTexts           [600]*byte
	cstrEmpty                 = linuxCString("")
	cstrGuigoDone             = linuxCString("guigo-done")
	cstrOctetStream           = linuxCString("application/octet-stream")
	cstrAppJSON               = linuxCString("application/json")
	cstrTextPlain             = linuxCString("text/plain")
	cstrTextHTML              = linuxCString("text/html; charset=utf-8")
	cstrImageSVG              = linuxCString("image/svg+xml")
	cstrNoStore               = linuxCString("no-store")
	cstrBytes                 = linuxCString("bytes")
	cstrOne                   = linuxCString("1")
	cstrHeaderToken           = linuxCString("X-Guigo-Token")
	cstrHeaderID              = linuxCString("X-Guigo-Id")
	cstrHeaderName            = linuxCString("X-Guigo-Name")
	cstrHeaderRaw             = linuxCString("X-Guigo-Raw")
	cstrHeaderFormat          = linuxCString("X-Guigo-Format")
	cstrHeaderLength          = linuxCString("X-Guigo-Length")
	cstrHeaderError           = linuxCString("X-Guigo-Error")
	cstrHeaderContentType     = linuxCString("Content-Type")
	cstrHeaderContentLength   = linuxCString("Content-Length")
	cstrHeaderCacheControl    = linuxCString("Cache-Control")
	cstrHeaderETag            = linuxCString("ETag")
	cstrHeaderRange           = linuxCString("Range")
	cstrHeaderIfNoneMatch     = linuxCString("If-None-Match")
	cstrHeaderIfModifiedSince = linuxCString("If-Modified-Since")
	cstrHeaderOrigin          = linuxCString("Origin")
	cstrHeaderReferer         = linuxCString("Referer")
	cstrHeaderSecFetchMode    = linuxCString("Sec-Fetch-Mode")
	cstrHeaderSecFetchDest    = linuxCString("Sec-Fetch-Dest")
	cstrHeaderSecFetchSite    = linuxCString("Sec-Fetch-Site")
	cstrHeaderAccept          = linuxCString("Accept")
	cstrHeaderAcceptEncoding  = linuxCString("Accept-Encoding")
	cstrHeaderUserAgent       = linuxCString("User-Agent")
	cstrHeaderAcceptRanges    = linuxCString("Accept-Ranges")
	cstrHeaderLastModified    = linuxCString("Last-Modified")
)

// fastResourceHeaders 保存Linux同步快路径按需懒加载的原生请求与SoupMessageHeaders句柄
type fastResourceHeaders struct {
	request      uintptr
	headers      uintptr
	headersReady bool
}

// pinnedLinuxBytes 保存零拷贝GMemoryInputStream固定内存句柄、引用计数与释放回调
type pinnedLinuxBytes struct {
	pin    runtime.Pinner
	refs   atomic.Int32
	onDone func()
	keep   [][]byte
}

// linuxHeaderSpec 聚合http.Header与扁平头字段，支持免Clone与零Header映射直出
type linuxHeaderSpec struct {
	header        http.Header
	contentType   string
	cacheControl  string
	etag          string
	rawHeaders    string
	contentLength int64
	omitLength    bool
}

// linuxInput 持有原生请求流、取消标识与256KiB池化预读缓冲以减少FFI调用次数
type linuxInput struct {
	mu          sync.Mutex
	closed      bool
	activeReads int
	stream      uintptr
	cancel      uintptr
	stop        func() bool
	bufPtr      *[]byte
	buf         []byte
	pos         int
	end         int
}

// linuxWriter 把HTTP响应直接写入原生管道
type linuxWriter struct {
	window  *nativeWindow
	request uintptr
	method  string
	ctx     context.Context
	header  http.Header
	status  int
	noBody  bool
	pipe    *os.File
	err     error
	stop    func() bool
}

// init 预缓存标准HTTP状态码对应的零结尾C字符串只读指针表
func init() {
	for code := 200; code < len(cstrStatusTexts); code++ {
		if text := http.StatusText(code); text != "" {
			cstrStatusTexts[code] = linuxCString(text)
		}
	}
}

// linuxCString 构造以零结尾的静态只读C字符串指针，供高频FFI零拷贝复用
// 入参: s 源字符串
// 返回: *byte 零结尾字节指针
func linuxCString(s string) *byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return &b[0]
}

// linuxStatusText 查表返回状态码对应的预缓存零结尾C字符串指针
// 入参: status 已规范化HTTP状态码
// 返回: *byte 零结尾状态文本指针
func linuxStatusText(status int) *byte {
	if status >= 0 && status < len(cstrStatusTexts) && cstrStatusTexts[status] != nil {
		return cstrStatusTexts[status]
	}
	return cstrEmpty
}

// lookupLinuxHeaderName 返回常见HTTP头名对应的预缓存零结尾指针，未命中返回nil
// 入参: name HTTP头名
// 返回: *byte 预缓存零结尾指针
func lookupLinuxHeaderName(name string) *byte {
	switch name {
	case "Content-Type":
		return cstrHeaderContentType
	case "Content-Length":
		return cstrHeaderContentLength
	case "Cache-Control":
		return cstrHeaderCacheControl
	case "ETag":
		return cstrHeaderETag
	case "Range":
		return cstrHeaderRange
	case "If-None-Match":
		return cstrHeaderIfNoneMatch
	case "If-Modified-Since":
		return cstrHeaderIfModifiedSince
	case "Origin":
		return cstrHeaderOrigin
	case "Referer":
		return cstrHeaderReferer
	case "Sec-Fetch-Mode":
		return cstrHeaderSecFetchMode
	case "Sec-Fetch-Dest":
		return cstrHeaderSecFetchDest
	case "Sec-Fetch-Site":
		return cstrHeaderSecFetchSite
	case "Accept":
		return cstrHeaderAccept
	case "Accept-Encoding":
		return cstrHeaderAcceptEncoding
	case "User-Agent":
		return cstrHeaderUserAgent
	case "Accept-Ranges":
		return cstrHeaderAcceptRanges
	case "Last-Modified":
		return cstrHeaderLastModified
	case "X-Guigo-Token":
		return cstrHeaderToken
	case "X-Guigo-Id":
		return cstrHeaderID
	case "X-Guigo-Name":
		return cstrHeaderName
	case "X-Guigo-Raw":
		return cstrHeaderRaw
	case "X-Guigo-Format":
		return cstrHeaderFormat
	case "X-Guigo-Length":
		return cstrHeaderLength
	case "X-Guigo-Error":
		return cstrHeaderError
	default:
		return nil
	}
}

// lookupLinuxHeaderValue 返回高频HTTP头值对应的预缓存零结尾指针，未命中返回nil
// 入参: value HTTP头值
// 返回: *byte 预缓存零结尾指针
func lookupLinuxHeaderValue(value string) *byte {
	switch value {
	case "":
		return cstrEmpty
	case "application/octet-stream":
		return cstrOctetStream
	case "application/json":
		return cstrAppJSON
	case "text/plain":
		return cstrTextPlain
	case "text/html; charset=utf-8":
		return cstrTextHTML
	case "image/svg+xml":
		return cstrImageSVG
	case "no-store":
		return cstrNoStore
	case "bytes":
		return cstrBytes
	case "1":
		return cstrOne
	default:
		return nil
	}
}

// withLinuxCString 使用栈上小缓冲或池化缓冲将Go字符串临时转为零结尾C字符串，免堆分配
// 入参: s 源字符串, fn 消费零结尾指针的回调
func withLinuxCString(s string, fn func(*byte)) {
	if len(s) == 0 {
		fn(cstrEmpty)
		return
	}
	if len(s) < 128 {
		var stack [128]byte
		copy(stack[:], s)
		stack[len(s)] = 0
		fn(&stack[0])
		runtime.KeepAlive(&stack)
		return
	}
	bufPtr := linuxCStringPool.Get().(*[]byte)
	buf := append((*bufPtr)[:0], s...)
	buf = append(buf, 0)
	*bufPtr = buf
	fn(&buf[0])
	runtime.KeepAlive(bufPtr)
	if cap(buf) <= maxPooledLinuxMsgCap {
		*bufPtr = buf[:0]
		linuxCStringPool.Put(bufPtr)
	}
}

// appendLinuxHeaderKeyPtr 向SoupMessageHeaders追加已知静态零结尾键名的HTTP响应头
// 入参: nativeHeaders 原生响应头句柄, keyPtr 零结尾键名指针, value 响应头值
func appendLinuxHeaderKeyPtr(nativeHeaders uintptr, keyPtr *byte, value string) {
	if valPtr := lookupLinuxHeaderValue(value); valPtr != nil {
		webkit.HeadersAppend(nativeHeaders, keyPtr, valPtr)
		return
	}
	withLinuxCString(value, func(valPtr *byte) {
		webkit.HeadersAppend(nativeHeaders, keyPtr, valPtr)
	})
}

// appendLinuxHeader 向SoupMessageHeaders追加HTTP响应头，优先命中静态头名与栈缓冲避免堆分配
// 入参: nativeHeaders 原生响应头句柄, key 响应头键名, value 响应头值
func appendLinuxHeader(nativeHeaders uintptr, key, value string) {
	if keyPtr := lookupLinuxHeaderName(key); keyPtr != nil {
		appendLinuxHeaderKeyPtr(nativeHeaders, keyPtr, value)
		return
	}
	withLinuxCString(key, func(keyPtr *byte) {
		appendLinuxHeaderKeyPtr(nativeHeaders, keyPtr, value)
	})
}

// setLinuxResponseType 设置WebKit响应Content-Type，优先命中静态常量指针或栈缓冲
// 入参: response 原生响应句柄, contentType 内容类型
func setLinuxResponseType(response uintptr, contentType string) {
	if ctPtr := lookupLinuxHeaderValue(contentType); ctPtr != nil {
		webkit.ResponseType(response, ctPtr)
		return
	}
	withLinuxCString(contentType, func(ctPtr *byte) {
		webkit.ResponseType(response, ctPtr)
	})
}

// linuxBytesFree 作为GBytes释放通知回调，在所有分片释放后解除Pin并触发完成钩子
// 入参: handle 固定内存句柄编号
func linuxBytesFree(handle uintptr) {
	if value, ok := linuxPinnedBytes.LoadAndDelete(handle); ok {
		releasePinnedLinuxBytes(value.(*pinnedLinuxBytes))
	}
}

// releasePinnedLinuxBytes 递减零拷贝固定内存引用计数并在归零时Unpin与触发onDone
// 入参: holder 固定内存持有者
func releasePinnedLinuxBytes(holder *pinnedLinuxBytes) {
	if holder.refs.Add(-1) == 0 {
		holder.pin.Unpin()
		holder.keep = nil
		invokeDiscard(holder.onDone)
	}
}

// newLinuxPinnedStream 通过g_bytes_new_with_free_func精确1对1句柄构造单段或多段零拷贝GMemoryInputStream
// 入参: parts 只读字节分片列表, onDone 流释放后回调
// 返回: uintptr 原生GInputStream句柄, bool 是否成功构造内存流
func newLinuxPinnedStream(parts [][]byte, onDone func()) (uintptr, bool) {
	total, nonEmpty, single := resourcePartsInfo(parts)
	if total == 0 {
		stream := glib.MemoryInput()
		if stream == 0 {
			return 0, false
		}
		invokeDiscard(onDone)
		return stream, true
	}
	if nonEmpty == 1 && glib.BytesNewWithFreeFunc != nil && glib.MemoryInputFromBytes != nil && glib.BytesUnref != nil {
		holder := &pinnedLinuxBytes{keep: [][]byte{single}}
		holder.refs.Store(2)
		holder.pin.Pin(&single[0])
		id := linuxBytesSeq.Add(1)
		linuxPinnedBytes.Store(id, holder)
		gbytes := glib.BytesNewWithFreeFunc(unsafe.Pointer(&single[0]), uintptr(len(single)), linuxCallbacks.bytesFree, id)
		if gbytes == 0 {
			linuxPinnedBytes.Delete(id)
			holder.pin.Unpin()
			holder.keep = nil
			return 0, false
		}
		stream := glib.MemoryInputFromBytes(gbytes)
		glib.BytesUnref(gbytes)
		if stream == 0 {
			if _, loaded := linuxPinnedBytes.LoadAndDelete(id); loaded {
				releasePinnedLinuxBytes(holder)
			}
			releasePinnedLinuxBytes(holder)
			return 0, false
		}
		holder.onDone = onDone
		releasePinnedLinuxBytes(holder)
		return stream, true
	}
	if glib.BytesNewWithFreeFunc != nil && glib.MemoryInputAddBytes != nil && glib.MemoryInput != nil && glib.BytesUnref != nil {
		stream := glib.MemoryInput()
		if stream == 0 {
			return 0, false
		}
		holder := &pinnedLinuxBytes{keep: make([][]byte, 0, nonEmpty)}
		holder.refs.Store(int32(nonEmpty) + 1)
		attached := 0
		for _, part := range parts {
			if len(part) == 0 {
				continue
			}
			holder.pin.Pin(&part[0])
			holder.keep = append(holder.keep, part)
			id := linuxBytesSeq.Add(1)
			linuxPinnedBytes.Store(id, holder)
			gbytes := glib.BytesNewWithFreeFunc(unsafe.Pointer(&part[0]), uintptr(len(part)), linuxCallbacks.bytesFree, id)
			if gbytes == 0 {
				linuxPinnedBytes.Delete(id)
				glib.Unref(stream)
				unattached := int32(nonEmpty - attached + 1)
				if holder.refs.Add(-unattached) == 0 {
					holder.pin.Unpin()
					holder.keep = nil
				}
				return 0, false
			}
			glib.MemoryInputAddBytes(stream, gbytes)
			glib.BytesUnref(gbytes)
			attached++
		}
		holder.onDone = onDone
		releasePinnedLinuxBytes(holder)
		return stream, true
	}
	if nonEmpty == 1 {
		stream := newLinuxMemoryStream(single)
		if stream != 0 {
			invokeDiscard(onDone)
			return stream, true
		}
	}
	return 0, false
}

// linuxHeaderSpecFromResource 从Resource提取无需克隆Header的响应头规格
// 入参: res 资源响应, contentLength 待补齐长度，负值不补齐, omitLength 是否剔除Content-Length
// 返回: linuxHeaderSpec 响应头规格
func linuxHeaderSpecFromResource(res *Resource, contentLength int64, omitLength bool) linuxHeaderSpec {
	return linuxHeaderSpec{
		header:        res.Header,
		contentType:   res.ContentType,
		cacheControl:  res.CacheControl,
		etag:          res.ETag,
		rawHeaders:    res.RawHeaders,
		contentLength: contentLength,
		omitLength:    omitLength,
	}
}

// applyLinuxHeaderSpecToMap 将响应头规格写入标准http.Header，供管道回退路径使用
// 入参: dst 目标响应头映射, spec 响应头规格
func applyLinuxHeaderSpecToMap(dst http.Header, spec linuxHeaderSpec) {
	hasCT, hasCC, hasETag, hasLength := false, false, false, false
	for key, values := range spec.header {
		if !validHeaderKey(key) {
			continue
		}
		isLength := strings.EqualFold(key, "Content-Length")
		if isLength && spec.omitLength {
			continue
		}
		isCT := strings.EqualFold(key, "Content-Type")
		isCC := strings.EqualFold(key, "Cache-Control")
		isETag := strings.EqualFold(key, "ETag")
		for _, v := range values {
			if !validHeaderValue(v) {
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
			dst.Add(key, v)
		}
	}
	if spec.rawHeaders != "" {
		iterateRawHeaders(spec.rawHeaders, func(key, value string) {
			if headerHasValidKey(spec.header, key) {
				return
			}
			if strings.EqualFold(key, "Content-Length") {
				if spec.omitLength {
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
			dst.Add(key, value)
		})
	}
	if !hasCT && spec.contentType != "" && validHeaderValue(spec.contentType) {
		dst.Set("Content-Type", spec.contentType)
	}
	if !hasCC && spec.cacheControl != "" && validHeaderValue(spec.cacheControl) {
		dst.Set("Cache-Control", spec.cacheControl)
	}
	if !hasETag && spec.etag != "" && validHeaderValue(spec.etag) {
		dst.Set("ETag", spec.etag)
	}
	if !spec.omitLength && !hasLength && spec.contentLength >= 0 {
		dst.Set("Content-Length", strconv.FormatInt(spec.contentLength, 10))
	}
}

// normalizeLinuxStatus 规范化Linux原生HTTP响应状态码
// 入参: status 原始状态码
// 返回: int 合法状态码
func normalizeLinuxStatus(status int) int {
	if status == 0 {
		return http.StatusOK
	}
	if status < 200 || status > 599 {
		return http.StatusInternalServerError
	}
	return status
}

// newLinuxMemoryStream 使用GMemoryInputStream零管道构造只读字节输入流
// 入参: data 只读字节切片
// 返回: uintptr 原生GInputStream句柄，失败返回0
func newLinuxMemoryStream(data []byte) uintptr {
	if len(data) == 0 {
		return glib.MemoryInput()
	}
	if glib.MemoryInputFromBytes == nil || glib.BytesNew == nil {
		return 0
	}
	bytesObj := glib.BytesNew(unsafe.Pointer(&data[0]), uintptr(len(data)))
	runtime.KeepAlive(data)
	if bytesObj == 0 {
		return 0
	}
	stream := glib.MemoryInputFromBytes(bytesObj)
	glib.BytesUnref(bytesObj)
	return stream
}

// stripFragment 移除URL中的片段标识以便与请求地址比较
// 入参: raw 原始地址
// 返回: string 去除片段后的地址
func stripFragment(raw string) string {
	if index := strings.IndexByte(raw, '#'); index >= 0 {
		return raw[:index]
	}
	return raw
}

// linuxNavigationRequest 判断自定义协议请求是否属于主文档导航，优先依据Fetch元数据并在缺失时回退WebKit导航状态
// 入参: req 已解析请求头的HTTP请求, uri 原始请求地址, navigating 是否处于主框架导航阶段, navigatingURI 待匹配导航地址
// 返回: bool 是否为主文档导航请求
func linuxNavigationRequest(req *http.Request, uri string, navigating bool, navigatingURI string) bool {
	if req.URL.Path == "/__guigo/call" {
		return false
	}
	mode := req.Header.Get("Sec-Fetch-Mode")
	dest := req.Header.Get("Sec-Fetch-Dest")
	if mode != "" || dest != "" {
		if strings.EqualFold(dest, "document") {
			return mode == "" || strings.EqualFold(mode, "navigate")
		}
		if dest == "" && strings.EqualFold(mode, "navigate") {
			return true
		}
		return false
	}
	if navigating {
		return true
	}
	return navigatingURI != "" && stripFragment(uri) == navigatingURI
}

// isLinuxPeerCanceled 判断写端错误是否来自WebKit取消单个请求关闭读端
// 入参: err 写入错误
// 返回: bool 是否为对端取消
func isLinuxPeerCanceled(err error) bool {
	return errors.Is(err, unix.EPIPE) || errors.Is(err, os.ErrClosed) || errors.Is(err, io.ErrClosedPipe)
}

// linuxRequestHeaderPtr 按预缓存零结尾头名指针直接查询单条WebKit请求头，避免整表枚举与堆复制
// 入参: headers 原生SoupMessageHeaders句柄, name 零结尾请求头名称指针
// 返回: string 请求头值，不存在返回空字符串
func linuxRequestHeaderPtr(headers uintptr, name *byte) string {
	if headers == 0 || name == nil {
		return ""
	}
	return nativeString(webkit.HeadersGetOne(headers, name))
}

// linuxRequestHeader 按名称直接查询单条WebKit请求头，优先命中静态头名指针
// 入参: headers 原生SoupMessageHeaders句柄, name 请求头名称
// 返回: string 请求头值，不存在返回空字符串
func linuxRequestHeader(headers uintptr, name string) string {
	if headers == 0 {
		return ""
	}
	if namePtr := lookupLinuxHeaderName(name); namePtr != nil {
		return nativeString(webkit.HeadersGetOne(headers, namePtr))
	}
	var out string
	withLinuxCString(name, func(namePtr *byte) {
		out = nativeString(webkit.HeadersGetOne(headers, namePtr))
	})
	return out
}

// linuxHeaders 复制请求头到Go对象
// 入参: key 字段名, value 字段值, data 用户数据
func linuxHeaders(key, value *byte, data uintptr) {
	if linuxHeaderTarget != nil {
		linuxHeaderTarget.Add(nativeString(key), nativeString(value))
	}
}

// extractLinuxFileFD 提取具体*os.File底层普通文件描述符及本地路径，严禁绕过自定义流包装器且不改变句柄状态
// 入参: body 可寻址只读流
// 返回: int 文件描述符, string 本地路径, bool 是否提取成功
func extractLinuxFileFD(body io.ReadSeekCloser) (int, string, bool) {
	f, ok := body.(*os.File)
	if !ok || f == nil {
		return -1, "", false
	}
	raw, err := f.SyscallConn()
	if err != nil {
		return -1, "", false
	}
	fd := -1
	if ctrlErr := raw.Control(func(u uintptr) { fd = int(u) }); ctrlErr != nil || fd < 0 {
		return -1, "", false
	}
	return fd, f.Name(), true
}

// attachLinuxStreamOnDone 通过g_object_set_data_full将完成回调绑定至原生GInputStream销毁生命周期
// 入参: stream 原生GInputStream句柄, onDone 流释放后回调
// 返回: bool 是否成功绑定
func attachLinuxStreamOnDone(stream uintptr, onDone func()) bool {
	if onDone == nil {
		return true
	}
	if stream == 0 || glib.ObjectSetDataFull == nil {
		return false
	}
	holder := &pinnedLinuxBytes{onDone: onDone}
	holder.refs.Store(1)
	id := linuxBytesSeq.Add(1)
	linuxPinnedBytes.Store(id, holder)
	glib.ObjectSetDataFull(stream, cstrGuigoDone, id, linuxCallbacks.bytesFree)
	return true
}

// tryOpenLinuxDirectStream 对处于起始偏移的*os.File常规文件优先构造GFileInputStream，次优通过dup FD构造GUnixInputStream零拷贝直供WebKit
// 入参: body 可寻址只读流，成功时所有权移交并关闭原Go文件句柄
// 返回: uintptr 原生GInputStream句柄, int64 文件字节长度, bool 是否成功直供
func tryOpenLinuxDirectStream(body io.ReadSeekCloser) (uintptr, int64, bool) {
	f, ok := body.(*os.File)
	if !ok || f == nil {
		return 0, 0, false
	}
	cur, err := f.Seek(0, io.SeekCurrent)
	if err != nil || cur != 0 {
		return 0, 0, false
	}
	fd, path, ok := extractLinuxFileFD(f)
	if !ok {
		return 0, 0, false
	}
	var fdStat unix.Stat_t
	if err := unix.Fstat(fd, &fdStat); err != nil || fdStat.Mode&unix.S_IFMT != unix.S_IFREG || fdStat.Size < 0 {
		return 0, 0, false
	}
	size := fdStat.Size
	if path != "" && strings.IndexByte(path, 0) < 0 && glib.FileNew != nil && glib.FileRead != nil {
		var pathStat unix.Stat_t
		if err := unix.Stat(path, &pathStat); err == nil && pathStat.Dev == fdStat.Dev && pathStat.Ino == fdStat.Ino && pathStat.Size == size {
			if gfile := glib.FileNew(path); gfile != 0 {
				var nativeErr *linuxError
				stream := glib.FileRead(gfile, 0, &nativeErr)
				glib.Unref(gfile)
				if nativeErr != nil && glib.ErrorFree != nil {
					glib.ErrorFree(nativeErr)
				}
				if stream != 0 {
					_ = f.Close()
					return stream, size, true
				}
			}
		}
	}
	if glib.UnixInput != nil {
		dupFd, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
		if err == nil && dupFd >= 0 {
			if _, seekErr := unix.Seek(dupFd, 0, io.SeekStart); seekErr == nil {
				if stream := glib.UnixInput(int32(dupFd), 1); stream != 0 {
					_ = f.Close()
					return stream, size, true
				}
			}
			_ = unix.Close(dupFd)
			_, _ = f.Seek(0, io.SeekStart)
		}
	}
	return 0, 0, false
}

// serveLinuxResource 将Resource交付给WebKit，优先走零拷贝GMemoryInputStream与GFileInputStream/FD直供并在未命中时回退管道
// 入参: w 管道写入器, n 所属窗口, request 原生请求, req HTTP请求, resource 资源响应
func serveLinuxResource(w *linuxWriter, n *nativeWindow, request uintptr, req *http.Request, resource *Resource) {
	if handled, status := n.tryDeliverLinuxMemoryResource(request, req.Method, resource); handled {
		w.status = status
		return
	}
	if handled, status := n.tryDeliverLinuxDirectResource(request, req.Method, resource); handled {
		w.status = status
		return
	}
	serveLinuxResourceFallback(w, req.Method, resource)
}

// serveLinuxResourceFallback 当纯内存零拷贝路径不可用或资源为io.ReadSeekCloser时通过linuxWriter管道流式发送
// 入参: w 管道写入器, method HTTP方法, resource 资源响应
func serveLinuxResourceFallback(w *linuxWriter, method string, resource *Resource) {
	if resource.Body != nil {
		defer resource.Body.Close()
	}
	rawStatus := resource.StatusCode
	if rawStatus == 0 {
		rawStatus = http.StatusOK
	}
	status := normalizeLinuxStatus(rawStatus)
	if resource.Bytes != nil || resource.Parts != nil {
		var parts [][]byte
		var total int64
		if resource.Bytes != nil {
			parts = [][]byte{resource.Bytes}
			total = int64(len(resource.Bytes))
		} else {
			parts = resource.Parts
			total, _, _ = resourcePartsInfo(parts)
		}
		spec := linuxHeaderSpecFromResource(resource, total, false)
		if method == http.MethodHead {
			invokeDiscard(resource.onDone)
			applyLinuxHeaderSpecToMap(w.header, spec)
			w.WriteHeader(status)
			return
		}
		defer invokeDiscard(resource.onDone)
		applyLinuxHeaderSpecToMap(w.header, spec)
		w.WriteHeader(status)
		for _, part := range parts {
			if len(part) == 0 {
				continue
			}
			if _, w.err = w.Write(part); w.err != nil {
				invokeDiscard(resource.onFail)
				return
			}
		}
		return
	}
	if resource.Body == nil {
		invokeDiscard(resource.onDone)
		invokeDiscard(resource.onFail)
		w.err = errors.New("missing resource body")
		http.Error(w, "Missing resource body", 500)
		return
	}
	size, err := resource.Body.Seek(0, io.SeekEnd)
	if err == nil {
		_, err = resource.Body.Seek(0, io.SeekStart)
	}
	if err != nil || size < 0 {
		invokeDiscard(resource.onDone)
		invokeDiscard(resource.onFail)
		w.err = err
		if w.err == nil {
			w.err = errors.New("invalid resource stream")
		}
		http.Error(w, "Invalid resource stream", 500)
		return
	}
	applyLinuxHeaderSpecToMap(w.header, linuxHeaderSpecFromResource(resource, size, false))
	w.WriteHeader(status)
	if method != http.MethodHead {
		bufPtr := linuxPipeCopyPool.Get().(*[]byte)
		_, w.err = io.CopyBuffer(w, resource.Body, *bufPtr)
		linuxPipeCopyPool.Put(bufPtr)
	}
	invokeDiscard(resource.onDone)
}

// linuxResource 获取原生请求，优先同源校验、/__guigo/call快速分支与FastResourceHandler同步直出，未命中时交给后台Goroutine
// 入参: request 请求对象, data 用户数据
func linuxResource(request, data uintptr) {
	a := activeApp.Load()
	if a == nil {
		return
	}
	n := a.windowsByView[webkit.RequestView(request)]
	if n == nil {
		return
	}
	if n.isClosed() {
		n.finishEmpty(request, 499, nil)
		return
	}
	uri := webkit.RequestURI(request)
	method := webkit.RequestMethod(request)
	if !localURL(uri) {
		n.finishEmpty(request, 403, nil)
		return
	}
	if isCall, queryID := isCallLocalURL(parsedResourceOrigin, uri); isCall && webkit.HeadersGetOne != nil {
		n.resourceCallFast(request, method, queryID)
		return
	}
	navigatingURI := n.navigatingURI
	if navigatingURI != "" && stripFragment(uri) == navigatingURI {
		n.navigatingURI = ""
	}
	if n.options.FastResourceHandler != nil && (method == http.MethodGet || method == http.MethodHead) && !isReservedLocalURL(parsedResourceOrigin, uri) && webkit.HeadersGetOne != nil {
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
			n.finishEmpty(request, 500, nil)
			return
		}
		if hit && res != nil {
			if n.tryRespondFast(request, method, res) {
				return
			}
			n.resourcePreloaded(request, method, res)
			return
		}
	}
	req, err := http.NewRequestWithContext(n.ctx, method, uri, nil)
	if err != nil {
		n.reportError(err)
		n.finishEmpty(request, 400, nil)
		return
	}
	req.RequestURI = req.URL.RequestURI()
	if headers := webkit.RequestHeaders(request); headers != 0 {
		linuxHeaderTarget = req.Header
		webkit.HeadersEach(headers, linuxCallbacks.headers, 0)
		linuxHeaderTarget = nil
	}
	if !linuxNavigationRequest(req, uri, n.navigating, navigatingURI) && n.pageCtx != nil {
		req = req.WithContext(n.pageCtx)
	}
	reqCtx, reqCancel := context.WithCancel(req.Context())
	req = req.WithContext(reqCtx)
	body := webkit.RequestBody(request)
	if body != 0 {
		input := &linuxInput{stream: body, cancel: glib.CancelNew()}
		input.stop = context.AfterFunc(req.Context(), input.cancelRead)
		req.Body = input
		req.ContentLength = -1
		if value := req.Header.Get("Content-Length"); value != "" {
			if parsed, parseErr := strconv.ParseInt(value, 10, 64); parseErr == nil && parsed >= 0 {
				req.ContentLength = parsed
			}
		}
	}
	glib.Ref(request)
	n.resources[request] = true
	calls := n.calls
	go func() {
		defer reqCancel()
		if req.Body != nil {
			defer req.Body.Close()
		}
		w := &linuxWriter{window: n, request: request, method: req.Method, ctx: req.Context(), header: make(http.Header)}
		defer func() {
			if v := recover(); v != nil {
				w.err = fmt.Errorf("resource handler panic: %v", v)
				if w.status == 0 {
					http.Error(w, "Internal Server Error", 500)
				}
			}
			if w.status == 0 {
				w.WriteHeader(200)
			}
			if w.pipe != nil {
				_ = w.pipe.Close()
			}
			if w.stop != nil {
				w.stop()
			}
			if w.err != nil && req.Context().Err() == nil && !isLinuxPeerCanceled(w.err) {
				n.reportError(w.err)
			}
		}()
		if req.URL.Path == "/__guigo/call" {
			input, _ := req.Body.(*linuxInput)
			serveLinuxResource(w, n, request, req, n.callResourceMeta(calls, callMetaFromRequest(req), input, req.Body != nil))
			return
		}
		if isReservedPath(req.URL.Path) {
			http.Error(w, "Not Found", 404)
			return
		}
		if n.options.ResourceHandler != nil {
			resource, err := n.options.ResourceHandler(req)
			if err != nil {
				if resource != nil {
					if resource.Body != nil {
						_ = resource.Body.Close()
					}
					invokeDiscard(resource.onDone)
					invokeDiscard(resource.onFail)
				}
				w.err = err
				http.Error(w, "Internal Server Error", 500)
				return
			}
			if resource != nil {
				serveLinuxResource(w, n, request, req, resource)
				return
			}
		}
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
}

// active 判断当前同步快路径请求是否绑定原生WebKit请求句柄
// 返回: bool 是否绑定原生请求
func (h *fastResourceHeaders) active() bool {
	return h.request != 0 || h.headers != 0
}

// header 懒获取WebKit请求头集合并按名称调用soup_message_headers_get_one，避免全量遍历
// 入参: name 请求头名称
// 返回: string 请求头值，未命中返回空字符串
func (h *fastResourceHeaders) header(name string) string {
	if !h.headersReady {
		h.headersReady = true
		if h.request != 0 && webkit.RequestHeaders != nil {
			h.headers = webkit.RequestHeaders(h.request)
		}
	}
	if h.headers == 0 || webkit.HeadersGetOne == nil {
		return ""
	}
	return linuxRequestHeader(h.headers, name)
}

// close 清空原生WebKit请求与请求头借用句柄，防止回调外误用
func (h *fastResourceHeaders) close() {
	h.headers = 0
	h.request = 0
	h.headersReady = false
}

// callResourceMeta 按协议元信息执行/__guigo/call调用并直接返回带Cache-Control: no-store的纯内存Resource
// 入参: calls 页面调用队列, meta 调用元信息, input 可选原生请求流, hasBody 是否携带请求体
// 返回: *Resource 调用响应资源
func (n *nativeWindow) callResourceMeta(calls *callQueue, meta callRequestMeta, input *linuxInput, hasBody bool) *Resource {
	if subtle.ConstantTimeCompare([]byte(meta.token), []byte(n.bridgeToken)) != 1 {
		return &Resource{StatusCode: http.StatusForbidden, CacheControl: "no-store", Bytes: []byte{}}
	}
	if meta.method != http.MethodPost {
		return &Resource{StatusCode: http.StatusMethodNotAllowed, CacheControl: "no-store", Bytes: []byte{}}
	}
	if calls == nil {
		return &Resource{StatusCode: http.StatusGone, CacheControl: "no-store", Bytes: []byte{}}
	}
	call, size, jsonBody, rawMode, status, replyErr := resolveCallMeta(calls, meta, hasBody)
	if replyErr != nil {
		jb, errData, _ := marshalReplyBuffer(*replyErr)
		if rawMode {
			return &Resource{
				StatusCode:   http.StatusInternalServerError,
				ContentType:  "application/json",
				CacheControl: "no-store",
				RawHeaders:   "X-Guigo-Error: 1\r\n",
				Bytes:        errData,
				onDone:       func() { releaseJSONBuffer(jb) },
			}
		}
		return &Resource{
			StatusCode:   http.StatusOK,
			ContentType:  "application/json",
			CacheControl: "no-store",
			Bytes:        errData,
			onDone:       func() { releaseJSONBuffer(jb) },
		}
	}
	if status != 0 {
		return &Resource{StatusCode: status, CacheControl: "no-store", Bytes: []byte{}}
	}
	var body io.Reader
	if input != nil {
		stop := context.AfterFunc(call.ctx, input.cancelRead)
		defer stop()
		body = input
	}
	outcome := calls.runCall(call, n.options.Bindings, body, size, jsonBody, rawMode)
	if rawMode {
		return buildCallRawResource(outcome)
	}
	jb, respData, ok := marshalReplyBuffer(outcome.reply)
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
		Bytes:        respData,
		onDone:       func() { releaseJSONBuffer(jb) },
		onFail:       onFail,
	}
}

// tryDeliverLinuxMemoryResource 优先以零拷贝内存流交付无体或纯内存Resource，统一无体失败兜底并跳过linuxWriter与os.Pipe开销
// 入参: request 原生请求对象, method HTTP方法, resource 响应资源
// 返回: bool 是否已完成交付或兜底, int 实际提交的HTTP状态码
func (n *nativeWindow) tryDeliverLinuxMemoryResource(request uintptr, method string, resource *Resource) (bool, int) {
	rawStatus := resource.StatusCode
	if rawStatus == 0 {
		rawStatus = http.StatusOK
	}
	status := normalizeLinuxStatus(rawStatus)
	if !statusAllowsBody(rawStatus) {
		if resource.Body != nil {
			_ = resource.Body.Close()
			resource.Body = nil
		}
		spec := linuxHeaderSpecFromResource(resource, -1, true)
		if n.respondMemoryParts(request, nil, -1, status, spec, resource.onDone, resource.onFail) {
			return true, status
		}
		invokeDiscard(resource.onDone)
		invokeDiscard(resource.onFail)
		_ = n.enqueue(func() { n.finishResponse(request, 500, nil) })
		return true, 500
	}
	if resource.Bytes == nil && resource.Parts == nil {
		return false, status
	}
	var parts [][]byte
	var total int64
	if resource.Bytes != nil {
		parts = [][]byte{resource.Bytes}
		total = int64(len(resource.Bytes))
	} else {
		parts = resource.Parts
		total, _, _ = resourcePartsInfo(parts)
	}
	spec := linuxHeaderSpecFromResource(resource, total, false)
	if method == http.MethodHead {
		if n.respondMemoryParts(request, nil, 0, status, spec, resource.onDone, resource.onFail) {
			if resource.Body != nil {
				_ = resource.Body.Close()
				resource.Body = nil
			}
			return true, status
		}
		return false, status
	}
	if n.respondMemoryParts(request, parts, total, status, spec, resource.onDone, resource.onFail) {
		if resource.Body != nil {
			_ = resource.Body.Close()
			resource.Body = nil
		}
		return true, status
	}
	return false, status
}

// tryDeliverLinuxDirectResource 对带本地路径或FD的Resource.Body优先经GFileInputStream/GUnixInputStream零拷贝直供WebKit
// 入参: request 原生请求对象, method HTTP方法, resource 响应资源
// 返回: bool 是否已完成交付, int 实际提交的HTTP状态码
func (n *nativeWindow) tryDeliverLinuxDirectResource(request uintptr, method string, resource *Resource) (bool, int) {
	if resource.Bytes != nil || resource.Parts != nil || resource.Body == nil {
		return false, 0
	}
	rawStatus := resource.StatusCode
	if rawStatus == 0 {
		rawStatus = http.StatusOK
	}
	status := normalizeLinuxStatus(rawStatus)
	if !statusAllowsBody(rawStatus) {
		return false, status
	}
	if method == http.MethodHead {
		size, err := resource.Body.Seek(0, io.SeekEnd)
		if err != nil || size < 0 {
			_, _ = resource.Body.Seek(0, io.SeekStart)
			return false, status
		}
		spec := linuxHeaderSpecFromResource(resource, size, false)
		if n.respondMemoryParts(request, nil, 0, status, spec, resource.onDone, resource.onFail) {
			_ = resource.Body.Close()
			resource.Body = nil
			return true, status
		}
		_, _ = resource.Body.Seek(0, io.SeekStart)
		return false, status
	}
	if resource.onDone != nil && glib.ObjectSetDataFull == nil {
		return false, status
	}
	stream, size, ok := tryOpenLinuxDirectStream(resource.Body)
	if !ok {
		return false, status
	}
	resource.Body = nil
	if !attachLinuxStreamOnDone(stream, resource.onDone) {
		glib.Unref(stream)
		invokeDiscard(resource.onDone)
		invokeDiscard(resource.onFail)
		_ = n.enqueue(func() { n.finishResponse(request, 500, nil) })
		return true, 500
	}
	spec := linuxHeaderSpecFromResource(resource, size, false)
	if spec.header != nil {
		spec.header = spec.header.Clone()
	}
	onFail := resource.onFail
	discard := func() {
		glib.Unref(stream)
		invokeDiscard(onFail)
	}
	if err := n.enqueueCleanup(func() {
		defer glib.Unref(stream)
		if !n.resources[request] {
			invokeDiscard(onFail)
			return
		}
		n.respondStreamSpec(request, stream, size, status, spec)
	}, discard); err != nil {
		discard()
	}
	return true, status
}

// deliverLinuxResource 绕过linuxWriter与os.Pipe将Resource纯内存体及文件流零拷贝交付WebKit，非直供体或失败时按需回退管道
// 入参: request 原生请求对象, method HTTP方法, reqCtx 请求上下文, resource 响应资源
func (n *nativeWindow) deliverLinuxResource(request uintptr, method string, reqCtx context.Context, resource *Resource) {
	if handled, _ := n.tryDeliverLinuxMemoryResource(request, method, resource); handled {
		return
	}
	if handled, _ := n.tryDeliverLinuxDirectResource(request, method, resource); handled {
		return
	}
	w := &linuxWriter{window: n, request: request, method: method, ctx: reqCtx, header: make(http.Header)}
	defer func() {
		if w.status == 0 {
			w.WriteHeader(200)
		}
		if w.pipe != nil {
			_ = w.pipe.Close()
		}
		if w.stop != nil {
			w.stop()
		}
		if w.err != nil && reqCtx.Err() == nil && !isLinuxPeerCanceled(w.err) {
			n.reportError(w.err)
		}
	}()
	serveLinuxResourceFallback(w, method, resource)
}

// resourceCallFast 在GTK线程直查/__guigo/call协议头，跳过全量HeadersEach与http.Request构造并经零拷贝内存流交付响应
// 入参: request 原生请求对象, method HTTP方法, queryID 查询参数id
func (n *nativeWindow) resourceCallFast(request uintptr, method, queryID string) {
	rawHeaders := webkit.RequestHeaders(request)
	token := linuxRequestHeaderPtr(rawHeaders, cstrHeaderToken)
	if subtle.ConstantTimeCompare([]byte(token), []byte(n.bridgeToken)) != 1 {
		n.finishEmptySpec(request, http.StatusForbidden, linuxHeaderSpec{cacheControl: "no-store"})
		return
	}
	if method != http.MethodPost {
		n.finishEmptySpec(request, http.StatusMethodNotAllowed, linuxHeaderSpec{cacheControl: "no-store"})
		return
	}
	calls := n.calls
	if calls == nil {
		n.finishEmptySpec(request, http.StatusGone, linuxHeaderSpec{cacheControl: "no-store"})
		return
	}
	meta := callRequestMeta{
		method:        method,
		token:         token,
		id:            linuxRequestHeaderPtr(rawHeaders, cstrHeaderID),
		queryID:       queryID,
		rawName:       linuxRequestHeaderPtr(rawHeaders, cstrHeaderName),
		rawMode:       linuxRequestHeaderPtr(rawHeaders, cstrHeaderRaw) == "1",
		format:        linuxRequestHeaderPtr(rawHeaders, cstrHeaderFormat),
		rawLength:     linuxRequestHeaderPtr(rawHeaders, cstrHeaderLength),
		contentType:   linuxRequestHeaderPtr(rawHeaders, cstrHeaderContentType),
		contentLength: -1,
	}
	if cl := linuxRequestHeaderPtr(rawHeaders, cstrHeaderContentLength); cl != "" {
		if parsed, err := strconv.ParseInt(cl, 10, 64); err == nil && parsed >= 0 {
			meta.contentLength = parsed
		}
	}
	parentContext := n.pageCtx
	if parentContext == nil {
		parentContext = n.ctx
	}
	reqCtx, reqCancel := context.WithCancel(parentContext)
	body := webkit.RequestBody(request)
	var input *linuxInput
	if body != 0 {
		input = &linuxInput{stream: body, cancel: glib.CancelNew()}
		input.stop = context.AfterFunc(reqCtx, input.cancelRead)
	}
	glib.Ref(request)
	n.resources[request] = true
	go func() {
		defer reqCancel()
		if input != nil {
			defer input.Close()
		}
		var res *Resource
		var panicErr error
		func() {
			defer func() {
				if v := recover(); v != nil {
					panicErr = fmt.Errorf("resource handler panic: %v", v)
				}
			}()
			res = n.callResourceMeta(calls, meta, input, body != 0)
		}()
		if panicErr != nil {
			if reqCtx.Err() == nil {
				n.reportError(panicErr)
			}
			_ = n.enqueue(func() { n.finishResponse(request, 500, nil) })
			return
		}
		n.deliverLinuxResource(request, method, reqCtx, res)
	}()
}

// resourcePreloaded 对FastResourceHandler命中但无法同步完成的资源跳过HeadersEach与http.Request直接交付后台发送
// 入参: request 原生请求对象, method HTTP方法, res 已命中的资源
func (n *nativeWindow) resourcePreloaded(request uintptr, method string, res *Resource) {
	parentContext := n.pageCtx
	if parentContext == nil {
		parentContext = n.ctx
	}
	reqCtx, reqCancel := context.WithCancel(parentContext)
	glib.Ref(request)
	n.resources[request] = true
	go func() {
		defer reqCancel()
		n.deliverLinuxResource(request, method, reqCtx, res)
	}()
}

// finishRead 释放当次FFI读持有的原生句柄并在流已关闭且无活跃读时归还池化预读缓冲
// 入参: stream 已增引原生流句柄, cancel 已增引取消对象句柄, nextPos 下次读起始偏移, nextEnd 缓冲有效尾偏移
func (r *linuxInput) finishRead(stream, cancel uintptr, nextPos, nextEnd int) {
	glib.Unref(stream)
	glib.Unref(cancel)
	r.mu.Lock()
	r.activeReads--
	var putPtr *[]byte
	if r.closed {
		if r.activeReads == 0 && r.bufPtr != nil {
			putPtr = r.bufPtr
			r.bufPtr = nil
			r.buf = nil
			r.pos = 0
			r.end = 0
		}
	} else if nextEnd >= 0 {
		r.pos = nextPos
		r.end = nextEnd
	}
	r.mu.Unlock()
	if putPtr != nil {
		linuxPipeCopyPool.Put(putPtr)
	}
}

// Read 读取原生流并通过256KiB池化预读缓冲批量填充以减少小块读取时的FFI次数
// 入参: data 输出缓冲区
// 返回: int 读取长度, error 读取错误
func (r *linuxInput) Read(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if r.pos < r.end {
		n := copy(data, r.buf[r.pos:r.end])
		r.pos += n
		r.mu.Unlock()
		return n, nil
	}
	r.activeReads++
	stream, cancel := glib.Ref(r.stream), glib.Ref(r.cancel)
	if len(data) >= linuxPipeCopySize {
		r.mu.Unlock()
		var nativeErr *linuxError
		count := glib.InputRead(stream, unsafe.Pointer(&data[0]), uintptr(len(data)), cancel, &nativeErr)
		runtime.KeepAlive(data)
		r.finishRead(stream, cancel, 0, -1)
		if count < 0 {
			return 0, nativeError(nativeErr)
		}
		if count == 0 {
			return 0, io.EOF
		}
		return int(count), nil
	}
	if r.bufPtr == nil {
		r.bufPtr = linuxPipeCopyPool.Get().(*[]byte)
		r.buf = *r.bufPtr
	}
	buf := r.buf
	r.mu.Unlock()
	var nativeErr *linuxError
	count := glib.InputRead(stream, unsafe.Pointer(&buf[0]), uintptr(len(buf)), cancel, &nativeErr)
	if count < 0 {
		r.finishRead(stream, cancel, 0, 0)
		return 0, nativeError(nativeErr)
	}
	if count == 0 {
		r.finishRead(stream, cancel, 0, 0)
		return 0, io.EOF
	}
	copied := copy(data, buf[:count])
	r.finishRead(stream, cancel, copied, int(count))
	return copied, nil
}

// Close 释放请求流及取消标识并在无在途FFI读时归还池化预读缓冲
// 返回: error 关闭错误
func (r *linuxInput) Close() error {
	if r.stop != nil {
		r.stop()
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	var putPtr *[]byte
	if r.activeReads == 0 && r.bufPtr != nil {
		putPtr = r.bufPtr
		r.bufPtr = nil
		r.buf = nil
		r.pos = 0
		r.end = 0
	}
	glib.Cancel(r.cancel)
	glib.Unref(r.stream)
	glib.Unref(r.cancel)
	r.mu.Unlock()
	if putPtr != nil {
		linuxPipeCopyPool.Put(putPtr)
	}
	return nil
}

// cancelRead 同步取消读取并避免访问已释放的原生标识
func (r *linuxInput) cancelRead() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		glib.Cancel(r.cancel)
	}
}

// Header 返回响应头集合
// 返回: http.Header 响应头
func (w *linuxWriter) Header() http.Header { return w.header }

// ServeStream 优先以GFileInputStream/FD零拷贝直供WebKit，不可直供时回退管道流式发送并负责关闭流
// 入参: status 响应状态码, stream 可寻址只读流
// 返回: error 定位或传输错误
func (w *linuxWriter) ServeStream(status int, stream io.ReadSeekCloser) error {
	if w.status != 0 {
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
		w.WriteHeader(status)
		return nil
	}
	if stream == nil {
		return errors.New("missing resource body")
	}
	if w.method != http.MethodHead && w.window != nil {
		if nativeStream, size, ok := tryOpenLinuxDirectStream(stream); ok {
			if w.header.Get("Content-Length") == "" {
				w.header.Set("Content-Length", strconv.FormatInt(size, 10))
			}
			normalized := normalizeLinuxStatus(status)
			w.status = normalized
			w.noBody = true
			headers := w.header.Clone()
			discard := func() { glib.Unref(nativeStream) }
			if err := w.window.enqueueCleanup(func() {
				defer glib.Unref(nativeStream)
				w.window.respondStream(w.request, nativeStream, size, normalized, headers)
			}, discard); err != nil {
				discard()
				w.err = err
				return err
			}
			return nil
		}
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
	if w.header.Get("Content-Length") == "" {
		w.header.Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(status)
	if w.method != http.MethodHead {
		bufPtr := linuxPipeCopyPool.Get().(*[]byte)
		_, err = io.CopyBuffer(w, stream, *bufPtr)
		linuxPipeCopyPool.Put(bufPtr)
		if err != nil {
			w.err = err
		}
		return err
	}
	return nil
}

// WriteHeader 对无体状态或HEAD请求直接投递空内存流并跳过管道，其余响应使用pipe2(O_CLOEXEC)创建管道发布
// 入参: status HTTP状态码
func (w *linuxWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	rawStatus := status
	if status < 200 || status > 599 {
		status = 500
	}
	w.status = status
	if !statusAllowsBody(rawStatus) || w.method == http.MethodHead {
		w.noBody = true
		headers := w.header.Clone()
		size := int64(0)
		if !statusAllowsBody(rawStatus) {
			headers.Del("Content-Length")
			size = -1
		}
		if w.window != nil {
			stream := glib.MemoryInput()
			if err := w.window.enqueueCleanup(func() {
				defer glib.Unref(stream)
				w.window.respondStream(w.request, stream, size, status, headers)
			}, func() { glib.Unref(stream) }); err != nil {
				glib.Unref(stream)
				w.err = err
			}
		}
		return
	}
	var fds [2]int
	if err := unix.Pipe2(fds[:], unix.O_CLOEXEC); err != nil {
		w.err = err
		_ = w.window.enqueue(func() { w.window.finishResponse(w.request, 500, nil) })
		return
	}
	_, _ = unix.FcntlInt(uintptr(fds[1]), unix.F_SETPIPE_SZ, linuxPipeCopySize)
	writer := os.NewFile(uintptr(fds[1]), "|1")
	stream := glib.UnixInput(int32(fds[0]), 1)
	if stream == 0 {
		_ = unix.Close(fds[0])
		_ = writer.Close()
		w.err = errors.New("unix input stream unavailable")
		_ = w.window.enqueue(func() { w.window.finishResponse(w.request, 500, nil) })
		return
	}
	w.pipe = writer
	stop := context.AfterFunc(w.ctx, func() { _ = writer.Close() })
	w.stop = stop
	headers := w.header.Clone()
	size := int64(-1)
	if value := headers.Get("Content-Length"); value != "" {
		if parsed, parseErr := strconv.ParseInt(value, 10, 64); parseErr == nil && parsed >= 0 {
			size = parsed
		}
	}
	discard := func() { glib.Unref(stream); _ = writer.Close(); stop() }
	if err := w.window.enqueueCleanup(func() {
		defer glib.Unref(stream)
		if !w.window.resources[w.request] {
			_ = writer.Close()
			stop()
			return
		}
		w.window.respondStream(w.request, stream, size, status, headers)
	}, discard); err != nil {
		discard()
		w.err = err
	}
}

// Write 发送HTTP响应内容并记录写端错误
// 入参: data 响应数据
// 返回: int 写入长度, error 写入错误
func (w *linuxWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		if w.header.Get("Content-Type") == "" {
			w.header.Set("Content-Type", http.DetectContentType(data))
		}
		w.WriteHeader(200)
	}
	if w.noBody {
		return 0, http.ErrBodyNotAllowed
	}
	if w.err != nil {
		return 0, w.err
	}
	if w.pipe == nil {
		return 0, errors.New("response stream unavailable")
	}
	n, err := w.pipe.Write(data)
	if err != nil {
		w.err = err
	}
	return n, err
}

// sendResponseSpec 免克隆向WebKit提交带扁平头与可选Header映射的原生流响应，全程使用预缓存指针与栈缓冲避免CString堆分配
// 入参: request 请求对象, stream 原生流, size 响应长度, status 状态码, spec 响应头规格
func (n *nativeWindow) sendResponseSpec(request, stream uintptr, size int64, status int, spec linuxHeaderSpec) {
	response := webkit.ResponseNew(stream, size)
	defer glib.Unref(response)
	webkit.ResponseStatus(response, uint32(status), linuxStatusText(status))
	nativeHeaders := webkit.HeadersNew(1)
	contentType := ""
	hasCC, hasETag, hasLength := false, false, false
	for key, values := range spec.header {
		if !validHeaderKey(key) {
			continue
		}
		isLength := strings.EqualFold(key, "Content-Length")
		if isLength && spec.omitLength {
			continue
		}
		isCT := strings.EqualFold(key, "Content-Type")
		isCC := strings.EqualFold(key, "Cache-Control")
		isETag := strings.EqualFold(key, "ETag")
		for _, value := range values {
			if !validHeaderValue(value) {
				continue
			}
			if isCT && contentType == "" {
				contentType = value
			} else if isCC {
				hasCC = true
			} else if isETag {
				hasETag = true
			} else if isLength {
				hasLength = true
			}
			appendLinuxHeader(nativeHeaders, key, value)
		}
	}
	if spec.rawHeaders != "" {
		iterateRawHeaders(spec.rawHeaders, func(key, value string) {
			if headerHasValidKey(spec.header, key) {
				return
			}
			if strings.EqualFold(key, "Content-Length") {
				if spec.omitLength {
					return
				}
				hasLength = true
			} else if strings.EqualFold(key, "Content-Type") {
				if contentType == "" {
					contentType = value
				}
			} else if strings.EqualFold(key, "Cache-Control") {
				hasCC = true
			} else if strings.EqualFold(key, "ETag") {
				hasETag = true
			}
			appendLinuxHeader(nativeHeaders, key, value)
		})
	}
	if contentType == "" && spec.contentType != "" && validHeaderValue(spec.contentType) {
		contentType = spec.contentType
		appendLinuxHeaderKeyPtr(nativeHeaders, cstrHeaderContentType, contentType)
	}
	if !hasCC && spec.cacheControl != "" && validHeaderValue(spec.cacheControl) {
		appendLinuxHeaderKeyPtr(nativeHeaders, cstrHeaderCacheControl, spec.cacheControl)
	}
	if !hasETag && spec.etag != "" && validHeaderValue(spec.etag) {
		appendLinuxHeaderKeyPtr(nativeHeaders, cstrHeaderETag, spec.etag)
	}
	if !spec.omitLength && !hasLength && spec.contentLength >= 0 {
		var lenBuf [24]byte
		b := strconv.AppendInt(lenBuf[:0], spec.contentLength, 10)
		b = append(b, 0)
		webkit.HeadersAppend(nativeHeaders, cstrHeaderContentLength, &b[0])
		runtime.KeepAlive(&lenBuf)
	}
	if contentType == "" {
		webkit.ResponseType(response, cstrOctetStream)
	} else {
		setLinuxResponseType(response, contentType)
	}
	webkit.ResponseHeaders(response, nativeHeaders)
	webkit.FinishResponse(request, response)
}

// finishEmptySpec 使用空内存流和扁平头规格直接结束尚未登记的原生请求
// 入参: request 请求对象, status 状态码, spec 响应头规格
func (n *nativeWindow) finishEmptySpec(request uintptr, status int, spec linuxHeaderSpec) {
	stream := glib.MemoryInput()
	defer glib.Unref(stream)
	n.sendResponseSpec(request, stream, 0, status, spec)
}

// finishEmpty 使用空内存流直接结束尚未登记的原生请求
// 入参: request 请求对象, status 状态码, headers 响应头
func (n *nativeWindow) finishEmpty(request uintptr, status int, headers http.Header) {
	n.finishEmptySpec(request, status, linuxHeaderSpec{header: headers, contentLength: -1})
}

// respondStreamSpec 将原生流和响应头规格交给WebKit并释放请求引用
// 入参: request 请求对象, stream 原生流, size 响应长度, status 状态码, spec 响应头规格
func (n *nativeWindow) respondStreamSpec(request, stream uintptr, size int64, status int, spec linuxHeaderSpec) {
	if !n.resources[request] {
		return
	}
	delete(n.resources, request)
	defer glib.Unref(request)
	n.sendResponseSpec(request, stream, size, status, spec)
}

// respondStream 将原生流交给WebKit并释放请求引用
// 入参: request 请求对象, stream 原生流, size 响应长度, status 状态码, headers 响应头
func (n *nativeWindow) respondStream(request, stream uintptr, size int64, status int, headers http.Header) {
	n.respondStreamSpec(request, stream, size, status, linuxHeaderSpec{header: headers, contentLength: -1})
}

// finishResponse 使用空内存流关闭尚未完成的请求
// 入参: request 请求对象, status 状态码, headers 响应头
func (n *nativeWindow) finishResponse(request uintptr, status int, headers http.Header) {
	if !n.resources[request] {
		return
	}
	stream := glib.MemoryInput()
	defer glib.Unref(stream)
	n.respondStream(request, stream, 0, status, headers)
}

// tryRespondFast 在GTK主线程通过零拷贝GMemoryInputStream同步完成响应，移除Header.Clone零管道零Goroutine
// 入参: request 原生请求对象, method 请求方法, res 同步命中资源
// 返回: bool 是否已同步完成响应
func (n *nativeWindow) tryRespondFast(request uintptr, method string, res *Resource) bool {
	rawStatus := res.StatusCode
	if rawStatus == 0 {
		rawStatus = http.StatusOK
	}
	status := normalizeLinuxStatus(rawStatus)
	if !statusAllowsBody(rawStatus) {
		if res.Body != nil {
			_ = res.Body.Close()
			res.Body = nil
		}
		stream := glib.MemoryInput()
		defer glib.Unref(stream)
		n.sendResponseSpec(request, stream, -1, status, linuxHeaderSpecFromResource(res, -1, true))
		invokeDiscard(res.onDone)
		return true
	}
	if res.Bytes != nil || res.Parts != nil {
		var parts [][]byte
		var total int64
		if res.Bytes != nil {
			parts = [][]byte{res.Bytes}
			total = int64(len(res.Bytes))
		} else {
			parts = res.Parts
			total, _, _ = resourcePartsInfo(parts)
		}
		spec := linuxHeaderSpecFromResource(res, total, false)
		if method == http.MethodHead {
			if res.Body != nil {
				_ = res.Body.Close()
				res.Body = nil
			}
			stream := glib.MemoryInput()
			defer glib.Unref(stream)
			n.sendResponseSpec(request, stream, 0, status, spec)
			invokeDiscard(res.onDone)
			return true
		}
		stream, ok := newLinuxPinnedStream(parts, res.onDone)
		if !ok {
			return false
		}
		if res.Body != nil {
			_ = res.Body.Close()
			res.Body = nil
		}
		defer glib.Unref(stream)
		n.sendResponseSpec(request, stream, total, status, spec)
		return true
	}
	if res.Body == nil {
		invokeDiscard(res.onDone)
		invokeDiscard(res.onFail)
		n.reportError(errors.New("missing resource body"))
		n.finishEmpty(request, 500, nil)
		return true
	}
	if method == http.MethodHead {
		if size, err := res.Body.Seek(0, io.SeekEnd); err == nil && size >= 0 {
			_ = res.Body.Close()
			res.Body = nil
			stream := glib.MemoryInput()
			defer glib.Unref(stream)
			n.sendResponseSpec(request, stream, 0, status, linuxHeaderSpecFromResource(res, size, false))
			invokeDiscard(res.onDone)
			return true
		}
		_, _ = res.Body.Seek(0, io.SeekStart)
		return false
	}
	if res.onDone != nil && glib.ObjectSetDataFull == nil {
		return false
	}
	if stream, size, ok := tryOpenLinuxDirectStream(res.Body); ok {
		res.Body = nil
		if !attachLinuxStreamOnDone(stream, res.onDone) {
			glib.Unref(stream)
			invokeDiscard(res.onDone)
			invokeDiscard(res.onFail)
			n.finishEmpty(request, 500, nil)
			return true
		}
		defer glib.Unref(stream)
		n.sendResponseSpec(request, stream, size, status, linuxHeaderSpecFromResource(res, size, false))
		return true
	}
	return false
}

// respondMemoryParts 在后台构造零拷贝多段GMemoryInputStream并投递至GTK线程完成响应，绕过os.Pipe
// 入参: request 原生请求对象, parts 字节分片列表, total 响应总长度，无体可传-1, status 状态码, spec 响应头规格, onDone 流释放后回调, onFail 投递失败回调
// 返回: bool 是否已走纯内存快路径提交
func (n *nativeWindow) respondMemoryParts(request uintptr, parts [][]byte, total int64, status int, spec linuxHeaderSpec, onDone, onFail func()) bool {
	status = normalizeLinuxStatus(status)
	var stream uintptr
	var ok bool
	if len(parts) == 0 {
		stream = glib.MemoryInput()
		if stream == 0 {
			return false
		}
		invokeDiscard(onDone)
		ok = true
	} else {
		stream, ok = newLinuxPinnedStream(parts, onDone)
	}
	if !ok {
		return false
	}
	if spec.header != nil {
		spec.header = spec.header.Clone()
	}
	discard := func() {
		glib.Unref(stream)
		invokeDiscard(onFail)
	}
	if err := n.enqueueCleanup(func() {
		defer glib.Unref(stream)
		if !n.resources[request] {
			invokeDiscard(onFail)
			return
		}
		n.respondStreamSpec(request, stream, total, status, spec)
	}, discard); err != nil {
		discard()
	}
	return true
}
