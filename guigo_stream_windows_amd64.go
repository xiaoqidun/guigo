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
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// 临时响应文件的独占访问权限、关闭自动删除标志、内存缓冲阈值、MTA工作池参数及原子流槽位规模
const (
	temporaryFileAccess      = syscall.GENERIC_READ | syscall.GENERIC_WRITE | 0x10000
	temporaryFileFlags       = 0x100 | 0x04000000
	responseSpoolMemoryLimit = 1 << 20
	mtaWorkerQueueSize       = 32
	streamBucketCount        = 256
	streamBucketMask         = streamBucketCount - 1
	streamBucketWays         = 8
)

// 原生IStream分段原子槽位表、溢出表、虚函数表、标准COM接口标识与MTA任务结果Channel池
var (
	streamBuckets              [streamBucketCount]streamBucket
	streamOverflowMu           sync.RWMutex
	streamOverflow             = make(map[uintptr]*nativeStream)
	streamOverflowCount        atomic.Int32
	streamTable                [14]uintptr
	iidUnknown                 = syscall.GUID{Data1: 0x00000000, Data2: 0x0000, Data3: 0x0000, Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	iidMarshal                 = syscall.GUID{Data1: 0x00000003, Data2: 0x0000, Data3: 0x0000, Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	iidStream                  = syscall.GUID{Data1: 0x0000000C, Data2: 0x0000, Data3: 0x0000, Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	iidSequentialStream        = syscall.GUID{Data1: 0x0C733A30, Data2: 0x2A1C, Data3: 0x11CE, Data4: [8]byte{0xAD, 0xE5, 0x00, 0xAA, 0x00, 0x44, 0x77, 0x3D}}
	iidAgileObject             = syscall.GUID{Data1: 0x94EA2B94, Data2: 0xE9CC, Data3: 0x49E0, Data4: [8]byte{0xC0, 0xFF, 0xEE, 0x64, 0xCA, 0x8F, 0x5B, 0x90}}
	clsidFreeThreadedMarshaler = syscall.GUID{Data1: 0x0000033A, Data2: 0x0000, Data3: 0x0000, Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	mtaDonePool                = sync.Pool{
		New: func() any {
			return make(chan error, 1)
		},
	}
)

// streamBucket 保存单个缓存行对齐的八路原生流原子指针桶
type streamBucket struct {
	slots [streamBucketWays]atomic.Pointer[nativeStream]
}

// mtaTask 保存待MTA工作池执行的操作或FTM构造参数与结果Channel
type mtaTask struct {
	fn     func() error
	ftmObj uintptr
	ftmOut **comObject
	done   chan error
}

// mtaWorker 保存单个MTA线程独占队列并通过填充隔离缓存行
type mtaWorker struct {
	tasks chan mtaTask
	_     [56]byte
}

// mtaPool 管理有界并发MTA工作线程池，采用按线程分片队列消除锁竞争与队头阻塞
type mtaPool struct {
	mu         sync.Mutex
	sendMu     sync.RWMutex
	workers    []mtaWorker
	stop       chan struct{}
	maxWorkers int
	ready      atomic.Bool
	closing    atomic.Bool
	closed     bool
	next       atomic.Uint64
	wg         sync.WaitGroup
}

// temporaryDirectory 管理当前窗口的临时文件目录
type temporaryDirectory struct {
	mu     sync.Mutex
	path   string
	closed bool
}

// temporaryFile 保存临时文件及所属目录
type temporaryFile struct {
	*os.File
	directory *temporaryDirectory
}

// responseSpool 为生产者和原生流提供内存优先、多段零拷贝及超限溢出临时文件的共享存储
type responseSpool struct {
	mu         sync.Mutex
	directory  *temporaryDirectory
	pool       *mtaPool
	memory     []byte
	parts      [][]byte
	file       io.ReadSeekCloser
	size       int64
	complete   bool
	immutable  bool
	done       atomic.Bool
	err        error
	refs       int
	streamRefs int
	cancel     context.CancelFunc
	stop       func() bool
	onDone     func()
}

// immutableStreamOwner 以纯原子引用计数管理不可变只读原生流及其克隆的取消与释放回调
type immutableStreamOwner struct {
	refs   atomic.Int32
	pool   *mtaPool
	cancel context.CancelFunc
	onDone func()
}

// nativeStream 实现可跨线程读取和克隆的只读IStream，不可变单块与多段分片走无spool锁直读快路径，FTM在首次查询IID_IMarshal时懒创建
type nativeStream struct {
	table     *[14]uintptr
	refs      atomic.Int32
	bucket    uint16
	way       int8
	immutable bool
	mu        sync.Mutex
	offset    int64
	size      int64
	mem       []byte
	parts     [][]byte
	partIdx   int
	partOff   int64
	spool     *responseSpool
	owner     *immutableStreamOwner
	pool      *mtaPool
	marshalMu sync.Mutex
	marshal   atomic.Pointer[comObject]
	pin       runtime.Pinner
}

// streamStat 对应STATSTG
type streamStat struct {
	Name     uintptr
	Type     uint32
	Size     uint64
	Modified uint64
	Created  uint64
	Accessed uint64
	Mode     uint32
	Locks    uint32
	Class    syscall.GUID
	State    uint32
	Reserved uint32
}

// init 固定原生流回调入口
func init() {
	streamTable = [14]uintptr{
		syscall.NewCallback(streamQuery),
		syscall.NewCallback(streamAddRef),
		syscall.NewCallback(streamRelease),
		syscall.NewCallback(streamRead),
		syscall.NewCallback(streamWrite),
		syscall.NewCallback(streamSeek),
		syscall.NewCallback(streamSetSize),
		syscall.NewCallback(streamCopy),
		syscall.NewCallback(streamCommit),
		syscall.NewCallback(streamRevert),
		syscall.NewCallback(streamRegion),
		syscall.NewCallback(streamRegion),
		syscall.NewCallback(streamGetStat),
		syscall.NewCallback(streamClone),
	}
}

// newDefaultMTAPool 创建按默认并发度配置的有界MTA工作线程池
// 返回: *mtaPool MTA工作池
func newDefaultMTAPool() *mtaPool {
	return newMTAPool(min(max(4, runtime.GOMAXPROCS(0)), 8))
}

// newMTAPool 创建按需启动的有界并发MTA工作线程池
// 入参: maxWorkers 最大并发工作线程数
// 返回: *mtaPool MTA工作池
func newMTAPool(maxWorkers int) *mtaPool {
	if maxWorkers < 1 {
		maxWorkers = 1
	}
	return &mtaPool{
		stop:       make(chan struct{}),
		maxWorkers: maxWorkers,
	}
}

// createFTMDirect 优先在当前线程直接创建自由线程封送器，未初始化COM失败时回退MTA工作池
// 入参: obj 外部COM对象指针, out 封送器输出地址, pool 可选MTA工作池
// 返回: error 创建错误
func createFTMDirect(obj uintptr, out **comObject, pool *mtaPool) error {
	hr, _, _ := procCoCreateFreeThreadedMarshaler.Call(obj, uintptr(unsafe.Pointer(out)))
	if err := hresult(hr); err == nil {
		return nil
	} else if pool == nil {
		return err
	}
	return pool.createFTM(obj, out)
}

// newImmutableNativeStream 为不可变单块或多段只读切片直接构造零拷贝MTA原生IStream，绕过responseSpool分配与锁竞争
// 入参: pool MTA工作池, mem 单块只读切片, parts 多段只读切片, size 总字节数, cancel 关联请求取消函数, onDone 流全部释放后回调
// 返回: *comObject 原生流, error 创建错误
func newImmutableNativeStream(pool *mtaPool, mem []byte, parts [][]byte, size int64, cancel context.CancelFunc, onDone func()) (*comObject, error) {
	if pool == nil {
		if cancel != nil {
			cancel()
		}
		invokeDiscard(onDone)
		return nil, ErrClosed
	}
	return newImmutableNativeStreamDirect(pool, mem, parts, size, cancel, onDone)
}

// newImmutableNativeStreamDirect 为不可变单块或多段只读切片零双拷直接构造分段只读IStream，支持同步直出免大块拼接与MTA切换
// 入参: pool 可选MTA工作池, mem 单块只读切片, parts 多段只读切片, size 总字节数, cancel 关联请求取消函数, onDone 流全部释放后回调
// 返回: *comObject 原生流, error 创建错误
func newImmutableNativeStreamDirect(pool *mtaPool, mem []byte, parts [][]byte, size int64, cancel context.CancelFunc, onDone func()) (*comObject, error) {
	if len(parts) > 0 {
		total, nonEmpty, single := resourcePartsInfo(parts)
		size = total
		if nonEmpty == 0 {
			mem, parts = nil, nil
		} else if nonEmpty == 1 {
			mem, parts = single, nil
		}
	} else {
		size = int64(len(mem))
	}
	owner := &immutableStreamOwner{pool: pool, cancel: cancel, onDone: onDone}
	owner.refs.Store(1)
	return owner.open(0, mem, parts, size)
}

// newResponseSpool 创建内存优先并在超限时溢出到临时文件的响应存储
// 入参: ctx 运行上下文, directory 临时目录, pool 所属MTA工作池
// 返回: *responseSpool 响应存储
func newResponseSpool(ctx context.Context, directory *temporaryDirectory, pool *mtaPool) *responseSpool {
	s := &responseSpool{directory: directory, pool: pool, refs: 1}
	s.stop = context.AfterFunc(ctx, func() { s.finish(ctx.Err()) })
	return s
}

// streamBucketIndex 计算原生流地址所属原子槽位桶索引
// 入参: self 原生流地址
// 返回: uintptr 桶索引
func streamBucketIndex(self uintptr) uintptr {
	return (((self >> 4) * 0x9e3779b97f4a7c15) >> 56) & streamBucketMask
}

// registerStream 将已固定的原生流无锁登记到分段原子槽位表，单桶满时回退溢出表
// 入参: self 原生流地址, stream 原生流对象
func registerStream(self uintptr, stream *nativeStream) {
	idx := streamBucketIndex(self)
	bucket := &streamBuckets[idx]
	stream.bucket = uint16(idx)
	for way := range streamBucketWays {
		stream.way = int8(way)
		if bucket.slots[way].CompareAndSwap(nil, stream) {
			return
		}
	}
	stream.way = -1
	streamOverflowMu.Lock()
	streamOverflow[self] = stream
	streamOverflowCount.Add(1)
	streamOverflowMu.Unlock()
}

// unregisterStream 从原子槽位表或溢出表原子摘除原生流并返回是否首次摘除
// 入参: self 原生流地址, stream 原生流对象
// 返回: bool 是否首次摘除
func unregisterStream(self uintptr, stream *nativeStream) bool {
	if stream.way >= 0 {
		return streamBuckets[stream.bucket].slots[stream.way].CompareAndSwap(stream, nil)
	}
	streamOverflowMu.Lock()
	cur, ok := streamOverflow[self]
	if ok && cur == stream {
		delete(streamOverflow, self)
		streamOverflowCount.Add(-1)
		streamOverflowMu.Unlock()
		return true
	}
	streamOverflowMu.Unlock()
	return false
}

// lookupStream 从分段原子槽位表无锁检索原生流对象，溢出表非空时回退查询
// 入参: self 原生流地址
// 返回: *nativeStream 流对象, bool 是否存在
func lookupStream(self uintptr) (*nativeStream, bool) {
	bucket := &streamBuckets[streamBucketIndex(self)]
	for way := range streamBucketWays {
		if stream := bucket.slots[way].Load(); stream != nil && uintptr(unsafe.Pointer(stream)) == self {
			return stream, true
		}
	}
	if streamOverflowCount.Load() == 0 {
		return nil, false
	}
	streamOverflowMu.RLock()
	stream, ok := streamOverflow[self]
	streamOverflowMu.RUnlock()
	return stream, ok
}

// releaseDirect 直接递减已知原生流对象的引用计数并在归零时解除固定与回收底层存储
// 入参: self 原生流地址, stream 原生流对象
// 返回: uintptr 递减后的引用计数
func releaseDirect(self uintptr, stream *nativeStream) uintptr {
	refs, decremented := releaseRefPositive(&stream.refs)
	if !decremented {
		return 0
	}
	if refs == 0 {
		if unregisterStream(self, stream) {
			release(stream.marshal.Swap(nil))
			stream.pool = nil
			stream.mem = nil
			stream.parts = nil
			if stream.owner != nil {
				owner := stream.owner
				stream.owner = nil
				owner.release()
			} else if stream.spool != nil {
				spool := stream.spool
				stream.spool = nil
				spool.dropStream()
			}
			stream.pin.Unpin()
		}
		return 0
	}
	return uintptr(refs)
}

// ensureMarshal 在首次查询IID_IMarshal时就地懒创建自由线程封送器，未初始化COM线程回退MTA工作池
// 入参: self 原生流地址
// 返回: *comObject 自由线程封送器对象，失败返回nil
func (s *nativeStream) ensureMarshal(self uintptr) *comObject {
	if m := s.marshal.Load(); m != nil {
		return m
	}
	s.marshalMu.Lock()
	defer s.marshalMu.Unlock()
	if m := s.marshal.Load(); m != nil {
		return m
	}
	var m *comObject
	if err := createFTMDirect(self, &m, s.pool); err != nil || m == nil {
		return nil
	}
	s.marshal.Store(m)
	return m
}

// streamQuery 提供流接口和敏捷对象标记，仅在查询IID_IMarshal时懒创建FTM并隔离异常
// 入参: self 原生流地址, iid 接口标识, out 接口输出
// 返回: uintptr HRESULT结果
func streamQuery(self uintptr, iid *syscall.GUID, out *uintptr) (result uintptr) {
	defer func() {
		if recover() != nil {
			result = 0x80004005
		}
	}()
	if out == nil || iid == nil {
		return 0x80004003
	}
	*out = 0
	stream, ok := lookupStream(self)
	if !ok {
		return 0x80004005
	}
	g := *iid
	if g != iidMarshal && g != iidUnknown && g != iidStream && g != iidSequentialStream && g != iidAgileObject {
		return 0x80004002
	}
	if addRefPositive(&stream.refs) == 0 {
		return 0x80004005
	}
	if g == iidMarshal {
		marshal := stream.ensureMarshal(self)
		if marshal == nil {
			releaseDirect(self, stream)
			return 0x80004002
		}
		hr := com2(marshal, 0, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(out)))
		releaseDirect(self, stream)
		return hr
	}
	*out = self
	return 0
}

// streamAddRef 增加原生流引用
// 入参: self 原生流地址
// 返回: uintptr 引用计数
func streamAddRef(self uintptr) uintptr {
	stream, ok := lookupStream(self)
	if !ok {
		return 0
	}
	return uintptr(addRefPositive(&stream.refs))
}

// streamRelease 释放原生流引用并在归零命中时解除对象固定
// 入参: self 原生流地址
// 返回: uintptr 引用计数
func streamRelease(self uintptr) uintptr {
	stream, ok := lookupStream(self)
	if !ok {
		return 0
	}
	return releaseDirect(self, stream)
}

// streamReadFile 读取底层非内存流并隔离外部ReadSeekCloser或ReaderAt异常
// 入参: stream 原生流对象, s 响应存储, file 底层文件流, size 已知长度, sErr 存储错误, buffer 输出缓冲区, count 读取上限, read 已读字节数输出
// 返回: uintptr HRESULT结果
func streamReadFile(stream *nativeStream, s *responseSpool, file io.ReadSeekCloser, size int64, sErr error, buffer *byte, count uint32, read *uint32) (result uintptr) {
	defer func() {
		if recover() != nil {
			result = 0x80004005
		}
	}()
	if readerAt, ok := file.(io.ReaderAt); ok {
		if stream.offset >= size {
			if sErr != nil {
				return 0x8003001e
			}
			return 1
		}
		length := min(int64(count), size-stream.offset)
		dst := unsafe.Slice(buffer, int(length))
		n, err := readerAt.ReadAt(dst, stream.offset)
		stream.offset += int64(n)
		if read != nil {
			*read = uint32(n)
		}
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return 0x8003001e
		}
		if uint32(n) < count {
			return 1
		}
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if stream.offset >= s.size {
		if s.err != nil {
			return 0x8003001e
		}
		return 1
	}
	available := s.size - stream.offset
	length := min(int64(count), available)
	dst := unsafe.Slice(buffer, int(length))
	if _, err := s.file.Seek(stream.offset, io.SeekStart); err != nil {
		return 0x80030019
	}
	n, err := io.ReadFull(s.file, dst)
	stream.offset += int64(n)
	if read != nil {
		*read = uint32(n)
	}
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return 0x8003001e
	}
	if uint32(n) < count {
		return 1
	}
	return 0
}

// readStreamParts 从多段只读切片按当前流偏移零拷贝填充输出缓冲区
// 入参: stream 原生流对象, parts 多段切片, size 总字节数, sErr 存储错误, buffer 输出缓冲区, count 读取上限, read 已读字节数输出
// 返回: uintptr HRESULT结果
func readStreamParts(stream *nativeStream, parts [][]byte, size int64, sErr error, buffer *byte, count uint32, read *uint32) uintptr {
	if stream.offset >= size {
		if sErr != nil {
			return 0x8003001e
		}
		return 1
	}
	length := min(int64(count), size-stream.offset)
	if stream.partIdx < 0 {
		rem := stream.offset
		idx := 0
		for idx < len(parts) && rem >= int64(len(parts[idx])) {
			rem -= int64(len(parts[idx]))
			idx++
		}
		stream.partIdx = idx
		stream.partOff = rem
	}
	dst := unsafe.Slice(buffer, int(length))
	written := 0
	for written < len(dst) && stream.partIdx < len(parts) {
		part := parts[stream.partIdx]
		if stream.partOff >= int64(len(part)) {
			stream.partIdx++
			stream.partOff = 0
			continue
		}
		copied := copy(dst[written:], part[stream.partOff:])
		written += copied
		stream.partOff += int64(copied)
		if stream.partOff >= int64(len(part)) {
			stream.partIdx++
			stream.partOff = 0
		}
	}
	stream.offset += int64(written)
	if read != nil {
		*read = uint32(written)
	}
	if uint32(written) < count {
		return 1
	}
	return 0
}

// streamRead 读取最多指定字节的完整响应内容，热路径零Defer免锁零拷贝读取只读内存与多段切片
// 入参: self 原生流地址, buffer 输出缓冲区, count 读取上限, read 已读字节数输出
// 返回: uintptr HRESULT结果
func streamRead(self uintptr, buffer *byte, count uint32, read *uint32) uintptr {
	if read != nil {
		*read = 0
	}
	if count == 0 {
		return 0
	}
	if buffer == nil {
		return 0x80030009
	}
	stream, ok := lookupStream(self)
	if !ok || addRefPositive(&stream.refs) == 0 {
		return 0x80004005
	}
	stream.mu.Lock()
	var hr uintptr
	if stream.immutable {
		if len(stream.parts) == 0 {
			if stream.offset >= stream.size {
				hr = 1
			} else {
				end := min(stream.offset+min(int64(count), stream.size-stream.offset), int64(len(stream.mem)))
				if stream.offset >= end {
					hr = 1
				} else {
					dst := unsafe.Slice(buffer, int(end-stream.offset))
					n := copy(dst, stream.mem[stream.offset:end])
					stream.offset += int64(n)
					if read != nil {
						*read = uint32(n)
					}
					if uint32(n) < count {
						hr = 1
					}
				}
			}
		} else {
			hr = readStreamParts(stream, stream.parts, stream.size, nil, buffer, count, read)
		}
		stream.mu.Unlock()
		releaseDirect(self, stream)
		return hr
	}
	s := stream.spool
	var size int64
	var sErr error
	var mem []byte
	var parts [][]byte
	var file io.ReadSeekCloser
	if s.immutable || s.done.Load() {
		size, sErr, mem, parts, file = s.size, s.err, s.memory, s.parts, s.file
	} else {
		s.mu.Lock()
		size, sErr, mem, parts, file = s.size, s.err, s.memory, s.parts, s.file
		s.mu.Unlock()
	}
	if len(parts) > 0 {
		hr = readStreamParts(stream, parts, size, sErr, buffer, count, read)
	} else if file == nil {
		if stream.offset >= size {
			if sErr != nil {
				hr = 0x8003001e
			} else {
				hr = 1
			}
		} else {
			end := min(stream.offset+min(int64(count), size-stream.offset), int64(len(mem)))
			if stream.offset >= end {
				hr = 1
			} else {
				dst := unsafe.Slice(buffer, int(end-stream.offset))
				n := copy(dst, mem[stream.offset:end])
				stream.offset += int64(n)
				if read != nil {
					*read = uint32(n)
				}
				if uint32(n) < count {
					hr = 1
				}
			}
		}
	} else {
		hr = streamReadFile(stream, s, file, size, sErr, buffer, count, read)
	}
	stream.mu.Unlock()
	releaseDirect(self, stream)
	return hr
}

// streamSeek 设置独立流位置
// 入参: self 原生流地址, offset 偏移量, origin 起始位置, position 最终位置输出
// 返回: uintptr HRESULT结果
func streamSeek(self uintptr, offset int64, origin uint32, position *uint64) uintptr {
	stream, ok := lookupStream(self)
	if !ok || addRefPositive(&stream.refs) == 0 {
		return 0x80004005
	}
	stream.mu.Lock()
	next := offset
	var hr uintptr
	switch origin {
	case 0:
	case 1:
		next += stream.offset
	case 2:
		if stream.immutable {
			next += stream.size
		} else {
			s := stream.spool
			if s.immutable || s.done.Load() {
				next += s.size
			} else {
				s.mu.Lock()
				next += s.size
				s.mu.Unlock()
			}
		}
	default:
		hr = 0x80030001
	}
	if hr == 0 {
		if next < 0 {
			hr = 0x80030001
		} else {
			stream.offset = next
			stream.partIdx = -1
			stream.partOff = 0
			if position != nil {
				*position = uint64(next)
			}
		}
	}
	stream.mu.Unlock()
	releaseDirect(self, stream)
	return hr
}

// streamGetStat 返回当前流类型及已知长度
// 入参: self 原生流地址, out 状态输出, flags 查询标记
// 返回: uintptr HRESULT结果
func streamGetStat(self uintptr, out *streamStat, flags uint32) uintptr {
	if out == nil {
		return 0x80030009
	}
	stream, ok := lookupStream(self)
	if !ok || addRefPositive(&stream.refs) == 0 {
		return 0x80004005
	}
	var size int64
	if stream.immutable {
		size = stream.size
	} else {
		s := stream.spool
		if s.immutable || s.done.Load() {
			size = s.size
		} else {
			s.mu.Lock()
			size = s.size
			s.mu.Unlock()
		}
	}
	*out = streamStat{Type: 2, Size: uint64(size)}
	releaseDirect(self, stream)
	return 0
}

// streamClone 克隆共享内容但独立位置的流
// 入参: self 原生流地址, out 克隆接口输出
// 返回: uintptr HRESULT结果
func streamClone(self uintptr, out **comObject) (result uintptr) {
	defer func() {
		if recover() != nil {
			result = 0x80004005
		}
	}()
	if out == nil {
		return 0x80030009
	}
	*out = nil
	stream, ok := lookupStream(self)
	if !ok || addRefPositive(&stream.refs) == 0 {
		return 0x80004005
	}
	defer releaseDirect(self, stream)
	stream.mu.Lock()
	defer stream.mu.Unlock()
	var cloned *comObject
	var err error
	if stream.owner != nil {
		stream.owner.refs.Add(1)
		cloned, err = stream.owner.open(stream.offset, stream.mem, stream.parts, stream.size)
	} else {
		cloned, err = stream.spool.native(stream.offset)
	}
	if err != nil {
		return 0x80004005
	}
	*out = cloned
	return 0
}

// streamWrite 拒绝写入只读流
// 入参: self 原生流地址, buffer 输入缓冲区, count 数据长度, written 写入长度输出
// 返回: uintptr HRESULT结果
func streamWrite(self uintptr, buffer *byte, count uint32, written *uint32) uintptr {
	if written != nil {
		*written = 0
	}
	return 0x80030005
}

// streamSetSize 拒绝调整只读流长度
// 入参: self 原生流地址, size 目标长度
// 返回: uintptr HRESULT结果
func streamSetSize(self uintptr, size uint64) uintptr {
	return 0x80030005
}

// streamCopy 返回不支持流间复制
// 入参: self 原生流地址, target 目标流, count 复制长度, read 读取长度输出, written 写入长度输出
// 返回: uintptr HRESULT结果
func streamCopy(self uintptr, target *comObject, count uint64, read, written *uint64) uintptr {
	return 0x80004001
}

// streamCommit 完成只读流的空提交
// 入参: self 原生流地址, flags 提交标记
// 返回: uintptr HRESULT结果
func streamCommit(self uintptr, flags uint32) uintptr {
	return 0
}

// streamRevert 返回不支持回滚
// 入参: self 原生流地址
// 返回: uintptr HRESULT结果
func streamRevert(self uintptr) uintptr {
	return 0x80030001
}

// streamRegion 返回不支持区域锁定
// 入参: self 原生流地址, offset 区域偏移, count 区域长度, kind 锁定类型
// 返回: uintptr HRESULT结果
func streamRegion(self uintptr, offset, count uint64, kind uint32) uintptr {
	return 0x80030001
}

// startWorker 启动单个锁定MTA的OS工作线程，遇到被污染的STA线程时销毁重试
// 返回: chan mtaTask 工作线程任务队列, error 初始化错误
func (p *mtaPool) startWorker() (chan mtaTask, error) {
	var lastErr error
	for range 8 {
		ready := make(chan uintptr, 1)
		queue := make(chan mtaTask, mtaWorkerQueueSize)
		p.wg.Add(1)
		go func() {
			runtime.LockOSThread()
			hr, _, _ := procCoInitializeEx.Call(0, 0)
			if hresult(hr) != nil {
				p.wg.Done()
				ready <- hr
				return
			}
			ready <- hr
			defer func() {
				procCoUninitialize.Call()
				runtime.UnlockOSThread()
				p.wg.Done()
			}()
			p.workerLoop(queue)
		}()
		hr := <-ready
		err := hresult(hr)
		if err == nil {
			return queue, nil
		}
		lastErr = err
		if uint32(hr) != 0x80010106 {
			break
		}
	}
	return nil, lastErr
}

// ensureReady 首次使用时初始化分片MTA工作线程池
// 返回: error 全部工作线程初始化失败时返回错误
func (p *mtaPool) ensureReady() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	if p.ready.Load() {
		return nil
	}
	workers := make([]mtaWorker, 0, p.maxWorkers)
	var lastErr error
	for range p.maxWorkers {
		queue, err := p.startWorker()
		if err != nil {
			lastErr = err
			if len(workers) == 0 {
				return lastErr
			}
			break
		}
		workers = append(workers, mtaWorker{tasks: queue})
	}
	p.sendMu.Lock()
	p.workers = workers
	p.ready.Store(true)
	p.sendMu.Unlock()
	return nil
}

// workerLoop 在锁定MTA线程上持续排空并处理专属分片队列中的全部任务
// 入参: queue 工作线程独占任务队列
func (p *mtaPool) workerLoop(queue chan mtaTask) {
	for task := range queue {
		p.exec(task)
	}
}

// exec 在MTA线程执行单次任务并隔离异常
// 入参: task 待执行任务
func (p *mtaPool) exec(task mtaTask) {
	var err error
	func() {
		defer func() {
			if v := recover(); v != nil {
				err = fmt.Errorf("MTA task panic: %v", v)
			}
		}()
		if task.fn != nil {
			err = task.fn()
		} else {
			hr, _, _ := procCoCreateFreeThreadedMarshaler.Call(task.ftmObj, uintptr(unsafe.Pointer(task.ftmOut)))
			err = hresult(hr)
		}
	}()
	task.done <- err
}

// submit 在状态锁保护下将任务投递到分片MTA工作线程，一旦入队必然等待执行完成
// 入参: task 待执行任务
// 返回: error 初始化或执行错误
func (p *mtaPool) submit(task mtaTask) error {
	for {
		if p.closing.Load() {
			return ErrClosed
		}
		if !p.ready.Load() {
			if err := p.ensureReady(); err != nil {
				return err
			}
		}
		p.sendMu.RLock()
		if p.closing.Load() {
			p.sendMu.RUnlock()
			return ErrClosed
		}
		workers := p.workers
		stop := p.stop
		if len(workers) == 0 {
			p.sendMu.RUnlock()
			continue
		}
		idx := p.next.Add(1) % uint64(len(workers))
		queue := workers[idx].tasks
		done := mtaDonePool.Get().(chan error)
		task.done = done
		select {
		case queue <- task:
			p.sendMu.RUnlock()
			err := <-done
			mtaDonePool.Put(done)
			return err
		case <-stop:
			p.sendMu.RUnlock()
			mtaDonePool.Put(done)
			return ErrClosed
		}
	}
}

// createFTM 在MTA工作池以零闭包方式创建自由线程封送器
// 入参: obj 外部COM对象指针, out 封送器输出地址
// 返回: error 创建错误
func (p *mtaPool) createFTM(obj uintptr, out **comObject) error {
	return p.submit(mtaTask{ftmObj: obj, ftmOut: out})
}

// close 停止接收新任务，等待全部已入队任务完成并释放所有MTA工作线程
func (p *mtaPool) close() {
	p.mu.Lock()
	already := p.closed
	if !already {
		p.closed = true
		p.closing.Store(true)
		close(p.stop)
	}
	p.mu.Unlock()
	if !already {
		p.sendMu.Lock()
		workers := p.workers
		p.workers = nil
		p.ready.Store(false)
		p.sendMu.Unlock()
		for _, w := range workers {
			close(w.tasks)
		}
	}
	p.wg.Wait()
}

// Close 关闭临时文件并回收已停用的空目录
// 返回: error 关闭错误
func (f *temporaryFile) Close() error {
	err := f.File.Close()
	f.directory.mu.Lock()
	defer f.directory.mu.Unlock()
	if f.directory.closed {
		os.Remove(f.directory.path)
	}
	return err
}

// close 停止创建临时文件并回收空目录
func (d *temporaryDirectory) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	if d.path != "" {
		os.Remove(d.path)
	}
}

