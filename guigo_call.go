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
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// 二进制调用体积上限、单块读取尺寸与提前取消ID缓冲容量
const (
	maxBinaryCallSize   int64 = 128 << 20
	binaryCallChunkSize       = 1 << 20
	maxPreCanceledIDs         = 1024
)

// callQueue 管理当前页面的调用及执行上限
type callQueue struct {
	mu           sync.Mutex
	ctx          context.Context
	items        map[string]*pendingCall
	canceled     map[string]int
	canceledRing []string
	canceledPos  int
	slots        chan struct{}
	maxPending   int
	direct       map[string]struct{}
}

// pendingCall 保存调用参数和取消状态
type pendingCall struct {
	ctx     context.Context
	cancel  context.CancelFunc
	message envelope
	started bool
	discard func()
}

// binaryCall 描述二进制参数的位置及长度
type binaryCall struct {
	Args  any          `json:"args"`
	Parts []binaryPart `json:"parts"`
}

// binaryPart 定位参数中的字节数据
type binaryPart struct {
	Path []string `json:"path"`
	Size int64    `json:"size"`
}

// pageContextKey 标识调用所属页面的生命周期
type pageContextKey struct{}

// callOutcome 保存单次调用的执行结果、原始字节直出信息及释放钩子
type callOutcome struct {
	reply       envelope
	raw         bool
	rawBytes    []byte
	contentType string
	header      http.Header
	discard     func()
}

// PageContext 从处理器调用上下文中提取所属页面的生命周期上下文
// 当页面发生导航或窗口关闭时，返回的上下文取消；非宿主上下文原样返回
// 入参: ctx 处理器收到的调用上下文
// 返回: context.Context 页面上下文
func PageContext(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	if page, ok := ctx.Value(pageContextKey{}).(context.Context); ok {
		return page
	}
	return ctx
}

// resolveCallLimits 计算页面调用并发上限与挂起队列上限
// 入参: maxConcurrent 期望并发上限，非正值使用默认值
// 返回: int 并发上限, int 挂起队列上限
func resolveCallLimits(maxConcurrent int) (int, int) {
	if maxConcurrent <= 0 {
		maxConcurrent = max(32, runtime.GOMAXPROCS(0)*2)
	}
	return maxConcurrent, max(128, maxConcurrent*4)
}

// newCallQueue 创建页面调用队列
// 入参: ctx 页面上下文, maxConcurrent 并发上限，非正值使用默认值, directCalls 跳过并发槽的轻量调用名
// 返回: *callQueue 调用队列
func newCallQueue(ctx context.Context, maxConcurrent int, directCalls []string) *callQueue {
	maxConcurrent, maxPending := resolveCallLimits(maxConcurrent)
	var direct map[string]struct{}
	if len(directCalls) > 0 {
		direct = make(map[string]struct{}, len(directCalls))
		for _, name := range directCalls {
			if name != "" {
				direct[name] = struct{}{}
			}
		}
	}
	return &callQueue{
		ctx:        ctx,
		items:      make(map[string]*pendingCall),
		slots:      make(chan struct{}, maxConcurrent),
		maxPending: maxPending,
		direct:     direct,
	}
}

// invokeDiscard 安全执行结果释放回调并隔离业务异常
// 入参: fn 释放回调
func invokeDiscard(fn func()) {
	if fn == nil {
		return
	}
	defer func() { _ = recover() }()
	fn()
}

