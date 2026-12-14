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
	"unsafe"

	"golang.org/x/sys/windows"
)

// requestBodyChunkSize 定义单次在STA线程读取原生请求流的块尺寸，减少跨线程切换频次
const requestBodyChunkSize = 1 << 20

// requestCopyPool 复用requestBody.WriteTo与小流直出使用的1MiB拷贝缓冲，宽字符头名供同步快路径零分配查询
var (
	requestCopyPool = sync.Pool{
		New: func() any {
			b := make([]byte, requestBodyChunkSize)
			return &b
		},
	}
	wideHeaderRange       = wide("Range")
	wideHeaderIfNoneMatch = wide("If-None-Match")
)

// resourceRequest 保存异步资源请求、所属线程请求流及单请求取消状态
type resourceRequest struct {
	deferral  *comObject
	body      *requestBody
	cancel    context.CancelFunc
	delivered bool
}

// requestBody 按块在窗口线程读取请求内容
type requestBody struct {
	mu     sync.Mutex
	window *nativeWindow
	ctx    context.Context
	object *comObject
}

// memoryResource 提供内存响应的寻址和关闭操作
type memoryResource struct{ *bytes.Reader }

// streamReader 在所属COM线程读取原生IStream
type streamReader struct {
	object *comObject
}

// resourceWriter 将响应延迟写入1MiB内存优先的共享存储，或通过ServeStream直通免落盘
type resourceWriter struct {
	ctx        context.Context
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
	r, _, _ := procSHCreateMemStream.Call(ptr, uintptr(uint32(len(data))))
	runtime.KeepAlive(data)
	if r == 0 {
		return nil, errors.New("SHCreateMemStream failed")
	}
	return *(**comObject)(unsafe.Pointer(&r)), nil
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

// formatHeadersWithLength 序列化安全的HTTP响应头文本，并按需补齐或剔除Content-Length
// 入参: headers 响应头集合, contentLength 待补齐长度，负值不补齐, omitLength 是否剔除Content-Length
// 返回: string HTTP响应头文本
func formatHeadersWithLength(headers http.Header, contentLength int64, omitLength bool) string {
	var header strings.Builder
	hasLength := false
	for key, values := range headers {
		if key == "" || strings.ContainsAny(key, " \t\r\n:\x00") {
			continue
		}
		if strings.EqualFold(key, "Content-Length") {
			if omitLength {
				continue
			}
			hasLength = true
		}
		for _, value := range values {
			if !strings.ContainsAny(value, "\r\n\x00") {
				header.WriteString(key)
				header.WriteString(": ")
				header.WriteString(value)
				header.WriteString("\r\n")
			}
		}
	}
	if !omitLength && !hasLength && contentLength >= 0 {
		header.WriteString("Content-Length: ")
		header.WriteString(strconv.FormatInt(contentLength, 10))
		header.WriteString("\r\n")
	}
	return header.String()
}

// formatHeaders 序列化安全的HTTP响应头文本
// 入参: headers 响应头集合
// 返回: string HTTP响应头文本
func formatHeaders(headers http.Header) string {
	return formatHeadersWithLength(headers, -1, false)
}

// Close 结束内存响应读取
// 返回: error 关闭错误
func (r *memoryResource) Close() error { return nil }

// Read 按需读取请求内容并在块间归还窗口线程
// 入参: b 输出缓冲区
// 返回: int 读取字节数, error 读取错误
func (r *requestBody) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	buffer := b[:min(len(b), requestBodyChunkSize)]
	var count int
	err := r.window.invoke(func() error {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if r.object == nil {
			return io.ErrClosedPipe
		}
		var err error
		count, err = (streamReader{r.object}).Read(buffer)
		return err
	})
	return count, err
}