// create 创建句柄关闭后由系统删除的临时文件
// 入参: prefix 文件名前缀
// 返回: *temporaryFile 临时文件, error 创建错误
func (d *temporaryDirectory) create(prefix string) (*temporaryFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, os.ErrClosed
	}
	for i := 0; d.path == "" && i < 100; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(10000000))
		if err != nil {
			return nil, err
		}
		path := filepath.Join(os.TempDir(), fmt.Sprintf("guigo-%07d", n.Int64()))
		if err := os.Mkdir(path, 0700); err != nil {
			if os.IsExist(err) {
				continue
			}
			return nil, err
		}
		d.path = path
	}
	if d.path == "" {
		return nil, os.ErrExist
	}
	for i := 0; i < 100; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(10000000))
		if err != nil {
			return nil, err
		}
		path := filepath.Join(d.path, fmt.Sprintf("%s%07d.tmp", prefix, n.Int64()))
		handle, err := syscall.CreateFile(wide(path), temporaryFileAccess, 0, nil, syscall.CREATE_NEW, temporaryFileFlags, 0)
		if err == syscall.ERROR_FILE_EXISTS || err == syscall.ERROR_ALREADY_EXISTS {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &temporaryFile{File: os.NewFile(uintptr(handle), path), directory: d}, nil
	}
	return nil, os.ErrExist
}