// marshalJSONValue 以不转义HTML的方式编码单个JSON值并隔离编码异常
// 入参: value 待编码值
// 返回: []byte JSON字节切片, bool 是否编码成功
func marshalJSONValue(value any) (data []byte, ok bool) {
	var jb *jsonBuffer
	defer func() {
		if recover() != nil {
			releaseJSONBuffer(jb)
			data, ok = nil, false
		}
	}()
	var raw []byte
	var err error
	jb, raw, err = marshalJSONBuffer(value)
	if err != nil {
		return nil, false
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	releaseJSONBuffer(jb)
	return out, true
}

// readJSONCall 分块读取JSON请求参数并限制总体积与取消响应
// 入参: ctx 调用上下文, body 请求流, size 请求长度
// 返回: any 已解码参数, error 读取或解码错误
func readJSONCall(ctx context.Context, body io.Reader, size int64) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if body == nil || size == 0 {
		return nil, nil
	}
	if size > maxBinaryCallSize {
		return nil, errors.New("invalid call payload size")
	}
	var data []byte
	if size > 0 {
		data = make([]byte, 0, min(int(size), binaryCallChunkSize))
	}
	buf := make([]byte, min(binaryCallChunkSize, 64<<10))
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := body.Read(buf)
		if n > 0 {
			if int64(len(data)+n) > maxBinaryCallSize {
				return nil, errors.New("invalid call payload size")
			}
			data = append(data, buf[:n]...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if len(data) == 0 {
		return nil, nil
	}
	var args any
	if err := json.Unmarshal(data, &args); err != nil {
		return nil, err
	}
	return args, nil
}

// readBinaryCall 读取元信息与原始字节并还原参数，限制总体积上限
// 入参: ctx 调用上下文, body 请求流, size 请求长度
// 返回: any 参数, error 解码错误
func readBinaryCall(ctx context.Context, body io.Reader, size int64) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if size < 4 || size > maxBinaryCallSize {
		return nil, errors.New("invalid binary size")
	}
	var prefix [4]byte
	if _, err := io.ReadFull(body, prefix[:]); err != nil {
		return nil, err
	}
	length := int64(binary.LittleEndian.Uint32(prefix[:]))
	if length > 4<<20 || size < length+4 {
		return nil, errors.New("invalid binary header")
	}
	header := make([]byte, int(length))
	if _, err := io.ReadFull(body, header); err != nil {
		return nil, err
	}
	var packet binaryCall
	if err := json.Unmarshal(header, &packet); err != nil {
		return nil, err
	}
	remaining := size - length - 4
	for _, part := range packet.Parts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if part.Size < 0 || part.Size > remaining || part.Size > int64(int(^uint(0)>>1)) {
			return nil, errors.New("invalid binary size")
		}
		data := make([]byte, int(part.Size))
		for offset := 0; offset < len(data); {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			end := min(offset+binaryCallChunkSize, len(data))
			if _, err := io.ReadFull(body, data[offset:end]); err != nil {
				return nil, err
			}
			offset = end
		}
		if err := assignBinary(&packet.Args, part.Path, data); err != nil {
			return nil, err
		}
		remaining -= part.Size
	}
	if remaining != 0 {
		return nil, errors.New("unexpected binary data")
	}
	return packet.Args, nil
}

// assignBinary 将原始字节写入元信息指定位置
// 入参: value 参数位置, path 字段路径, data 原始字节
// 返回: error 路径错误
func assignBinary(value *any, path []string, data []byte) error {
	if len(path) == 0 {
		if *value != nil {
			return errors.New("invalid binary target")
		}
		*value = data
		return nil
	}
	switch parent := (*value).(type) {
	case map[string]any:
		child, ok := parent[path[0]]
		if !ok {
			break
		}
		if err := assignBinary(&child, path[1:], data); err != nil {
			return err
		}
		parent[path[0]] = child
		return nil
	case []any:
		i, err := strconv.Atoi(path[0])
		if err != nil || i < 0 || i >= len(parent) {
			break
		}
		return assignBinary(&parent[i], path[1:], data)
	}
	return errors.New("invalid binary path")
}