// WriteTo 分块传输请求内容
// 入参: w 输出目标
// 返回: int64 写入字节数, error 传输错误
func (r *requestBody) WriteTo(w io.Writer) (int64, error) {
	bufPtr := requestCopyPool.Get().(*[]byte)
	defer requestCopyPool.Put(bufPtr)
	return io.CopyBuffer(struct{ io.Writer }{w}, struct{ io.Reader }{r}, *bufPtr)
}

// Close 在窗口线程释放请求流
// 返回: error 关闭错误
func (r *requestBody) Close() error {
	return r.window.enqueue(func() {
		release(r.object)
		r.object = nil
	})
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

// WriteHeader 设置响应状态码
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

// callResource 校验凭据后执行二进制调用或callRaw原始直出调用并直接返回纯内存响应
// 入参: calls 页面调用队列, r 资源请求
// 返回: *Resource 调用响应, error 请求错误
func (n *nativeWindow) callResource(calls *callQueue, r *http.Request) (*Resource, error) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Guigo-Token")), []byte(n.bridgeToken)) != 1 {
		return &Resource{StatusCode: 403, Bytes: []byte{}}, nil
	}
	if r.Method != http.MethodPost {
		return &Resource{StatusCode: http.StatusMethodNotAllowed, Bytes: []byte{}}, nil
	}
	if calls == nil {
		return &Resource{StatusCode: http.StatusGone, Bytes: []byte{}}, nil
	}
	call, size, jsonBody, rawMode, status, replyErr := resolveCallRequest(calls, r)
	if replyErr != nil {
		data, _ := marshalReply(*replyErr)
		if rawMode {
			return &Resource{
				StatusCode: http.StatusInternalServerError,
				Header:     http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}, "X-Guigo-Error": {"1"}},
				Bytes:      data,
			}, nil
		}
		return &Resource{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}}, Bytes: data}, nil
	}
	if status != 0 {
		return &Resource{StatusCode: status, Bytes: []byte{}}, nil
	}
	if body, ok := r.Body.(*requestBody); ok {
		body.ctx = call.ctx
	}
	outcome := calls.runCall(call, n.options.Bindings, r.Body, size, jsonBody, rawMode)
	if rawMode {
		code, headers, data, discardOnFinish, discardOnFail := buildCallRawResponse(outcome)
		return &Resource{
			StatusCode: code,
			Header:     headers,
			Bytes:      data,
			onDone:     discardOnFinish,
			onFail:     discardOnFail,
		}, nil
	}
	data, ok := marshalReply(outcome.reply)
	var onFail func()
	if outcome.reply.NeedAck {
		if !ok {
			calls.finish(call)
		} else {
			onFail = func() { calls.finish(call) }
		}
	}
	return &Resource{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}},
		Bytes:      data,
		onFail:     onFail,
	}, nil
}

