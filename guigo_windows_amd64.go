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
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows宿主保留资源来源、池化缓冲上限、定时器与自定义消息标识、无响应探测超时与DPI感知常量
const (
	resourceOrigin                       = "https://guigo.localhost"
	maxPooledWideCap                     = 2 << 20
	maxPooledUTF8Cap                     = 2 << 20
	printerPropsTimerID                  = 0x5001
	moveNotifyTimerID                    = 0x5003
	moveNotifyMsg                        = 0x8004
	moveNotifyInterval                   = 16 * time.Millisecond
	closeProbeTimeout                    = 500 * time.Millisecond
	dpiAwarenessContextSystemAware       = ^uintptr(1)
	dpiAwarenessContextPerMonitorAware   = ^uintptr(2)
	dpiAwarenessContextPerMonitorAwareV2 = ^uintptr(3)
	processSystemDPIAware                = uintptr(1)
	processPerMonitorDPIAware            = uintptr(2)
	mdtEffectiveDPI                      = uintptr(0)
	logPixelsX                           = uintptr(88)
	hresultAccessDenied                  = uint32(0x80070005)
)

// Win32与COM延迟加载库、预缓存过程入口、当前应用宿主状态及原生回调入口
var (
	user32                                    = windows.NewLazySystemDLL("user32.dll")
	ole32                                     = windows.NewLazySystemDLL("ole32.dll")
	combase                                   = windows.NewLazySystemDLL("combase.dll")
	shell32                                   = windows.NewLazySystemDLL("shell32.dll")
	shlwapi                                   = windows.NewLazySystemDLL("shlwapi.dll")
	shcore                                    = windows.NewLazySystemDLL("shcore.dll")
	kernel32                                  = windows.NewLazySystemDLL("kernel32.dll")
	procGetMessageW                           = user32.NewProc("GetMessageW")
	procPeekMessageW                          = user32.NewProc("PeekMessageW")
	procTranslateMessage                      = user32.NewProc("TranslateMessage")
	procDispatchMessageW                      = user32.NewProc("DispatchMessageW")
	procDefWindowProcW                        = user32.NewProc("DefWindowProcW")
	procPostMessageW                          = user32.NewProc("PostMessageW")
	procSendMessageW                          = user32.NewProc("SendMessageW")
	procPostQuitMessage                       = user32.NewProc("PostQuitMessage")
	procMsgWaitForMultipleObjects             = user32.NewProc("MsgWaitForMultipleObjects")
	procRegisterClassExW                      = user32.NewProc("RegisterClassExW")
	procUnregisterClassW                      = user32.NewProc("UnregisterClassW")
	procCreateWindowExW                       = user32.NewProc("CreateWindowExW")
	procDestroyWindow                         = user32.NewProc("DestroyWindow")
	procLoadCursorW                           = user32.NewProc("LoadCursorW")
	procGetClientRect                         = user32.NewProc("GetClientRect")
	procGetWindowRect                         = user32.NewProc("GetWindowRect")
	procFillRect                              = user32.NewProc("FillRect")
	procSetWindowPos                          = user32.NewProc("SetWindowPos")
	procSetWindowTextW                        = user32.NewProc("SetWindowTextW")
	procShowWindow                            = user32.NewProc("ShowWindow")
	procIsIconic                              = user32.NewProc("IsIconic")
	procSetForegroundWindow                   = user32.NewProc("SetForegroundWindow")
	procEndMenu                               = user32.NewProc("EndMenu")
	procMonitorFromWindow                     = user32.NewProc("MonitorFromWindow")
	procGetMonitorInfoW                       = user32.NewProc("GetMonitorInfoW")
	procSetThreadDpiAwarenessContext          = user32.NewProc("SetThreadDpiAwarenessContext")
	procSetProcessDPIAware                    = user32.NewProc("SetProcessDPIAware")
	procSetProcessDpiAwareness                = shcore.NewProc("SetProcessDpiAwareness")
	procGetDpiForMonitor                      = shcore.NewProc("GetDpiForMonitor")
	procGetDpiForSystem                       = user32.NewProc("GetDpiForSystem")
	procGetDpiForWindow                       = user32.NewProc("GetDpiForWindow")
	procAdjustWindowRectExForDpi              = user32.NewProc("AdjustWindowRectExForDpi")
	procAdjustWindowRectEx                    = user32.NewProc("AdjustWindowRectEx")
	procGetDC                                 = user32.NewProc("GetDC")
	procReleaseDC                             = user32.NewProc("ReleaseDC")
	procGetDeviceCaps                         = gdi32.NewProc("GetDeviceCaps")
	procCoInitializeEx                        = ole32.NewProc("CoInitializeEx")
	procCoUninitialize                        = ole32.NewProc("CoUninitialize")
	procCoTaskMemFree                         = ole32.NewProc("CoTaskMemFree")
	procCoCreateFreeThreadedMarshaler         = ole32.NewProc("CoCreateFreeThreadedMarshaler")
	procCoMarshalInterThreadInterfaceInStream = ole32.NewProc("CoMarshalInterThreadInterfaceInStream")
	procCoGetInterfaceAndReleaseStream        = ole32.NewProc("CoGetInterfaceAndReleaseStream")
	procCoReleaseMarshalData                  = ole32.NewProc("CoReleaseMarshalData")
	procRoGetAgileReference                   = combase.NewProc("RoGetAgileReference")
	procGetCurrentThreadId                    = kernel32.NewProc("GetCurrentThreadId")
	procGetModuleHandleW                      = kernel32.NewProc("GetModuleHandleW")
	procOpenProcess                           = kernel32.NewProc("OpenProcess")
	procCloseHandle                           = kernel32.NewProc("CloseHandle")
	procDragAcceptFiles                       = shell32.NewProc("DragAcceptFiles")
	procDragQueryFileW                        = shell32.NewProc("DragQueryFileW")
	procDragFinish                            = shell32.NewProc("DragFinish")
	procShellExecuteW                         = shell32.NewProc("ShellExecuteW")
	procSHGetPropertyStoreForWindow           = shell32.NewProc("SHGetPropertyStoreForWindow")
	procSHCreateMemStream                     = shlwapi.NewProc("SHCreateMemStream")
	procGetStockObject                        = gdi32.NewProc("GetStockObject")
	procCreateSolidBrush                      = gdi32.NewProc("CreateSolidBrush")
	procDwmGetWindowAttribute                 = dwmapi.NewProc("DwmGetWindowAttribute")
	wideBufferPool                            = sync.Pool{
		New: func() any {
			return &wideBuffer{data: make([]uint16, 0, 4096)}
		},
	}
	utf8BufferPool = sync.Pool{
		New: func() any {
			return &utf8Buffer{data: make([]byte, 0, 4096)}
		},
	}
	wideResourceOriginPrefix = utf16.Encode([]rune(resourceOrigin))
	activeApp                atomic.Pointer[nativeApp]
	hostCallback             = syscall.NewCallback(hostWindowProc)
	wndCallback              = syscall.NewCallback(windowProc)
	callbackTable            = [4]uintptr{
		syscall.NewCallback(callbackQuery),
		syscall.NewCallback(callbackAdd),
		syscall.NewCallback(callbackRelease),
		syscall.NewCallback(callbackInvoke),
	}
	scalarCallbackTable = [4]uintptr{
		syscall.NewCallback(callbackQuery),
		syscall.NewCallback(callbackAdd),
		syscall.NewCallback(callbackRelease),
		syscall.NewCallback(scalarCallbackInvoke),
	}
	callbackRoots sync.Map
)

// rect 保存Win32客户区矩形
type rect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

// point 保存Win32坐标
type point struct {
	X int32
	Y int32
}

// monitorInfo 保存显示器范围和工作区
type monitorInfo struct {
	Size    uint32
	Monitor rect
	Work    rect
	Flags   uint32
}

// message 对应Win32 MSG
type message struct {
	Window  uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Point   point
	Private uint32
}

// windowClass 对应WNDCLASSEXW
type windowClass struct {
	Size        uint32
	Style       uint32
	Proc        uintptr
	ClassExtra  int32
	WindowExtra int32
	Instance    uintptr
	Icon        uintptr
	Cursor      uintptr
	Background  uintptr
	Menu        *uint16
	Name        *uint16
	SmallIcon   uintptr
}

// comCallback 保存COM回调、固定句柄与引用计数
type comCallback struct {
	Table    *[4]uintptr
	Refs     atomic.Int32
	IID      syscall.GUID
	Fn       func(uintptr, *comObject) uintptr
	ScalarFn func(uintptr, uintptr) uintptr
	pin      runtime.Pinner
}

// comObject 表示COM接口指针
type comObject struct {
	table *uintptr
}

// eventToken 保存WebView2事件注销信息
type eventToken struct {
	removeIndex int
	token       int64
}

// windowsEnvKey 标识可跨窗口复用的WebView2浏览器环境
type windowsEnvKey struct {
	libraryPath string
	userDataDir string
}

// windowsEnv 保存按引用计数共享的WebView2环境及其等待队列
type windowsEnv struct {
	key      windowsEnvKey
	env      *comObject
	refs     int
	creating bool
	waiters  []func(*windowsEnv, error)
}

// nativeApp 保存Windows应用级STA事件循环宿主、托盘、对话框与多窗口状态
type nativeApp struct {
	options                   AppOptions
	iconData                  []byte
	ctx                       context.Context
	cancel                    context.CancelFunc
	done                      chan struct{}
	threadID                  uint32
	dpi                       uint32
	instanceHandle            uintptr
	hostHWND                  uintptr
	windowClassAtom           uintptr
	contentClassAtom          uintptr
	titleClassAtom            uintptr
	mu                        sync.Mutex
	queue                     ringQueue[queuedCall]
	drain                     []queuedCall
	queuePosted               bool
	postMessage               func(uintptr, uintptr) error
	topQueue                  []func()
	topPosted                 bool
	topRunning                bool
	dispatching               int
	windows                   map[uintptr]*nativeWindow
	dragWindows               map[uintptr]*nativeWindow
	trays                     map[uint32]*windowsTray
	nextTrayID                uint32
	activeTrayMenu            *windowsTray
	activeDialog              *comObject
	activeDialogOwner         uintptr
	activePrinterProps        bool
	activePrinterPropsID      uint64
	activePrinterPropsClosing bool
	activePrinterPropsOwner   uintptr
	activePrinterPropsBase    map[uintptr]struct{}
	dialogActive              atomic.Bool
	modalActive               int
	quitAfterModal            bool
	pumpingExit               int
	lastSystemDark            bool
	envs                      map[windowsEnvKey]*windowsEnv
	mta                       *mtaPool
	readyWG                   sync.WaitGroup
	closeWG                   sync.WaitGroup
	onCloseReady              atomic.Bool
	quitting                  bool
	closed                    bool
	err                       error
}

// nativeWindow 保存单个Windows窗口及WebView2运行状态
type nativeWindow struct {
	app                  *nativeApp
	handle               *Window
	options              WindowOptions
	bridgeToken          string
	ctx                  context.Context
	cancel               context.CancelFunc
	done                 chan struct{}
	hwnd                 uintptr
	contentWindow        uintptr
	dragWindow           uintptr
	dragRegions          []Rect
	titleBarState        TitleBarInfo
	titleBarDPI          uint32
	titleBarEvents       chan TitleBarInfo
	titleBarWG           sync.WaitGroup
	titleBarReady        bool
	titleBarPending      bool
	titleBarNeedsRecheck bool
	titleBarLayout       bool
	titleBarInSizeMove   bool
	titleBarDPIDirty     bool
	titleBarRecheckArmed bool
	lastClientRect       rect
	lastDPI              uint32
	lastZoomed           bool
	lastVisible          bool
	titleBarCacheValid   bool
	appliedClientRect    rect
	appliedDPI           uint32
	appliedZoomed        bool
	appliedVisible       bool
	appliedTitleHeight   int32
	appliedButtonsRect   rect
	titleBarApplied      bool
	titleBarPosApplied   bool
	appliedSubOffset     int32
	appliedSubBounds     rect
	frameMarginsApplied  bool
	appliedFrameMargins  [4]int32
	titleBarColorApplied bool
	appliedTitleDark     uint32
	appliedTitleBg       uint32
	appliedTitleFg       uint32
	contentRgnApplied    bool
	contentRgnDeferred   bool
	contentRgnBounds     rect
	contentRgnButtons    rect
	dragRgnApplied       bool
	dragRgnDeferred      bool
	dragRgnValid         bool
	dragRgnTop           rect
	dragRgnButtons       rect
	dragRgnBounds        rect
	dragRgnDPI           uint32
	dragRgnRects         []rect
	dragRgnScratch       []rect
	cachedTitleHeight    int32
	cachedRawTitleHeight int32
	cachedTitleBorder    int32
	cachedTitleOffset    int32
	cachedButtonsRect    rect
	cachedButtonsWidth   int32
	cachedButtonRects    [4]rect
	cachedButtonsExact   bool
	cachedButtonsRetried bool
	moveNotifyPending    bool
	moveNotifyTimerArmed bool
	lastMoveNotify       time.Time
	titleBarMu           sync.RWMutex
	titleBarSnapshot     TitleBarInfo
	titleBarSnapshotSet  bool
	dpi                  uint32
	iconData             []byte
	icons                [2]uintptr
	bgBrush              uintptr
	envEntry             *windowsEnv
	controller           *comObject
	webview              *comObject
	contextMenuView      *comObject
	contextMenuToken     int64
	titleMenuPending     atomic.Bool
	printTrack           printTracker
	callbacks            []*comCallback
	eventTokens          []eventToken
	generation           uint64
	pageCtx              context.Context
	pageCancel           context.CancelFunc
	calls                *callQueue
	events               eventQueue
	eventFlusher         eventFlusher
	replies              replyQueue
	replyFlusher         eventFlusher
	webMessages          webMessageQueue
	resources            map[*comObject]resourceRequest
	temporary            temporaryDirectory
	initializing         bool
	initialLoaded        bool
	contentCommitted     bool
	ready                bool
	shown                bool
	hidden               bool
	closing              bool
	closePending         bool
	closeProbing         atomic.Bool
	closeProbeTimer      *time.Timer
	closeRequested       bool
	unresponsive         atomic.Bool
	processFailing       bool
	closed               atomic.Bool
	initState            atomic.Int32
	initDone             chan error
	initOnce             sync.Once
	probeTimeout         time.Duration
	probeResponsive      func(func(bool)) error
}

// queuedCall 保存主线程操作及关闭时的资源回收操作
type queuedCall struct {
	run     func()
	discard func()
}

// wideBuffer 保存可池化复用的以零结尾UTF16编码缓冲
type wideBuffer struct {
	data []uint16
}

// utf8Buffer 保存可池化复用的UTF16解码UTF8字节缓冲
type utf8Buffer struct {
	data []byte
}

// webMessageItem 保存待后台工作Goroutine解码与路由的原始页面消息字节
type webMessageItem struct {
	buf        *utf8Buffer
	generation uint64
	calls      *callQueue
}

// webMessageQueue 管理窗口FIFO页面消息缓冲队列与专属解码工作Goroutine
type webMessageQueue struct {
	mu      sync.Mutex
	items   []webMessageItem
	drain   []webMessageItem
	notify  chan struct{}
	closed  bool
	started bool
}

