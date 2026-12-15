// Copyright 2026 肖其顿 (XIAO QI DUN)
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

// Linux请求头同步遍历目标、零拷贝GBytes固定句柄表及大管道拷贝缓冲池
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
)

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

// linuxInput 持有原生请求流及取消标识
type linuxInput struct {
	mu     sync.Mutex
	closed bool
	stream uintptr
	cancel uintptr
	stop   func() bool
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

// newLinuxPinnedStream 使用g_bytes_new_with_free_func与g_memory_input_stream_add_bytes实现任意大小单段或多段零拷贝流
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
	if glib.BytesNewWithFreeFunc != nil && glib.MemoryInputAddBytes != nil && glib.MemoryInput != nil {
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
	if nonEmpty == 1 && total <= maxMemStreamSize {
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
		if strings.EqualFold(key, "Content-Length") {
			if spec.omitLength {
				continue
			}
			hasLength = true
		} else if strings.EqualFold(key, "Content-Type") {
			hasCT = true
		} else if strings.EqualFold(key, "Cache-Control") {
			hasCC = true
		} else if strings.EqualFold(key, "ETag") {
			hasETag = true
		}
		for _, v := range values {
			if validHeaderValue(v) {
				dst.Add(key, v)
			}
		}
	}
	if spec.rawHeaders != "" {
		iterateRawHeaders(spec.rawHeaders, func(key, value string) {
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

// writeLinuxBinaryReply 写入已编码的二进制调用响应，写入失败时立即完成调用并触发Discard清理未交付资源
// 入参: w 响应写入器, calls 调用队列, call 当前调用, data 已编码响应字节
func writeLinuxBinaryReply(w http.ResponseWriter, calls *callQueue, call *pendingCall, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, err := w.Write(data)
	if err != nil && call != nil {
		calls.finish(call)
	}
}

// writeLinuxCallRawResource 向标准响应写入器写出callRaw结果Resource并管理Discard与池回收生命周期
// 入参: w 响应写入器, res 响应资源
// 返回: error 写入错误
func writeLinuxCallRawResource(w http.ResponseWriter, res *Resource) error {
	defer invokeDiscard(res.onDone)
	var total int64
	if res.Bytes != nil {
		total = int64(len(res.Bytes))
	} else if res.Parts != nil {
		total, _, _ = resourcePartsInfo(res.Parts)
	}
	applyLinuxHeaderSpecToMap(w.Header(), linuxHeaderSpecFromResource(res, total, false))
	w.WriteHeader(normalizeLinuxStatus(res.StatusCode))
	var err error
	if res.Bytes != nil {
		_, err = w.Write(res.Bytes)
	} else if res.Parts != nil {
		for _, part := range res.Parts {
			if len(part) == 0 {
				continue
			}
			if _, err = w.Write(part); err != nil {
				break
			}
		}
	}
	if err != nil {
		invokeDiscard(res.onFail)
	}
	return err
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

// linuxNavigationRequest 判断自定义协议请求是否属于主文档导航，避免被旧页面上下文截断
// 入参: req 已解析请求头的HTTP请求, uri 原始请求地址, navigating 是否处于主框架导航阶段, navigatingURI 待匹配导航地址
// 返回: bool 是否为主文档导航请求
func linuxNavigationRequest(req *http.Request, uri string, navigating bool, navigatingURI string) bool {
	if req.URL.Path == "/__guigo/call" {
		return false
	}
	if navigating {
		return true
	}
	if navigatingURI != "" && stripFragment(uri) == navigatingURI {
		return true
	}
	if strings.EqualFold(req.Header.Get("Sec-Fetch-Mode"), "navigate") || strings.EqualFold(req.Header.Get("Sec-Fetch-Dest"), "document") {
		return true
	}
	return strings.Contains(strings.ToLower(req.Header.Get("Accept")), "text/html")
}

// isLinuxPeerCanceled 判断写端错误是否来自WebKit取消单个请求关闭读端
// 入参: err 写入错误
// 返回: bool 是否为对端取消
func isLinuxPeerCanceled(err error) bool {
	return errors.Is(err, unix.EPIPE) || errors.Is(err, os.ErrClosed) || errors.Is(err, io.ErrClosedPipe)
}

// linuxHeaders 复制请求头到Go对象
// 入参: key 字段名, value 字段值, data 用户数据
func linuxHeaders(key, value *byte, data uintptr) {
	if linuxHeaderTarget != nil {
		linuxHeaderTarget.Add(nativeString(key), nativeString(value))
	}
}

// serveLinuxResource 将Resource交付给WebKit，优先走零拷贝GMemoryInputStream免管道路径
// 入参: w 管道写入器, n 所属窗口, request 原生请求, req HTTP请求, resource 资源响应
func serveLinuxResource(w *linuxWriter, n *nativeWindow, request uintptr, req *http.Request, resource *Resource) {
	if resource.Body != nil {
		defer resource.Body.Close()
	}
	rawStatus := resource.StatusCode
	if rawStatus == 0 {
		rawStatus = http.StatusOK
	}
	status := normalizeLinuxStatus(rawStatus)
	if !statusAllowsBody(rawStatus) {
		spec := linuxHeaderSpecFromResource(resource, -1, true)
		if n.respondMemoryParts(request, nil, -1, status, spec, resource.onDone, resource.onFail) {
			w.status = status
			return
		}
		applyLinuxHeaderSpecToMap(w.header, spec)
		invokeDiscard(resource.onDone)
		w.WriteHeader(rawStatus)
		return
	}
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
		if req.Method == http.MethodHead {
			if n.respondMemoryParts(request, nil, 0, status, spec, resource.onDone, resource.onFail) {
				w.status = status
				return
			}
			invokeDiscard(resource.onDone)
			applyLinuxHeaderSpecToMap(w.header, spec)
			w.WriteHeader(status)
			return
		}
		if n.respondMemoryParts(request, parts, total, status, spec, resource.onDone, resource.onFail) {
			w.status = status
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
	if req.Method != http.MethodHead {
		bufPtr := linuxPipeCopyPool.Get().(*[]byte)
		_, w.err = io.CopyBuffer(w, resource.Body, *bufPtr)
		linuxPipeCopyPool.Put(bufPtr)
	}
	invokeDiscard(resource.onDone)
}

// linuxResource 获取原生请求，优先同源校验与FastResourceHandler同步直出，未命中时交给后台Goroutine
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
	navigatingURI := n.navigatingURI
	if navigatingURI != "" && stripFragment(uri) == navigatingURI {
		n.navigatingURI = ""
	}
	var preloaded *Resource
	if n.options.FastResourceHandler != nil && (method == http.MethodGet || method == http.MethodHead) && !isReservedLocalURL(parsedResourceOrigin, uri) && webkit.HeadersGetOne != nil {
		var rangeHeader, ifNoneMatch string
		if rawHeaders := webkit.RequestHeaders(request); rawHeaders != 0 {
			rangeHeader = nativeString(webkit.HeadersGetOne(rawHeaders, "Range"))
			ifNoneMatch = nativeString(webkit.HeadersGetOne(rawHeaders, "If-None-Match"))
		}
		res, hit, fastErr := invokeFastResourceHandler(n.options.FastResourceHandler, method, uri, rangeHeader, ifNoneMatch)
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
			preloaded = res
		}
	}
	req, err := http.NewRequestWithContext(n.ctx, method, uri, nil)
	if err != nil {
		if preloaded != nil && preloaded.Body != nil {
			_ = preloaded.Body.Close()
		}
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
		if preloaded != nil {
			serveLinuxResource(w, n, request, req, preloaded)
			return
		}
		if req.URL.Path == "/__guigo/call" {
			if subtle.ConstantTimeCompare([]byte(req.Header.Get("X-Guigo-Token")), []byte(n.bridgeToken)) != 1 {
				http.Error(w, "Forbidden", 403)
				return
			}
			if req.Method != http.MethodPost {
				http.Error(w, "Method Not Allowed", 405)
				return
			}
			if calls == nil {
				http.Error(w, "Call closed", 410)
				return
			}
			call, size, jsonBody, rawMode, status, replyErr := resolveCallRequest(calls, req)
			if replyErr != nil {
				jb, errData, _ := marshalReplyBuffer(*replyErr)
				if rawMode {
					serveLinuxResource(w, n, request, req, &Resource{
						StatusCode:   http.StatusInternalServerError,
						ContentType:  "application/json",
						CacheControl: "no-store",
						RawHeaders:   "X-Guigo-Error: 1\r\n",
						Bytes:        errData,
						onDone:       func() { releaseJSONBuffer(jb) },
					})
					return
				}
				serveLinuxResource(w, n, request, req, &Resource{
					StatusCode:   http.StatusOK,
					ContentType:  "application/json",
					CacheControl: "no-store",
					Bytes:        errData,
					onDone:       func() { releaseJSONBuffer(jb) },
				})
				return
			}
			if status != 0 {
				http.Error(w, http.StatusText(status), status)
				return
			}
			if input, ok := req.Body.(*linuxInput); ok {
				stop := context.AfterFunc(call.ctx, input.cancelRead)
				defer stop()
			}
			outcome := calls.runCall(call, n.options.Bindings, req.Body, size, jsonBody, rawMode)
			if rawMode {
				serveLinuxResource(w, n, request, req, buildCallRawResource(outcome))
				return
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
			serveLinuxResource(w, n, request, req, &Resource{
				StatusCode:   http.StatusOK,
				ContentType:  "application/json",
				CacheControl: "no-store",
				Bytes:        respData,
				onDone:       func() { releaseJSONBuffer(jb) },
				onFail:       onFail,
			})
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
		if _, ok := n.options.Handler.(fileHandler); ok && strings.HasSuffix(req.URL.Path, "/index.html") {
			req.URL.Path = strings.TrimSuffix(req.URL.Path, "index.html")
			req.URL.RawPath = ""
		}
		n.options.Handler.ServeHTTP(w, req)
	}()
}

// Read 读取原生流并传递取消或读取错误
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
	stream, cancel := glib.Ref(r.stream), glib.Ref(r.cancel)
	r.mu.Unlock()
	defer glib.Unref(stream)
	defer glib.Unref(cancel)
	var nativeErr *linuxError
	count := glib.InputRead(stream, unsafe.Pointer(&data[0]), uintptr(len(data)), cancel, &nativeErr)
	runtime.KeepAlive(data)
	if count < 0 {
		return 0, nativeError(nativeErr)
	}
	if count == 0 {
		return 0, io.EOF
	}
	return int(count), nil
}

// Close 释放请求流及取消标识
// 返回: error 关闭错误
func (r *linuxInput) Close() error {
	if r.stop != nil {
		r.stop()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	glib.Cancel(r.cancel)
	glib.Unref(r.stream)
	glib.Unref(r.cancel)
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

// ServeStream 直接流式发送可寻址只读流并负责关闭流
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

// WriteHeader 使用pipe2(O_CLOEXEC)单次系统调用创建管道并发布原生响应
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
	if !statusAllowsBody(rawStatus) {
		w.noBody = true
		headers := w.header.Clone()
		headers.Del("Content-Length")
		if w.window != nil {
			stream := glib.MemoryInput()
			if err := w.window.enqueueCleanup(func() {
				defer glib.Unref(stream)
				w.window.respondStream(w.request, stream, -1, status, headers)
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

// sendResponseSpec 免克隆向WebKit提交带扁平头与可选Header映射的原生流响应
// 入参: request 请求对象, stream 原生流, size 响应长度, status 状态码, spec 响应头规格
func (n *nativeWindow) sendResponseSpec(request, stream uintptr, size int64, status int, spec linuxHeaderSpec) {
	response := webkit.ResponseNew(stream, size)
	defer glib.Unref(response)
	webkit.ResponseStatus(response, uint32(status), http.StatusText(status))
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
			webkit.HeadersAppend(nativeHeaders, key, value)
		}
	}
	if spec.rawHeaders != "" {
		iterateRawHeaders(spec.rawHeaders, func(key, value string) {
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
			webkit.HeadersAppend(nativeHeaders, key, value)
		})
	}
	if contentType == "" && spec.contentType != "" && validHeaderValue(spec.contentType) {
		contentType = spec.contentType
		webkit.HeadersAppend(nativeHeaders, "Content-Type", contentType)
	}
	if !hasCC && spec.cacheControl != "" && validHeaderValue(spec.cacheControl) {
		webkit.HeadersAppend(nativeHeaders, "Cache-Control", spec.cacheControl)
	}
	if !hasETag && spec.etag != "" && validHeaderValue(spec.etag) {
		webkit.HeadersAppend(nativeHeaders, "ETag", spec.etag)
	}
	if !spec.omitLength && !hasLength && spec.contentLength >= 0 {
		webkit.HeadersAppend(nativeHeaders, "Content-Length", strconv.FormatInt(spec.contentLength, 10))
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	webkit.ResponseType(response, contentType)
	webkit.ResponseHeaders(response, nativeHeaders)
	webkit.FinishResponse(request, response)
}

// sendResponse 向WebKit提交原生流响应
// 入参: request 请求对象, stream 原生流, size 响应长度, status 状态码, headers 响应头
func (n *nativeWindow) sendResponse(request, stream uintptr, size int64, status int, headers http.Header) {
	n.sendResponseSpec(request, stream, size, status, linuxHeaderSpec{header: headers, contentLength: -1})
}

// finishEmpty 使用空内存流直接结束尚未登记的原生请求
// 入参: request 请求对象, status 状态码, headers 响应头
func (n *nativeWindow) finishEmpty(request uintptr, status int, headers http.Header) {
	stream := glib.MemoryInput()
	defer glib.Unref(stream)
	n.sendResponse(request, stream, 0, status, headers)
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