// tryRespondFast 在STA线程同步完成纯内存或无体资源响应，跳过Deferral与Goroutine调度
// 入参: args 请求参数, method 请求方法, res 同步命中资源
// 返回: bool 是否已同步完成响应
func (n *nativeWindow) tryRespondFast(args *comObject, method string, res *Resource) bool {
	rawStatus := res.StatusCode
	if rawStatus == 0 {
		rawStatus = http.StatusOK
	}
	status := normalizeHTTPStatus(rawStatus)
	if !statusAllowsBody(rawStatus) {
		if res.Body != nil {
			_ = res.Body.Close()
		}
		headerText := formatHeadersWithLength(res.Header, -1, true)
		if !n.setResponse(args, nil, status, headerText) {
			invokeDiscard(res.onFail)
		}
		invokeDiscard(res.onDone)
		return true
	}
	if res.Bytes != nil {
		if len(res.Bytes) > maxMemStreamSize {
			return false
		}
		if res.Body != nil {
			_ = res.Body.Close()
		}
		headerText := formatHeadersWithLength(res.Header, int64(len(res.Bytes)), false)
		if method == http.MethodHead {
			if !n.setResponse(args, nil, status, headerText) {
				invokeDiscard(res.onFail)
			}
			invokeDiscard(res.onDone)
			return true
		}
		stream, err := createMemStream(res.Bytes)
		invokeDiscard(res.onDone)
		if err != nil {
			invokeDiscard(res.onFail)
			n.reportError(err)
			n.setResponse(args, nil, 500, "")
			return true
		}
		defer release(stream)
		if !n.setResponse(args, stream, status, headerText) {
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

// deliverResource 异步交付Resource对象，优先走SHCreateMemStream纯内存快路径
// 入参: args 请求参数, req HTTP请求, reqCancel 请求取消函数, resource 响应资源
// 返回: bool 取消函数所有权是否已转交responseSpool
func (n *nativeWindow) deliverResource(args *comObject, req *http.Request, reqCancel context.CancelFunc, resource *Resource) bool {
	rawStatus := resource.StatusCode
	if rawStatus == 0 {
		rawStatus = http.StatusOK
	}
	status := normalizeHTTPStatus(rawStatus)
	if !statusAllowsBody(rawStatus) {
		if resource.Body != nil {
			_ = resource.Body.Close()
		}
		headerText := formatHeadersWithLength(resource.Header, -1, true)
		invokeDiscard(resource.onDone)
		n.deliverNativeStream(args, nil, status, headerText, resource.onFail)
		return false
	}
	if resource.Bytes != nil {
		if resource.Body != nil {
			_ = resource.Body.Close()
		}
		headerText := formatHeadersWithLength(resource.Header, int64(len(resource.Bytes)), false)
		if req.Method == http.MethodHead {
			invokeDiscard(resource.onDone)
			n.deliverNativeStream(args, nil, status, headerText, resource.onFail)
			return false
		}
		if len(resource.Bytes) <= maxMemStreamSize {
			stream, err := createMemStream(resource.Bytes)
			invokeDiscard(resource.onDone)
			if err != nil {
				invokeDiscard(resource.onFail)
				if req.Context().Err() == nil {
					n.reportError(err)
				}
				_ = n.enqueue(func() {
					n.respond(args, nil, 500, "")
					n.finishResource(args)
				})
				return false
			}
			n.deliverNativeStream(args, stream, status, headerText, resource.onFail)
			return false
		}
		var body io.ReadSeekCloser
		if resource.onDone != nil {
			body = &discardReadSeekCloser{Reader: bytes.NewReader(resource.Bytes), discard: resource.onDone}
		} else {
			body = &memoryResource{bytes.NewReader(resource.Bytes)}
		}
		direct := &responseSpool{file: body, size: int64(len(resource.Bytes)), complete: true, refs: 1, cancel: reqCancel, pool: n.app.mta}
		defer direct.drop()
		n.deliverWithFail(args, direct, status, headerText, resource.onFail)
		return true
	}
	if resource.Body == nil {
		invokeDiscard(resource.onDone)
		invokeDiscard(resource.onFail)
		if req.Context().Err() == nil {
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
		if req.Context().Err() == nil {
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
	headerText := formatHeadersWithLength(resource.Header, size, false)
	if req.Method == http.MethodHead {
		_ = resource.Body.Close()
		invokeDiscard(resource.onDone)
		n.deliverNativeStream(args, nil, status, headerText, resource.onFail)
		return false
	}
	direct := &responseSpool{file: resource.Body, size: size, complete: true, refs: 1, cancel: reqCancel, pool: n.app.mta}
	defer direct.drop()
	n.deliverWithFail(args, direct, status, headerText, resource.onFail)
	return true
}

// resource 拦截请求，优先执行同源校验与FastResourceHandler同步快路径，未命中时移交后台Goroutine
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
	method, err := comString(request, 5)
	if err != nil {
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	if !localURL(uri) {
		n.setResponse(args, nil, 403, "")
		return
	}
	var preloaded *Resource
	if n.options.FastResourceHandler != nil && (method == http.MethodGet || method == http.MethodHead) && !isReservedLocalURL(parsedResourceOrigin, uri) {
		var rangeHeader, ifNoneMatch string
		var fastHeaders *comObject
		if hresult(com1(request, 9, uintptr(unsafe.Pointer(&fastHeaders)))) == nil && fastHeaders != nil {
			rangeHeader = comRequestHeader(fastHeaders, wideHeaderRange)
			ifNoneMatch = comRequestHeader(fastHeaders, wideHeaderIfNoneMatch)
			release(fastHeaders)
		}
		res, hit, fastErr := invokeFastResourceHandler(n.options.FastResourceHandler, method, uri, rangeHeader, ifNoneMatch)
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
			preloaded = res
		}
	}
	var content *comObject
	if err := hresult(com1(request, 7, uintptr(unsafe.Pointer(&content)))); err != nil {
		if preloaded != nil && preloaded.Body != nil {
			_ = preloaded.Body.Close()
		}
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
	if content != nil {
		body = &requestBody{window: n, ctx: reqCtx, object: content}
		input = body
	}
	req, err := http.NewRequestWithContext(reqCtx, method, uri, input)
	if err != nil {
		if preloaded != nil && preloaded.Body != nil {
			_ = preloaded.Body.Close()
		}
		reqCancel()
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	req.RequestURI = req.URL.RequestURI()
	if body != nil {
		req.ContentLength = -1
		var stat streamStat
		if hresult(com2(content, 12, uintptr(unsafe.Pointer(&stat)), 1)) == nil && int64(stat.Size) >= 0 {
			req.ContentLength = int64(stat.Size)
		}
	}
	if preloaded == nil {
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
	}
	var deferral *comObject
	if err := hresult(com1(args, 6, uintptr(unsafe.Pointer(&deferral)))); err != nil {
		if preloaded != nil && preloaded.Body != nil {
			_ = preloaded.Body.Close()
		}
		reqCancel()
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	com(args, 1)
	if n.resources == nil {
		n.resources = make(map[*comObject]resourceRequest)
	}
	if content != nil {
		com(content, 1)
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
		if preloaded != nil {
			cancelTransferred = n.deliverResource(args, req, reqCancel, preloaded)
			return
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
		w := &resourceWriter{ctx: req.Context(), temporary: &n.temporary, mta: n.app.mta, header: make(http.Header)}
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
			headerText := formatHeaders(w.header)
			if req.Method == http.MethodHead {
				_ = w.direct.Close()
				n.deliverNativeStream(args, nil, w.status, headerText, nil)
				return
			}
			if w.directSize <= responseSpoolMemoryLimit {
				bufPtr := requestCopyPool.Get().(*[]byte)
				data := (*bufPtr)[:int(w.directSize)]
				_, readErr := w.direct.Seek(0, io.SeekStart)
				if readErr == nil && len(data) > 0 {
					_, readErr = io.ReadFull(w.direct, data)
				}
				_ = w.direct.Close()
				if readErr == nil {
					stream, streamErr := createMemStream(data)
					requestCopyPool.Put(bufPtr)
					if streamErr == nil {
						n.deliverNativeStream(args, stream, w.status, headerText, nil)
						return
					}
					if req.Context().Err() == nil {
						n.reportError(streamErr)
					}
					_ = n.enqueue(func() {
						n.respond(args, nil, 500, "")
						n.finishResource(args)
					})
					return
				}
				requestCopyPool.Put(bufPtr)
				if req.Context().Err() == nil {
					n.reportError(readErr)
				}
				_ = n.enqueue(func() {
					n.respond(args, nil, 500, "")
					n.finishResource(args)
				})
				return
			}
			direct := &responseSpool{file: w.direct, size: w.directSize, complete: true, refs: 1, cancel: reqCancel, pool: n.app.mta}
			cancelTransferred = true
			defer direct.drop()
			n.deliverWithFail(args, direct, w.status, headerText, nil)
			return
		}
		w.WriteHeader(200)
		headerText := formatHeaders(w.header)
		if w.spool == nil {
			if req.Method == http.MethodHead || w.noBody {
				n.deliverNativeStream(args, nil, w.status, headerText, nil)
				return
			}
			stream, streamErr := createMemStream(nil)
			if streamErr == nil {
				n.deliverNativeStream(args, stream, w.status, headerText, nil)
				return
			}
			empty := &responseSpool{complete: true, refs: 1, cancel: reqCancel, pool: n.app.mta}
			cancelTransferred = true
			defer empty.drop()
			n.deliverWithFail(args, empty, w.status, headerText, nil)
			return
		}
		defer w.spool.drop()
		w.spool.finish(nil)
		if req.Method == http.MethodHead {
			n.deliverNativeStream(args, nil, w.status, headerText, nil)
			return
		}
		if w.spool.file == nil {
			stream, streamErr := createMemStream(w.spool.memory)
			if streamErr == nil {
				n.deliverNativeStream(args, stream, w.status, headerText, nil)
				return
			}
		}
		w.spool.mu.Lock()
		w.spool.cancel = reqCancel
		w.spool.mu.Unlock()
		cancelTransferred = true
		n.deliverWithFail(args, w.spool, w.status, headerText, nil)
	}()
}

// deliverNativeStream 将已就绪的纯内存或空原生流投递到STA线程响应请求，失败时执行清理回调
// 入参: args 请求参数, stream 原生流, status 状态码, headerText 已格式化响应头, onFail 失败释放回调
func (n *nativeWindow) deliverNativeStream(args, stream *comObject, status int, headerText string, onFail func()) {
	if n.isClosed() {
		release(stream)
		invokeDiscard(onFail)
		return
	}
	status = normalizeHTTPStatus(status)
	if err := n.enqueueCleanup(func() {
		defer release(stream)
		entry, ok := n.resources[args]
		if !ok {
			invokeDiscard(onFail)
			return
		}
		entry.delivered = true
		n.resources[args] = entry
		defer n.finishResource(args)
		if !n.respond(args, stream, status, headerText) {
			invokeDiscard(onFail)
		}
	}, func() {
		release(stream)
		invokeDiscard(onFail)
	}); err != nil {
		release(stream)
		invokeDiscard(onFail)
	}
}

// deliverWithFail 把完整可读资源通过MTA原生流交给WebView2，不在内存复制整个响应
// 入参: args 请求参数, spool 响应存储, status 状态码, headerText 已格式化响应头, onFail 失败释放回调
func (n *nativeWindow) deliverWithFail(args *comObject, spool *responseSpool, status int, headerText string, onFail func()) {
	if n.isClosed() {
		invokeDiscard(onFail)
		return
	}
	stream, err := spool.native(0)
	if err != nil {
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
	n.deliverNativeStream(args, stream, status, headerText, onFail)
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
			release(request.body.object)
			request.body.object = nil
		}
		com(request.deferral, 3)
		release(request.deferral)
		release(args)
	}
}

// setResponse 为单次WebView2资源请求写入原生响应
// 入参: args 请求参数, stream 响应流, status 状态码, headers 响应头文本
// 返回: bool 是否成功交付原生响应
func (n *nativeWindow) setResponse(args, stream *comObject, status int, headers string) bool {
	env := n.env()
	if env == nil {
		return false
	}
	status = normalizeHTTPStatus(status)
	var response *comObject
	if err := hresult(com(env, 4, uintptr(unsafe.Pointer(stream)), uintptr(status), uintptr(unsafe.Pointer(wide(http.StatusText(status)))), uintptr(unsafe.Pointer(wide(headers))), uintptr(unsafe.Pointer(&response)))); err != nil {
		if n.ctx.Err() == nil {
			n.reportError(err)
		}
		return false
	}
	defer release(response)
	if err := hresult(com(args, 5, uintptr(unsafe.Pointer(response)))); err != nil {
		if n.ctx.Err() == nil {
			n.reportError(err)
		}
		return false
	}
	return true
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