// Write 增量追加内容至响应存储，超出内存阈值后自动溢出到临时文件
// 入参: b 待写入数据
// 返回: int 写入字节数, error 写入错误
func (s *responseSpool) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.complete {
		if s.err != nil {
			return 0, s.err
		}
		return 0, io.ErrClosedPipe
	}
	if len(b) == 0 {
		return 0, nil
	}
	if s.file == nil {
		if s.size+int64(len(b)) <= responseSpoolMemoryLimit {
			s.memory = append(s.memory, b...)
			s.size += int64(len(b))
			return len(b), nil
		}
		file, err := s.directory.create("stream-")
		if err != nil {
			s.err = err
			s.complete = true
			return 0, err
		}
		if len(s.memory) > 0 {
			if _, err := file.Write(s.memory); err != nil {
				_ = file.Close()
				s.err = err
				s.complete = true
				return 0, err
			}
			s.memory = nil
		}
		s.file = file
	}
	if _, err := s.file.Seek(s.size, io.SeekStart); err != nil {
		s.err = err
		s.complete = true
		return 0, err
	}
	n, err := s.file.(io.Writer).Write(b)
	s.size += int64(n)
	if err != nil {
		s.err = err
		s.complete = true
	}
	return n, err
}

// finish 标记流结束或取消并发布无锁只读完成态
// 入参: err 结束错误
func (s *responseSpool) finish(err error) {
	s.mu.Lock()
	if !s.complete {
		s.complete = true
		s.err = err
		s.done.Store(true)
	}
	s.mu.Unlock()
}

