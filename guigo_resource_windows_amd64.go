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

// requestCopyPool 复用requestBody.WriteTo使用的1MiB拷贝缓冲
var requestCopyPool = sync.Pool{
	New: func() any {
		b := make([]byte, requestBodyChunkSize)
		return &b
	},
}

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

// formatHeaders 序列化安全的HTTP响应头文本
// 入参: headers 响应头集合
// 返回: string HTTP响应头文本
func formatHeaders(headers http.Header) string {
	var header strings.Builder
	for key, values := range headers {
		if key == "" || strings.ContainsAny(key, " \t\r\n:\x00") {
			continue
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
	return header.String()
}

// Close 结束内存响应读取
// 返回: error 关闭错误
func (r *memoryResource) Close() error { return nil }

// callResource 校验凭据后执行单步直传或预登记的二进制调用并直接返回内存响应
// 入参: calls 页面调用队列, r 资源请求
// 返回: *Resource 调用响应, error 请求错误
func (n *nativeWindow) callResource(calls *callQueue, r *http.Request) (*Resource, error) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Guigo-Token")), []byte(n.bridgeToken)) != 1 {
		return &Resource{StatusCode: 403, Body: &memoryResource{bytes.NewReader(nil)}}, nil
	}
	if r.Method != http.MethodPost {
		return &Resource{StatusCode: http.StatusMethodNotAllowed, Body: &memoryResource{bytes.NewReader(nil)}}, nil
	}
	if calls == nil {
		return &Resource{StatusCode: http.StatusGone, Body: &memoryResource{bytes.NewReader(nil)}}, nil
	}
	call, size, status, replyErr := resolveBinaryCall(calls, r)
	if replyErr != nil {
		data := marshalReply(*replyErr)
		return &Resource{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}}, Body: &memoryResource{bytes.NewReader(data)}}, nil
	}
	if status != 0 {
		return &Resource{StatusCode: status, Body: &memoryResource{bytes.NewReader(nil)}}, nil
	}
	if body, ok := r.Body.(*requestBody); ok {
		body.ctx = call.ctx
	}
	result := calls.run(call, n.options.Bindings, r.Body, size)
	data := marshalReply(result)
	return &Resource{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}}, Body: &memoryResource{bytes.NewReader(data)}}, nil
}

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

