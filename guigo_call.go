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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// 二进制调用体积上限、单块读取尺寸、提前取消ID缓冲容量、通知队列容量、直通待处理余量与JSON临时读缓冲尺寸
const (
	maxBinaryCallSize   int64 = 128 << 20
	binaryCallChunkSize       = 1 << 20
	maxPreCanceledIDs         = 1024
	maxNotifyQueue            = 1024
	maxDirectPending          = 64
	jsonReadPoolSize          = 64 << 10
)

// jsonReadPool 复用读入JSON参数与二进制调用头使用的64KiB临时缓冲
var jsonReadPool = sync.Pool{
	New: func() any {
		b := make([]byte, jsonReadPoolSize)
		return &b
	},
}

// callQueue 管理当前页面的调用、并发上限及单向异步通知队列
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
	notifyCh     chan notifyMessage
}

// notifyMessage 保存待后台异步解码与派发的页面单向通知
type notifyMessage struct {
	name string
	raw  json.RawMessage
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

// callRequestMeta 保存无需构造http.Request即可完成协议解析的调用请求元信息
type callRequestMeta struct {
	method        string
	token         string
	id            string
	queryID       string
	rawName       string
	rawMode       bool
	format        string
	rawLength     string
	contentType   string
	contentLength int64
}

// callOutcome 保存单次调用的执行结果、原始字节或多段直出信息及释放钩子
type callOutcome struct {
	reply       envelope
	raw         bool
	rawBytes    []byte
	rawParts    [][]byte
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

// marshalJSONValueBuffer 以不转义HTML的方式将单个JSON值编码到池化缓冲并隔离编码异常
// 入参: value 待编码值
// 返回: *jsonBuffer 池化编码缓冲, []byte JSON字节切片, bool 是否编码成功
func marshalJSONValueBuffer(value any) (jb *jsonBuffer, data []byte, ok bool) {
	defer func() {
		if recover() != nil {
			releaseJSONBuffer(jb)
			jb, data, ok = nil, nil, false
		}
	}()
	var err error
	jb, data, err = marshalJSONBuffer(value)
	if err != nil {
		return nil, nil, false
	}
	return jb, data, true
}

// decodeJSONArgs 将JSON参数字节解码为通用Go值，空载荷返回nil
// 入参: raw 原始JSON字节
// 返回: any 已解码参数, error 解码错误
func decodeJSONArgs(raw []byte) (any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var args any
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	return args, nil
}

// readJSONCall 按已知长度精确读满或用池化64KiB缓冲分块读取JSON参数并限制体积与取消响应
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
	if size > 0 {
		var data []byte
		if size <= jsonReadPoolSize {
			bufPtr := jsonReadPool.Get().(*[]byte)
			defer jsonReadPool.Put(bufPtr)
			data = (*bufPtr)[:int(size)]
		} else {
			data = make([]byte, int(size))
		}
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
		return decodeJSONArgs(data)
	}
	bufPtr := jsonReadPool.Get().(*[]byte)
	defer jsonReadPool.Put(bufPtr)
	buf := *bufPtr
	var data []byte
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
	return decodeJSONArgs(data)
}

// readBinaryCallBytes 直接从内存切片解码二进制调用帧并拷贝各二进制分片
// 入参: ctx 调用上下文, raw 完整二进制帧字节
// 返回: any 参数, error 解码错误
func readBinaryCallBytes(ctx context.Context, raw []byte) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := int64(len(raw))
	if size < 4 || size > maxBinaryCallSize {
		return nil, errors.New("invalid binary size")
	}
	length := int64(binary.LittleEndian.Uint32(raw[:4]))
	if length > 4<<20 || size < length+4 {
		return nil, errors.New("invalid binary header")
	}
	var packet binaryCall
	if err := json.Unmarshal(raw[4:4+length], &packet); err != nil {
		return nil, err
	}
	offset := 4 + length
	remaining := size - offset
	for _, part := range packet.Parts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if part.Size < 0 || part.Size > remaining || part.Size > int64(int(^uint(0)>>1)) {
			return nil, errors.New("invalid binary size")
		}
		data := make([]byte, int(part.Size))
		copy(data, raw[offset:offset+part.Size])
		if err := assignBinary(&packet.Args, part.Path, data); err != nil {
			return nil, err
		}
		offset += part.Size
		remaining -= part.Size
	}
	if remaining != 0 {
		return nil, errors.New("unexpected binary data")
	}
	return packet.Args, nil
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
	var header []byte
	var headerPoolPtr *[]byte
	if length <= jsonReadPoolSize {
		headerPoolPtr = jsonReadPool.Get().(*[]byte)
		header = (*headerPoolPtr)[:int(length)]
	} else {
		header = make([]byte, int(length))
	}
	if _, err := io.ReadFull(body, header); err != nil {
		if headerPoolPtr != nil {
			jsonReadPool.Put(headerPoolPtr)
		}
		return nil, err
	}
	var packet binaryCall
	err := json.Unmarshal(header, &packet)
	if headerPoolPtr != nil {
		jsonReadPool.Put(headerPoolPtr)
	}
	if err != nil {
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

// callMetaFromRequest 从标准http.Request提取调用请求协议头元信息
// 入参: r HTTP请求
// 返回: callRequestMeta 调用元信息
func callMetaFromRequest(r *http.Request) callRequestMeta {
	queryID := ""
	if r.URL != nil && r.URL.RawQuery != "" {
		queryID = r.URL.Query().Get("id")
	}
	return callRequestMeta{
		method:        r.Method,
		token:         r.Header.Get("X-Guigo-Token"),
		id:            r.Header.Get("X-Guigo-Id"),
		queryID:       queryID,
		rawName:       r.Header.Get("X-Guigo-Name"),
		rawMode:       r.Header.Get("X-Guigo-Raw") == "1",
		format:        r.Header.Get("X-Guigo-Format"),
		rawLength:     r.Header.Get("X-Guigo-Length"),
		contentType:   r.Header.Get("Content-Type"),
		contentLength: r.ContentLength,
	}
}

// resolveCallMeta 按协议头元信息解析二进制帧或JSON参数调用及callRaw原始直出模式
// 入参: calls 页面调用队列, meta 调用元信息, hasBody 是否携带请求体
// 返回: *pendingCall 待执行调用, int64 请求体长度, bool 是否JSON请求体, bool 是否原始响应模式, int 异常状态码, *envelope 协议级错误响应
func resolveCallMeta(calls *callQueue, meta callRequestMeta, hasBody bool) (*pendingCall, int64, bool, bool, int, *envelope) {
	rawMode := meta.rawMode
	jsonBody := meta.format == "json" || (rawMode && meta.format == "" && meta.rawLength == "" && (meta.contentLength == 0 || strings.Contains(strings.ToLower(meta.contentType), "application/json")))
	if !jsonBody {
		call, size, status, replyErr := resolveBinaryCallMeta(calls, meta, hasBody)
		return call, size, false, rawMode, status, replyErr
	}
	name, err := url.PathUnescape(meta.rawName)
	id := meta.id
	if id == "" {
		id = meta.queryID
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
	if meta.contentLength > maxBinaryCallSize {
		calls.finish(call)
		return nil, 0, true, rawMode, http.StatusBadRequest, nil
	}
	return call, meta.contentLength, true, rawMode, 0, nil
}

// resolveBinaryCallMeta 按协议头元信息解析单步直传或两步握手的二进制调用请求
// 入参: calls 页面调用队列, meta 调用元信息, hasBody 是否携带请求体
// 返回: *pendingCall 待执行调用, int64 请求体长度, int 异常状态码, *envelope 协议级错误响应
func resolveBinaryCallMeta(calls *callQueue, meta callRequestMeta, hasBody bool) (*pendingCall, int64, int, *envelope) {
	var call *pendingCall
	if meta.rawName != "" {
		name, err := url.PathUnescape(meta.rawName)
		id := meta.id
		if id == "" {
			id = meta.queryID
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
		call = calls.take(meta.queryID)
		if call == nil {
			return nil, 0, http.StatusGone, nil
		}
	}
	if !hasBody {
		calls.finish(call)
		return nil, 0, http.StatusBadRequest, nil
	}
	size := meta.contentLength
	if meta.rawLength != "" {
		parsed, err := strconv.ParseInt(meta.rawLength, 10, 64)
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

// resolveCallRequest 解析HTTP调用请求，兼容二进制帧与JSON参数及callRaw原始直出模式
// 入参: calls 页面调用队列, r HTTP请求
// 返回: *pendingCall 待执行调用, int64 请求体长度, bool 是否JSON请求体, bool 是否原始响应模式, int 异常状态码, *envelope 协议级错误响应
func resolveCallRequest(calls *callQueue, r *http.Request) (*pendingCall, int64, bool, bool, int, *envelope) {
	return resolveCallMeta(calls, callMetaFromRequest(r), r.Body != nil)
}

// replaceHeaderKey 大小写不敏感检查响应头是否存在目标键，存在时克隆删除全部同名键再写入新值
// 入参: h 原始响应头, key 规范头键名, value 新头值
// 返回: http.Header 替换后的响应头，未命中时原样返回
func replaceHeaderKey(h http.Header, key, value string) http.Header {
	if len(h) == 0 {
		return h
	}
	found := false
	for k := range h {
		if strings.EqualFold(k, key) {
			found = true
			break
		}
	}
	if !found {
		return h
	}
	cloned := h.Clone()
	for k := range cloned {
		if strings.EqualFold(k, key) {
			delete(cloned, k)
		}
	}
	cloned.Set(key, value)
	return cloned
}

// buildCallRawResource 将原始模式调用结果零拷贝封装为带扁平头与池回收回调的Resource
// 入参: outcome 调用执行结果
// 返回: *Resource 响应资源
func buildCallRawResource(outcome callOutcome) *Resource {
	if outcome.reply.Error != "" {
		invokeDiscard(outcome.discard)
		jb, data, _ := marshalReplyBuffer(outcome.reply)
		return &Resource{
			StatusCode:   http.StatusInternalServerError,
			ContentType:  "application/json",
			CacheControl: "no-store",
			RawHeaders:   "X-Guigo-Error: 1\r\n",
			Bytes:        data,
			onDone:       func() { releaseJSONBuffer(jb) },
		}
	}
	if outcome.raw {
		ct := outcome.contentType
		header := outcome.header
		if ct != "" {
			header = replaceHeaderKey(header, "Content-Type", ct)
		} else if !headerHasValidKey(header, "Content-Type") {
			ct = "application/octet-stream"
		}
		var onDone func()
		if outcome.discard != nil {
			discard := outcome.discard
			onDone = func() { go invokeDiscard(discard) }
		}
		return &Resource{
			StatusCode:   http.StatusOK,
			Header:       header,
			ContentType:  ct,
			CacheControl: "no-store",
			Bytes:        outcome.rawBytes,
			Parts:        outcome.rawParts,
			onDone:       onDone,
		}
	}
	jb, data, ok := marshalJSONValueBuffer(outcome.reply.Value)
	if !ok {
		invokeDiscard(outcome.discard)
		errBuf, errData, _ := marshalReplyBuffer(envelope{ID: outcome.reply.ID, Type: "reply", Error: "result is not JSON encodable"})
		return &Resource{
			StatusCode:   http.StatusInternalServerError,
			ContentType:  "application/json",
			CacheControl: "no-store",
			RawHeaders:   "X-Guigo-Error: 1\r\n",
			Bytes:        errData,
			onDone:       func() { releaseJSONBuffer(errBuf) },
		}
	}
	header := replaceHeaderKey(outcome.header, "Content-Type", "application/json")
	var onFail func()
	if outcome.discard != nil {
		discard := outcome.discard
		onFail = func() { go invokeDiscard(discard) }
	}
	return &Resource{
		StatusCode:   http.StatusOK,
		Header:       header,
		ContentType:  "application/json",
		CacheControl: "no-store",
		Bytes:        data,
		onDone:       func() { releaseJSONBuffer(jb) },
		onFail:       onFail,
	}
}

// pendingLimit 返回指定调用允许的待处理上限，直通调用享有独立余量
// 入参: name 调用方法名
// 返回: int 待处理上限
func (q *callQueue) pendingLimit(name string) int {
	if _, ok := q.direct[name]; ok {
		return q.maxPending + maxDirectPending
	}
	return q.maxPending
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
	if len(q.items) >= q.pendingLimit(message.Name) {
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
	if len(q.items) >= q.pendingLimit(name) {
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

// enqueueNotify 非阻塞将页面单向通知投递至异步保序队列，队列满或页面取消时安全丢弃
// 入参: name 通知名称, raw 原始JSON参数, handler 业务通知回调, onError 错误报告回调
// 返回: bool 是否成功入队
func (q *callQueue) enqueueNotify(name string, raw json.RawMessage, handler func(context.Context, string, any), onError func(error)) bool {
	if name == "" || handler == nil {
		return false
	}
	q.mu.Lock()
	if q.ctx.Err() != nil {
		q.mu.Unlock()
		return false
	}
	ch := q.notifyCh
	if ch == nil {
		ch = make(chan notifyMessage, maxNotifyQueue)
		q.notifyCh = ch
		go q.runNotifyLoop(ch, handler, onError)
	}
	q.mu.Unlock()
	select {
	case ch <- notifyMessage{name: name, raw: raw}:
		return true
	default:
		return false
	}
}

// runNotifyLoop 在后台Goroutine按到达顺序解码并派发页面单向通知，页面上下文取消后自动退出
// 入参: ch 通知队列, handler 业务通知回调, onError 错误报告回调
func (q *callQueue) runNotifyLoop(ch chan notifyMessage, handler func(context.Context, string, any), onError func(error)) {
	ctx := context.WithValue(q.ctx, pageContextKey{}, q.ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-ch:
			if ctx.Err() != nil {
				return
			}
			value, err := decodeJSONArgs(msg.raw)
			if err != nil {
				if onError != nil {
					onError(err)
				}
				continue
			}
			func() {
				defer func() {
					if v := recover(); v != nil && onError != nil {
						onError(fmt.Errorf("OnNotify panic: %v", v))
					}
				}()
				handler(ctx, msg.name, value)
			}()
		}
	}
}

// runCall 等待执行额度、解码请求参数并调用业务处理器，按需标记NeedAck或提取原始直出结果
// 入参: call 待执行调用, bindings 方法集合, body 请求流, size 请求长度, jsonBody 是否JSON参数, rawMode 是否原始响应模式
// 返回: callOutcome 调用结果
func (q *callQueue) runCall(call *pendingCall, bindings map[string]HandlerFunc, body io.Reader, size int64, jsonBody bool, rawMode bool) callOutcome {
	return q.runCallData(call, bindings, body, nil, size, jsonBody, rawMode)
}

// runCallData 支持流式或内联内存切片参数解码，在后台Goroutine反序列化参数并调用业务处理器
// 入参: call 待执行调用, bindings 方法集合, body 请求流, inlineBytes 已内联请求体字节, size 请求长度, jsonBody 是否JSON参数, rawMode 是否原始响应模式
// 返回: callOutcome 调用结果
func (q *callQueue) runCallData(call *pendingCall, bindings map[string]HandlerFunc, body io.Reader, inlineBytes []byte, size int64, jsonBody bool, rawMode bool) callOutcome {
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
	var args any
	var decodeErr error
	if inlineBytes != nil {
		if jsonBody {
			args, decodeErr = decodeJSONArgs(inlineBytes)
		} else {
			args, decodeErr = readBinaryCallBytes(call.ctx, inlineBytes)
		}
	} else if body != nil {
		if jsonBody {
			args, decodeErr = readJSONCall(call.ctx, body, size)
		} else {
			args, decodeErr = readBinaryCall(call.ctx, body, size)
		}
	} else if len(call.message.Args) > 0 {
		args, decodeErr = decodeJSONArgs(call.message.Args)
	}
	if decodeErr != nil {
		if ctxErr := call.ctx.Err(); ctxErr != nil {
			return callOutcome{reply: envelope{ID: call.message.ID, Type: "reply", Error: ctxErr.Error(), ErrorName: "AbortError", Code: "canceled"}}
		}
		reply := envelope{ID: call.message.ID, Type: "reply", Error: decodeErr.Error()}
		if errors.Is(decodeErr, context.Canceled) || errors.Is(decodeErr, context.DeadlineExceeded) {
			reply.ErrorName = "AbortError"
			reply.Code = "canceled"
		}
		return callOutcome{reply: reply}
	}
	reply := dispatchWithArgs(call.ctx, bindings, call.message, args)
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
			} else if result.RawParts != nil {
				outcome.raw = true
				outcome.rawParts = result.RawParts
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