// appendWide 过滤空字符并将UTF8字符串编码为以零结尾的UTF16切片追加至目标缓冲
// 入参: dst 目标缓冲, s 输入字符串
// 返回: []uint16 以零结尾的UTF16切片
func appendWide(dst []uint16, s string) []uint16 {
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	start := len(dst)
	need := start + len(s) + 1
	if cap(dst) < need {
		grown := make([]uint16, start, need)
		copy(grown, dst)
		dst = grown
	}
	out := dst[:need]
	n := start
	for i := 0; i < len(s); {
		for i+8 <= len(s) {
			c0, c1, c2, c3 := s[i], s[i+1], s[i+2], s[i+3]
			c4, c5, c6, c7 := s[i+4], s[i+5], s[i+6], s[i+7]
			if (c0|c1|c2|c3|c4|c5|c6|c7)&0x80 != 0 {
				break
			}
			dst8 := out[n : n+8]
			dst8[0] = uint16(c0)
			dst8[1] = uint16(c1)
			dst8[2] = uint16(c2)
			dst8[3] = uint16(c3)
			dst8[4] = uint16(c4)
			dst8[5] = uint16(c5)
			dst8[6] = uint16(c6)
			dst8[7] = uint16(c7)
			n += 8
			i += 8
		}
		if i >= len(s) {
			break
		}
		if c := s[i]; c < 0x80 {
			out[n] = uint16(c)
			n++
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r <= 0xffff {
			out[n] = uint16(r)
			n++
		} else {
			r1, r2 := utf16.EncodeRune(r)
			out[n] = uint16(r1)
			out[n+1] = uint16(r2)
			n += 2
		}
		i += size
	}
	out[n] = 0
	return out[:n+1]
}

// encodeEventBatchWide 将一批已编码事件项合并为JSON信封并编码为池化UTF16缓冲
// 入参: batch 非空已编码事件切片
// 返回: *wideBuffer 池化UTF16缓冲
func encodeEventBatchWide(batch [][]byte) *wideBuffer {
	jb, raw := buildEventBatchBuffer(batch)
	msgBuf := acquireWideBytes(raw)
	releaseJSONBuffer(jb)
	return msgBuf
}

// acquireWideBytes 从缓冲池取得缓冲并将字节切片编码为以零结尾的UTF16
// 入参: b 字节切片
// 返回: *wideBuffer 池化UTF16缓冲
func acquireWideBytes(b []byte) *wideBuffer {
	buf := wideBufferPool.Get().(*wideBuffer)
	if len(b) == 0 {
		buf.data = append(buf.data[:0], 0)
		return buf
	}
	buf.data = appendWide(buf.data[:0], unsafe.String(&b[0], len(b)))
	return buf
}

// acquireWideString 从缓冲池取得缓冲并将UTF8字符串编码为以零结尾的UTF16
// 入参: s 字符串
// 返回: *wideBuffer 池化UTF16缓冲
func acquireWideString(s string) *wideBuffer {
	buf := wideBufferPool.Get().(*wideBuffer)
	if len(s) == 0 {
		buf.data = append(buf.data[:0], 0)
		return buf
	}
	buf.data = appendWide(buf.data[:0], s)
	return buf
}

// releaseWideBuffer 将不超过容量上限的UTF16缓冲归还缓冲池
// 入参: buf 池化UTF16缓冲
func releaseWideBuffer(buf *wideBuffer) {
	if buf == nil || cap(buf.data) > maxPooledWideCap {
		return
	}
	buf.data = buf.data[:0]
	wideBufferPool.Put(buf)
}

// acquireUTF8Buffer 从缓冲池取出已复位的UTF8解码缓冲
// 返回: *utf8Buffer 池化UTF8缓冲
func acquireUTF8Buffer() *utf8Buffer {
	buf := utf8BufferPool.Get().(*utf8Buffer)
	buf.data = buf.data[:0]
	return buf
}

// releaseUTF8Buffer 将不超过容量上限的UTF8缓冲归还缓冲池
// 入参: buf 池化UTF8缓冲
func releaseUTF8Buffer(buf *utf8Buffer) {
	if buf == nil || cap(buf.data) > maxPooledUTF8Cap {
		return
	}
	buf.data = buf.data[:0]
	utf8BufferPool.Put(buf)
}

// validWideURLTail 零分配校验UTF16路径、查询与片段部分不含控制字符且百分号转义合法
// 入参: p 以零结尾的UTF16尾部指针
// 返回: bool 是否合法
func validWideURLTail(p *uint16) bool {
	inQuery := false
	for i := uintptr(0); ; i++ {
		c := *(*uint16)(unsafe.Add(unsafe.Pointer(p), i*2))
		if c == 0 {
			return true
		}
		if c >= 0x20 && c < 0x7f && c != '%' && c != '?' && c != '#' {
			continue
		}
		if c < 0x20 || c == 0x7f {
			return false
		}
		if c == '?' {
			inQuery = true
		} else if c == '#' {
			inQuery = false
		} else if c == '%' && !inQuery {
			c1 := *(*uint16)(unsafe.Add(unsafe.Pointer(p), (i+1)*2))
			if c1 == 0 || c1 > 0x7f || !isHexByte(byte(c1)) {
				return false
			}
			c2 := *(*uint16)(unsafe.Add(unsafe.Pointer(p), (i+2)*2))
			if c2 == 0 || c2 > 0x7f || !isHexByte(byte(c2)) {
				return false
			}
			i += 2
		}
	}
}

// wideIsLocalOrigin 直接从UTF16指针零分配校验前缀同源，非常规大小写或默认端口回退完整判定
// 入参: p 以零结尾的UTF16地址指针
// 返回: bool 是否属于宿主来源
func wideIsLocalOrigin(p *uint16) bool {
	if p == nil {
		return false
	}
	plen := len(wideResourceOriginPrefix)
	for i := 0; i < plen; i++ {
		if *(*uint16)(unsafe.Add(unsafe.Pointer(p), uintptr(i)*2)) != wideResourceOriginPrefix[i] {
			return localURL(windows.UTF16PtrToString(p))
		}
	}
	tail := (*uint16)(unsafe.Add(unsafe.Pointer(p), uintptr(plen)*2))
	next := *tail
	if next == 0 {
		return true
	}
	if next == '/' || next == '?' || next == '#' {
		return validWideURLTail(tail)
	}
	return localURL(windows.UTF16PtrToString(p))
}

// decodeWidePtrToUTF8 将以零结尾的UTF16指针解码追加到复用UTF8字节缓冲，热路径8×uint16批量展开ASCII
// 入参: dst 复用目标缓冲, p 以零结尾的UTF16指针
// 返回: []byte 解码后的UTF8切片
func decodeWidePtrToUTF8(dst []byte, p *uint16) []byte {
	if p == nil {
		return dst[:0]
	}
	n := 0
	for *(*uint16)(unsafe.Add(unsafe.Pointer(p), uintptr(n)*2)) != 0 {
		n++
	}
	if n == 0 {
		return dst[:0]
	}
	src := unsafe.Slice(p, n)
	out := dst[:0]
	if cap(out) < n {
		out = make([]byte, 0, n)
	}
	for i := 0; i < len(src); {
		if i+8 <= len(src) {
			if cap(out)-len(out) < 8 {
				grown := make([]byte, len(out), max(cap(out)*2, len(out)+len(src)-i))
				copy(grown, out)
				out = grown
			}
			for i+8 <= len(src) && len(out)+8 <= cap(out) {
				s8 := src[i : i+8]
				c0, c1, c2, c3 := s8[0], s8[1], s8[2], s8[3]
				c4, c5, c6, c7 := s8[4], s8[5], s8[6], s8[7]
				if (c0|c1|c2|c3|c4|c5|c6|c7)&0xff80 != 0 {
					break
				}
				pos := len(out)
				out = out[:pos+8]
				d8 := out[pos : pos+8]
				d8[0] = byte(c0)
				d8[1] = byte(c1)
				d8[2] = byte(c2)
				d8[3] = byte(c3)
				d8[4] = byte(c4)
				d8[5] = byte(c5)
				d8[6] = byte(c6)
				d8[7] = byte(c7)
				i += 8
			}
			if i >= len(src) {
				break
			}
		}
		c := src[i]
		if c < 0x80 {
			out = append(out, byte(c))
			i++
			continue
		}
		if c >= 0xd800 && c <= 0xdbff && i+1 < len(src) {
			c2 := src[i+1]
			if c2 >= 0xdc00 && c2 <= 0xdfff {
				out = utf8.AppendRune(out, utf16.DecodeRune(rune(c), rune(c2)))
				i += 2
				continue
			}
		}
		if c >= 0xd800 && c <= 0xdfff {
			out = utf8.AppendRune(out, utf8.RuneError)
		} else {
			out = utf8.AppendRune(out, rune(c))
		}
		i++
	}
	return out
}

// comLocalURL 零分配读取COM字符串指针并校验是否属于宿主来源，随后释放COM内存
// 入参: object 接口对象, index 方法索引
// 返回: bool 是否同源, error 调用错误
func comLocalURL(object *comObject, index int) (bool, error) {
	var p *uint16
	if err := hresult(com1(object, index, uintptr(unsafe.Pointer(&p)))); err != nil {
		return false, err
	}
	if p == nil {
		return false, nil
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
	return wideIsLocalOrigin(p), nil
}

// comUTF8Buffer 读取COM分配的UTF16字符串并直接解码到池化UTF8字节缓冲
// 入参: object 接口对象, index 方法索引
// 返回: *utf8Buffer 池化缓冲, []byte UTF8切片, error 调用错误
func comUTF8Buffer(object *comObject, index int) (*utf8Buffer, []byte, error) {
	var p *uint16
	if err := hresult(com1(object, index, uintptr(unsafe.Pointer(&p)))); err != nil {
		return nil, nil, err
	}
	buf := acquireUTF8Buffer()
	if p == nil {
		return buf, buf.data, nil
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
	buf.data = decodeWidePtrToUTF8(buf.data, p)
	return buf, buf.data, nil
}

// wideSlice 过滤空字符并将字符串编码为以零结尾的UTF16切片
// 入参: s 字符串
// 返回: []uint16 以零结尾的UTF16切片
func wideSlice(s string) []uint16 {
	return appendWide(nil, s)
}

// wide 过滤空字符并将字符串编码为UTF16指针
// 入参: s 字符串
// 返回: *uint16 UTF16字符串
func wide(s string) *uint16 {
	return &wideSlice(s)[0]
}

// com 调用COM虚函数，15个以内参数使用栈上定长数组避免堆分配
// 入参: object 接口对象, index 方法索引, args 方法参数
// 返回: uintptr 调用结果
//
//go:uintptrescapes
func com(object *comObject, index int, args ...uintptr) uintptr {
	fn := *(*uintptr)(unsafe.Add(unsafe.Pointer(object.table), uintptr(index)*unsafe.Sizeof(uintptr(0))))
	if len(args) < 16 {
		var argv [16]uintptr
		argv[0] = uintptr(unsafe.Pointer(object))
		copy(argv[1:], args)
		r, _, _ := syscall.SyscallN(fn, argv[:len(args)+1]...)
		runtime.KeepAlive(object)
		return r
	}
	argv := make([]uintptr, len(args)+1)
	argv[0] = uintptr(unsafe.Pointer(object))
	copy(argv[1:], args)
	r, _, _ := syscall.SyscallN(fn, argv...)
	runtime.KeepAlive(object)
	return r
}

// com0 调用无参数COM虚函数，避免变参切片逃逸分配
// 入参: object 接口对象, index 方法索引
// 返回: uintptr 调用结果
//
//go:uintptrescapes
func com0(object *comObject, index int) uintptr {
	fn := *(*uintptr)(unsafe.Add(unsafe.Pointer(object.table), uintptr(index)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, uintptr(unsafe.Pointer(object)))
	runtime.KeepAlive(object)
	return r
}

// com1 调用单参数COM虚函数，避免变参切片在调用点逃逸分配
// 入参: object 接口对象, index 方法索引, a1 第一参数
// 返回: uintptr 调用结果
//
//go:uintptrescapes
func com1(object *comObject, index int, a1 uintptr) uintptr {
	fn := *(*uintptr)(unsafe.Add(unsafe.Pointer(object.table), uintptr(index)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, uintptr(unsafe.Pointer(object)), a1)
	runtime.KeepAlive(object)
	return r
}

// com2 调用双参数COM虚函数，避免变参切片在调用点逃逸分配
// 入参: object 接口对象, index 方法索引, a1 第一参数, a2 第二参数
// 返回: uintptr 调用结果
//
//go:uintptrescapes
func com2(object *comObject, index int, a1, a2 uintptr) uintptr {
	fn := *(*uintptr)(unsafe.Add(unsafe.Pointer(object.table), uintptr(index)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, uintptr(unsafe.Pointer(object)), a1, a2)
	runtime.KeepAlive(object)
	return r
}

// com3 调用三参数COM虚函数，避免变参切片在调用点逃逸分配
// 入参: object 接口对象, index 方法索引, a1 第一参数, a2 第二参数, a3 第三参数
// 返回: uintptr 调用结果
//
//go:uintptrescapes
func com3(object *comObject, index int, a1, a2, a3 uintptr) uintptr {
	fn := *(*uintptr)(unsafe.Add(unsafe.Pointer(object.table), uintptr(index)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, uintptr(unsafe.Pointer(object)), a1, a2, a3)
	runtime.KeepAlive(object)
	return r
}

// com5 调用五参数COM虚函数，避免变参切片在调用点逃逸分配
// 入参: object 接口对象, index 方法索引, a1 第一参数, a2 第二参数, a3 第三参数, a4 第四参数, a5 第五参数
// 返回: uintptr 调用结果
//
//go:uintptrescapes
func com5(object *comObject, index int, a1, a2, a3, a4, a5 uintptr) uintptr {
	fn := *(*uintptr)(unsafe.Add(unsafe.Pointer(object.table), uintptr(index)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, uintptr(unsafe.Pointer(object)), a1, a2, a3, a4, a5)
	runtime.KeepAlive(object)
	return r
}

// com6 调用六参数COM虚函数，避免变参切片在调用点逃逸分配
// 入参: object 接口对象, index 方法索引, a1 第一参数, a2 第二参数, a3 第三参数, a4 第四参数, a5 第五参数, a6 第六参数
// 返回: uintptr 调用结果
//
//go:uintptrescapes
func com6(object *comObject, index int, a1, a2, a3, a4, a5, a6 uintptr) uintptr {
	fn := *(*uintptr)(unsafe.Add(unsafe.Pointer(object.table), uintptr(index)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, uintptr(unsafe.Pointer(object)), a1, a2, a3, a4, a5, a6)
	runtime.KeepAlive(object)
	return r
}

// hresult 检查HRESULT失败位
// 入参: hr 原生返回值
// 返回: error 调用错误
func hresult(hr uintptr) error {
	if int32(hr) < 0 {
		return fmt.Errorf("HRESULT 0x%08X", uint32(hr))
	}
	return nil
}

// release 释放COM引用
// 入参: p 接口对象
func release(p *comObject) {
	if p != nil {
		com0(p, 2)
	}
}

// comString 读取并释放COM分配的字符串
// 入参: object 接口对象, index 方法索引
// 返回: string 字符串, error 调用错误
func comString(object *comObject, index int) (string, error) {
	var p *uint16
	if err := hresult(com1(object, index, uintptr(unsafe.Pointer(&p)))); err != nil {
		return "", err
	}
	if p == nil {
		return "", nil
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
	return windows.UTF16PtrToString(p), nil
}

// addRefPositive 仅在引用计数大于零时原子递增，拒绝已归零对象复活
// 入参: refs 原子引用计数
// 返回: int32 新引用计数，已归零返回零
func addRefPositive(refs *atomic.Int32) int32 {
	for {
		current := refs.Load()
		if current <= 0 {
			return 0
		}
		if refs.CompareAndSwap(current, current+1) {
			return current + 1
		}
	}
}

// releaseRefPositive 仅在引用计数大于零时原子递减
// 入参: refs 原子引用计数
// 返回: int32 递减后的引用计数, bool 是否实际递减
func releaseRefPositive(refs *atomic.Int32) (int32, bool) {
	for {
		current := refs.Load()
		if current <= 0 {
			return 0, false
		}
		if refs.CompareAndSwap(current, current-1) {
			return current - 1, true
		}
	}
}

// callbackQuery 提供IUnknown和指定回调接口并隔离异常
// 入参: self 回调地址, iid 接口标识, out 接口输出
// 返回: uintptr HRESULT结果
func callbackQuery(self uintptr, iid *syscall.GUID, out *uintptr) (result uintptr) {
	defer func() {
		if recover() != nil {
			result = 0x80004005
		}
	}()
	if out == nil || iid == nil {
		return 0x80004003
	}
	*out = 0
	value, ok := callbackRoots.Load(self)
	if !ok {
		return 0x80004005
	}
	c := value.(*comCallback)
	g := *iid
	if g != iidUnknown && g != c.IID {
		return 0x80004002
	}
	if addRefPositive(&c.Refs) == 0 {
		return 0x80004005
	}
	*out = self
	return 0
}

// callbackAdd 增加回调引用
// 入参: self 回调地址
// 返回: uintptr 引用计数
func callbackAdd(self uintptr) (result uintptr) {
	defer func() {
		if recover() != nil {
			result = 0
		}
	}()
	value, ok := callbackRoots.Load(self)
	if !ok {
		return 0
	}
	return uintptr(addRefPositive(&value.(*comCallback).Refs))
}

// callbackRelease 释放回调引用并在归零命中时取消固定
// 入参: self 回调地址
// 返回: uintptr 引用计数
func callbackRelease(self uintptr) (result uintptr) {
	defer func() {
		if recover() != nil {
			result = 0
		}
	}()
	value, ok := callbackRoots.Load(self)
	if !ok {
		return 0
	}
	c := value.(*comCallback)
	n, decremented := releaseRefPositive(&c.Refs)
	if !decremented {
		return 0
	}
	if n == 0 {
		if _, loaded := callbackRoots.LoadAndDelete(self); loaded {
			c.pin.Unpin()
		}
		return 0
	}
	return uintptr(n)
}

// releaseCallback 释放Go侧持有的回调引用
// 入参: c 回调对象
func releaseCallback(c *comCallback) {
	if c != nil {
		callbackRelease(uintptr(unsafe.Pointer(c)))
	}
}

// callbackInvoke 调度COM对象参数回调并隔离异常
// 入参: self 回调地址, a 数值参数, b COM对象参数
// 返回: uintptr HRESULT结果
func callbackInvoke(self, a uintptr, b *comObject) (result uintptr) {
	defer func() {
		if recover() != nil {
			result = 0x80004005
		}
	}()
	value, ok := callbackRoots.Load(self)
	if !ok {
		return 0x80004005
	}
	c := value.(*comCallback)
	if c.Fn == nil {
		return 0
	}
	return c.Fn(a, b)
}

// scalarCallbackInvoke 调度标量或非COM指针参数回调并隔离异常，满足checkptr对齐检查
// 入参: self 回调地址, a 第一参数, b 第二参数
// 返回: uintptr HRESULT结果
func scalarCallbackInvoke(self, a, b uintptr) (result uintptr) {
	defer func() {
		if recover() != nil {
			result = 0x80004005
		}
	}()
	value, ok := callbackRoots.Load(self)
	if !ok {
		return 0x80004005
	}
	c := value.(*comCallback)
	if c.ScalarFn == nil {
		return 0
	}
	return c.ScalarFn(a, b)
}

// newCallback 创建初始引用计数为1并固定的COM对象参数回调
// 入参: iid 接口标识, fn 回调函数
// 返回: *comCallback 回调对象, uintptr 回调地址
func newCallback(iid string, fn func(uintptr, *comObject) uintptr) (*comCallback, uintptr) {
	c := &comCallback{Table: &callbackTable, IID: guid(iid), Fn: fn}
	c.Refs.Store(1)
	c.pin.Pin(c)
	p := uintptr(unsafe.Pointer(c))
	callbackRoots.Store(p, c)
	return c, p
}

// newScalarCallback 创建初始引用计数为1并固定的COM标量参数回调
// 入参: iid 接口标识, fn 回调函数
// 返回: *comCallback 回调对象, uintptr 回调地址
func newScalarCallback(iid string, fn func(uintptr, uintptr) uintptr) (*comCallback, uintptr) {
	c := &comCallback{Table: &scalarCallbackTable, IID: guid(iid), ScalarFn: fn}
	c.Refs.Store(1)
	c.pin.Pin(c)
	p := uintptr(unsafe.Pointer(c))
	callbackRoots.Store(p, c)
	return c, p
}

// buildWindowsBridgeScript 构造带随机凭据隔离的Windows文档初始化脚本
// 入参: token 仅向顶层宿主页面注入的随机凭据, dropEnabled 是否启用文件拖放桥接
// 返回: string 文档初始化脚本
func buildWindowsBridgeScript(token string, dropEnabled bool) string {
	encoded := bridgeScriptQuoted(token)
	drop := "false"
	if dropEnabled {
		drop = "true"
	}
	return bridgeScript(
		`if (location.origin !== "`+resourceOrigin+`" || window !== window.top) return;`,
		`const bridgeToken = `+encoded+`;`,
		`const dropEnabled = `+drop+`;`,
		`const webview = chrome.webview;`,
		`const nativeFetch = window.fetch.bind(window);`,
		`const transport = {`,
		`fetch: nativeFetch,`,
		`postMessage: message => webview.postMessage({...message, token: bridgeToken}),`,
		`addEventListener: (name, listener) => webview.addEventListener(name, listener),`,
		`postMessageWithAdditionalObjects: webview.postMessageWithAdditionalObjects ? (message, files) => webview.postMessageWithAdditionalObjects({...message, token: bridgeToken}, files) : null`,
		`};`,
	)
}

// enableWindowsDPIAwareness 按线程V2/PerMonitor/SystemAware与进程级API逐级降级启用DPI感知，不因失败中止启动
// 返回: func() 线程DPI上下文恢复回调
func enableWindowsDPIAwareness() func() {
	var setThread func(uintptr) uintptr
	if procSetThreadDpiAwarenessContext.Find() == nil {
		setThread = func(ctx uintptr) uintptr {
			old, _, _ := procSetThreadDpiAwarenessContext.Call(ctx)
			return old
		}
	}
	var setProcess func(uintptr) uintptr
	if procSetProcessDpiAwareness.Find() == nil {
		setProcess = func(level uintptr) uintptr {
			hr, _, _ := procSetProcessDpiAwareness.Call(level)
			return hr
		}
	}
	var setLegacy func() uintptr
	if procSetProcessDPIAware.Find() == nil {
		setLegacy = func() uintptr {
			ok, _, _ := procSetProcessDPIAware.Call()
			return ok
		}
	}
	return applyWindowsDPIAwareness(setThread, setProcess, setLegacy)
}

// applyWindowsDPIAwareness 按V2、PerMonitor、SystemAware线程上下文与进程级DPI接口逐级降级设置DPI感知
// 入参: setThread 线程上下文设置回调, setProcess 进程DPI感知级别设置回调, setLegacy 旧版系统DPI感知设置回调
// 返回: func() 线程上下文恢复回调
func applyWindowsDPIAwareness(setThread func(uintptr) uintptr, setProcess func(uintptr) uintptr, setLegacy func() uintptr) func() {
	if setThread != nil {
		for _, ctx := range [3]uintptr{dpiAwarenessContextPerMonitorAwareV2, dpiAwarenessContextPerMonitorAware, dpiAwarenessContextSystemAware} {
			if old := setThread(ctx); old != 0 {
				return func() { setThread(old) }
			}
		}
	}
	if setProcess != nil {
		for _, level := range [2]uintptr{processPerMonitorDPIAware, processSystemDPIAware} {
			hr := setProcess(level)
			if hr == 0 || uint32(hr) == hresultAccessDenied {
				return nil
			}
		}
	}
	if setLegacy != nil {
		setLegacy()
	}
	return nil
}

// resolveSystemDPI 按GetDpiForSystem、GetDeviceCaps与96DPI逐级降级解析系统DPI
// 入参: getForSystem 系统DPI查询回调, getDeviceCaps 设备上下文DPI查询回调
// 返回: uint32 解析后的系统DPI
func resolveSystemDPI(getForSystem func() uint32, getDeviceCaps func() uint32) uint32 {
	if getForSystem != nil {
		if dpi := getForSystem(); dpi != 0 {
			return dpi
		}
	}
	if getDeviceCaps != nil {
		if dpi := getDeviceCaps(); dpi != 0 {
			return dpi
		}
	}
	return 96
}

// queryDeviceCapsDPI 通过窗口或屏幕设备上下文读取水平逻辑像素密度
// 入参: hwnd 窗口句柄，0表示主屏幕
// 返回: uint32 查询到的DPI，不可用时返回0
func queryDeviceCapsDPI(hwnd uintptr) uint32 {
	if procGetDC.Find() != nil || procReleaseDC.Find() != nil || procGetDeviceCaps.Find() != nil {
		return 0
	}
	hdc, _, _ := procGetDC.Call(hwnd)
	if hdc == 0 {
		return 0
	}
	dpi, _, _ := procGetDeviceCaps.Call(hdc, logPixelsX)
	procReleaseDC.Call(hwnd, hdc)
	return uint32(dpi)
}

// querySystemDPI 按Win10+与旧版GDI接口逐级降级查询系统基准DPI
// 返回: uint32 系统DPI
func querySystemDPI() uint32 {
	var getForSystem func() uint32
	if procGetDpiForSystem.Find() == nil {
		getForSystem = func() uint32 {
			dpi, _, _ := procGetDpiForSystem.Call()
			return uint32(dpi)
		}
	}
	return resolveSystemDPI(getForSystem, func() uint32 { return queryDeviceCapsDPI(0) })
}

// resolveWindowDPI 按GetDpiForWindow、GetDpiForMonitor、GetDeviceCaps与兜底值逐级降级解析窗口DPI
// 入参: getForWindow 窗口DPI查询回调, getForMonitor 显示器DPI查询回调, getDeviceCaps 设备DPI查询回调, fallback 兜底DPI
// 返回: uint32 解析后的窗口DPI
func resolveWindowDPI(getForWindow func() uint32, getForMonitor func() uint32, getDeviceCaps func() uint32, fallback uint32) uint32 {
	if getForWindow != nil {
		if dpi := getForWindow(); dpi != 0 {
			return dpi
		}
	}
	if getForMonitor != nil {
		if dpi := getForMonitor(); dpi != 0 {
			return dpi
		}
	}
	if getDeviceCaps != nil {
		if dpi := getDeviceCaps(); dpi != 0 {
			return dpi
		}
	}
	if fallback != 0 {
		return fallback
	}
	return 96
}

// adjustWindowRect 按DPI专用接口或旧版AdjustWindowRectEx计算窗口外框矩形并按需保留顶部客户区
// 入参: r 客户区矩形, style 窗口样式, dpi 当前DPI, titleBar 标题栏模式, adjustForDPI Win10+边框计算回调, adjustLegacy 旧版边框计算回调
// 返回: error 计算错误
func adjustWindowRect(r *rect, style uintptr, dpi uint32, titleBar TitleBarMode, adjustForDPI func(*rect, uintptr, uint32) error, adjustLegacy func(*rect, uintptr) error) error {
	top := r.Top
	var err error
	if adjustForDPI != nil {
		err = adjustForDPI(r, style, dpi)
	} else if adjustLegacy != nil {
		err = adjustLegacy(r, style)
	} else {
		return errors.New("AdjustWindowRectEx unavailable")
	}
	if err != nil {
		return err
	}
	if titleBar == TitleBarContent {
		r.Top = top
	}
	return nil
}

// runApp 启动Windows应用级STA事件循环宿主，不预先加载WebView2运行时
// 入参: parent 运行上下文, o 应用选项
// 返回: error 启动或运行错误
func runApp(parent context.Context, o AppOptions) error {
	a := &nativeApp{
		options:        o,
		done:           make(chan struct{}),
		windows:        make(map[uintptr]*nativeWindow),
		dragWindows:    make(map[uintptr]*nativeWindow),
		envs:           make(map[windowsEnvKey]*windowsEnv),
		mta:            newDefaultMTAPool(),
		lastSystemDark: systemDark(),
	}
	if !activeApp.CompareAndSwap(nil, a) {
		return ErrAlreadyRunning
	}
	defer func() {
		if a.onCloseReady.Load() && o.OnClose != nil {
			o.OnClose()
		}
	}()
	defer activeApp.Store(nil)
	if err := parent.Err(); err != nil {
		return err
	}
	iconBytes, err := iconData(o.Icon, o.IconPath)
	if err != nil {
		return err
	}
	a.iconData = iconBytes
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	tid, _, _ := procGetCurrentThreadId.Call()
	a.threadID = uint32(tid)
	defer func() {
		var msg message
		for {
			ok, _, _ := procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0x12, 0x12, 1)
			if ok == 0 {
				break
			}
		}
	}()
	if restoreDPI := enableWindowsDPIAwareness(); restoreDPI != nil {
		defer restoreDPI()
	}
	a.dpi = querySystemDPI()
	a.ctx, a.cancel = context.WithCancel(parent)
	defer func() {
		a.cancel()
		a.readyWG.Wait()
		a.closeWG.Wait()
	}()
	hr, _, _ := procCoInitializeEx.Call(0, 2)
	if err := hresult(hr); err != nil {
		return err
	}
	defer func() {
		a.mta.close()
		releaseRuntimes()
		procCoUninitialize.Call()
	}()
	if err := parent.Err(); err != nil {
		return err
	}
	a.instanceHandle, _, _ = procGetModuleHandleW.Call(0)
	hostClassName := wide("GUIGo.App.Host")
	hostClass := windowClass{Proc: hostCallback, Instance: a.instanceHandle, Name: hostClassName}
	hostClass.Size = uint32(unsafe.Sizeof(hostClass))
	hostAtom, _, e := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&hostClass)))
	if hostAtom == 0 && e != syscall.Errno(1410) {
		return e
	}
	if hostAtom != 0 {
		defer func() { procUnregisterClassW.Call(hostAtom, a.instanceHandle) }()
	}
	a.hostHWND, _, e = procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(hostClassName)), 0, 0, 0, 0, 0, 0, 0, 0, a.instanceHandle, 0)
	runtime.KeepAlive(hostClassName)
	if a.hostHWND == 0 {
		return e
	}
	if o.Instance != nil {
		if entry, ok := o.Instance.listener.(*windowInstance); ok {
			entry.attachApp(a)
			defer entry.detachApp(a)
		}
	}
	defer func() {
		a.cancel()
		a.mu.Lock()
		a.closed = true
		close(a.done)
		queue := a.queue.drainAll()
		a.drain = nil
		a.queuePosted = false
		a.topQueue = nil
		a.topPosted = false
		var live []*nativeWindow
		for _, w := range a.windows {
			live = append(live, w)
		}
		a.mu.Unlock()
		for _, call := range queue {
			if call.discard != nil {
				call.discard()
			}
		}
		for _, w := range live {
			w.destroy()
		}
		for _, tray := range a.trays {
			tray.release()
		}
		for _, envEntry := range a.envs {
			if envEntry.env != nil {
				release(envEntry.env)
				envEntry.env = nil
			}
		}
		a.envs = nil
		procDestroyWindow.Call(a.hostHWND)
		if a.titleClassAtom != 0 {
			procUnregisterClassW.Call(a.titleClassAtom, a.instanceHandle)
		}
		if a.contentClassAtom != 0 {
			procUnregisterClassW.Call(a.contentClassAtom, a.instanceHandle)
		}
		if a.windowClassAtom != 0 {
			procUnregisterClassW.Call(a.windowClassAtom, a.instanceHandle)
		}
	}()
	stopCancel := context.AfterFunc(a.ctx, func() { _ = a.enqueue(a.postQuit) })
	defer stopCancel()
	a.onCloseReady.Store(true)
	if o.OnReady != nil {
		a.readyWG.Add(1)
		go func() {
			defer a.readyWG.Done()
			var panicErr error
			func() {
				defer func() {
					if v := recover(); v != nil {
						panicErr = fmt.Errorf("OnReady panic: %v", v)
					}
				}()
				o.OnReady(&App{native: a})
			}()
			if panicErr != nil {
				_ = a.enqueue(func() { a.fail(panicErr) })
			}
		}()
	}
	var msg message
	for {
		a.drainTop()
		r, _, err := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) == -1 {
			return err
		}
		if r == 0 {
			break
		}
		if msg.Message == 0x8002 {
			continue
		}
		a.dispatching++
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
		a.dispatching--
	}
	if a.err != nil {
		return a.err
	}
	return parent.Err()
}

// hostWindowProc 处理隐藏应用宿主窗口的队列调度、托盘交互与任务栏重建消息
// 入参: hwnd 宿主窗口句柄, msg 消息类型, wparam 消息参数, lparam 消息参数
// 返回: uintptr 消息处理结果
func hostWindowProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	a := activeApp.Load()
	if a != nil && hwnd == a.hostHWND {
		if a.trayProc(msg, wparam, lparam) {
			return 0
		}
		if msg == 0x1a || msg == 0x31a {
			a.checkSystemTheme()
		}
		if msg == 0x0113 && wparam == printerPropsTimerID {
			a.closePrinterProperties()
			return 0
		}
		if msg == 0x8001 {
			if a.pumpingExit > 0 {
				return 0
			}
			a.drainQueue()
			return 0
		}
		if msg == 0x8002 {
			a.mu.Lock()
			a.topPosted = false
			a.mu.Unlock()
			if a.pumpingExit == 0 && a.modalActive == 0 && !a.topRunning && a.dispatching == 0 {
				a.drainTop()
			}
			return 0
		}
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

// waitBrowserExit 在清理阶段继续处理消息并限时等待浏览器进程退出，保留期间到达的WM_QUIT
// 入参: process 浏览器进程句柄
func waitBrowserExit(process uintptr) {
	sawQuit := false
	var quitCode uintptr
	defer func() {
		if sawQuit {
			procPostQuitMessage.Call(quitCode)
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return
		}
		timeout := uint32(remaining / time.Millisecond)
		if timeout == 0 {
			timeout = 1
		}
		status, _, _ := procMsgWaitForMultipleObjects.Call(1, uintptr(unsafe.Pointer(&process)), 0, uintptr(timeout), 0x4ff)
		if status == 0 || status == 0x102 || status == 0xffffffff {
			return
		}
		var msg message
		for {
			ok, _, _ := procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 1)
			if ok == 0 {
				break
			}
			if msg.Message == 0x12 {
				sawQuit = true
				quitCode = msg.WParam
			} else {
				procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
				procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
			}
		}
	}
}

// centerPosition 计算工作区内的可见窗口位置，保留负坐标显示器原点
// 入参: bounds 可见边框, work 显示器工作区
// 返回: point 窗口左上角坐标
func centerPosition(bounds, work rect) point {
	return point{
		X: work.Left + max(0, (work.Right-work.Left-(bounds.Right-bounds.Left))/2),
		Y: work.Top + max(0, (work.Bottom-work.Top-(bounds.Bottom-bounds.Top))/2),
	}
}

// windowProc 按窗口句柄路由并处理Win32消息
// 入参: hwnd 窗口句柄, msg 消息类型, wparam 消息参数, lparam 消息参数
// 返回: uintptr 消息处理结果
func windowProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	a := activeApp.Load()
	var n *nativeWindow
	if a != nil {
		n = a.windows[hwnd]
	}
	if n != nil {
		if result, handled := n.titleBarProc(hwnd, msg, wparam, lparam); handled {
			return result
		}
		switch msg {
		case 0x14:
			if n.options.WindowMaterial != WindowSolid {
				var bounds rect
				procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&bounds)))
				brush, _, _ := procGetStockObject.Call(4)
				procFillRect.Call(wparam, uintptr(unsafe.Pointer(&bounds)), brush)
				return 1
			}
			if n.bgBrush != 0 {
				var bounds rect
				procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&bounds)))
				if n.options.TitleBar == TitleBarContent {
					top := min(bounds.Bottom, n.titleBarFrameTop())
					if top > 0 {
						topRect := rect{Left: bounds.Left, Top: bounds.Top, Right: bounds.Right, Bottom: top}
						brush, _, _ := procGetStockObject.Call(4)
						procFillRect.Call(wparam, uintptr(unsafe.Pointer(&topRect)), brush)
					}
					if top < bounds.Bottom {
						bodyRect := rect{Left: bounds.Left, Top: top, Right: bounds.Right, Bottom: bounds.Bottom}
						procFillRect.Call(wparam, uintptr(unsafe.Pointer(&bodyRect)), n.bgBrush)
					}
					return 1
				}
				procFillRect.Call(wparam, uintptr(unsafe.Pointer(&bounds)), n.bgBrush)
				return 1
			}
		case 5:
			n.resizeForSize(wparam)
			return 0
		case 3:
			n.scheduleMoveNotify()
		case moveNotifyMsg:
			if n.moveNotifyPending {
				n.flushMoveNotify()
			}
			return 0
		case 0x0113:
			if wparam == moveNotifyTimerID {
				n.flushMoveNotify()
				return 0
			}
		case 6:
			if wparam&0xffff != 0 && a.options.Instance != nil {
				if entry, ok := a.options.Instance.listener.(*windowInstance); ok {
					entry.recordActivation(hwnd)
				}
			}
		case 0x10:
			n.requestClose()
			return 0
		case 0x2e0:
			dpi := uint32(wparam & 0xffff)
			if dpi == 0 {
				dpi = uint32(wparam >> 16)
			}
			if dpi != 0 {
				n.dpi = dpi
			}
			n.titleBarDPIDirty = true
			n.titleBarNeedsRecheck = true
			n.invalidateTitleBarCache()
			if lparam != 0 {
				r := *(**rect)(unsafe.Pointer(&lparam))
				procSetWindowPos.Call(hwnd, 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top), 0x34)
			}
			if err := n.updateIcons(); err != nil {
				n.reportError(err)
			}
			if n.contentWindow == 0 || !n.titleBarApplied {
				n.resizeWith(true)
			} else {
				n.scheduleTitleBarChangeWith(true)
			}
			if n.options.TitleBar == TitleBarContent {
				n.titleBarColorApplied = false
				if err := n.applyTitleBarColors(n.isActive()); err != nil {
					n.reportError(err)
				}
			}
			if n.controller != nil && lparam == 0 {
				com0(n.controller, 23)
			}
			return 0
		case 0x24:
			if lparam == 0 {
				return 0
			}
			info := *(**[5]point)(unsafe.Pointer(&lparam))
			o := n.options
			minw, minh, maxw, maxh := o.MinWidth, o.MinHeight, o.MaxWidth, o.MaxHeight
			if o.FixedSize {
				minw = o.Width
				maxw = o.Width
				minh = o.Height
				maxh = o.Height
			}
			r := rect{}
			if err := n.adjustRect(&r); err != nil {
				n.reportError(err)
				return 0
			}
			dx, dy := r.Right-r.Left, r.Bottom-r.Top
			if minw > 0 {
				info[3].X = n.pixels(minw) + dx
			}
			if minh > 0 {
				info[3].Y = n.pixels(minh) + dy
			}
			if maxw > 0 {
				info[4].X = n.pixels(maxw) + dx
				if info[1].X > info[4].X {
					info[1].X = info[4].X
				}
			}
			if maxh > 0 {
				info[4].Y = n.pixels(maxh) + dy
				if info[1].Y > info[4].Y {
					info[1].Y = info[4].Y
				}
			}
			return 0
		case 0x233:
			count, _, _ := procDragQueryFileW.Call(wparam, 0xffffffff, 0, 0)
			if count == 0 || n.options.OnDrop == nil {
				procDragFinish.Call(wparam)
				return 0
			}
			paths := make([]string, 0, count)
			for i := uintptr(0); i < count; i++ {
				size, _, _ := procDragQueryFileW.Call(wparam, i, 0, 0)
				if size == 0 {
					continue
				}
				b := make([]uint16, size+1)
				procDragQueryFileW.Call(wparam, i, uintptr(unsafe.Pointer(&b[0])), size+1)
				if path := syscall.UTF16ToString(b); path != "" {
					paths = append(paths, path)
				}
			}
			procDragFinish.Call(wparam)
			if len(paths) > 0 {
				go func() {
					defer func() {
						if v := recover(); v != nil {
							n.reportError(fmt.Errorf("OnDrop panic: %v", v))
						}
					}()
					n.options.OnDrop(paths)
				}()
			}
			return 0
		}
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