// resolveCallRequest 解析HTTP调用请求，兼容二进制帧与JSON参数及callRaw原始直出模式
// 入参: calls 页面调用队列, r HTTP请求
// 返回: *pendingCall 待执行调用, int64 请求体长度, bool 是否JSON请求体, bool 是否原始响应模式, int 异常状态码, *envelope 协议级错误响应
func resolveCallRequest(calls *callQueue, r *http.Request) (*pendingCall, int64, bool, bool, int, *envelope) {
	rawMode := r.Header.Get("X-Guigo-Raw") == "1"
	format := r.Header.Get("X-Guigo-Format")
	jsonBody := format == "json" || (rawMode && format == "" && r.Header.Get("X-Guigo-Length") == "" && (r.ContentLength == 0 || strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json")))
	if !jsonBody {
		call, size, status, replyErr := resolveBinaryCall(calls, r)
		return call, size, false, rawMode, status, replyErr
	}
	rawName := r.Header.Get("X-Guigo-Name")
	name, err := url.PathUnescape(rawName)
	id := r.Header.Get("X-Guigo-Id")
	if id == "" {
		id = r.URL.Query().Get("id")
	}
	if err != nil || name == "" || id == "" {
		return nil, 0, true, rawMode, http.StatusBadRequest, nil
	}
	call, err := calls.startCall(id, name, false)
	if err != nil {
		reply := envelope{ID: id, Type: "reply", Error: err.Error()}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			reply.ErrorName = "AbortError"
			reply.Code = "canceled"
		}
		return nil, 0, true, rawMode, http.StatusOK, &reply
	}
	if r.ContentLength > maxBinaryCallSize {
		calls.finish(call)
		return nil, 0, true, rawMode, http.StatusBadRequest, nil
	}
	return call, r.ContentLength, true, rawMode, 0, nil
}

// buildCallRawResponse 将原始模式调用结果转换为HTTP状态码、响应头、响应体与释放回调
// 入参: outcome 调用执行结果
// 返回: int 状态码, http.Header 响应头, []byte 响应字节, func() 写完即释回调, func() 失败即释回调
func buildCallRawResponse(outcome callOutcome) (int, http.Header, []byte, func(), func()) {
	if outcome.reply.Error != "" {
		invokeDiscard(outcome.discard)
		headers := http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}, "X-Guigo-Error": {"1"}}
		data, _ := marshalReply(outcome.reply)
		headers.Set("Content-Length", strconv.Itoa(len(data)))
		return http.StatusInternalServerError, headers, data, nil, nil
	}
	if outcome.raw {
		headers := outcome.header.Clone()
		if headers == nil {
			headers = make(http.Header)
		}
		if outcome.contentType != "" {
			headers.Set("Content-Type", outcome.contentType)
		} else if headers.Get("Content-Type") == "" {
			headers.Set("Content-Type", "application/octet-stream")
		}
		if headers.Get("Cache-Control") == "" {
			headers.Set("Cache-Control", "no-store")
		}
		headers.Set("Content-Length", strconv.Itoa(len(outcome.rawBytes)))
		return http.StatusOK, headers, outcome.rawBytes, outcome.discard, nil
	}
	data, ok := marshalJSONValue(outcome.reply.Value)
	if !ok {
		invokeDiscard(outcome.discard)
		headers := http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}, "X-Guigo-Error": {"1"}}
		errData, _ := marshalReply(envelope{ID: outcome.reply.ID, Type: "reply", Error: "result is not JSON encodable"})
		headers.Set("Content-Length", strconv.Itoa(len(errData)))
		return http.StatusInternalServerError, headers, errData, nil, nil
	}
	headers := outcome.header.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "application/json")
	if headers.Get("Cache-Control") == "" {
		headers.Set("Cache-Control", "no-store")
	}
	headers.Set("Content-Length", strconv.Itoa(len(data)))
	return http.StatusOK, headers, data, nil, outcome.discard
}

// resolveBinaryCall 解析单步直传或两步握手的二进制调用请求并提取合法长度
// 入参: calls 页面调用队列, r HTTP请求
// 返回: *pendingCall 待执行调用, int64 请求体长度, int 异常HTTP状态码, *envelope 协议级错误响应
func resolveBinaryCall(calls *callQueue, r *http.Request) (*pendingCall, int64, int, *envelope) {
	rawName := r.Header.Get("X-Guigo-Name")
	var call *pendingCall
	if rawName != "" {
		name, err := url.PathUnescape(rawName)
		id := r.Header.Get("X-Guigo-Id")
		if id == "" {
			id = r.URL.Query().Get("id")
		}
		if err != nil || name == "" || id == "" {
			return nil, 0, http.StatusBadRequest, nil
		}
		call, err = calls.startBinary(id, name)
		if err != nil {
			reply := envelope{ID: id, Type: "reply", Error: err.Error()}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				reply.ErrorName = "AbortError"
				reply.Code = "canceled"
			}
			return nil, 0, http.StatusOK, &reply
		}
	} else {
		call = calls.take(r.URL.Query().Get("id"))
		if call == nil {
			return nil, 0, http.StatusGone, nil
		}
	}
	if r.Body == nil {
		calls.finish(call)
		return nil, 0, http.StatusBadRequest, nil
	}
	size := r.ContentLength
	if rawLength := r.Header.Get("X-Guigo-Length"); rawLength != "" {
		parsed, err := strconv.ParseInt(rawLength, 10, 64)
		if err != nil {
			calls.finish(call)
			return nil, 0, http.StatusBadRequest, nil
		}
		size = parsed
	}
	if size < 4 || size > maxBinaryCallSize {
		calls.finish(call)
		return nil, 0, http.StatusBadRequest, nil
	}
	return call, size, 0, nil
}