// drop 释放生产者引用并在总引用归零时回收底层存储、取消函数与完成钩子
func (s *responseSpool) drop() {
	s.mu.Lock()
	s.refs--
	release := s.refs == 0
	var stop func() bool
	var file io.ReadSeekCloser
	var cancel context.CancelFunc
	var onDone func()
	if release {
		stop = s.stop
		s.stop = nil
		file = s.file
		s.file = nil
		s.memory = nil
		s.parts = nil
		cancel = s.cancel
		s.cancel = nil
		onDone = s.onDone
		s.onDone = nil
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if release {
		if stop != nil {
			stop()
		}
		if file != nil {
			_ = file.Close()
		}
		invokeDiscard(onDone)
	}
}

// dropStream 释放原生流引用，在所有读取端释放时自动取消关联请求上下文并回收存储
func (s *responseSpool) dropStream() {
	s.mu.Lock()
	s.streamRefs--
	var cancel context.CancelFunc
	if s.streamRefs == 0 {
		cancel = s.cancel
		s.cancel = nil
	}
	s.refs--
	release := s.refs == 0
	var stop func() bool
	var file io.ReadSeekCloser
	var onDone func()
	if release {
		stop = s.stop
		s.stop = nil
		file = s.file
		s.file = nil
		s.memory = nil
		s.parts = nil
		onDone = s.onDone
		s.onDone = nil
		if cancel == nil {
			cancel = s.cancel
			s.cancel = nil
		}
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if release {
		if stop != nil {
			stop()
		}
		if file != nil {
			_ = file.Close()
		}
		invokeDiscard(onDone)
	}
}

// open 创建共享不可变切片与所有权计数的零拷贝原生IStream，延迟至IID_IMarshal首次查询再建FTM
// 入参: offset 初始偏移, mem 单块只读切片, parts 多段只读切片, size 总字节数
// 返回: *comObject 原生流, error 创建错误
func (o *immutableStreamOwner) open(offset int64, mem []byte, parts [][]byte, size int64) (*comObject, error) {
	stream := &nativeStream{
		table:     &streamTable,
		immutable: true,
		offset:    offset,
		size:      size,
		mem:       mem,
		parts:     parts,
		partIdx:   -1,
		owner:     o,
		pool:      o.pool,
	}
	stream.refs.Store(1)
	stream.pin.Pin(stream)
	p := uintptr(unsafe.Pointer(stream))
	registerStream(p, stream)
	return (*comObject)(unsafe.Pointer(stream)), nil
}

// release 递减不可变流引用计数并在归零时取消请求上下文及触发完成回调
func (o *immutableStreamOwner) release() {
	if o.refs.Add(-1) == 0 {
		cancel := o.cancel
		onDone := o.onDone
		o.cancel = nil
		o.onDone = nil
		if cancel != nil {
			cancel()
		}
		invokeDiscard(onDone)
	}
}

// native 创建支持跨线程按需封送的COM只读流，免跨OS线程同步预建FTM
// 入参: offset 初始偏移
// 返回: *comObject 原生流, error 创建错误
func (s *responseSpool) native(offset int64) (*comObject, error) {
	if s.pool == nil {
		return nil, ErrClosed
	}
	s.mu.Lock()
	s.refs++
	s.streamRefs++
	immutable := (s.immutable || s.done.Load()) && s.file == nil && s.err == nil
	var size int64
	var mem []byte
	var parts [][]byte
	if immutable {
		size, mem, parts = s.size, s.memory, s.parts
	}
	s.mu.Unlock()
	if immutable && len(parts) > 0 {
		total, nonEmpty, single := resourcePartsInfo(parts)
		size = total
		if nonEmpty == 0 {
			mem, parts = nil, nil
		} else if nonEmpty == 1 {
			mem, parts = single, nil
		}
	}
	stream := &nativeStream{
		table:     &streamTable,
		immutable: immutable,
		spool:     s,
		pool:      s.pool,
		offset:    offset,
		size:      size,
		mem:       mem,
		parts:     parts,
		partIdx:   -1,
	}
	stream.refs.Store(1)
	stream.pin.Pin(stream)
	p := uintptr(unsafe.Pointer(stream))
	registerStream(p, stream)
	return (*comObject)(unsafe.Pointer(stream)), nil
}