// openURL 调用系统浏览器并返回ShellExecute失败信息
// 入参: raw 外部地址
// 返回: error 打开错误
func openURL(raw string) error {
	result, _, _ := procShellExecuteW.Call(0, uintptr(unsafe.Pointer(wide("open"))), uintptr(unsafe.Pointer(wide(raw))), 0, 0, 1)
	if result <= 32 {
		return fmt.Errorf("open external URL failed (%d)", result)
	}
	return nil
}

// allowWindowsContextMenuItem 判断WebView2内置右键菜单项是否属于允许保留的编辑命令
// 入参: name 菜单项英文标识, editable 目标是否可编辑
// 返回: bool 是否允许保留
func allowWindowsContextMenuItem(name string, editable bool) bool {
	if !editable {
		return name == "copy"
	}
	switch name {
	case "undo", "redo", "cut", "copy", "paste", "pasteAndMatchStyle", "delete", "selectAll", "emoji":
		return true
	default:
		return false
	}
}

// isJSONSpace 报告字节是否为RFC 8259定义的JSON空白字符
// 入参: b 待检测字节
// 返回: bool 是否为JSON空白
func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// skipJSONValue 非递归跳过当前位置的一个JSON值，避免嵌套对象或数组触发栈溢出
// 入参: raw 原始UTF-8消息字节, pos 当前位置指针
// 返回: bool 是否完整跳过合法边界
func skipJSONValue(raw []byte, pos *int) bool {
	i := *pos
	n := len(raw)
	if i >= n {
		return false
	}
	if raw[i] == '{' || raw[i] == '[' {
		depth := 0
		for i < n {
			switch raw[i] {
			case '"':
				i++
				for i < n && raw[i] != '"' {
					if raw[i] == '\\' {
						i += 2
						continue
					}
					i++
				}
				if i >= n {
					return false
				}
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					*pos = i + 1
					return true
				}
			}
			i++
		}
		return false
	}
	for i < n && !isJSONSpace(raw[i]) && raw[i] != ',' && raw[i] != '}' && raw[i] != ']' {
		i++
	}
	*pos = i
	return true
}

