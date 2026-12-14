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
	"unsafe"

	"golang.org/x/sys/unix"
)

// linuxHeaderTarget 保存GTK线程同步遍历请求头时的目标头映射
var linuxHeaderTarget http.Header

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

// writeLinuxCallRawData 向标准响应写入器写出已编码的callRaw响应字节并管理Discard生命周期
// 入参: w 响应写入器, code 状态码, headers 响应头, data 响应字节, discardOnFinish 写完释放回调, discardOnFail 失败释放回调
// 返回: error 写入错误
func writeLinuxCallRawData(w http.ResponseWriter, code int, headers http.Header, data []byte, discardOnFinish, discardOnFail func()) error {
	defer invokeDiscard(discardOnFinish)
	dst := w.Header()
	for k, vals := range headers {
		dst[k] = append([]string(nil), vals...)
	}
	w.WriteHeader(code)
	_, err := w.Write(data)
	if err != nil {
		invokeDiscard(discardOnFail)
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

// prepareLinuxHeaders 复制响应头并按需补齐或删除Content-Length，不修改调用方头映射
// 入参: src 原始响应头, contentLength 待补齐长度，负值不补齐, omitLength 是否删除Content-Length
// 返回: http.Header 副本响应头
func prepareLinuxHeaders(src http.Header, contentLength int64, omitLength bool) http.Header {
	headers := src.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	if omitLength {
		headers.Del("Content-Length")
		return headers
	}
	if contentLength >= 0 && headers.Get("Content-Length") == "" {
		headers.Set("Content-Length", strconv.FormatInt(contentLength, 10))
	}
	return headers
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

// serveLinuxResource 将Resource交付给WebKit，优先走GMemoryInputStream免管道路径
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
		w.header = prepareLinuxHeaders(resource.Header, -1, true)
		invokeDiscard(resource.onDone)
		w.WriteHeader(rawStatus)
		return
	}
	if resource.Bytes != nil {
		headers := prepareLinuxHeaders(resource.Header, int64(len(resource.Bytes)), false)
		if req.Method == http.MethodHead {
			if n.respondMemory(request, nil, status, headers, resource.onDone, resource.onFail) {
				w.status = status
				return
			}
			invokeDiscard(resource.onDone)
			w.header = headers
			w.WriteHeader(status)
			return
		}
		if n.respondMemory(request, resource.Bytes, status, headers, resource.onDone, resource.onFail) {
			w.status = status
			return
		}
		defer invokeDiscard(resource.onDone)
		w.header = headers
		w.WriteHeader(status)
		_, w.err = w.Write(resource.Bytes)
		if w.err != nil {
			invokeDiscard(resource.onFail)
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
	w.header = prepareLinuxHeaders(resource.Header, size, false)
	w.WriteHeader(status)
	if req.Method != http.MethodHead {
		_, w.err = io.Copy(w, resource.Body)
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
				buf, errData, _ := marshalReplyBuffer(*replyErr)
				defer releaseJSONBuffer(buf)
				if rawMode {
					errHeaders := http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}, "X-Guigo-Error": {"1"}, "Content-Length": {strconv.Itoa(len(errData))}}
					if n.respondMemory(request, errData, http.StatusInternalServerError, errHeaders, nil, nil) {
						w.status = http.StatusInternalServerError
						return
					}
					for k, vals := range errHeaders {
						w.header[k] = vals
					}
					w.WriteHeader(http.StatusInternalServerError)
					_, w.err = w.Write(errData)
					return
				}
				errHeaders := http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}, "Content-Length": {strconv.Itoa(len(errData))}}
				if n.respondMemory(request, errData, http.StatusOK, errHeaders, nil, nil) {
					w.status = http.StatusOK
					return
				}
				writeLinuxBinaryReply(w, calls, nil, errData)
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
				code, respHeaders, respData, discardOnFinish, discardOnFail := buildCallRawResponse(outcome)
				if n.respondMemory(request, respData, code, respHeaders, discardOnFinish, discardOnFail) {
					w.status = code
					return
				}
				w.err = writeLinuxCallRawData(w, code, respHeaders, respData, discardOnFinish, discardOnFail)
				return
			}
			buf, respData, ok := marshalReplyBuffer(outcome.reply)
			defer releaseJSONBuffer(buf)
			var onFail func()
			var failCall *pendingCall
			if outcome.reply.NeedAck {
				if !ok {
					calls.finish(call)
				} else {
					onFail = func() { calls.finish(call) }
					failCall = call
				}
			}
			respHeaders := http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}, "Content-Length": {strconv.Itoa(len(respData))}}
			if n.respondMemory(request, respData, http.StatusOK, respHeaders, nil, onFail) {
				w.status = http.StatusOK
				return
			}
			writeLinuxBinaryReply(w, calls, failCall, respData)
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
		_, err = io.Copy(w, stream)
		if err != nil {
			w.err = err
		}
		return err
	}
	return nil
}