// resource 拦截请求并为单次请求建立独立可取消子上下文后移交后台Goroutine
// 入参: args 资源请求参数
func (n *nativeWindow) resource(args *comObject) {
	var request *comObject
	if err := hresult(com(args, 3, uintptr(unsafe.Pointer(&request)))); err != nil {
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
	var content *comObject
	if err := hresult(com(request, 7, uintptr(unsafe.Pointer(&content)))); err != nil {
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
		reqCancel()
		n.reportError(err)
		n.setResponse(args, nil, 500, "")
		return
	}
	req.RequestURI = req.URL.RequestURI()
	if body != nil {
		req.ContentLength = -1
		var stat streamStat
		if hresult(com(content, 12, uintptr(unsafe.Pointer(&stat)), 1)) == nil && int64(stat.Size) >= 0 {
			req.ContentLength = int64(stat.Size)
		}
	}
	var headers, iterator *comObject
	if hresult(com(request, 9, uintptr(unsafe.Pointer(&headers)))) == nil && headers != nil {
		if hresult(com(headers, 8, uintptr(unsafe.Pointer(&iterator)))) == nil && iterator != nil {
			var has int32
			if hresult(com(iterator, 4, uintptr(unsafe.Pointer(&has)))) == nil {
				for has != 0 {
					var key, value *uint16
					if hresult(com(iterator, 3, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&value)))) != nil {
						break
					}
					req.Header.Add(windows.UTF16PtrToString(key), windows.UTF16PtrToString(value))
					procCoTaskMemFree.Call(uintptr(unsafe.Pointer(key)))
					procCoTaskMemFree.Call(uintptr(unsafe.Pointer(value)))
					has = 0
					if hresult(com(iterator, 5, uintptr(unsafe.Pointer(&has)))) != nil {
						break
					}
				}
			}
			release(iterator)
		}
		release(headers)
	}
	var deferral *comObject
	if err := hresult(com(args, 6, uintptr(unsafe.Pointer(&deferral)))); err != nil {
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
		if !localURL(uri) {
			_ = n.enqueue(func() {
				n.respond(args, nil, 403, "")
				n.finishResource(args)
			})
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
				if resource != nil && resource.Body != nil {
					resource.Body.Close()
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
				rawStatus := resource.StatusCode
				if rawStatus == 0 {
					rawStatus = http.StatusOK
				}
				status := normalizeHTTPStatus(rawStatus)
				if !statusAllowsBody(rawStatus) {
					if resource.Body != nil {
						_ = resource.Body.Close()
					}
					cloned := resource.Header.Clone()
					if cloned != nil {
						cloned.Del("Content-Length")
					}
					headerText := formatHeaders(cloned)
					_ = n.enqueue(func() {
						n.respond(args, nil, status, headerText)
						n.finishResource(args)
					})
					return
				}
				if resource.Body == nil {
					if req.Context().Err() == nil {
						n.reportError(errors.New("missing resource body"))
					}
					_ = n.enqueue(func() {
						n.respond(args, nil, 500, "")
						n.finishResource(args)
					})
					return
				}
				size, e := resource.Body.Seek(0, io.SeekEnd)
				if e != nil || size < 0 {
					resource.Body.Close()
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
					return
				}
				cloned := resource.Header.Clone()
				if cloned == nil {
					cloned = make(http.Header)
				}
				if cloned.Get("Content-Length") == "" {
					cloned.Set("Content-Length", strconv.FormatInt(size, 10))
				}
				if req.Method == http.MethodHead {
					resource.Body.Close()
					headerText := formatHeaders(cloned)
					_ = n.enqueue(func() {
						n.respond(args, nil, status, headerText)
						n.finishResource(args)
					})
					return
				}
				direct := &responseSpool{file: resource.Body, size: size, complete: true, refs: 1, cancel: reqCancel, pool: n.app.mta}
				cancelTransferred = true
				defer direct.drop()
				n.deliver(args, direct, status, cloned)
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
			if req.Method == http.MethodHead {
				_ = w.direct.Close()
				headerText := formatHeaders(w.header.Clone())
				_ = n.enqueue(func() {
					n.respond(args, nil, w.status, headerText)
					n.finishResource(args)
				})
				return
			}
			direct := &responseSpool{file: w.direct, size: w.directSize, complete: true, refs: 1, cancel: reqCancel, pool: n.app.mta}
			cancelTransferred = true
			defer direct.drop()
			n.deliver(args, direct, w.status, w.header.Clone())
			return
		}
		w.WriteHeader(200)
		if w.spool == nil {
			headerText := formatHeaders(w.header.Clone())
			if req.Method == http.MethodHead || w.noBody || !statusAllowsBody(w.status) {
				_ = n.enqueue(func() {
					n.respond(args, nil, w.status, headerText)
					n.finishResource(args)
				})
				return
			}
			empty := &responseSpool{complete: true, refs: 1, cancel: reqCancel, pool: n.app.mta}
			cancelTransferred = true
			defer empty.drop()
			n.deliver(args, empty, w.status, w.header.Clone())
			return
		}
		defer w.spool.drop()
		w.spool.finish(nil)
		if req.Method == http.MethodHead {
			headerText := formatHeaders(w.header.Clone())
			_ = n.enqueue(func() {
				n.respond(args, nil, w.status, headerText)
				n.finishResource(args)
			})
			return
		}
		w.spool.mu.Lock()
		w.spool.cancel = reqCancel
		w.spool.mu.Unlock()
		cancelTransferred = true
		n.deliver(args, w.spool, w.status, w.header.Clone())
	}()
}

// deliver 把完整可读资源交给原生流，不在内存复制整个响应
// 入参: args 请求参数, spool 响应存储, status 状态码, headers 响应头
func (n *nativeWindow) deliver(args *comObject, spool *responseSpool, status int, headers http.Header) {
	if n.isClosed() {
		return
	}
	stream, err := spool.native(0)
	if err != nil {
		if n.ctx.Err() == nil {
			n.reportError(err)
		}
		_ = n.enqueue(func() {
			n.respond(args, nil, 500, "")
			n.finishResource(args)
		})
		return
	}
	status = normalizeHTTPStatus(status)
	headerText := formatHeaders(headers)
	if err := n.enqueueCleanup(func() {
		defer release(stream)
		entry, ok := n.resources[args]
		if !ok {
			return
		}
		entry.delivered = true
		n.resources[args] = entry
		defer n.finishResource(args)
		n.respond(args, stream, status, headerText)
	}, func() { release(stream) }); err != nil {
		release(stream)
	}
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
func (n *nativeWindow) setResponse(args, stream *comObject, status int, headers string) {
	env := n.env()
	if env == nil {
		return
	}
	status = normalizeHTTPStatus(status)
	var response *comObject
	if err := hresult(com(env, 4, uintptr(unsafe.Pointer(stream)), uintptr(status), uintptr(unsafe.Pointer(wide(http.StatusText(status)))), uintptr(unsafe.Pointer(wide(headers))), uintptr(unsafe.Pointer(&response)))); err != nil {
		if n.ctx.Err() == nil {
			n.reportError(err)
		}
		return
	}
	defer release(response)
	if err := hresult(com(args, 5, uintptr(unsafe.Pointer(response)))); err != nil && n.ctx.Err() == nil {
		n.reportError(err)
	}
}

// respond 创建WebView2资源响应
// 入参: args 请求参数, stream 响应流, status 状态码, headers 响应头文本
func (n *nativeWindow) respond(args, stream *comObject, status int, headers string) {
	if _, ok := n.resources[args]; !ok {
		return
	}
	n.setResponse(args, stream, status, headers)
}