// isJSONDropMessage 以零分配方式识别顶层type字段可能为drop的JSON消息，容忍键值与冒号间任意合法空白与转义
// 入参: raw 原始UTF-8消息字节
// 返回: bool 是否应进入drop消息反序列化与鉴权分支
func isJSONDropMessage(raw []byte) bool {
	i := 0
	n := len(raw)
	for i < n && isJSONSpace(raw[i]) {
		i++
	}
	if i >= n || raw[i] != '{' {
		return false
	}
	i++
	for i < n {
		for i < n && isJSONSpace(raw[i]) {
			i++
		}
		if i >= n || raw[i] == '}' {
			return false
		}
		if raw[i] != '"' {
			return false
		}
		keyStart := i + 1
		i++
		keyEscaped := false
		for i < n && raw[i] != '"' {
			if raw[i] == '\\' {
				keyEscaped = true
				i += 2
				continue
			}
			i++
		}
		if i >= n {
			return false
		}
		key := raw[keyStart:i]
		i++
		for i < n && isJSONSpace(raw[i]) {
			i++
		}
		if i >= n || raw[i] != ':' {
			return false
		}
		i++
		for i < n && isJSONSpace(raw[i]) {
			i++
		}
		if i >= n {
			return false
		}
		if keyEscaped {
			return true
		}
		isTypeKey := len(key) == 4 && (key[0] == 't' || key[0] == 'T') && (key[1] == 'y' || key[1] == 'Y') && (key[2] == 'p' || key[2] == 'P') && (key[3] == 'e' || key[3] == 'E')
		if raw[i] == '"' {
			valStart := i + 1
			i++
			valEscaped := false
			for i < n && raw[i] != '"' {
				if raw[i] == '\\' {
					valEscaped = true
					i += 2
					continue
				}
				i++
			}
			if i >= n {
				return false
			}
			if isTypeKey {
				val := raw[valStart:i]
				if valEscaped || (len(val) == 4 && val[0] == 'd' && val[1] == 'r' && val[2] == 'o' && val[3] == 'p') {
					return true
				}
			}
			i++
		} else if !skipJSONValue(raw, &i) {
			return false
		}
		for i < n && isJSONSpace(raw[i]) {
			i++
		}
		if i < n && raw[i] == ',' {
			i++
			continue
		}
		return false
	}
	return false
}

// ensureWindowClass 按需注册普通窗口或内容标题栏窗口类
// 入参: content 是否为内容标题栏模式
// 返回: *uint16 类名指针, error 注册错误
func (a *nativeApp) ensureWindowClass(content bool) (*uint16, error) {
	if content {
		name := wide("GUIGo.Native.Window.Content")
		if a.contentClassAtom == 0 {
			cursor, _, _ := procLoadCursorW.Call(0, 32512)
			background, _, _ := procGetStockObject.Call(4)
			class := windowClass{Style: 8, Proc: wndCallback, Instance: a.instanceHandle, Cursor: cursor, Background: background, Name: name}
			class.Size = uint32(unsafe.Sizeof(class))
			atom, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&class)))
			if atom == 0 && err != syscall.Errno(1410) {
				return nil, err
			}
			a.contentClassAtom = atom
		}
		return name, nil
	}
	name := wide("GUIGo.Native.Window")
	if a.windowClassAtom == 0 {
		cursor, _, _ := procLoadCursorW.Call(0, 32512)
		class := windowClass{Style: 8, Proc: wndCallback, Instance: a.instanceHandle, Cursor: cursor, Name: name}
		class.Size = uint32(unsafe.Sizeof(class))
		atom, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&class)))
		if atom == 0 && err != syscall.Errno(1410) {
			return nil, err
		}
		a.windowClassAtom = atom
	}
	return name, nil
}

// ensureTitleClass 按需注册内容标题栏子窗口类
// 返回: *uint16 类名指针, error 注册错误
func (a *nativeApp) ensureTitleClass() (*uint16, error) {
	name := wide("GUIGo.Native.Content")
	if a.titleClassAtom == 0 {
		cursor, _, _ := procLoadCursorW.Call(0, 32512)
		background, _, _ := procGetStockObject.Call(5)
		class := windowClass{Style: 8, Proc: titleBarCallback, Instance: a.instanceHandle, Cursor: cursor, Background: background, Name: name}
		class.Size = uint32(unsafe.Sizeof(class))
		atom, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&class)))
		if atom == 0 && err != syscall.Errno(1410) {
			return nil, err
		}
		a.titleClassAtom = atom
	}
	return name, nil
}

// acquireEnv 按运行时路径与数据目录共享或异步创建WebView2环境，仅在STA线程调用
// 入参: libraryPath 显式运行时路径, userDataDir 数据目录绝对路径, onReady 就绪回调
func (a *nativeApp) acquireEnv(libraryPath, userDataDir string, onReady func(*windowsEnv, error)) {
	normLib := ""
	if libraryPath != "" {
		if abs, err := filepath.Abs(libraryPath); err == nil {
			normLib = strings.ToLower(abs)
		} else {
			normLib = strings.ToLower(libraryPath)
		}
	}
	key := windowsEnvKey{libraryPath: normLib, userDataDir: strings.ToLower(userDataDir)}
	if existing := a.envs[key]; existing != nil {
		existing.refs++
		if existing.env != nil {
			onReady(existing, nil)
			return
		}
		existing.waiters = append(existing.waiters, onReady)
		return
	}
	if err := os.MkdirAll(userDataDir, 0700); err != nil {
		onReady(nil, err)
		return
	}
	dll, runtimeType, err := loadRuntime(libraryPath)
	if err != nil {
		onReady(nil, err)
		return
	}
	create, err := dll.FindProc("CreateWebViewEnvironmentWithOptionsInternal")
	if err != nil {
		onReady(nil, fmt.Errorf("%w: %w", ErrRuntimeUnavailable, err))
		return
	}
	entry := &windowsEnv{key: key, refs: 1, creating: true, waiters: []func(*windowsEnv, error){onReady}}
	a.envs[key] = entry
	envObj, envCB := newCallback("{4E8A3389-C9D8-4BD2-B6B5-124FEE6CC14D}", func(hr uintptr, env *comObject) uintptr {
		entry.creating = false
		waiters := entry.waiters
		entry.waiters = nil
		var createErr error
		if a.closed || a.quitting {
			createErr = ErrClosed
		} else if err := hresult(hr); err != nil {
			createErr = fmt.Errorf("%w: %w", ErrRuntimeUnavailable, err)
		} else if env == nil {
			createErr = ErrRuntimeUnavailable
		} else {
			version, err := comString(env, 5)
			if err == nil {
				err = checkRuntimeVersion(version)
			}
			createErr = err
		}
		if createErr != nil {
			delete(a.envs, key)
			if len(a.envs) == 0 {
				releaseRuntimes()
			}
			for _, fn := range waiters {
				fn(nil, createErr)
			}
			return 0
		}
		entry.env = env
		com(env, 1)
		for _, fn := range waiters {
			fn(entry, nil)
		}
		return 0
	})
	hr, _, _ := create.Call(1, runtimeType, uintptr(unsafe.Pointer(wide(userDataDir))), 0, envCB)
	releaseCallback(envObj)
	if err := hresult(hr); err != nil {
		entry.creating = false
		waiters := entry.waiters
		entry.waiters = nil
		delete(a.envs, key)
		if len(a.envs) == 0 {
			releaseRuntimes()
		}
		callErr := fmt.Errorf("%w: create WebView2 (install Microsoft WebView2 Runtime): %w", ErrRuntimeUnavailable, err)
		for _, fn := range waiters {
			fn(nil, callErr)
		}
	}
}

// releaseEnv 递减共享环境引用，最后一个关联窗口关闭后释放环境并等待浏览器退出
// 入参: entry 共享环境, browserPID 浏览器主进程标识
func (a *nativeApp) releaseEnv(entry *windowsEnv, browserPID uint32) {
	if entry == nil {
		return
	}
	entry.refs--
	if entry.refs > 0 || entry.creating {
		return
	}
	delete(a.envs, entry.key)
	var browser uintptr
	if browserPID != 0 {
		browser, _, _ = procOpenProcess.Call(0x100000, 0, uintptr(browserPID))
	}
	if entry.env != nil {
		release(entry.env)
		entry.env = nil
	}
	if browser != 0 {
		a.pumpingExit++
		waitBrowserExit(browser)
		a.pumpingExit--
		procCloseHandle.Call(browser)
		if a.pumpingExit == 0 {
			a.resumeQueueAfterExit()
		}
	}
	if len(a.envs) == 0 {
		releaseRuntimes()
	}
}

// quit 投递应用退出请求
// 返回: error 投递错误
func (a *nativeApp) quit() error {
	return a.enqueue(a.postQuit)
}

// listWindows 返回当前活动窗口列表副本
// 返回: []*Window 活动窗口列表
func (a *nativeApp) listWindows() []*Window {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || len(a.windows) == 0 {
		return nil
	}
	result := make([]*Window, 0, len(a.windows))
	for _, w := range a.windows {
		if w.initState.Load() == 1 && !w.closed.Load() {
			result = append(result, w.handle)
		}
	}
	return result
}

