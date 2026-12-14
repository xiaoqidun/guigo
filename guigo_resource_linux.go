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

// writeLinuxBinaryReply 写入二进制调用响应，写入失败时立即完成调用并触发Discard清理未交付资源
// 入参: w 响应写入器, calls 调用队列, call 当前调用, reply 调用结果
func writeLinuxBinaryReply(w http.ResponseWriter, calls *callQueue, call *pendingCall, reply envelope) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	buf, data := marshalReplyBuffer(reply)
	_, err := w.Write(data)
	releaseJSONBuffer(buf)
	if err != nil && call != nil {
		calls.finish(call)
	}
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

// linuxResource 获取原生请求并按所属视图路由交给后台Goroutine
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
	req, err := http.NewRequestWithContext(n.ctx, webkit.RequestMethod(request), uri, nil)
	if err != nil {
		n.reportError(err)
		n.finishEmpty(request, 400, nil)
		return
	}
	req.RequestURI = req.URL.RequestURI()
	headers := webkit.RequestHeaders(request)
	linuxHeaderTarget = req.Header
	webkit.HeadersEach(headers, linuxCallbacks.headers, 0)
	linuxHeaderTarget = nil
	navigatingURI := n.navigatingURI
	if navigatingURI != "" && stripFragment(uri) == navigatingURI {
		n.navigatingURI = ""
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
			req.ContentLength, _ = strconv.ParseInt(value, 10, 64)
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
		if !localURL(uri) {
			http.Error(w, "Forbidden", 403)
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
			call, size, status, replyErr := resolveBinaryCall(calls, req)
			if replyErr != nil {
				writeLinuxBinaryReply(w, calls, nil, *replyErr)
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
			reply := calls.run(call, n.options.Bindings, req.Body, size)
			writeLinuxBinaryReply(w, calls, call, reply)
			return
		}
		if isReservedPath(req.URL.Path) {
			http.Error(w, "Not Found", 404)
			return
		}
		if n.options.ResourceHandler != nil {
			resource, err := n.options.ResourceHandler(req)
			if resource != nil && resource.Body != nil {
				defer resource.Body.Close()
			}
			if err != nil {
				w.err = err
				http.Error(w, "Internal Server Error", 500)
				return
			}
			if resource != nil {
				status := resource.StatusCode
				if status == 0 {
					status = http.StatusOK
				}
				if !statusAllowsBody(status) {
					if resource.Header != nil {
						w.header = resource.Header.Clone()
					}
					w.header.Del("Content-Length")
					w.WriteHeader(status)
					return
				}
				if resource.Body == nil {
					w.err = errors.New("missing resource body")
					http.Error(w, "Missing resource body", 500)
					return
				}
				size, err := resource.Body.Seek(0, io.SeekEnd)
				if err == nil {
					_, err = resource.Body.Seek(0, io.SeekStart)
				}
				if err != nil || size < 0 {
					w.err = err
					if w.err == nil {
						w.err = errors.New("invalid resource stream")
					}
					http.Error(w, "Invalid resource stream", 500)
					return
				}
				if resource.Header != nil {
					w.header = resource.Header.Clone()
				}
				if w.header.Get("Content-Length") == "" {
					w.header.Set("Content-Length", strconv.FormatInt(size, 10))
				}
				w.WriteHeader(status)
				if req.Method != http.MethodHead {
					_, w.err = io.Copy(w, resource.Body)
				}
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