// add 登记调用并限制待处理数量
// 入参: message 请求消息
// 返回: *pendingCall 已登记调用, error 登记错误
func (q *callQueue) add(message envelope) (*pendingCall, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.ctx.Err(); err != nil {
		return nil, err
	}
	if message.ID == "" || message.Name == "" || q.items[message.ID] != nil {
		return nil, errors.New("invalid call")
	}
	if len(q.items) >= q.maxPending {
		return nil, errors.New("too many pending calls")
	}
	ctx, cancel := context.WithCancel(context.WithValue(q.ctx, pageContextKey{}, q.ctx))
	call := &pendingCall{ctx: ctx, cancel: cancel, message: message}
	q.items[message.ID] = call
	return call, nil
}

// startCall 单步登记并启动直传调用，兼容提前到达的取消信号
// 入参: id 请求标识, name 调用方法名, binary 是否为二进制帧
// 返回: *pendingCall 已启动调用, error 登记或取消错误
func (q *callQueue) startCall(id, name string, binary bool) (*pendingCall, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.ctx.Err(); err != nil {
		return nil, err
	}
	if id == "" || name == "" || q.items[id] != nil {
		return nil, errors.New("invalid call")
	}
	if idx, canceled := q.canceled[id]; canceled {
		delete(q.canceled, id)
		if idx >= 0 && idx < len(q.canceledRing) && q.canceledRing[idx] == id {
			q.canceledRing[idx] = ""
		}
		return nil, context.Canceled
	}
	if len(q.items) >= q.maxPending {
		return nil, errors.New("too many pending calls")
	}
	ctx, cancel := context.WithCancel(context.WithValue(q.ctx, pageContextKey{}, q.ctx))
	call := &pendingCall{
		ctx:     ctx,
		cancel:  cancel,
		message: envelope{ID: id, Type: "call", Name: name, Binary: binary},
		started: true,
	}
	q.items[id] = call
	return call, nil
}

// startBinary 单步登记并启动直传二进制调用，兼容提前到达的取消信号
// 入参: id 请求标识, name 调用方法名
// 返回: *pendingCall 已启动调用, error 登记或取消错误
func (q *callQueue) startBinary(id, name string) (*pendingCall, error) {
	return q.startCall(id, name, true)
}

// take 取得尚未开始的二进制调用
// 入参: id 请求标识
// 返回: *pendingCall 待执行调用
func (q *callQueue) take(id string) *pendingCall {
	q.mu.Lock()
	defer q.mu.Unlock()
	call := q.items[id]
	if call == nil || !call.message.Binary || call.started {
		return nil
	}
	call.started = true
	return call
}

// remove 取消调用并移除未执行请求，尚未登记的标识记入有界提前取消集
// 入参: id 请求标识
func (q *callQueue) remove(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if call := q.items[id]; call != nil {
		call.cancel()
		if !call.started {
			delete(q.items, id)
		}
		return
	}
	if id == "" {
		return
	}
	if q.canceled == nil {
		q.canceled = make(map[string]int, 16)
		q.canceledRing = make([]string, 0, maxPreCanceledIDs)
	}
	if _, exists := q.canceled[id]; exists {
		return
	}
	var slot int
	if len(q.canceledRing) < maxPreCanceledIDs {
		slot = len(q.canceledRing)
		q.canceledRing = append(q.canceledRing, id)
	} else {
		slot = q.canceledPos
		if evicted := q.canceledRing[slot]; evicted != "" {
			delete(q.canceled, evicted)
		}
		q.canceledRing[slot] = id
		q.canceledPos = (q.canceledPos + 1) % maxPreCanceledIDs
	}
	q.canceled[id] = slot
}

// accept 确认页面已接收结果并移交资源所有权
// 入参: id 请求标识
func (q *callQueue) accept(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if call := q.items[id]; call != nil && call.discard != nil && call.ctx.Err() == nil {
		call.discard = nil
		call.cancel()
		delete(q.items, id)
	}
}