// newWindow 在STA线程创建新窗口与WebView2并等待桥接就绪后返回句柄
// 入参: ctx 创建上下文, o 窗口选项
// 返回: *Window 窗口句柄, error 创建错误
func (a *nativeApp) newWindow(ctx context.Context, o WindowOptions) (*Window, error) {
	dataDir, err := resolveUserDataDir(o.UserDataDir, a.options.UserDataDir, a.options.AppID)
	if err != nil {
		return nil, err
	}
	libraryPath := o.LibraryPath
	if libraryPath == "" {
		libraryPath = a.options.LibraryPath
	}
	var iconBytes []byte
	if len(o.Icon) != 0 || o.IconPath != "" {
		iconBytes, err = iconData(o.Icon, o.IconPath)
		if err != nil {
			return nil, err
		}
	} else {
		iconBytes = a.iconData
	}
	o.UserDataDir = dataDir
	o.LibraryPath = libraryPath
	n := &nativeWindow{
		app:         a,
		options:     o,
		bridgeToken: rand.Text(),
		done:        make(chan struct{}),
		dpi:         a.dpi,
		iconData:    iconBytes,
		hidden:      o.Hidden,
		initDone:    make(chan error, 1),
	}
	n.handle = &Window{native: n}
	n.ctx, n.cancel = context.WithCancel(a.ctx)
	if err := a.enqueueCleanup(func() {
		if n.initState.Load() != 0 {
			return
		}
		if a.closed || a.quitting {
			n.failInit(ErrClosed)
			return
		}
		if err := ctx.Err(); err != nil {
			n.failInit(err)
			return
		}
		if err := n.start(ctx); err != nil {
			n.failInit(err)
			n.destroy()
		}
	}, func() {
		n.failInit(ErrClosed)
	}); err != nil {
		n.events.close()
		n.eventFlusher.close()
		n.replies.close()
		n.replyFlusher.close()
		n.cancel()
		return nil, err
	}
	select {
	case err := <-n.initDone:
		if err != nil {
			return nil, err
		}
		return n.handle, nil
	case <-ctx.Done():
		if n.initState.CompareAndSwap(0, 2) {
			_ = a.enqueue(n.destroy)
			return nil, ctx.Err()
		}
		select {
		case err := <-n.initDone:
			if err != nil {
				return nil, err
			}
			return n.handle, nil
		case <-a.done:
			return nil, ErrClosed
		}
	case <-a.done:
		if n.initState.CompareAndSwap(0, 2) {
			return nil, ErrClosed
		}
		select {
		case err := <-n.initDone:
			if err != nil {
				return nil, err
			}
			return n.handle, nil
		default:
			return nil, ErrClosed
		}
	}
}

// drainTop 仅在非嵌套栈循环排空最外层操作队列直至真正为空，避免重入WndProc、COM回调或模态期挂起
func (a *nativeApp) drainTop() {
	if a.topRunning || a.modalActive > 0 || a.pumpingExit > 0 {
		return
	}
	a.topRunning = true
	defer func() {
		a.topRunning = false
	}()
	for {
		a.mu.Lock()
		if len(a.topQueue) == 0 {
			a.topPosted = false
			a.mu.Unlock()
			return
		}
		queue := a.topQueue
		a.topQueue = nil
		a.topPosted = false
		a.mu.Unlock()
		for i, fn := range queue {
			queue[i] = nil
			if a.closed || a.quitting {
				clear(queue[i+1:])
				return
			}
			fn()
		}
	}
}

// ensureTopWake 在存在待执行最外层操作且无在途唤醒消息时补发唤醒通知
func (a *nativeApp) ensureTopWake() {
	a.mu.Lock()
	if len(a.topQueue) == 0 || a.closed || a.topPosted {
		a.mu.Unlock()
		return
	}
	if a.postWakeMessage(0x8002) == nil {
		a.topPosted = true
	}
	a.mu.Unlock()
}

// invokeTop 等待最外层消息循环执行操作，不在WndProc或COM回调栈显示模态窗口，排队阶段响应上下文取消
// 入参: ctx 调用上下文, fn 待执行操作
// 返回: error 执行错误
func (a *nativeApp) invokeTop(ctx context.Context, fn func() error) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	result := make(chan error, 1)
	var state atomic.Int32
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return ErrClosed
	}
	a.topQueue = append(a.topQueue, func() {
		if !state.CompareAndSwap(0, 1) {
			return
		}
		result <- fn()
	})
	if !a.topPosted {
		if err := a.postWakeMessage(0x8002); err != nil {
			last := len(a.topQueue) - 1
			a.topQueue[last] = nil
			a.topQueue = a.topQueue[:last]
			a.mu.Unlock()
			return err
		}
		a.topPosted = true
	}
	a.mu.Unlock()
	if ctx == nil {
		select {
		case err := <-result:
			return err
		case <-a.done:
			return ErrClosed
		}
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		if state.CompareAndSwap(0, 2) {
			return ctx.Err()
		}
		select {
		case err := <-result:
			return err
		case <-a.done:
			return ErrClosed
		}
	case <-a.done:
		return ErrClosed
	}
}

// leaveModal 退出嵌套模态循环并在需要时补发主循环退出或唤醒消息
func (a *nativeApp) leaveModal() {
	a.modalActive--
	if a.modalActive == 0 {
		if a.quitAfterModal {
			a.quitAfterModal = false
			procPostQuitMessage.Call(0)
			return
		}
		if !a.topRunning {
			a.ensureTopWake()
		}
	}
}

// postQuit 关闭全部窗口、菜单与对话框并退出主消息循环，存在嵌套模态循环时延迟退出
func (a *nativeApp) postQuit() {
	if a.quitting {
		return
	}
	a.quitting = true
	if a.activeTrayMenu != nil {
		a.activeTrayMenu.endMenu()
	}
	procEndMenu.Call()
	if a.activeDialog != nil {
		closeFileDialog(a.activeDialog)
	}
	if a.activePrinterProps {
		a.cancelPrinterProperties()
	}
	var live []*nativeWindow
	for _, w := range a.windows {
		live = append(live, w)
	}
	for _, w := range live {
		w.destroy()
	}
	if a.modalActive > 0 {
		a.quitAfterModal = true
		return
	}
	procPostQuitMessage.Call(0)
}

// fail 在STA主线程保存首个致命错误并退出消息循环
// 入参: err 运行错误
func (a *nativeApp) fail(err error) {
	if a.err == nil {
		a.err = err
	}
	a.postQuit()
}

// checkSystemTheme 检测系统深浅色变化并异步通知应用回调
func (a *nativeApp) checkSystemTheme() {
	dark := systemDark()
	if dark == a.lastSystemDark {
		return
	}
	a.lastSystemDark = dark
	if fn := a.options.OnSystemThemeChanged; fn != nil {
		go func() {
			defer func() {
				if v := recover(); v != nil {
					a.reportError(fmt.Errorf("OnSystemThemeChanged panic: %v", v))
				}
			}()
			fn(dark)
		}()
	}
}

// reportError 异步向应用报告非致命运行错误
// 入参: err 运行错误
func (a *nativeApp) reportError(err error) {
	if err != nil && a.options.OnError != nil {
		go func() {
			defer func() { _ = recover() }()
			a.options.OnError(err)
		}()
	}
}

// postWakeMessage 向应用隐藏宿主窗口投递唤醒消息
// 入参: msg Win32消息标识
// 返回: error 投递错误
func (a *nativeApp) postWakeMessage(msg uintptr) error {
	if a.postMessage != nil {
		return a.postMessage(a.hostHWND, msg)
	}
	r, _, err := procPostMessageW.Call(a.hostHWND, msg, 0, 0)
	if r == 0 {
		if err == nil || err == syscall.Errno(0) {
			return errors.New("PostMessageW failed")
		}
		return err
	}
	return nil
}

// resumeQueueAfterExit 在等待浏览器退出结束后持锁恢复待执行队列唤醒，连续投递失败时排空并通知取消清理
func (a *nativeApp) resumeQueueAfterExit() {
	var drop []queuedCall
	a.mu.Lock()
	if a.queue.len() > 0 && !a.closed {
		posted := false
		for range 3 {
			if a.postWakeMessage(0x8001) == nil {
				posted = true
				break
			}
		}
		if posted {
			a.queuePosted = true
		} else {
			drop = a.queue.drainAll()
			a.queuePosted = false
		}
	} else {
		a.queuePosted = false
	}
	if len(a.topQueue) > 0 && !a.closed && !a.topPosted {
		if a.postWakeMessage(0x8002) == nil {
			a.topPosted = true
		}
	}
	a.mu.Unlock()
	for _, call := range drop {
		if call.discard != nil {
			call.discard()
		}
	}
}

// enqueue 将操作投递到应用STA线程
// 入参: fn 待执行操作
// 返回: error 投递错误
func (a *nativeApp) enqueue(fn func()) error {
	return a.enqueueCleanup(fn, nil)
}

// enqueueCleanup 将带有取消清理的操作投递到应用STA线程并合并冗余唤醒消息
// 入参: fn 待执行操作, discard 取消清理操作
// 返回: error 投递错误
func (a *nativeApp) enqueueCleanup(fn, discard func()) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return ErrClosed
	}
	a.queue.push(queuedCall{run: fn, discard: discard})
	if !a.queuePosted {
		if err := a.postWakeMessage(0x8001); err != nil {
			a.queue.popBack()
			a.mu.Unlock()
			return err
		}
		a.queuePosted = true
	}
	a.mu.Unlock()
	return nil
}

// drainQueue 使用有界环形队列与单批条数时间预算平滑排空主线程队列，超时O(1)逆推留队首并每8条检查一次时间
func (a *nativeApp) drainQueue() {
	a.mu.Lock()
	var batch []queuedCall
	if a.queue.len() > 0 {
		batch = a.queue.popBatch(a.drain, maxQueuedDrainBatch)
		a.drain = nil
	}
	a.queuePosted = false
	a.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	deadline := time.Now().Add(maxQueuedDrainTime)
	executed := 0
	for i := range batch {
		if i > 0 && i&7 == 0 && time.Now().After(deadline) {
			break
		}
		fn := batch[i]
		if !a.closed {
			fn.run()
		} else if fn.discard != nil {
			fn.discard()
		}
		executed = i + 1
	}
	var drop []queuedCall
	a.mu.Lock()
	if executed < len(batch) {
		leftover := batch[executed:]
		if a.closed {
			drop = append(drop, leftover...)
		} else {
			a.queue.pushFrontSlice(leftover)
		}
	}
	clear(batch)
	if a.drain == nil && cap(batch) <= maxRetainedRingCap {
		a.drain = batch[:0]
	}
	if a.queue.len() == 0 {
		a.queue.shrink(maxRetainedRingCap)
	}
	if !a.closed && a.queue.len() > 0 && !a.queuePosted {
		posted := false
		for range 3 {
			if a.postWakeMessage(0x8001) == nil {
				posted = true
				break
			}
		}
		if posted {
			a.queuePosted = true
		} else {
			drop = append(drop, a.queue.drainAll()...)
		}
	}
	a.mu.Unlock()
	for _, call := range drop {
		if call.discard != nil {
			call.discard()
		}
	}
}

// invoke 等待应用STA线程执行操作完成或被关闭流程丢弃
// 入参: fn 待执行操作
// 返回: error 执行错误
func (a *nativeApp) invoke(fn func() error) error {
	result := acquireInvokeChan()
	if err := a.enqueueCleanup(func() { result <- fn() }, func() { result <- ErrClosed }); err != nil {
		releaseInvokeChan(result)
		return err
	}
	err := <-result
	releaseInvokeChan(result)
	return err
}

// failInit 记录窗口初始化失败并交付错误结果，阻止触发OnClose
// 入参: err 初始化错误
func (n *nativeWindow) failInit(err error) {
	n.initState.CompareAndSwap(0, 2)
	n.initOnce.Do(func() { n.initDone <- err })
}

// deliverInit 原子确认窗口成功交付给调用方并开放标题栏通知
// 返回: bool 是否交付成功，已被调用方取消时返回false
func (n *nativeWindow) deliverInit() bool {
	if !n.initState.CompareAndSwap(0, 1) {
		return false
	}
	n.titleBarReady = true
	n.publishTitleBarChange(true)
	n.initOnce.Do(func() { n.initDone <- nil })
	return true
}

// push 非阻塞追加原始页面消息并按需拉起窗口专属FIFO解码工作Goroutine
// 入参: item 原始消息载荷, runner 后台解码与路由回调
// 返回: bool 是否成功入队
func (q *webMessageQueue) push(item webMessageItem, runner func(webMessageItem)) bool {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		releaseUTF8Buffer(item.buf)
		return false
	}
	q.items = append(q.items, item)
	if !q.started {
		q.started = true
		q.notify = make(chan struct{}, 1)
		go q.loop(runner)
	}
	select {
	case q.notify <- struct{}{}:
	default:
	}
	q.mu.Unlock()
	return true
}

// loop 在后台工作Goroutine按严格到达顺序排空并路由页面消息，窗口关闭时释放残余缓冲退出
// 入参: runner 后台解码与路由回调
func (q *webMessageQueue) loop(runner func(webMessageItem)) {
	for {
		q.mu.Lock()
		if q.closed {
			leftover := q.items
			q.items = nil
			q.drain = nil
			q.mu.Unlock()
			for _, item := range leftover {
				releaseUTF8Buffer(item.buf)
			}
			return
		}
		if len(q.items) == 0 {
			ch := q.notify
			q.mu.Unlock()
			<-ch
			continue
		}
		batch := q.items
		q.items = q.drain[:0]
		q.drain = nil
		q.mu.Unlock()
		for _, item := range batch {
			runner(item)
		}
		clear(batch)
		q.mu.Lock()
		if !q.closed && q.drain == nil && cap(batch) <= 1024 {
			q.drain = batch[:0]
		}
		q.mu.Unlock()
	}
}

// close 关闭页面消息队列，唤醒退出后台工作Goroutine并回收未处理缓冲
func (q *webMessageQueue) close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	leftover := q.items
	q.items = nil
	q.drain = nil
	notify := q.notify
	q.mu.Unlock()
	if notify != nil {
		select {
		case notify <- struct{}{}:
		default:
		}
	}
	for _, item := range leftover {
		releaseUTF8Buffer(item.buf)
	}
}

// createController 在环境与Win32窗口双双就绪后异步创建WebView2控制器并执行setup
// 入参: ctx 创建上下文
func (n *nativeWindow) createController(ctx context.Context) {
	if n.closed.Load() {
		return
	}
	if ctx.Err() != nil {
		n.initializing = false
		n.failInit(ctx.Err())
		n.destroy()
		return
	}
	env := n.env()
	if env == nil {
		n.initializing = false
		n.failInit(ErrRuntimeUnavailable)
		n.destroy()
		return
	}
	ctrlObj, cb := newCallback("{6C4819F3-C9B7-4260-8127-C9F5BDE7F68C}", func(hr uintptr, controller *comObject) uintptr {
		n.initializing = false
		if n.closed.Load() {
			return 0
		}
		if ctx.Err() != nil {
			n.failInit(ctx.Err())
			n.destroy()
			return 0
		}
		if err := hresult(hr); err != nil {
			n.failInit(err)
			n.destroy()
			return 0
		}
		if controller == nil {
			n.failInit(ErrRuntimeUnavailable)
			n.destroy()
			return 0
		}
		n.controller = controller
		com(controller, 1)
		if err := hresult(com(controller, 25, uintptr(unsafe.Pointer(&n.webview)))); err != nil {
			n.failInit(err)
			n.destroy()
			return 0
		}
		if err := n.setup(ctx); err != nil {
			n.failInit(err)
			n.destroy()
		}
		return 0
	})
	parent := n.hwnd
	if n.contentWindow != 0 {
		parent = n.contentWindow
	}
	callErr := hresult(com(env, 3, parent, cb))
	releaseCallback(ctrlObj)
	if callErr != nil {
		n.initializing = false
		n.failInit(callErr)
		n.destroy()
	}
}

// start 在STA线程尽早拉起WebView2环境并与Win32窗口及图标初始化并行，汇合后创建WebView2控制器
// 入参: ctx 创建上下文
// 返回: error 同步阶段初始化错误
func (n *nativeWindow) start(ctx context.Context) error {
	n.updateBackgroundBrush()
	var envReady, windowReady bool
	var envErr error
	n.initializing = true
	n.app.acquireEnv(n.options.LibraryPath, n.options.UserDataDir, func(envEntry *windowsEnv, err error) {
		if n.closed.Load() {
			if envEntry != nil {
				n.app.releaseEnv(envEntry, 0)
			}
			return
		}
		if err != nil {
			envErr = err
			if windowReady {
				n.initializing = false
				n.failInit(err)
				n.destroy()
			}
			return
		}
		n.envEntry = envEntry
		envReady = true
		if windowReady {
			n.createController(ctx)
		}
	})
	if envErr != nil {
		n.initializing = false
		return envErr
	}
	className, err := n.app.ensureWindowClass(n.options.TitleBar == TitleBarContent)
	if err != nil {
		n.initializing = false
		return err
	}
	style := n.style()
	r := rect{Right: n.pixels(n.options.Width), Bottom: n.pixels(n.options.Height)}
	if err := n.adjustRect(&r); err != nil {
		n.initializing = false
		return err
	}
	var e error
	n.hwnd, _, e = procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(wide(n.options.Title))), style, 0x80000000, 0x80000000, uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top), 0, 0, n.app.instanceHandle, 0)
	runtime.KeepAlive(className)
	if n.hwnd == 0 {
		n.initializing = false
		return e
	}
	n.app.mu.Lock()
	n.app.windows[n.hwnd] = n
	n.app.mu.Unlock()
	if n.options.OnTitleBarChanged != nil {
		n.titleBarEvents = make(chan TitleBarInfo, 1)
		n.titleBarWG.Add(1)
		go n.deliverTitleBarChanges()
	}
	if n.app.options.AppID != "" {
		if err := n.setAppID(n.app.options.AppID); err != nil {
			n.initializing = false
			return err
		}
	}
	if n.app.options.Instance != nil {
		if entry, ok := n.app.options.Instance.listener.(*windowInstance); ok {
			if err := entry.attachWindow(n); err != nil {
				n.initializing = false
				return err
			}
		}
	}
	if err := n.initializeDPI(); err != nil {
		n.initializing = false
		return err
	}
	if err := n.initializeTitleBar(); err != nil {
		n.initializing = false
		return err
	}
	if err := n.updateIcons(); err != nil {
		n.initializing = false
		return err
	}
	if n.options.OnDrop != nil {
		procDragAcceptFiles.Call(n.hwnd, 1)
	}
	windowReady = true
	if envReady {
		n.createController(ctx)
	}
	return nil
}