// WriteHeader 创建带FD_CLOEXEC标记的管道并发布原生响应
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
	reader, writer, err := os.Pipe()
	if err != nil {
		w.err = err
		_ = w.window.enqueue(func() { w.window.finishResponse(w.request, 500, nil) })
		return
	}
	fd, err := unix.FcntlInt(reader.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	runtime.KeepAlive(reader)
	_ = reader.Close()
	if err != nil {
		_ = writer.Close()
		w.err = err
		_ = w.window.enqueue(func() { w.window.finishResponse(w.request, 500, nil) })
		return
	}
	stream := glib.UnixInput(int32(fd), 1)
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
	if err = w.window.enqueueCleanup(func() {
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

// sendResponse 向WebKit提交原生流响应
// 入参: request 请求对象, stream 原生流, size 响应长度, status 状态码, headers 响应头
func (n *nativeWindow) sendResponse(request, stream uintptr, size int64, status int, headers http.Header) {
	response := webkit.ResponseNew(stream, size)
	defer glib.Unref(response)
	webkit.ResponseStatus(response, uint32(status), http.StatusText(status))
	contentType := headers.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	webkit.ResponseType(response, contentType)
	nativeHeaders := webkit.HeadersNew(1)
	for key, values := range headers {
		for _, value := range values {
			if key != "" && !strings.ContainsAny(key, " \t\r\n:\x00") && !strings.ContainsAny(value, "\r\n\x00") {
				webkit.HeadersAppend(nativeHeaders, key, value)
			}
		}
	}
	webkit.ResponseHeaders(response, nativeHeaders)
	webkit.FinishResponse(request, response)
}

// finishEmpty 使用空内存流直接结束尚未登记的原生请求
// 入参: request 请求对象, status 状态码, headers 响应头
func (n *nativeWindow) finishEmpty(request uintptr, status int, headers http.Header) {
	stream := glib.MemoryInput()
	defer glib.Unref(stream)
	n.sendResponse(request, stream, 0, status, headers)
}

// respondStream 将原生流交给WebKit并释放请求引用
// 入参: request 请求对象, stream 原生流, size 响应长度, status 状态码, headers 响应头
func (n *nativeWindow) respondStream(request, stream uintptr, size int64, status int, headers http.Header) {
	if !n.resources[request] {
		return
	}
	delete(n.resources, request)
	defer glib.Unref(request)
	n.sendResponse(request, stream, size, status, headers)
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

// tryRespondFast 在GTK主线程通过GMemoryInputStream同步完成响应，零管道零Goroutine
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
		headers := prepareLinuxHeaders(res.Header, -1, true)
		stream := glib.MemoryInput()
		defer glib.Unref(stream)
		n.sendResponse(request, stream, -1, status, headers)
		invokeDiscard(res.onDone)
		return true
	}
	if res.Bytes != nil {
		if len(res.Bytes) > maxMemStreamSize || (len(res.Bytes) > 0 && glib.MemoryInputFromBytes == nil) {
			return false
		}
		headers := prepareLinuxHeaders(res.Header, int64(len(res.Bytes)), false)
		if method == http.MethodHead {
			if res.Body != nil {
				_ = res.Body.Close()
				res.Body = nil
			}
			n.finishEmpty(request, status, headers)
			invokeDiscard(res.onDone)
			return true
		}
		stream := newLinuxMemoryStream(res.Bytes)
		if stream == 0 {
			return false
		}
		if res.Body != nil {
			_ = res.Body.Close()
			res.Body = nil
		}
		invokeDiscard(res.onDone)
		defer glib.Unref(stream)
		n.sendResponse(request, stream, int64(len(res.Bytes)), status, headers)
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

// respondMemory 在后台线程构造GMemoryInputStream并投递至GTK线程完成响应，绕过os.Pipe
// 入参: request 原生请求对象, data 响应字节, status 状态码, headers 响应头, onDone 拷贝完释放回调, onFail 投递失败释放回调
// 返回: bool 是否已走纯内存快路径提交
func (n *nativeWindow) respondMemory(request uintptr, data []byte, status int, headers http.Header, onDone, onFail func()) bool {
	if len(data) > maxMemStreamSize || (len(data) > 0 && glib.MemoryInputFromBytes == nil) {
		return false
	}
	status = normalizeLinuxStatus(status)
	stream := newLinuxMemoryStream(data)
	if stream == 0 {
		return false
	}
	invokeDiscard(onDone)
	size := int64(len(data))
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
		n.respondStream(request, stream, size, status, headers)
	}, discard); err != nil {
		discard()
	}
	return true
}