// finish 移除调用并释放未交付结果
// 入参: call 已执行调用
func (q *callQueue) finish(call *pendingCall) {
	q.mu.Lock()
	call.cancel()
	discard := call.discard
	call.discard = nil
	if q.items[call.message.ID] == call {
		delete(q.items, call.message.ID)
	}
	q.mu.Unlock()
	invokeDiscard(discard)
}

// runCall 等待执行额度、解码请求参数并调用业务处理器，按需标记NeedAck或提取原始字节直出结果
// 入参: call 待执行调用, bindings 方法集合, body 请求流, size 请求长度, jsonBody 是否JSON参数, rawMode 是否原始响应模式
// 返回: callOutcome 调用结果
func (q *callQueue) runCall(call *pendingCall, bindings map[string]HandlerFunc, body io.Reader, size int64, jsonBody bool, rawMode bool) callOutcome {
	delivered := false
	defer func() {
		if !delivered {
			q.finish(call)
		}
	}()
	q.mu.Lock()
	call.started = true
	q.mu.Unlock()
	if _, ok := q.direct[call.message.Name]; !ok {
		select {
		case q.slots <- struct{}{}:
			defer func() { <-q.slots }()
		case <-call.ctx.Done():
			return callOutcome{reply: envelope{ID: call.message.ID, Type: "reply", Error: call.ctx.Err().Error(), ErrorName: "AbortError", Code: "canceled"}}
		}
	} else if err := call.ctx.Err(); err != nil {
		return callOutcome{reply: envelope{ID: call.message.ID, Type: "reply", Error: err.Error(), ErrorName: "AbortError", Code: "canceled"}}
	}
	if body != nil {
		var args any
		var err error
		if jsonBody {
			args, err = readJSONCall(call.ctx, body, size)
		} else {
			args, err = readBinaryCall(call.ctx, body, size)
		}
		if err != nil {
			if ctxErr := call.ctx.Err(); ctxErr != nil {
				return callOutcome{reply: envelope{ID: call.message.ID, Type: "reply", Error: ctxErr.Error(), ErrorName: "AbortError", Code: "canceled"}}
			}
			reply := envelope{ID: call.message.ID, Type: "reply", Error: err.Error()}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				reply.ErrorName = "AbortError"
				reply.Code = "canceled"
			}
			return callOutcome{reply: reply}
		}
		call.message.Args = args
	}
	reply := dispatch(call.ctx, bindings, call.message)
	var result Result
	var hasResult bool
	switch value := reply.Value.(type) {
	case Result:
		result, hasResult = value, true
	case *Result:
		if value != nil {
			result, hasResult = *value, true
		} else {
			reply.Value = nil
		}
	}
	if rawMode {
		if hasResult {
			reply.Value = result.Value
		}
		if err := call.ctx.Err(); err != nil {
			if hasResult {
				invokeDiscard(result.Discard)
			}
			reply.Value = nil
			reply.Error = err.Error()
			reply.ErrorName = "AbortError"
			reply.Code = "canceled"
			return callOutcome{reply: reply}
		}
		outcome := callOutcome{reply: reply}
		if hasResult {
			if result.RawBytes != nil {
				outcome.raw = true
				outcome.rawBytes = result.RawBytes
				outcome.contentType = result.ContentType
			}
			outcome.header = result.Header
			outcome.discard = result.Discard
		}
		return outcome
	}
	if hasResult {
		reply.Value = result.Value
		if result.Discard != nil {
			q.mu.Lock()
			call.discard = result.Discard
			if call.ctx.Err() == nil {
				delivered = true
				reply.NeedAck = true
			}
			q.mu.Unlock()
			if delivered {
				context.AfterFunc(call.ctx, func() { q.finish(call) })
			}
		}
	}
	if err := call.ctx.Err(); err != nil {
		reply.Value = nil
		reply.NeedAck = false
		reply.Error = err.Error()
		reply.ErrorName = "AbortError"
		reply.Code = "canceled"
	}
	return callOutcome{reply: reply}
}

// run 等待执行额度并调用业务处理器
// 入参: call 待执行调用, bindings 方法集合, body 二进制请求流, size 请求长度
// 返回: envelope 调用结果
func (q *callQueue) run(call *pendingCall, bindings map[string]HandlerFunc, body io.Reader, size int64) envelope {
	return q.runCall(call, bindings, body, size, false, false).reply
}