// env 返回当前窗口关联的WebView2环境接口
// 返回: *comObject WebView2环境对象
func (n *nativeWindow) env() *comObject {
	if n.envEntry == nil {
		return nil
	}
	return n.envEntry.env
}

// destroy 在STA线程彻底释放单个窗口及其WebView2实例，不影响应用及其他窗口
func (n *nativeWindow) destroy() {
	if !n.closed.CompareAndSwap(false, true) {
		return
	}
	n.clearCloseProbeTimer()
	n.closeProbing.Store(false)
	n.closeRequested = false
	n.events.close()
	n.eventFlusher.close()
	n.replies.close()
	n.replyFlusher.close()
	n.webMessages.close()
	n.cancel()
	if n.pageCancel != nil {
		n.pageCancel()
	}
	close(n.done)
	n.printTrack.closeAll()
	if n.hwnd != 0 && n.app.activeDialog != nil && n.app.activeDialogOwner == n.hwnd {
		closeFileDialog(n.app.activeDialog)
	}
	if n.hwnd != 0 && n.app.activePrinterProps && n.app.activePrinterPropsOwner == n.hwnd {
		n.app.cancelPrinterProperties()
	}
	var browserPID uint32
	if n.webview != nil {
		_ = hresult(com(n.webview, 37, uintptr(unsafe.Pointer(&browserPID))))
	}
	for args := range n.resources {
		n.finishResource(args)
	}
	if n.webview != nil {
		for _, item := range n.eventTokens {
			com(n.webview, item.removeIndex, uintptr(item.token))
		}
	}
	n.eventTokens = nil
	if n.contextMenuView != nil {
		com1(n.contextMenuView, 101, uintptr(n.contextMenuToken))
		release(n.contextMenuView)
		n.contextMenuView = nil
		n.contextMenuToken = 0
	}
	if n.controller != nil {
		com0(n.controller, 24)
	}
	release(n.webview)
	release(n.controller)
	n.webview = nil
	n.controller = nil
	if n.app.options.Instance != nil {
		if entry, ok := n.app.options.Instance.listener.(*windowInstance); ok {
			entry.detachWindow(n)
		}
	}
	if n.hwnd != 0 {
		n.app.mu.Lock()
		delete(n.app.windows, n.hwnd)
		n.app.mu.Unlock()
	}
	if n.dragWindow != 0 {
		delete(n.app.dragWindows, n.dragWindow)
	}
	if n.hwnd != 0 {
		n.titleBarInSizeMove = false
		n.contentRgnDeferred = false
		n.dragRgnDeferred = false
		n.clearTitleBarRecheckTimer()
		n.clearMoveNotifyTimer()
		if n.app.options.AppID != "" {
			_ = n.setAppID("")
		}
		procDestroyWindow.Call(n.hwnd)
		n.hwnd = 0
		n.contentWindow = 0
		n.dragWindow = 0
	}
	destroyIcons(n.icons)
	n.icons = [2]uintptr{}
	if n.bgBrush != 0 {
		procDeleteObject.Call(n.bgBrush)
		n.bgBrush = 0
	}
	n.temporary.close()
	for _, c := range n.callbacks {
		releaseCallback(c)
	}
	n.callbacks = nil
	envEntry := n.envEntry
	n.envEntry = nil
	n.app.releaseEnv(envEntry, browserPID)
	n.failInit(ErrClosed)
	if n.initState.Load() == 1 && n.options.OnClose != nil {
		onClose := n.options.OnClose
		n.app.closeWG.Add(1)
		go func() {
			defer n.app.closeWG.Done()
			n.titleBarWG.Wait()
			defer func() {
				if v := recover(); v != nil {
					n.reportError(fmt.Errorf("OnClose panic: %v", v))
				}
			}()
			onClose()
		}()
	}
}

// isClosed 查询窗口是否已关闭
// 返回: bool 是否已关闭
func (n *nativeWindow) isClosed() bool {
	return n.closed.Load()
}

// callback 注册随窗口生命周期释放的COM对象参数回调
// 入参: iid 接口标识, fn 回调函数
// 返回: uintptr 回调地址
func (n *nativeWindow) callback(iid string, fn func(uintptr, *comObject) uintptr) uintptr {
	c, p := newCallback(iid, fn)
	n.callbacks = append(n.callbacks, c)
	return p
}

// activate 恢复最小化窗口并请求前台激活
// 返回: error 请求投递错误
func (n *nativeWindow) activate() error {
	return n.enqueue(func() {
		n.hidden = false
		iconic, _, _ := procIsIconic.Call(n.hwnd)
		if iconic != 0 {
			procShowWindow.Call(n.hwnd, 9)
			procSetForegroundWindow.Call(n.hwnd)
		} else if n.shown || n.ready {
			n.show()
			procSetForegroundWindow.Call(n.hwnd)
		}
	})
}

// show 显示窗口并在首次显示时应用初始最大化配置
func (n *nativeWindow) show() {
	show := uintptr(5)
	if !n.shown && n.options.Maximized && !n.options.FixedSize {
		show = 3
	}
	n.shown = true
	procShowWindow.Call(n.hwnd, show)
	if n.contentWindow != 0 {
		if err := n.layoutTitleBarWith(true); err != nil {
			n.reportError(err)
		}
		n.publishTitleBarChange(false)
	}
}

// hide 隐藏窗口并保留首次加载前的显隐意图
// 返回: error 请求投递错误
func (n *nativeWindow) hide() error {
	return n.enqueue(func() {
		n.hidden = true
		n.titleBarInSizeMove = false
		n.contentRgnDeferred = false
		n.dragRgnDeferred = false
		n.clearTitleBarRecheckTimer()
		n.clearMoveNotifyTimer()
		procShowWindow.Call(n.hwnd, 0)
	})
}

// setAppID 设置窗口应用标识，空字符串移除窗口属性
// 入参: appID 应用标识
// 返回: error 设置错误
func (n *nativeWindow) setAppID(appID string) error {
	iid := guid("{886D8EEB-8CF2-4446-8D02-CDBA1DBDCF99}")
	var store *comObject
	hr, _, _ := procSHGetPropertyStoreForWindow.Call(n.hwnd, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&store)))
	if err := hresult(hr); err != nil {
		return err
	}
	defer release(store)
	key := struct {
		Format syscall.GUID
		ID     uint32
	}{guid("{9F4C2855-9F79-4B39-A8D0-E1D42DE1D5F3}"), 5}
	value := struct {
		Type     uint16
		Reserved [3]uint16
		Text     *uint16
		Padding  uintptr
	}{}
	if appID != "" {
		value.Type = 31
		value.Text = wide(appID)
	}
	hr = com(store, 6, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&value)))
	runtime.KeepAlive(value.Text)
	return hresult(hr)
}

// style 返回窗口样式
// 返回: uintptr 窗口样式
func (n *nativeWindow) style() uintptr {
	if n.options.FixedSize {
		return 0x00CA0000
	}
	return 0x00CF0000
}

// reportError 异步向窗口或应用报告非致命运行错误
// 入参: err 运行错误
func (n *nativeWindow) reportError(err error) {
	if err == nil {
		return
	}
	if n.options.OnError != nil {
		go func() {
			defer func() { _ = recover() }()
			n.options.OnError(err)
		}()
		return
	}
	n.app.reportError(err)
}

// enqueue 将窗口操作投递到应用STA线程，窗口已关闭时安全忽略
// 入参: fn 待执行操作
// 返回: error 投递错误
func (n *nativeWindow) enqueue(fn func()) error {
	return n.enqueueCleanup(fn, nil)
}

// enqueueCleanup 将带有取消清理的窗口操作投递到应用STA线程
// 入参: fn 待执行操作, discard 取消清理操作
// 返回: error 投递错误
func (n *nativeWindow) enqueueCleanup(fn, discard func()) error {
	if n.isClosed() {
		return ErrClosed
	}
	return n.app.enqueueCleanup(func() {
		if n.isClosed() {
			if discard != nil {
				discard()
			}
			return
		}
		fn()
	}, discard)
}

// invoke 等待窗口操作在STA线程执行完成或因关闭返回ErrClosed
// 入参: fn 待执行操作
// 返回: error 执行错误
func (n *nativeWindow) invoke(fn func() error) error {
	result := acquireInvokeChan()
	if err := n.enqueueCleanup(func() { result <- fn() }, func() { result <- ErrClosed }); err != nil {
		releaseInvokeChan(result)
		return err
	}
	err := <-result
	releaseInvokeChan(result)
	return err
}

// close 异步请求关闭窗口
// 返回: error 请求错误
func (n *nativeWindow) close() error {
	return n.enqueue(func() { procPostMessageW.Call(n.hwnd, 0x10, 0, 0) })
}

// postWebMessage 在STA线程向WebView投递已编码的UTF16 JSON消息
// 入参: msg 以零结尾的UTF16消息切片
// 返回: error COM调用错误
func (n *nativeWindow) postWebMessage(msg []uint16) error {
	hr := com1(n.webview, 32, uintptr(unsafe.Pointer(&msg[0])))
	runtime.KeepAlive(msg)
	return hresult(hr)
}

// enqueueReply 将已编码的RPC响应压入窗口微批合包队列（小回复写入连续环形字节Arena）并按需唤醒后台预编码循环
// 入参: generation 页面代际, jb 池化JSON编码缓冲, raw 已编码JSON字节, cancelQueue 失败待取消调用队列, cancelID 失败待取消调用标识
func (n *nativeWindow) enqueueReply(generation uint64, jb *jsonBuffer, raw []byte, cancelQueue *callQueue, cancelID string) {
	if n.closed.Load() {
		releaseJSONBuffer(jb)
		if cancelQueue != nil {
			cancelQueue.remove(cancelID)
		}
		return
	}
	needWake, ok := n.replies.pushBytes(generation, jb, raw, cancelQueue, cancelID)
	if !ok {
		if cancelQueue != nil {
			cancelQueue.remove(cancelID)
		}
		return
	}
	if needWake {
		if err := n.replyFlusher.wake(n.flushReplies); err != nil {
			n.replies.clearScheduled()
			if errors.Is(err, ErrClosed) {
				n.replies.close()
			}
		}
	}
}

// flushReplies 在后台Goroutine微批合并并发RPC响应、预编码UTF16并串行投递STA，以单在途回执大幅降低COM IPC次数
// 入参: notify 入队唤醒通道, posted STA投递完成回执通道, stop 窗口关闭停止通道
func (n *nativeWindow) flushReplies(notify, posted, stop chan struct{}) {
	type replyAck struct {
		queue *callQueue
		id    string
	}
	cancelAcks := func(acks []replyAck) {
		for _, ack := range acks {
			ack.queue.remove(ack.id)
		}
	}
	signalPosted := func() {
		select {
		case posted <- struct{}{}:
		default:
		}
	}
	var batch []replyItem
	for {
		select {
		case <-stop:
			return
		case <-notify:
		}
		for {
			if n.closed.Load() {
				return
			}
			var generation uint64
			batch, generation = n.replies.drainBatch(batch)
			if len(batch) == 0 {
				break
			}
			var acks []replyAck
			for i := range batch {
				if batch[i].cancelQueue != nil {
					acks = append(acks, replyAck{queue: batch[i].cancelQueue, id: batch[i].cancelID})
				}
			}
			jb, raw := buildReplyBatchBuffer(batch)
			msgBuf := acquireWideBytes(raw)
			releaseJSONBuffer(jb)
			n.replies.releaseBatch(batch, false)
			if err := n.enqueueCleanup(func() {
				defer releaseWideBuffer(msgBuf)
				defer signalPosted()
				if !n.closed.Load() && n.webview != nil && generation == n.generation {
					if n.postWebMessage(msgBuf.data) != nil {
						cancelAcks(acks)
					}
				} else {
					cancelAcks(acks)
				}
			}, func() {
				releaseWideBuffer(msgBuf)
				cancelAcks(acks)
				signalPosted()
			}); err != nil {
				releaseWideBuffer(msgBuf)
				cancelAcks(acks)
				if errors.Is(err, ErrClosed) {
					return
				}
				continue
			}
			select {
			case <-posted:
			case <-stop:
				return
			}
		}
	}
}

// postEnvelopeAsync 在后台完成JSON编码，reply类型接入微批合包，其余控制信封直接转UTF16投递至STA发送
// 入参: generation 页面代际, reply 待发送信封, cancelQueue 失败待取消调用队列, cancelID 失败待取消调用标识
func (n *nativeWindow) postEnvelopeAsync(generation uint64, reply envelope, cancelQueue *callQueue, cancelID string) {
	buf, raw, _ := marshalReplyBuffer(reply)
	if reply.Type == "reply" {
		n.enqueueReply(generation, buf, raw, cancelQueue, cancelID)
		return
	}
	msgBuf := acquireWideBytes(raw)
	releaseJSONBuffer(buf)
	err := n.enqueueCleanup(func() {
		defer releaseWideBuffer(msgBuf)
		if !n.closed.Load() && n.webview != nil && generation == n.generation {
			if n.postWebMessage(msgBuf.data) != nil && cancelQueue != nil {
				cancelQueue.remove(cancelID)
			}
		} else if cancelQueue != nil {
			cancelQueue.remove(cancelID)
		}
	}, func() {
		releaseWideBuffer(msgBuf)
		if cancelQueue != nil {
			cancelQueue.remove(cancelID)
		}
	})
	if err != nil {
		releaseWideBuffer(msgBuf)
		if cancelQueue != nil {
			cancelQueue.remove(cancelID)
		}
	}
}

// runWebMessageCall 在工作Goroutine执行业务调用并将编码结果接入微批合包队列投递STA
// 入参: calls 页面调用队列, call 待执行调用, generation 页面代际, id 调用标识
func (n *nativeWindow) runWebMessageCall(calls *callQueue, call *pendingCall, generation uint64, id string) {
	reply := calls.run(call, n.options.Bindings, nil, 0)
	var cancelQueue *callQueue
	buf, raw, ok := marshalReplyBuffer(reply)
	if reply.NeedAck {
		if !ok {
			calls.finish(call)
		} else {
			cancelQueue = calls
		}
	}
	n.enqueueReply(generation, buf, raw, cancelQueue, id)
}

// handleWebMessage 在后台工作Goroutine执行JSON反序列化、凭据校验与命令路由
// 入参: item 原始页面消息项
func (n *nativeWindow) handleWebMessage(item webMessageItem) {
	var received struct {
		envelope
		Token string `json:"token"`
	}
	unmarshalErr := json.Unmarshal(item.buf.data, &received)
	releaseUTF8Buffer(item.buf)
	if unmarshalErr != nil || subtle.ConstantTimeCompare([]byte(received.Token), []byte(n.bridgeToken)) != 1 {
		return
	}
	if n.closed.Load() {
		return
	}
	n.markResponsiveAsync()
	calls := item.calls
	if calls == nil {
		return
	}
	message := received.envelope
	switch message.Type {
	case "notify":
		if n.options.OnNotify != nil && message.Name != "" {
			calls.enqueueNotify(message.Name, message.Args, n.options.OnNotify, n.reportError)
		}
	case "cancel":
		calls.remove(message.ID)
	case "accept":
		calls.accept(message.ID)
	case "call":
		call, err := calls.add(message)
		if err != nil {
			n.postEnvelopeAsync(item.generation, envelope{ID: message.ID, Type: "reply", Error: err.Error()}, nil, "")
			return
		}
		if message.Binary {
			n.postEnvelopeAsync(item.generation, envelope{ID: message.ID, Type: "upload"}, calls, message.ID)
			return
		}
		globalCallWorkers.submit(callWork{
			run:        n.runWebMessageCall,
			calls:      calls,
			call:       call,
			generation: item.generation,
			id:         message.ID,
		})
	}
}

// postEventWide 在STA线程仅执行轻量的PostWebMessageAsJson投递并归还预编码UTF16缓冲
// 入参: msgBuf 后台预编码的池化UTF16缓冲, generation 所属页面代际
func (n *nativeWindow) postEventWide(msgBuf *wideBuffer, generation uint64) {
	defer releaseWideBuffer(msgBuf)
	if n.closed.Load() || n.webview == nil || !n.ready || generation != n.generation {
		return
	}
	if err := n.postWebMessage(msgBuf.data); err != nil {
		n.reportError(err)
	}
}

// flushEvents 在后台Goroutine合并事件批、预编码UTF16并串行投递STA，以单在途回执实现高频自动合批
// 入参: notify 入队唤醒通道, posted STA投递完成回执通道, stop 窗口关闭停止通道
func (n *nativeWindow) flushEvents(notify, posted, stop chan struct{}) {
	signalPosted := func() {
		select {
		case posted <- struct{}{}:
		default:
		}
	}
	for {
		select {
		case <-stop:
			return
		case <-notify:
		}
		for {
			if n.closed.Load() {
				return
			}
			batch, generation := n.events.drainBatchGen()
			if len(batch) == 0 {
				break
			}
			msgBuf := encodeEventBatchWide(batch)
			n.events.recycleBatch(batch)
			if err := n.enqueueCleanup(func() {
				n.postEventWide(msgBuf, generation)
				signalPosted()
			}, func() {
				releaseWideBuffer(msgBuf)
				signalPosted()
			}); err != nil {
				releaseWideBuffer(msgBuf)
				if errors.Is(err, ErrClosed) {
					return
				}
				n.reportError(err)
				continue
			}
			select {
			case <-posted:
			case <-stop:
				return
			}
		}
	}
}

// wakeEvents 唤醒后台事件批预编码Goroutine
// 返回: error 窗口关闭错误
func (n *nativeWindow) wakeEvents() error {
	return n.eventFlusher.wake(n.flushEvents)
}

// emit 非阻塞将已编码事件入队并合并唤醒后台事件编码循环
// 入参: raw 已编码事件项字节
// 返回: error 关闭错误
func (n *nativeWindow) emit(raw []byte) error {
	if n.isClosed() {
		return ErrClosed
	}
	needWake, err := n.events.push(raw)
	if needWake {
		if wakeErr := n.wakeEvents(); wakeErr != nil {
			n.events.clearScheduled()
			if errors.Is(wakeErr, ErrClosed) {
				return ErrClosed
			}
			if err == nil {
				return wakeErr
			}
		}
	}
	return err
}

// emitContext 带上下文将已编码事件入队并合并唤醒后台事件编码循环
// 入参: ctx 调用上下文, raw 已编码事件项字节
// 返回: error 上下文取消或关闭错误
func (n *nativeWindow) emitContext(ctx context.Context, raw []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return n.emit(raw)
}

// setTitle 设置原生标题
// 入参: title 窗口标题
// 返回: error 设置错误
func (n *nativeWindow) setTitle(title string) error {
	if n.isClosed() {
		return ErrClosed
	}
	titleUTF16 := wideSlice(title)
	return n.invoke(func() error {
		r, _, e := procSetWindowTextW.Call(n.hwnd, uintptr(unsafe.Pointer(&titleUTF16[0])))
		runtime.KeepAlive(titleUTF16)
		if r == 0 {
			return e
		}
		return nil
	})
}

// setSize 调整窗口客户区
// 入参: w 客户区宽度, h 客户区高度
// 返回: error 调整错误
func (n *nativeWindow) setSize(w, h int) error {
	return n.invoke(func() error {
		return n.setClientSize(w, h)
	})
}

// queryDPI 按Win10+、Win8.1显示器接口、旧版GDI与96DPI逐级降级查询窗口DPI
// 入参: monitor 已知显示器句柄，为0时自动从窗口解析
// 返回: uint32 窗口DPI
func (n *nativeWindow) queryDPI(monitor uintptr) uint32 {
	var getForWindow func() uint32
	if n.hwnd != 0 && procGetDpiForWindow.Find() == nil {
		getForWindow = func() uint32 {
			dpi, _, _ := procGetDpiForWindow.Call(n.hwnd)
			return uint32(dpi)
		}
	}
	var getForMonitor func() uint32
	if procGetDpiForMonitor.Find() == nil {
		getForMonitor = func() uint32 {
			m := monitor
			if m == 0 && n.hwnd != 0 {
				m, _, _ = procMonitorFromWindow.Call(n.hwnd, 2)
			}
			if m == 0 {
				return 0
			}
			var dpiX, dpiY uint32
			hr, _, _ := procGetDpiForMonitor.Call(m, mdtEffectiveDPI, uintptr(unsafe.Pointer(&dpiX)), uintptr(unsafe.Pointer(&dpiY)))
			if hr != 0 {
				return 0
			}
			return dpiX
		}
	}
	var fallback uint32
	if n.app != nil {
		fallback = n.app.dpi
	}
	return resolveWindowDPI(getForWindow, getForMonitor, func() uint32 { return queryDeviceCapsDPI(n.hwnd) }, fallback)
}

// initializeDPI 按实际窗口所在显示器校正初始客户区，缺失新版DPI接口时逐级降级不中止建窗
// 返回: error 初始化错误
func (n *nativeWindow) initializeDPI() error {
	var monitor uintptr
	if n.options.Center {
		monitor, _, _ = procMonitorFromWindow.Call(n.hwnd, 2)
		if monitor == 0 {
			return errors.New("cannot determine window monitor")
		}
	}
	n.dpi = n.queryDPI(monitor)
	if err := n.setClientSize(n.options.Width, n.options.Height); err != nil {
		return err
	}
	if n.options.Center {
		return n.center(monitor)
	}
	return nil
}

// center 按指定显示器工作区限制可调整窗口的初始尺寸并将可见边框居中
// 入参: monitor 显示器句柄
// 返回: error 定位错误
func (n *nativeWindow) center(monitor uintptr) error {
	info := monitorInfo{Size: uint32(unsafe.Sizeof(monitorInfo{}))}
	ok, _, err := procGetMonitorInfoW.Call(monitor, uintptr(unsafe.Pointer(&info)))
	if ok == 0 {
		return err
	}
	var bounds rect
	ok, _, err = procGetWindowRect.Call(n.hwnd, uintptr(unsafe.Pointer(&bounds)))
	if ok == 0 {
		return err
	}
	var frame rect
	hr, _, _ := procDwmGetWindowAttribute.Call(n.hwnd, 9, uintptr(unsafe.Pointer(&frame)), unsafe.Sizeof(frame))
	if hresult(hr) != nil || frame.Right <= frame.Left || frame.Bottom <= frame.Top {
		frame = bounds
	}
	border := rect{Left: frame.Left - bounds.Left, Top: frame.Top - bounds.Top, Right: bounds.Right - frame.Right, Bottom: bounds.Bottom - frame.Bottom}
	if !n.options.FixedSize {
		bounds.Right = bounds.Left + min(bounds.Right-bounds.Left, info.Work.Right-info.Work.Left)
		bounds.Bottom = bounds.Top + min(bounds.Bottom-bounds.Top, info.Work.Bottom-info.Work.Top)
	}
	frame = rect{Right: bounds.Right - bounds.Left - border.Left - border.Right, Bottom: bounds.Bottom - bounds.Top - border.Top - border.Bottom}
	position := centerPosition(frame, info.Work)
	position.X -= border.Left
	position.Y -= border.Top
	ok, _, err = procSetWindowPos.Call(n.hwnd, 0, uintptr(position.X), uintptr(position.Y), uintptr(bounds.Right-bounds.Left), uintptr(bounds.Bottom-bounds.Top), 0x14)
	if ok == 0 {
		return err
	}
	return nil
}

// setClientSize 在STA线程应用逻辑客户区尺寸及约束
// 入参: w 客户区宽度, h 客户区高度
// 返回: error 调整错误
func (n *nativeWindow) setClientSize(w, h int) error {
	width, height := clampWindowSize(n.options, w, h)
	r := rect{Right: n.pixels(width), Bottom: n.pixels(height)}
	if err := n.adjustRect(&r); err != nil {
		return err
	}
	previousWidth, previousHeight := n.options.Width, n.options.Height
	n.options.Width, n.options.Height = width, height
	ok, _, e := procSetWindowPos.Call(n.hwnd, 0, 0, 0, uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top), 0x16)
	if ok == 0 {
		n.options.Width, n.options.Height = previousWidth, previousHeight
		return e
	}
	return nil
}

// syncDPI 从系统核准窗口当前所在显示器DPI并在变化时同步窗口图标
// 返回: bool DPI是否发生变化
func (n *nativeWindow) syncDPI() bool {
	if n.hwnd == 0 {
		return false
	}
	dpi := n.queryDPI(0)
	if dpi == 0 || dpi == n.dpi {
		return false
	}
	n.dpi = dpi
	if err := n.updateIcons(); err != nil {
		n.reportError(err)
	}
	return true
}

// clearMoveNotifyTimer 停止并清除WM_MOVE节流合并定时器及待通知标记
func (n *nativeWindow) clearMoveNotifyTimer() {
	n.moveNotifyPending = false
	if !n.moveNotifyTimerArmed {
		return
	}
	n.moveNotifyTimerArmed = false
	if n.hwnd != 0 {
		procKillTimer.Call(n.hwnd, moveNotifyTimerID)
	}
}

// flushMoveNotify 立即执行合并后的NotifyParentWindowPositionChanged并清除节流状态
func (n *nativeWindow) flushMoveNotify() {
	n.clearMoveNotifyTimer()
	if n.controller == nil || n.closed.Load() {
		return
	}
	com0(n.controller, 23)
	n.lastMoveNotify = time.Now()
}

// scheduleMoveNotify 合并并按帧节流WM_MOVE触发的WebView2父窗口位置变更通知，拖拽期间以16ms上限合批
func (n *nativeWindow) scheduleMoveNotify() {
	if n.controller == nil || n.hwnd == 0 {
		return
	}
	if !n.titleBarInSizeMove && !n.moveNotifyTimerArmed && (n.lastMoveNotify.IsZero() || time.Since(n.lastMoveNotify) >= moveNotifyInterval) {
		if n.moveNotifyPending {
			return
		}
		n.moveNotifyPending = true
		if ok, _, _ := procPostMessageW.Call(n.hwnd, moveNotifyMsg, 0, 0); ok == 0 {
			n.flushMoveNotify()
		}
		return
	}
	n.moveNotifyPending = true
	if n.moveNotifyTimerArmed {
		return
	}
	if id, _, _ := procSetTimer.Call(n.hwnd, moveNotifyTimerID, uintptr(moveNotifyInterval/time.Millisecond), 0); id != 0 {
		n.moveNotifyTimerArmed = true
		return
	}
	n.flushMoveNotify()
}

// syncControllerBounds 按当前宿主客户区同步WebView2视口尺寸并通知父窗口位置变更
func (n *nativeWindow) syncControllerBounds() {
	if n.controller == nil || n.hwnd == 0 {
		return
	}
	iconic, _, _ := procIsIconic.Call(n.hwnd)
	if iconic != 0 {
		return
	}
	var r rect
	hwnd := n.hwnd
	if n.contentWindow != 0 {
		hwnd = n.contentWindow
	}
	procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	com1(n.controller, 6, uintptr(unsafe.Pointer(&r)))
	n.flushMoveNotify()
}

// sizeChangeNeedsRecheck 判断WM_SIZE状态码是否涉及最大化或还原切换而需复测标题栏
// 入参: sizeType WM_SIZE的wParam状态码
// 返回: bool 是否需要触发标题栏复测
func (n *nativeWindow) sizeChangeNeedsRecheck(sizeType uintptr) bool {
	if sizeType == 1 {
		return false
	}
	if sizeType == 2 {
		return true
	}
	return sizeType == 0 && (n.lastZoomed || n.appliedZoomed)
}

// resizeForSize 按WM_SIZE状态码区分普通缩放与最大化还原切换并更新WebView客户区
// 入参: sizeType WM_SIZE的wParam状态码
func (n *nativeWindow) resizeForSize(sizeType uintptr) {
	n.resizeWith(n.sizeChangeNeedsRecheck(sizeType))
}

// resize 更新WebView客户区并调度普通标题栏布局通知
func (n *nativeWindow) resize() {
	n.resizeWith(false)
}

// resizeWith 更新WebView客户区并按需标记异步标题栏复测
// 入参: recheck 后续异步通知是否强制复测系统标题栏几何
func (n *nativeWindow) resizeWith(recheck bool) {
	if n.contentWindow != 0 {
		if err := n.layoutTitleBar(); err != nil {
			n.reportError(err)
		}
	} else if n.controller != nil {
		iconic, _, _ := procIsIconic.Call(n.hwnd)
		if iconic == 0 {
			var r rect
			procGetClientRect.Call(n.hwnd, uintptr(unsafe.Pointer(&r)))
			com1(n.controller, 6, uintptr(unsafe.Pointer(&r)))
		}
	}
	n.scheduleTitleBarChangeWith(recheck)
}

// initializeSettings 配置WebView2桌面应用设置，关闭浏览器状态条、滑动导航、标题栏缩放及非调试态开发与菜单入口
// 返回: error WebView2设置错误
func (n *nativeWindow) initializeSettings() error {
	var settings *comObject
	if err := hresult(com1(n.webview, 3, uintptr(unsafe.Pointer(&settings)))); err != nil {
		return err
	}
	defer release(settings)
	if err := hresult(com1(settings, 10, 0)); err != nil {
		return err
	}
	devTools := uintptr(0)
	if n.options.DevTools {
		devTools = 1
	}
	if err := hresult(com1(settings, 12, devTools)); err != nil {
		return err
	}
	iid3 := guid("{FDB5AB74-AF33-4854-84F0-0A631DEB5EBA}")
	var settings3 *comObject
	if hresult(com2(settings, 0, uintptr(unsafe.Pointer(&iid3)), uintptr(unsafe.Pointer(&settings3)))) == nil {
		com1(settings3, 24, devTools)
		release(settings3)
	}
	iid4 := guid("{CB56846C-4168-4D53-B04F-03B6D6796FF2}")
	var settings4 *comObject
	if hresult(com2(settings, 0, uintptr(unsafe.Pointer(&iid4)), uintptr(unsafe.Pointer(&settings4)))) == nil {
		com1(settings4, 26, 0)
		com1(settings4, 28, 0)
		release(settings4)
	}
	iid6 := guid("{11CB3ACD-9BC8-43B8-83BF-F40753714F87}")
	var settings6 *comObject
	if hresult(com2(settings, 0, uintptr(unsafe.Pointer(&iid6)), uintptr(unsafe.Pointer(&settings6)))) == nil {
		com1(settings6, 32, 0)
		release(settings6)
	}
	if err := n.initializeTitleBarZoom(settings); err != nil {
		return err
	}
	if !n.options.DevTools {
		return n.initializeContextMenu(settings)
	}
	return nil
}

// initializeContextMenu 注册桌面右键菜单过滤器，运行时不支持扩展接口时回退禁用默认菜单
// 入参: settings 当前WebView2设置接口
// 返回: error 接口设置错误
func (n *nativeWindow) initializeContextMenu(settings *comObject) error {
	iid := guid("{0BE78E56-C193-4051-B943-23B460C08BDB}")
	var view11 *comObject
	if hresult(com2(n.webview, 0, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&view11)))) != nil {
		return hresult(com1(settings, 14, 0))
	}
	handler := n.callback("{04D3FE1D-AB87-42FB-A898-DA241D35B63C}", func(_ uintptr, args *comObject) uintptr {
		if n.closed.Load() || n.webview == nil || args == nil {
			return 0
		}
		n.markResponsive()
		n.filterContextMenu(args)
		return 0
	})
	var token int64
	if hresult(com2(view11, 100, handler, uintptr(unsafe.Pointer(&token)))) != nil {
		release(view11)
		return hresult(com1(settings, 14, 0))
	}
	n.contextMenuView = view11
	n.contextMenuToken = token
	return nil
}

// filterContextMenu 按桌面应用策略过滤WebView2右键菜单，非编辑与非选区直接拦截，编辑区仅留纯文本操作项
// 入参: args 右键菜单事件参数接口
func (n *nativeWindow) filterContextMenu(args *comObject) {
	var target *comObject
	if hresult(com1(args, 4, uintptr(unsafe.Pointer(&target)))) != nil {
		com1(args, 8, 1)
		return
	}
	defer release(target)
	var kind, editable, hasSelection int32
	com1(target, 3, uintptr(unsafe.Pointer(&kind)))
	com1(target, 4, uintptr(unsafe.Pointer(&editable)))
	com1(target, 14, uintptr(unsafe.Pointer(&hasSelection)))
	isEditable := editable != 0
	isSelection := hasSelection != 0 || kind == 2
	if !isEditable && !isSelection {
		com1(args, 8, 1)
		return
	}
	var items *comObject
	if hresult(com1(args, 3, uintptr(unsafe.Pointer(&items)))) != nil {
		com1(args, 8, 1)
		return
	}
	defer release(items)
	var count uint32
	if hresult(com1(items, 3, uintptr(unsafe.Pointer(&count)))) != nil || count == 0 {
		com1(args, 8, 1)
		return
	}
	entries := make([]contextMenuEntry, count)
	for i := uint32(0); i < count; i++ {
		var item *comObject
		if hresult(com2(items, 4, uintptr(i), uintptr(unsafe.Pointer(&item)))) != nil {
			continue
		}
		var itemKind int32
		if hresult(com1(item, 8, uintptr(unsafe.Pointer(&itemKind)))) == nil && itemKind == 3 {
			entries[i].separator = true
		} else if name, err := comString(item, 3); err == nil {
			entries[i].keep = allowWindowsContextMenuItem(name, isEditable)
		}
		release(item)
	}
	keep, commands := contextMenuRetention(entries)
	if commands == 0 {
		com1(args, 8, 1)
		return
	}
	for i := int(count) - 1; i >= 0; i-- {
		if !keep[i] {
			com1(items, 5, uintptr(i))
		}
	}
}

// setup 注册资源与桥接并保存事件令牌，等待注入完成后交付句柄并开始导航
// 入参: createCtx 窗口创建上下文
// 返回: error 初始化错误
func (n *nativeWindow) setup(createCtx context.Context) error {
	if err := n.initializeSettings(); err != nil {
		return err
	}
	if err := n.initializeWindowMaterial(); err != nil {
		return err
	}
	n.resize()
	if err := hresult(com(n.controller, 4, 1)); err != nil {
		return err
	}
	register := func(addIndex, removeIndex int, handler uintptr) error {
		var token int64
		if err := hresult(com(n.webview, addIndex, handler, uintptr(unsafe.Pointer(&token)))); err != nil {
			return err
		}
		n.eventTokens = append(n.eventTokens, eventToken{removeIndex: removeIndex, token: token})
		return nil
	}
	nav := n.callback("{9ADBE429-F36D-432B-9DDC-F8881FBD76E3}", func(_ uintptr, args *comObject) uintptr {
		if n.closed.Load() || n.webview == nil || args == nil {
			return 0
		}
		n.markResponsive()
		uri, err := comString(args, 3)
		if err != nil || !localURL(uri) {
			com(args, 8, 1)
			if err == nil && externalURL(uri) {
				n.external(uri)
			}
		}
		return 0
	})
	if err := register(7, 8, nav); err != nil {
		return err
	}
	contentLoading := n.callback("{364471E7-F2BE-4910-BDBA-D72077D51C4B}", func(_ uintptr, args *comObject) uintptr {
		if n.closed.Load() || n.webview == nil || args == nil {
			return 0
		}
		n.generation++
		if n.pageCancel != nil {
			n.pageCancel()
		}
		n.pageCtx, n.pageCancel = context.WithCancel(n.ctx)
		n.calls = newCallQueue(n.pageCtx)
		n.ready = false
		n.events.setReady(false)
		n.markResponsive()
		n.contentCommitted = true
		return 0
	})
	if err := register(9, 10, contentLoading); err != nil {
		return err
	}
	processFailed := n.callback("{79E0AEA4-990B-42D9-AA1D-0FCC2E5BC7F1}", func(_ uintptr, args *comObject) uintptr {
		if n.closed.Load() || n.webview == nil || args == nil {
			return 0
		}
		var kind int32
		if hresult(com(args, 3, uintptr(unsafe.Pointer(&kind)))) != nil {
			kind = -1
		}
		err := fmt.Errorf("webview process failed: kind=%d", kind)
		switch kind {
		case 0, 1:
			n.handleProcessFailed(err)
		case 2:
			n.reportError(err)
			n.unresponsive.Store(true)
			if n.closeRequested {
				n.closeRequested = false
				n.destroy()
			}
		default:
			n.reportError(err)
		}
		return 0
	})
	if err := register(25, 26, processFailed); err != nil {
		return err
	}
	popup := n.callback("{D4C185FE-C81C-4989-97AF-2D3FA7AB5651}", func(_ uintptr, args *comObject) uintptr {
		if n.closed.Load() || n.webview == nil || args == nil {
			return 0
		}
		n.markResponsive()
		com(args, 6, 1)
		uri, err := comString(args, 3)
		if err == nil && externalURL(uri) && !localURL(uri) {
			n.external(uri)
		}
		return 0
	})
	if err := register(44, 45, popup); err != nil {
		return err
	}
	titleChanged := n.callback("{F5F2B923-953E-4042-9F95-F3A118E1AFD4}", func(_ uintptr, _ *comObject) uintptr {
		if !n.closed.Load() && n.webview != nil {
			n.markResponsive()
		}
		return 0
	})
	if err := register(46, 47, titleChanged); err != nil {
		return err
	}
	msg := n.callback("{57213F19-00E6-49FA-8E07-898EA01ECBD2}", func(_ uintptr, args *comObject) uintptr {
		if n.closed.Load() || n.webview == nil || args == nil {
			return 0
		}
		okOrigin, err := comLocalURL(args, 3)
		if err != nil || !okOrigin {
			return 0
		}
		utf8Buf, rawBytes, err := comUTF8Buffer(args, 4)
		if err != nil {
			return 0
		}
		if n.options.OnDrop != nil && isJSONDropMessage(rawBytes) {
			var dropMsg struct {
				Type  string `json:"type"`
				Token string `json:"token"`
			}
			if json.Unmarshal(rawBytes, &dropMsg) == nil && dropMsg.Type == "drop" {
				releaseUTF8Buffer(utf8Buf)
				if subtle.ConstantTimeCompare([]byte(dropMsg.Token), []byte(n.bridgeToken)) == 1 {
					n.markResponsive()
					n.fileDrop(args)
				}
				return 0
			}
		}
		calls := n.calls
		if calls == nil {
			releaseUTF8Buffer(utf8Buf)
			return 0
		}
		n.webMessages.push(webMessageItem{buf: utf8Buf, generation: n.generation, calls: calls}, n.handleWebMessage)
		return 0
	})
	if err := register(34, 35, msg); err != nil {
		return err
	}
	resource := n.callback("{AB00B74C-15F1-4646-80E8-E76341D25D71}", func(_ uintptr, args *comObject) uintptr {
		if n.closed.Load() || n.webview == nil || args == nil {
			return 0
		}
		n.markResponsive()
		n.resource(args)
		return 0
	})
	if err := register(55, 56, resource); err != nil {
		return err
	}
	if err := hresult(com(n.webview, 57, uintptr(unsafe.Pointer(wide("http://*"))), 0)); err != nil {
		return err
	}
	if err := hresult(com(n.webview, 57, uintptr(unsafe.Pointer(wide("https://*"))), 0)); err != nil {
		return err
	}
	navCompleted2IID := guid("{FDF8B738-EE1E-4DB2-A329-8D7D7B74D792}")
	loaded := n.callback("{D33A35BF-1C49-4F98-93AB-006E0533FE1C}", func(_ uintptr, args *comObject) uintptr {
		if n.closed.Load() || n.webview == nil || args == nil {
			return 0
		}
		n.markResponsive()
		if n.ctx.Err() != nil {
			n.destroy()
			return 0
		}
		var success int32
		com(args, 3, uintptr(unsafe.Pointer(&success)))
		if success == 0 {
			var status int32
			hasStatus := hresult(com(args, 4, uintptr(unsafe.Pointer(&status)))) == nil
			if hasStatus && status == 9 && (n.closeRequested || n.app.quitting) {
				return 0
			}
			if hasStatus && status == 14 {
				if !n.contentCommitted {
					if !n.initialLoaded && !n.closeRequested && !n.app.quitting {
						n.reportError(errors.New("navigation canceled"))
						n.destroy()
					}
					return 0
				}
			} else {
				var httpStatus int32
				var args2 *comObject
				if hresult(com(args, 0, uintptr(unsafe.Pointer(&navCompleted2IID)), uintptr(unsafe.Pointer(&args2)))) == nil && args2 != nil {
					_ = hresult(com(args2, 6, uintptr(unsafe.Pointer(&httpStatus))))
					release(args2)
				}
				if httpStatus <= 0 {
					n.contentCommitted = false
					if !n.initialLoaded {
						n.reportError(errors.New("navigation failed"))
						n.destroy()
					}
					return 0
				}
			}
		}
		n.initialLoaded = true
		n.contentCommitted = false
		if !n.ready {
			n.ready = true
			if n.events.markReady(n.generation) {
				_ = n.wakeEvents()
			}
		}
		if !n.shown && !n.hidden {
			n.show()
		}
		return 0
	})
	if err := register(15, 16, loaded); err != nil {
		return err
	}
	closed := n.callback("{5C19E9E0-092F-486B-AFFA-CA8231913039}", func(_ uintptr, _ *comObject) uintptr {
		if !n.closed.Load() {
			n.destroy()
		}
		return 0
	})
	if err := register(59, 60, closed); err != nil {
		return err
	}
	completedObj, completed := newScalarCallback("{B99369F3-9B11-47B5-BC6F-8E7895FCEA17}", func(hr, _ uintptr) uintptr {
		if n.closed.Load() {
			return 0
		}
		if err := hresult(hr); err != nil {
			n.failInit(err)
			n.destroy()
			return 0
		}
		if err := createCtx.Err(); err != nil {
			n.failInit(err)
			n.destroy()
			return 0
		}
		if n.app.quitting || n.ctx.Err() != nil {
			n.failInit(ErrClosed)
			n.destroy()
			return 0
		}
		if err := hresult(com(n.webview, 5, uintptr(unsafe.Pointer(wide(resourceURL(n.options.EntryPath)))))); err != nil {
			n.failInit(err)
			n.destroy()
			return 0
		}
		if !n.deliverInit() {
			n.destroy()
		}
		return 0
	})
	defer releaseCallback(completedObj)
	script := buildWindowsBridgeScript(n.bridgeToken, n.options.OnDrop != nil)
	return hresult(com(n.webview, 27, uintptr(unsafe.Pointer(wide(script))), completed))
}

// external 异步打开外部地址并通知宿主错误
// 入参: raw 外部地址
func (n *nativeWindow) external(raw string) {
	go func() {
		if err := OpenURL(raw); err != nil {
			n.reportError(err)
		}
	}()
}

// pixels 将逻辑像素换算为当前显示器物理像素
// 入参: value 逻辑像素
// 返回: int32 物理像素
func (n *nativeWindow) pixels(value int) int32 {
	return int32((int64(value)*int64(n.dpi) + 48) / 96)
}

// clearCloseProbeTimer 停止并清除无响应心跳探测定时器
func (n *nativeWindow) clearCloseProbeTimer() {
	if n.closeProbeTimer != nil {
		n.closeProbeTimer.Stop()
		n.closeProbeTimer = nil
	}
}

// markResponsive 复位无响应标记，若正在关闭探测则立即恢复正常关闭流程
func (n *nativeWindow) markResponsive() {
	n.unresponsive.Store(false)
	if n.closeProbing.Load() {
		n.finishCloseProbe(true)
	}
}

// markResponsiveAsync 在后台Goroutine完成bridgeToken鉴权后按需投递至STA线程复位无响应标记
func (n *nativeWindow) markResponsiveAsync() {
	if !n.unresponsive.Load() && !n.closeProbing.Load() {
		return
	}
	if n.app == nil {
		n.unresponsive.Store(false)
		return
	}
	_ = n.enqueue(func() {
		n.markResponsive()
	})
}

// handleProcessFailed 报告进程异常终止，在销毁窗口前先同步完成OnProcessFailed回调且避免主线程重入死锁
// 入参: err 进程异常错误
func (n *nativeWindow) handleProcessFailed(err error) {
	if n.closed.Load() || n.processFailing {
		return
	}
	n.processFailing = true
	n.clearCloseProbeTimer()
	n.closeProbing.Store(false)
	n.closeRequested = false
	if n.pageCancel != nil {
		n.pageCancel()
	}
	n.reportError(err)
	onProcessFailed := n.options.OnProcessFailed
	if onProcessFailed == nil {
		n.failInit(err)
		n.destroy()
		return
	}
	n.app.closeWG.Add(1)
	go func() {
		defer n.app.closeWG.Done()
		func() {
			defer func() {
				if v := recover(); v != nil {
					n.reportError(fmt.Errorf("OnProcessFailed panic: %v", v))
				}
			}()
			onProcessFailed(err)
		}()
		_ = n.enqueue(func() {
			n.failInit(err)
			n.destroy()
		})
	}()
}

// finishCloseProbe 结束无响应心跳探测，确认恢复响应时继续正常关闭校验，否则直接销毁窗口
// 入参: responsive 是否确认恢复响应
func (n *nativeWindow) finishCloseProbe(responsive bool) {
	if !n.closeProbing.Load() {
		return
	}
	n.closeProbing.Store(false)
	n.clearCloseProbeTimer()
	if n.closed.Load() {
		return
	}
	if !responsive || n.processFailing || n.webview == nil && n.probeResponsive == nil {
		n.destroy()
		return
	}
	n.unresponsive.Store(false)
	n.runClosingCheck()
}

// startCloseProbe 在曾触发无响应时发起限时脚本心跳探测，避免粘滞状态误跳过OnClosing
func (n *nativeWindow) startCloseProbe() {
	n.closeProbing.Store(true)
	n.clearCloseProbeTimer()
	timeout := n.probeTimeout
	if timeout <= 0 {
		timeout = closeProbeTimeout
	}
	var timer *time.Timer
	timer = time.AfterFunc(timeout, func() {
		_ = n.enqueue(func() {
			if n.closeProbeTimer == timer {
				n.finishCloseProbe(false)
			}
		})
	})
	n.closeProbeTimer = timer
	if n.probeResponsive != nil {
		if err := n.probeResponsive(func(ok bool) {
			_ = n.enqueue(func() {
				if n.closeProbeTimer == timer {
					n.finishCloseProbe(ok)
				}
			})
		}); err != nil {
			n.finishCloseProbe(false)
		}
		return
	}
	cb, callback := newScalarCallback("{49511172-CC67-4BCA-9923-137112F4C4CC}", func(hr, _ uintptr) uintptr {
		if n.closeProbeTimer == timer {
			n.finishCloseProbe(hresult(hr) == nil)
		}
		return 0
	})
	defer releaseCallback(cb)
	if err := hresult(com(n.webview, 29, uintptr(unsafe.Pointer(wide("0"))), callback)); err != nil {
		n.finishCloseProbe(false)
	}
}

// runClosingCheck 异步执行OnClosing回调，允许后触发浏览器beforeunload
func (n *nativeWindow) runClosingCheck() {
	n.closing = true
	go func() {
		allowed := true
		if n.options.OnClosing != nil {
			func() {
				defer func() {
					if v := recover(); v != nil {
						allowed = false
						n.reportError(fmt.Errorf("OnClosing panic: %v", v))
					}
				}()
				allowed = n.options.OnClosing(n.ctx)
			}()
		}
		_ = n.enqueue(func() {
			n.closing = false
			if n.closed.Load() {
				return
			}
			pending := n.closePending
			n.closePending = false
			if !allowed {
				if pending {
					n.requestClose()
				}
				return
			}
			if n.webview == nil || n.unresponsive.Load() || n.processFailing {
				n.destroy()
				return
			}
			cb, callback := newScalarCallback("{5C4889F0-5EF6-4C5A-952C-D8F1B92D0574}", func(hr, _ uintptr) uintptr {
				if n.closed.Load() {
					return 0
				}
				n.closeRequested = false
				if err := hresult(hr); err != nil {
					n.reportError(err)
					n.destroy()
				} else {
					n.markResponsive()
				}
				return 0
			})
			defer releaseCallback(cb)
			n.closeRequested = true
			if err := hresult(com(n.webview, 36, uintptr(unsafe.Pointer(wide("Page.close"))), uintptr(unsafe.Pointer(wide("{}"))), callback)); err != nil {
				n.closeRequested = false
				n.reportError(err)
				n.destroy()
			}
		})
	}()
}

// requestClose 异步检查窗口关闭条件，保留校验期间的新请求并在无响应时先执行心跳探测
func (n *nativeWindow) requestClose() {
	if n.initializing {
		n.initializing = false
		n.destroy()
		return
	}
	if n.ctx.Err() != nil || n.processFailing || n.webview == nil && n.probeResponsive == nil {
		n.destroy()
		return
	}
	if n.closing {
		n.closePending = true
		return
	}
	if n.closeProbing.Load() {
		return
	}
	if n.closeRequested {
		if n.unresponsive.Load() {
			n.closeRequested = false
			n.destroy()
		}
		return
	}
	if n.unresponsive.Load() {
		n.startCloseProbe()
		return
	}
	n.runClosingCheck()
}

// adjustRect 根据当前显示器DPI计算窗口边框，缺失新版接口时降级调用AdjustWindowRectEx
// 入参: r 客户区矩形，返回窗口矩形
// 返回: error 计算错误
func (n *nativeWindow) adjustRect(r *rect) error {
	var adjustForDPI func(*rect, uintptr, uint32) error
	if procAdjustWindowRectExForDpi.Find() == nil {
		adjustForDPI = func(target *rect, style uintptr, dpi uint32) error {
			ok, _, err := procAdjustWindowRectExForDpi.Call(uintptr(unsafe.Pointer(target)), style, 0, 0, uintptr(dpi))
			if ok == 0 {
				return err
			}
			return nil
		}
	}
	var adjustLegacy func(*rect, uintptr) error
	if procAdjustWindowRectEx.Find() == nil {
		adjustLegacy = func(target *rect, style uintptr) error {
			ok, _, err := procAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(target)), style, 0, 0)
			if ok == 0 {
				return err
			}
			return nil
		}
	}
	return adjustWindowRect(r, n.style(), n.dpi, n.options.TitleBar, adjustForDPI, adjustLegacy)
}
