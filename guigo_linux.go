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
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// 内部资源来源、外网拦截规则与缓存标识、桌面快捷键抑制脚本、缓冲池上限、硬件加速策略与关闭检查间隔毫秒数
const (
	resourceOrigin             = "guigo://localhost"
	linuxBlockExternalFilterID = "guigo-block-external"
	linuxBlockExternalRules    = `[{"trigger":{"url-filter":"^http://"},"action":{"type":"block"}},{"trigger":{"url-filter":"^https://"},"action":{"type":"block"}},{"trigger":{"url-filter":"^ws://"},"action":{"type":"block"}},{"trigger":{"url-filter":"^wss://"},"action":{"type":"block"}},{"trigger":{"url-filter":"^ftp://"},"action":{"type":"block"}}]`
	linuxDesktopShortcutScript = `window.addEventListener("keydown",event=>{if(event.defaultPrevented||event.isComposing)return;const key=event.key.toLowerCase();if(key==="f5"||(event.ctrlKey||event.metaKey)&&!event.altKey&&key==="r"||event.altKey&&!event.ctrlKey&&!event.metaKey&&(key==="arrowleft"||key==="arrowright"))event.preventDefault();});`
	linuxCloseTimeoutMS        = 1500
	maxPooledLinuxMsgCap       = 2 << 20
	maxPooledLinuxScriptCap    = 2 << 20
	linuxHardwareAccelAlways   = 0
	linuxHardwareAccelNever    = 1
	glibTypeBoolean            = uintptr(20)
)

// Linux应用宿主全局运行状态、固定原生线程、代际标识、复用缓冲池与原生回调表
var (
	activeApp       atomic.Pointer[nativeApp]
	linuxRunning    atomic.Bool
	linuxThread     sync.Once
	linuxRuns       = make(chan linuxRun)
	linuxAppIDs     atomic.Uint64
	linuxWindowIDs  atomic.Uint64
	linuxSessionIDs atomic.Uint64
	linuxMsgBufPool = sync.Pool{
		New: func() any {
			return &linuxByteBuffer{data: make([]byte, 0, 4096)}
		},
	}
	linuxScriptBufPool = sync.Pool{
		New: func() any {
			return &linuxByteBuffer{data: make([]byte, 0, 4096)}
		},
	}
	linuxCallbacks = struct {
		tick, closing, closed, loaded, message, scheme, headers, policy, failed, dialog, drop, loadFailed, startup uintptr
		titleChanged, titlePosition, dragPosition, filterLoaded, filterSaved, dialogShutdown, responsive           uintptr
		closeTimeout, contextMenu, bytesFree                                                                       uintptr
	}{}
)

// linuxWebSession 保存按数据目录引用计数共享的WebKit上下文、网络会话与外网拦截过滤器
type linuxWebSession struct {
	id            uintptr
	dir           string
	webContext    uintptr
	session       uintptr
	filterStore   uintptr
	filterCancel  uintptr
	filter        uintptr
	filterLoading bool
	filterReady   bool
	filterWaiters []*nativeWindow
	refs          int
}

// nativeApp 保存Linux应用级事件循环宿主、托盘、对话框与多窗口路由表
type nativeApp struct {
	options             AppOptions
	iconData            []byte
	appID               uintptr
	mu                  sync.Mutex
	queue               ringQueue[linuxJob]
	drain               []linuxJob
	source              uint32
	closed              bool
	quitting            bool
	ctx                 context.Context
	cancel              context.CancelFunc
	done                chan struct{}
	loop                uintptr
	gtkReady            bool
	lastSystemDark      bool
	systemThemeKnown    bool
	preferDarkApplied   bool
	preferDarkValue     bool
	windows             map[uintptr]*nativeWindow
	windowsByWidget     map[uintptr]*nativeWindow
	windowsByView       map[uintptr]*nativeWindow
	windowsByManager    map[uintptr]*nativeWindow
	windowsByDrop       map[uintptr]*nativeWindow
	windowsByOverlay    map[uintptr]*nativeWindow
	windowsByControl    map[uintptr]*nativeWindow
	sessions            map[string]*linuxWebSession
	sessionsByID        map[uintptr]*linuxWebSession
	trays               map[uintptr]*linuxTray
	dialogsPending      map[uintptr]*linuxDialog
	dialogShutdownTimer uint32
	printModalDepth     int
	quitPending         bool
	readyWG             sync.WaitGroup
	closeWG             sync.WaitGroup
	onCloseReady        atomic.Bool
	err                 error
}

// nativeWindow 保存固定原生线程拥有的单个GTK窗口及WebKitGTK页面状态
type nativeWindow struct {
	app                                        *nativeApp
	handle                                     *Window
	options                                    WindowOptions
	windowID                                   uintptr
	mu                                         sync.Mutex
	closed                                     bool
	delivered                                  atomic.Bool
	onCloseSent                                bool
	ctx                                        context.Context
	cancel                                     context.CancelFunc
	done                                       chan struct{}
	sessionEntry                               *linuxWebSession
	window, view, manager                      uintptr
	dropTarget                                 uintptr
	captionOverlay, dragOverlay                uintptr
	captionControls                            [2]uintptr
	captionStyle, captionDisplay               uintptr
	themeStyle, themeDisplay                   uintptr
	dragHandles                                []linuxDragHandle
	dragRegions                                []Rect
	titleBarColors                             TitleBarColors
	titleInfo                                  TitleBarInfo
	titleScale                                 int32
	titleBarWG                                 sync.WaitGroup
	titleCallbacksReady                        bool
	titleInfoSet, titleUpdatePending           bool
	titleCallbackRunning, titleCallbackPending bool
	titleMetricsValid                          bool
	titleControlsHeight                        int32
	titleControlsWidths                        [2]int32
	captionMinSet                              bool
	captionMinWidth                            int32
	captionMinHeight                           int32
	pageCtx                                    context.Context
	pageCancel                                 context.CancelFunc
	calls                                      *callQueue
	generation                                 uint64
	ready, closing                             bool
	closePending                               bool
	closeRequested                             bool
	closeTimer                                 uint32
	unresponsive                               bool
	unresponsiveFlag                           atomic.Bool
	processFailing                             bool
	printTrack                                 printTracker
	events                                     eventQueue
	eventFlusher                               eventFlusher
	replies                                    replyQueue
	replyFlusher                               eventFlusher
	webMessages                                linuxWebMessageQueue
	resources                                  map[uintptr]bool
	printModalDepth                            int
	destroyPending                             bool
	iconDir                                    string
	iconData                                   []byte
	bridgeToken                                string
	receiveToken                               string
	receivePrefix                              string
	startupTimer                               uint32
	entryLoaded                                bool
	navigating                                 bool
	navigatingURI                              string
	shown                                      bool
	hidden                                     bool
}

// linuxJob 保存线程操作及关闭时的资源释放操作
type linuxJob struct {
	run     func()
	discard func()
}

// linuxRunResult 保存固定原生线程的退出错误及关闭回调资格
type linuxRunResult struct {
	onCloseReady bool
	err          error
}

// linuxRun 保存传给固定原生线程的运行请求
type linuxRun struct {
	parent  context.Context
	options AppOptions
	result  chan linuxRunResult
}

// linuxDragHandle 保存由GTK原生标题栏手势处理的内容区矩形
type linuxDragHandle struct {
	widget uintptr
	region Rect
}

// linuxByteBuffer 保存可池化复用的Linux消息与脚本拼接字节缓冲
type linuxByteBuffer struct {
	data []byte
}

// linuxWebMessageItem 保存待后台工作Goroutine解码与路由的原始页面消息字节
type linuxWebMessageItem struct {
	buf        *linuxByteBuffer
	generation uint64
	calls      *callQueue
}

// linuxWebMessageQueue 管理Linux窗口FIFO页面消息缓冲队列与专属解码工作Goroutine
type linuxWebMessageQueue struct {
	mu      sync.Mutex
	items   []linuxWebMessageItem
	drain   []linuxWebMessageItem
	notify  chan struct{}
	closed  bool
	started bool
}

// init 注册进程生命周期内复用的原生回调
func init() {
	linuxCallbacks.tick = purego.NewCallback(linuxTick)
	linuxCallbacks.closing = purego.NewCallback(linuxClosing)
	linuxCallbacks.closed = purego.NewCallback(linuxClosed)
	linuxCallbacks.loaded = purego.NewCallback(linuxLoadedPage)
	linuxCallbacks.message = purego.NewCallback(linuxMessage)
	linuxCallbacks.scheme = purego.NewCallback(linuxResource)
	linuxCallbacks.headers = purego.NewCallback(linuxHeaders)
	linuxCallbacks.policy = purego.NewCallback(linuxPolicy)
	linuxCallbacks.failed = purego.NewCallback(linuxProcessFailed)
	linuxCallbacks.dialog = purego.NewCallback(linuxDialogFinished)
	linuxCallbacks.drop = purego.NewCallback(linuxDrop)
	linuxCallbacks.loadFailed = purego.NewCallback(linuxLoadFailed)
	linuxCallbacks.startup = purego.NewCallback(linuxStartupTimeout)
	linuxCallbacks.titleChanged = purego.NewCallback(linuxTitleChanged)
	linuxCallbacks.titlePosition = purego.NewCallback(linuxTitlePosition)
	linuxCallbacks.dragPosition = purego.NewCallback(linuxDragPosition)
	linuxCallbacks.filterLoaded = purego.NewCallback(linuxFilterLoaded)
	linuxCallbacks.filterSaved = purego.NewCallback(linuxFilterSaved)
	linuxCallbacks.dialogShutdown = purego.NewCallback(linuxDialogShutdownTimeout)
	linuxCallbacks.responsive = purego.NewCallback(linuxResponsiveChanged)
	linuxCallbacks.closeTimeout = purego.NewCallback(linuxCloseTimeout)
	linuxCallbacks.contextMenu = purego.NewCallback(linuxContextMenu)
	linuxCallbacks.bytesFree = purego.NewCallback(linuxBytesFree)
}

// acquireLinuxMsgBuffer 扫描原生零结尾字节指针并复制进池化解码缓冲
// 入参: p 原生零结尾UTF8字节指针
// 返回: *linuxByteBuffer 池化消息缓冲
func acquireLinuxMsgBuffer(p *byte) *linuxByteBuffer {
	buf := linuxMsgBufPool.Get().(*linuxByteBuffer)
	buf.data = buf.data[:0]
	if p == nil {
		return buf
	}
	var length uintptr
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), length)) != 0 {
		length++
	}
	if length > 0 {
		buf.data = append(buf.data, unsafe.Slice(p, length)...)
	}
	return buf
}

// releaseLinuxMsgBuffer 将不超过容量上限的消息缓冲归还缓冲池
// 入参: buf 池化消息缓冲
func releaseLinuxMsgBuffer(buf *linuxByteBuffer) {
	if buf == nil || cap(buf.data) > maxPooledLinuxMsgCap {
		return
	}
	buf.data = buf.data[:0]
	linuxMsgBufPool.Put(buf)
}

// acquireLinuxScriptBuffer 从缓冲池取出已复位的脚本拼接缓冲
// 返回: *linuxByteBuffer 池化脚本缓冲
func acquireLinuxScriptBuffer() *linuxByteBuffer {
	buf := linuxScriptBufPool.Get().(*linuxByteBuffer)
	buf.data = buf.data[:0]
	return buf
}

// releaseLinuxScriptBuffer 将不超过容量上限的脚本缓冲归还缓冲池
// 入参: buf 池化脚本缓冲
func releaseLinuxScriptBuffer(buf *linuxByteBuffer) {
	if buf == nil || cap(buf.data) > maxPooledLinuxScriptCap {
		return
	}
	buf.data = buf.data[:0]
	linuxScriptBufPool.Put(buf)
}

// linuxEnvEnabled 判断环境变量是否显式开启，非空且不为0时视为开启
// 入参: key 环境变量名称
// 返回: bool 是否开启
func linuxEnvEnabled(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	return v != "" && v != "0"
}

// linuxHardwareAccelPolicy 结合无GPU软件渲染环境变量计算WebKitGTK6安全硬件加速策略
// 返回: int32 WebKitHardwareAccelerationPolicy枚举值
func linuxHardwareAccelPolicy() int32 {
	if linuxEnvEnabled("WEBKIT_DISABLE_COMPOSITING_MODE") || linuxEnvEnabled("LIBGL_ALWAYS_SOFTWARE") {
		return linuxHardwareAccelNever
	}
	return linuxHardwareAccelAlways
}

// linuxWindowThemeCSS 生成窗口级深浅色GTK样式规则，覆盖窗口主体、头部栏、弹出菜单与悬停态
// 入参: winClass 窗口专属CSS类名, colors 标题栏自定义配色, dark 是否深色外观
// 返回: string GTK CSS规则文本
func linuxWindowThemeCSS(winClass string, colors TitleBarColors, dark bool) string {
	themeClass := "guigo-light"
	bg, fg, inBg, inFg := "#fafafa", "#2e3436", "#f6f5f4", "#5e5c64"
	headerBg, headerInBg, menuBg := "#ebebeb", "#f6f5f4", "#ffffff"
	border, hoverBg := "rgba(0, 0, 0, 0.12)", "rgba(0, 0, 0, 0.08)"
	if dark {
		themeClass = "guigo-dark"
		bg, fg, inBg, inFg = "#242424", "#ffffff", "#2e2e2e", "#cccccc"
		headerBg, headerInBg, menuBg = "#303030", "#242424", "#303030"
		border, hoverBg = "rgba(255, 255, 255, 0.12)", "rgba(255, 255, 255, 0.12)"
	}
	if colors != (TitleBarColors{}) {
		bg, fg = colors.Background, colors.Foreground
		inBg, inFg = colors.InactiveBackground, colors.InactiveForeground
		headerBg, headerInBg, menuBg = colors.Background, colors.InactiveBackground, colors.Background
	}
	sel := "." + winClass + "." + themeClass
	return fmt.Sprintf(
		"%s { background-color: %s; color: %s; } %s:backdrop { background-color: %s; color: %s; } %s headerbar { background-color: %s; color: %s; border-bottom-color: %s; } %s headerbar:backdrop { background-color: %s; color: %s; } %s popover > contents, %s menu { background-color: %s; color: %s; border-color: %s; } %s popover modelbutton:hover, %s popover modelbutton:selected, %s menuitem:hover { background-color: %s; color: %s; }",
		sel, bg, fg,
		sel, inBg, inFg,
		sel, headerBg, fg, border,
		sel, headerInBg, inFg,
		sel, sel, menuBg, fg, border,
		sel, sel, sel, hoverBg, fg,
	)
}

// supportsWindowMaterial 查询当前平台是否提供指定窗口材质
// 入参: material 窗口材质
// 返回: bool 是否支持
func supportsWindowMaterial(material WindowMaterial) bool {
	return material == WindowSolid
}

// runApp 在固定原生线程启动应用事件循环，退出后在调用方Goroutine执行OnClose
// 入参: parent 运行上下文, o 应用选项
// 返回: error 启动或上下文错误
func runApp(parent context.Context, o AppOptions) error {
	if !linuxRunning.CompareAndSwap(false, true) {
		return ErrAlreadyRunning
	}
	linuxThread.Do(func() {
		go func() {
			runtime.LockOSThread()
			for request := range linuxRuns {
				onCloseReady, err := runLinuxApp(request.parent, request.options)
				request.result <- linuxRunResult{onCloseReady: onCloseReady, err: err}
			}
		}()
	})
	result := make(chan linuxRunResult, 1)
	linuxRuns <- linuxRun{parent: parent, options: o, result: result}
	outcome := <-result
	linuxRunning.Store(false)
	if outcome.onCloseReady && o.OnClose != nil {
		o.OnClose()
	}
	return outcome.err
}

// runLinuxApp 仅加载GLib基础层并运行主循环，不预先加载GTK4或WebKitGTK
// 入参: parent 运行上下文, o 应用选项
// 返回: onCloseReady 是否需要执行OnClose, err 启动或上下文错误
func runLinuxApp(parent context.Context, o AppOptions) (onCloseReady bool, err error) {
	a := &nativeApp{
		options:          o,
		appID:            uintptr(linuxAppIDs.Add(1)),
		done:             make(chan struct{}),
		windows:          make(map[uintptr]*nativeWindow),
		windowsByWidget:  make(map[uintptr]*nativeWindow),
		windowsByView:    make(map[uintptr]*nativeWindow),
		windowsByManager: make(map[uintptr]*nativeWindow),
		windowsByDrop:    make(map[uintptr]*nativeWindow),
		windowsByOverlay: make(map[uintptr]*nativeWindow),
		windowsByControl: make(map[uintptr]*nativeWindow),
		sessions:         make(map[string]*linuxWebSession),
		sessionsByID:     make(map[uintptr]*linuxWebSession),
		dialogsPending:   make(map[uintptr]*linuxDialog),
	}
	activeApp.Store(a)
	defer activeApp.Store(nil)
	if err := parent.Err(); err != nil {
		return false, err
	}
	iconBytes, err := iconData(o.Icon, o.IconPath)
	if err != nil {
		return false, err
	}
	a.iconData = iconBytes
	if err := loadGLib(); err != nil {
		return false, err
	}
	if o.AppID != "" {
		var restore []byte
		hasPrevious := false
		if previous := glib.GetPrgname(); previous != nil {
			hasPrevious = true
			restore = append([]byte(nativeString(previous)), 0)
		}
		defer func() {
			if hasPrevious {
				glib.Prgname(&restore[0])
				runtime.KeepAlive(restore)
			} else {
				glib.Prgname(nil)
			}
		}()
		name := append([]byte(o.AppID), 0)
		glib.Prgname(&name[0])
		runtime.KeepAlive(name)
	}
	a.ctx, a.cancel = context.WithCancel(parent)
	defer a.cancel()
	a.loop = glib.LoopNew(0, 0)
	defer glib.LoopUnref(a.loop)
	defer func() {
		a.shutdown()
		if a.dialogShutdownTimer != 0 {
			glib.SourceRemove(a.dialogShutdownTimer)
			a.dialogShutdownTimer = 0
		}
		a.mu.Lock()
		source := a.source
		a.source = 0
		a.mu.Unlock()
		if source != 0 {
			glib.SourceRemove(source)
		}
		for _, session := range a.sessions {
			releaseSessionNative(session)
		}
		a.sessions = nil
		a.sessionsByID = nil
		a.drain = nil
		a.readyWG.Wait()
		a.closeWG.Wait()
		onCloseReady = a.onCloseReady.Load()
	}()
	stopCancel := context.AfterFunc(a.ctx, func() { _ = a.enqueue(a.shutdown) })
	defer stopCancel()
	a.onCloseReady.Store(true)
	if o.OnSystemThemeChanged != nil {
		a.lastSystemDark = systemDark()
		a.systemThemeKnown = true
	}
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
	glib.LoopRun(a.loop)
	if a.err != nil {
		return a.onCloseReady.Load(), a.err
	}
	return a.onCloseReady.Load(), parent.Err()
}

// releaseSessionNative 释放单个共享会话持有的过滤器、取消句柄、网络会话与上下文对象
// 入参: entry 共享会话
func releaseSessionNative(entry *linuxWebSession) {
	if entry == nil {
		return
	}
	entry.filterWaiters = nil
	if entry.filterCancel != 0 {
		glib.Cancel(entry.filterCancel)
		glib.Unref(entry.filterCancel)
		entry.filterCancel = 0
	}
	if entry.filterStore != 0 {
		glib.Unref(entry.filterStore)
		entry.filterStore = 0
	}
	if entry.filter != 0 {
		webkit.FilterUnref(entry.filter)
		entry.filter = 0
	}
	if entry.session != 0 {
		glib.Unref(entry.session)
		entry.session = 0
	}
	if entry.webContext != 0 {
		glib.Unref(entry.webContext)
		entry.webContext = 0
	}
}

// linuxFilterLoaded 安装从缓存加载的会话级外网拦截过滤器，未命中时回退编译保存
// 入参: store 过滤器存储对象, result 异步结果, data 会话标识
func linuxFilterLoaded(store, result, data uintptr) {
	a := activeApp.Load()
	if a == nil {
		return
	}
	s := a.sessionsByID[data]
	if s == nil || s.filterStore != store {
		return
	}
	var nativeErr *linuxError
	filter := webkit.FilterLoadFinish(store, result, &nativeErr)
	if filter != 0 {
		s.finishFilter(filter, nil)
		return
	}
	canceled := false
	if nativeErr != nil {
		canceled = nativeErr.Domain == glib.IOErrorQuark() && nativeErr.Code == 19
		glib.ErrorFree(nativeErr)
	}
	if canceled || s.refs <= 0 {
		s.finishFilter(0, nil)
		return
	}
	s.saveExternalFilter()
}

// linuxFilterSaved 安装编译完成的会话级外网拦截过滤器并推进所有等待窗口的首次加载
// 入参: store 过滤器存储对象, result 异步结果, data 会话标识
func linuxFilterSaved(store, result, data uintptr) {
	a := activeApp.Load()
	if a == nil {
		return
	}
	s := a.sessionsByID[data]
	if s == nil || s.filterStore != store {
		return
	}
	var nativeErr *linuxError
	filter := webkit.FilterSaveFinish(store, result, &nativeErr)
	if filter != 0 {
		s.finishFilter(filter, nil)
		return
	}
	var err error
	if nativeErr != nil {
		canceled := nativeErr.Domain == glib.IOErrorQuark() && nativeErr.Code == 19
		parsed := nativeError(nativeErr)
		if !canceled {
			err = parsed
		}
	}
	s.finishFilter(0, err)
}

// linuxDialogShutdownTimeout 在XDG门户不响应取消时强制结束残余对话框并退出主循环
// 入参: data 应用代际标识
// 返回: uintptr 是否继续计时
func linuxDialogShutdownTimeout(data uintptr) uintptr {
	a := activeApp.Load()
	if a == nil || a.appID != data {
		return 0
	}
	a.dialogShutdownTimer = 0
	for id := range a.dialogsPending {
		a.finishDialog(id, nil, ErrClosed)
	}
	if a.printModalDepth == 0 {
		glib.LoopQuit(a.loop)
	}
	return 0
}

// linuxIconDirectory 创建仅用于图标的私有临时目录
// 返回: string 目录路径, error 创建错误
func linuxIconDirectory() (string, error) {
	for range 32 {
		number, err := rand.Int(rand.Reader, big.NewInt(10000000))
		if err != nil {
			return "", err
		}
		path := filepath.Join(os.TempDir(), fmt.Sprintf("guigo-%07d", number.Int64()))
		if err = os.Mkdir(path, 0700); err == nil {
			return path, nil
		} else if !os.IsExist(err) {
			return "", err
		}
	}
	return "", errors.New("could not allocate icon directory")
}

// linuxLoadFailed 报告导航错误并关闭首屏加载失败的窗口
// 入参: view 浏览器对象, event 加载阶段, uri 失败地址, nativeErr 原生错误, data 用户数据
// 返回: uintptr 是否已经处理
func linuxLoadFailed(view uintptr, event int32, uri *byte, nativeErr *linuxError, data uintptr) uintptr {
	a := activeApp.Load()
	if a == nil {
		return 0
	}
	n := a.windowsByView[view]
	if n == nil {
		return 0
	}
	if n.ctx.Err() != nil {
		return 1
	}
	message := "navigation failed"
	if nativeErr != nil {
		if nativeErr.Domain == webkit.NetworkErrorQuark() && nativeErr.Code == 302 || nativeErr.Domain == webkit.PolicyErrorQuark() && nativeErr.Code == 102 {
			return 1
		}
		message = nativeString(nativeErr.Message)
	}
	n.navigating = false
	n.navigatingURI = ""
	err := fmt.Errorf("load %s: %s", nativeString(uri), message)
	n.reportError(err)
	if !n.shown {
		n.destroy()
	}
	return 1
}

// linuxStartupTimeout 终止超时的首次页面加载并关闭窗口
// 入参: data 窗口代际标识
// 返回: uintptr 是否继续计时
func linuxStartupTimeout(data uintptr) uintptr {
	a := activeApp.Load()
	if a == nil {
		return 0
	}
	if n := a.windows[data]; n != nil && !n.shown {
		n.startupTimer = 0
		err := errors.New("initial page load timed out")
		n.reportError(err)
		n.destroy()
	}
	return 0
}

// linuxBridgeScript 适配WebKit消息入口、双向凭据校验与公共桥接协议
// 入参: bridgeToken 顶层页面向宿主发送消息的随机凭据, receiveToken 宿主向页面投递消息的随机凭据
// 返回: string 文档初始化脚本
func linuxBridgeScript(bridgeToken, receiveToken string) string {
	encodedBridge := bridgeScriptQuoted(bridgeToken)
	encodedReceive := bridgeScriptQuoted(receiveToken)
	return bridgeScript(
		`if (location.protocol !== "guigo:" || location.host !== "localhost" || window !== window.top) return;`,
		`const bridgeToken = `+encodedBridge+`;`,
		`const receiveToken = `+encodedReceive+`;`,
		`const dropEnabled = false;`,
		`const nativeFetch = window.fetch.bind(window);`,
		`const readBlobBody = async blob => {`,
		`if (blob.size <= 262144) return blob.arrayBuffer();`,
		`let out = new Uint8Array(blob.size);`,
		`let offset = 0;`,
		`const append = chunk => {`,
		`if (!chunk.byteLength) return;`,
		`if (offset + chunk.byteLength > out.byteLength) {`,
		`const grown = new Uint8Array(Math.max(out.byteLength * 2, offset + chunk.byteLength));`,
		`grown.set(out.subarray(0, offset));`,
		`out = grown;`,
		`}`,
		`out.set(chunk, offset);`,
		`offset += chunk.byteLength;`,
		`};`,
		`if (typeof blob.stream === "function") {`,
		`const reader = blob.stream().getReader();`,
		`try {`,
		`for (;;) {`,
		`const {done, value} = await reader.read();`,
		`if (done) break;`,
		`if (value) append(value);`,
		`}`,
		`} finally { reader.releaseLock(); }`,
		`} else {`,
		`const step = 1048576;`,
		`for (let pos = 0; pos < blob.size; pos += step) {`,
		`const part = await blob.slice(pos, Math.min(pos + step, blob.size)).arrayBuffer();`,
		`append(new Uint8Array(part));`,
		`}`,
		`}`,
		`return offset === out.byteLength ? out : out.subarray(0, offset);`,
		`};`,
		`window.fetch = async (input, options) => {`,
		`const url = new URL(input instanceof Request ? input.url : input, location.href);`,
		`if (url.protocol === "guigo:" && url.host === "localhost") {`,
		`const method = String(options?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase();`,
		`if (options?.body instanceof Blob) {`,
		`const headers = new Headers(options.headers ?? (input instanceof Request ? input.headers : undefined));`,
		`if (options.body.type && !headers.has("Content-Type")) headers.set("Content-Type", options.body.type);`,
		`options = {...options, headers, body:await readBlobBody(options.body)};`,
		`} else if (input instanceof Request && options?.body === undefined && method !== "GET" && method !== "HEAD") {`,
		`const body = await input.clone().arrayBuffer();`,
		`if (body.byteLength) options = {...options, body};`,
		`}`,
		`}`,
		`return nativeFetch(input, options);`,
		`};`,
		`let receive;`,
		`const transport = {`,
		`fetch: nativeFetch,`,
		`postMessage: message => window.webkit.messageHandlers.guigo.postMessage(JSON.stringify({...message, token: bridgeToken})),`,
		`addEventListener: (name, listener) => { receive = listener; },`,
		`body: readBlobBody`,
		`};`,
		`Object.defineProperty(window, "__guigoReceive", {`,
		`value: (token, message) => { if (token === receiveToken) receive?.({data: message}); },`,
		`writable: false,`,
		`configurable: false,`,
		`enumerable: false`,
		`});`,
	)
}

// linuxTick 使用有界环形队列与单批条数时间预算平滑排空主线程队列，超时O(1)逆推留队首并每8条检查一次时间
// 入参: data 应用代际标识
// 返回: uintptr 是否继续计时
func linuxTick(data uintptr) uintptr {
	a := activeApp.Load()
	if a == nil || a.appID != data {
		return 0
	}
	a.mu.Lock()
	var work []linuxJob
	if a.queue.len() > 0 {
		work = a.queue.popBatch(a.drain, maxQueuedDrainBatch)
		a.drain = nil
	}
	a.source = 0
	a.mu.Unlock()
	deadline := time.Now().Add(maxQueuedDrainTime)
	executed := 0
	for i := range work {
		if i > 0 && i&7 == 0 && time.Now().After(deadline) {
			break
		}
		job := work[i]
		if !a.isClosed() {
			job.run()
		} else if job.discard != nil {
			job.discard()
		}
		executed = i + 1
	}
	var drop []linuxJob
	a.mu.Lock()
	if executed < len(work) {
		leftover := work[executed:]
		if a.closed {
			drop = append(drop, leftover...)
		} else {
			a.queue.pushFrontSlice(leftover)
		}
	}
	clear(work)
	if a.drain == nil && cap(work) <= maxRetainedRingCap {
		a.drain = work[:0]
	}
	if a.queue.len() == 0 {
		a.queue.shrink(maxRetainedRingCap)
	}
	if !a.closed && a.queue.len() > 0 && a.source == 0 {
		a.source = glib.Idle(0, linuxCallbacks.tick, a.appID, 0)
	}
	a.mu.Unlock()
	for _, job := range drop {
		if job.discard != nil {
			job.discard()
		}
	}
	if a.ctx.Err() != nil {
		a.shutdown()
	}
	return 0
}

// linuxLoadedPage 跟踪导航提交与完成并发送等待中的事件
// 入参: view 浏览器对象, event 加载状态, data 用户数据
func linuxLoadedPage(view uintptr, event int32, data uintptr) {
	a := activeApp.Load()
	if a == nil {
		return
	}
	n := a.windowsByView[view]
	if n == nil || n.isClosed() {
		return
	}
	n.setUnresponsive(false)
	switch event {
	case 0, 1:
		n.navigating = true
		if uri := stripFragment(webkit.URI(n.view)); uri != "" {
			n.navigatingURI = uri
		}
	case 2:
		n.navigating = false
		n.navigatingURI = ""
		n.newPage()
	case 3:
		n.navigating = false
		n.navigatingURI = ""
		if !n.shown && n.ctx.Err() == nil {
			n.shown = true
			if n.startupTimer != 0 {
				glib.SourceRemove(n.startupTimer)
				n.startupTimer = 0
			}
			if n.options.Maximized && !n.options.FixedSize {
				gtk.Maximize(n.window)
			}
			if !n.hidden {
				gtk.Present(n.window)
			}
		}
		if !n.ready {
			n.ready = true
			if n.events.markReady(n.generation) {
				_ = n.wakeEvents()
			}
		}
	}
}

// linuxMessage 在GTK主线程快速拷贝原始消息至池化缓冲并交给后台FIFO工作Goroutine解码与路由
// 入参: manager 内容管理器, value JavaScript值, data 用户数据
func linuxMessage(manager, value, data uintptr) {
	a := activeApp.Load()
	if a == nil {
		return
	}
	n := a.windowsByManager[manager]
	if n == nil || n.isClosed() || !localURL(webkit.URI(n.view)) {
		return
	}
	calls := n.calls
	if calls == nil {
		return
	}
	p := webkit.JSText(value)
	buf := acquireLinuxMsgBuffer(p)
	glib.Free(unsafe.Pointer(p))
	n.webMessages.push(linuxWebMessageItem{buf: buf, generation: n.generation, calls: calls}, n.handleWebMessage)
}

// linuxClosing 截获用户关闭请求
// 入参: window 窗口对象, data 用户数据
// 返回: uintptr 是否阻止默认销毁
func linuxClosing(window, data uintptr) uintptr {
	if a := activeApp.Load(); a != nil {
		if n := a.windowsByWidget[window]; n != nil {
			n.requestClose()
		}
	}
	return 1
}

// linuxClosed 完成WebKit允许的单窗关闭请求并取消超时兜底定时器
// 入参: view 浏览器对象, data 用户数据
func linuxClosed(view, data uintptr) {
	if a := activeApp.Load(); a != nil {
		if n := a.windowsByView[view]; n != nil {
			n.clearCloseTimer()
			n.closeRequested = false
			n.destroy()
		}
	}
}

// linuxResponsiveChanged 同步WebKit渲染进程响应状态，若正在等待关闭且失去响应则立即销毁窗口
// 入参: view 浏览器对象, property 属性定义, data 用户数据
func linuxResponsiveChanged(view, property, data uintptr) {
	a := activeApp.Load()
	if a == nil {
		return
	}
	n := a.windowsByView[view]
	if n == nil || n.isClosed() || webkit.Responsive == nil {
		return
	}
	n.setUnresponsive(webkit.Responsive(view) == 0)
	if n.unresponsive && n.closeRequested {
		n.clearCloseTimer()
		n.closeRequested = false
		n.destroy()
	}
}

// linuxCloseTimeout 在TryClose超时后检查渲染进程响应状态，仅确认无响应时销毁，否则安全复位关闭请求标记
// 入参: data 窗口代际标识
// 返回: uintptr 是否继续计时
func linuxCloseTimeout(data uintptr) uintptr {
	a := activeApp.Load()
	if a == nil {
		return 0
	}
	if n := a.windows[data]; n != nil && !n.isClosed() && n.closeRequested {
		n.closeTimer = 0
		n.closeRequested = false
		if n.unresponsive || n.view == 0 || (webkit.Responsive != nil && webkit.Responsive(n.view) == 0) {
			n.setUnresponsive(true)
			n.destroy()
		}
	}
	return 0
}

// linuxTitleChanged 跟踪对应窗口及原生按钮布局变化并失效测量缓存
// 入参: object 原生对象, property 属性定义, data 用户数据
func linuxTitleChanged(object, property, data uintptr) {
	a := activeApp.Load()
	if a == nil {
		return
	}
	n := a.windowsByWidget[object]
	if n == nil {
		n = a.windowsByControl[object]
	}
	if n != nil && !n.isClosed() {
		n.titleMetricsValid = false
		n.queueTitleInfo()
	}
}

// linuxTitlePosition 将真实GTK控件分配在内容区顶部的左右两侧，复用按钮测量缓存避免每帧双向布局死循环
// 入参: overlay 叠放容器, child 原生控件, allocation 输出分配区域, data 用户数据
// 返回: uintptr 是否提供分配区域
func linuxTitlePosition(overlay, child uintptr, allocation *linuxRectangle, data uintptr) uintptr {
	a := activeApp.Load()
	if a == nil || allocation == nil {
		return 0
	}
	n := a.windowsByOverlay[overlay]
	if n == nil || overlay != n.captionOverlay {
		return 0
	}
	wasValid := n.titleMetricsValid
	height, widths := n.cachedTitleControls()
	for side, controls := range n.captionControls {
		if child == controls {
			*allocation = linuxRectangle{Width: widths[side], Height: height}
			if side == 1 {
				allocation.X = gtk.WidgetWidth(overlay) - allocation.Width
			}
			if !wasValid || n.titleMetricsDiffer(height, widths) {
				n.queueTitleInfo()
			}
			return 1
		}
	}
	return 0
}

// linuxDragPosition 将拖动命中区裁剪到WebView逻辑坐标，不包含窗口阴影和原生边框
// 入参: overlay 叠放容器, child 拖动控件, allocation 输出分配区域, data 用户数据
// 返回: uintptr 是否提供分配区域
func linuxDragPosition(overlay, child uintptr, allocation *linuxRectangle, data uintptr) uintptr {
	a := activeApp.Load()
	if a == nil || allocation == nil {
		return 0
	}
	n := a.windowsByOverlay[overlay]
	if n == nil || overlay != n.dragOverlay {
		return 0
	}
	for _, handle := range n.dragHandles {
		if child == handle.widget {
			*allocation = linuxClipDragRegion(handle.region, gtk.WidgetWidth(n.view), gtk.WidgetHeight(n.view))
			return 1
		}
	}
	return 0
}

// linuxClipDragRegion 向内取整并裁剪区域，避免将相邻交互内容作为拖动命中区
// 入参: region 逻辑矩形, width 内容宽度, height 内容高度
// 返回: linuxRectangle GTK分配区域
func linuxClipDragRegion(region Rect, width, height int32) linuxRectangle {
	x := math.Ceil(max(0, min(float64(width), region.X)))
	y := math.Ceil(max(0, min(float64(height), region.Y)))
	right := math.Floor(max(x, min(float64(width), region.X+region.Width)))
	bottom := math.Floor(max(y, min(float64(height), region.Y+region.Height)))
	return linuxRectangle{X: int32(x), Y: int32(y), Width: int32(right - x), Height: int32(bottom - y)}
}

// openURL 使用按需加载的GIO打开外部链接，不触发GTK与WebKitGTK加载
// 入参: raw 外部地址
// 返回: error 启动错误
func openURL(raw string) error {
	return linuxOpenURL(raw)
}

// linuxPolicy 限制页面导航到受信来源，允许顶层或新窗口外链打开外部浏览器
// 入参: view 浏览器对象, decision 导航决策, kind 决策类型, data 用户数据
// 返回: uintptr 是否已经处理
func linuxPolicy(view, decision uintptr, kind int32, data uintptr) uintptr {
	if kind != 0 && kind != 1 {
		return 0
	}
	a := activeApp.Load()
	if a == nil {
		return 0
	}
	n := a.windowsByView[view]
	if n == nil {
		return 0
	}
	action := webkit.NavigationAction(decision)
	uri := webkit.NavigationURI(webkit.ActionRequest(action))
	if kind == 0 && localURL(uri) {
		n.navigatingURI = stripFragment(uri)
		return 0
	}
	webkit.PolicyIgnore(decision)
	if !externalURL(uri) || localURL(uri) {
		return 1
	}
	frameName := nativeString(webkit.ActionFrameName(action))
	if kind == 1 || frameName == "" || frameName == "_self" || frameName == "_top" {
		go func() {
			if err := openURL(uri); err != nil {
				n.reportError(err)
			}
		}()
	}
	return 1
}

// linuxProcessFailed 报告浏览器进程异常，在销毁窗口前先通知OnProcessFailed避免无声闪退
// 入参: view 浏览器对象, reason 退出原因, data 用户数据
func linuxProcessFailed(view uintptr, reason int32, data uintptr) {
	if a := activeApp.Load(); a != nil {
		if n := a.windowsByView[view]; n != nil {
			n.handleProcessFailed(fmt.Errorf("WebKit web process terminated: %d", reason))
		}
	}
}

// linuxContextMenu 过滤WebKitGTK右键菜单，非编辑与非选区直接拦截，编辑区仅留纯文本操作项
// 入参: view 浏览器对象, menu 原生右键菜单, hitTest 命中测试结果, data 用户数据
// 返回: uintptr 非零表示阻止弹出默认菜单
func linuxContextMenu(view, menu, hitTest, data uintptr) uintptr {
	a := activeApp.Load()
	if a == nil {
		return 0
	}
	n := a.windowsByView[view]
	if n == nil || n.options.DevTools {
		return 0
	}
	if menu == 0 || hitTest == 0 {
		return 1
	}
	editable := webkit.HitEditable(hitTest) != 0
	selection := webkit.HitSelection(hitTest) != 0
	if !editable && !selection {
		return 1
	}
	count := webkit.MenuCount(menu)
	if count == 0 {
		return 1
	}
	items := make([]uintptr, count)
	entries := make([]contextMenuEntry, count)
	for i := uint32(0); i < count; i++ {
		item := webkit.MenuItemAt(menu, i)
		items[i] = item
		if item == 0 {
			continue
		}
		if webkit.MenuItemSeparator(item) != 0 {
			entries[i].separator = true
		} else {
			entries[i].keep = allowLinuxContextMenuAction(webkit.MenuItemAction(item), editable)
		}
	}
	keep, commands := contextMenuRetention(entries)
	if commands == 0 {
		return 1
	}
	for i := int(count) - 1; i >= 0; i-- {
		if !keep[i] && items[i] != 0 {
			webkit.MenuRemove(menu, items[i])
		}
	}
	return 0
}

// allowLinuxContextMenuAction 判断WebKitGTK右键动作是否属于允许保留的编辑命令
// 入参: action WebKitContextMenuAction枚举值, editable 目标是否可编辑
// 返回: bool 是否允许保留
func allowLinuxContextMenuAction(action int32, editable bool) bool {
	if !editable {
		return action == 14
	}
	switch action {
	case 14, 15, 16, 17, 18, 19, 20, 44, 45:
		return true
	default:
		return false
	}
}

// linuxDrop 读取GdkFileList并异步通知业务
// 入参: target 拖放目标, value 文件列表, x 横坐标, y 纵坐标, data 用户数据
// 返回: uintptr 是否接收文件
func linuxDrop(target, value uintptr, x, y float64, data uintptr) uintptr {
	a := activeApp.Load()
	if a == nil || target == 0 {
		return 0
	}
	n := a.windowsByDrop[target]
	if n == nil || n.options.OnDrop == nil || n.isClosed() || n.ctx.Err() != nil {
		return 0
	}
	list := gtk.DropFiles(glib.ValueBoxed(value))
	defer glib.ListFree(list)
	var paths []string
	for list != nil {
		p := glib.FilePath(list.Data)
		if p != nil {
			paths = append(paths, nativeString(p))
			glib.Free(unsafe.Pointer(p))
		}
		list = list.Next
	}
	if len(paths) == 0 {
		return 0
	}
	go func() {
		defer func() {
			if v := recover(); v != nil {
				n.reportError(fmt.Errorf("OnDrop panic: %v", v))
			}
		}()
		if n.isClosed() || n.ctx.Err() != nil {
			return
		}
		n.options.OnDrop(paths)
	}()
	return 1
}

// ensureGTK 在固定主线程按需加载并初始化GTK4
// 返回: error 加载或显示连接错误
func (a *nativeApp) ensureGTK() error {
	if a.gtkReady {
		return nil
	}
	if err := loadGTK(); err != nil {
		return err
	}
	if gtk.Init() == 0 {
		return fmt.Errorf("%w: GTK could not open display", ErrRuntimeUnavailable)
	}
	a.gtkReady = true
	a.syncGTKPreferDark(systemDark())
	return nil
}

// ensureWebKit 在固定主线程按需加载GTK4与WebKitGTK6
// 入参: path 显式运行时路径
// 返回: error 加载错误
func (a *nativeApp) ensureWebKit(path string) error {
	if err := a.ensureGTK(); err != nil {
		return err
	}
	return loadWebKit(path)
}

// acquireSession 按数据目录共享或新建WebKit上下文与网络会话，仅在原生主线程调用
// 入参: dir 数据目录绝对路径
// 返回: *linuxWebSession 共享会话, error 创建错误
func (a *nativeApp) acquireSession(dir string) (*linuxWebSession, error) {
	if existing := a.sessions[dir]; existing != nil {
		existing.refs++
		return existing, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	webContext := webkit.ContextNew()
	if webkit.SetCacheModel != nil {
		webkit.SetCacheModel(webContext, 2)
	}
	session := webkit.SessionNew(filepath.Join(dir, "data"), filepath.Join(dir, "cache"))
	if proxy := webkit.ProxyNew("http://127.0.0.1:0", 0); proxy != 0 {
		webkit.SessionProxy(session, 2, proxy)
		webkit.ProxyFree(proxy)
	}
	security := webkit.Security(webContext)
	webkit.SecureScheme(security, "guigo")
	webkit.CorsScheme(security, "guigo")
	webkit.RegisterScheme(webContext, "guigo", linuxCallbacks.scheme, 0, 0)
	entry := &linuxWebSession{id: uintptr(linuxSessionIDs.Add(1)), dir: dir, webContext: webContext, session: session, refs: 1}
	a.sessions[dir] = entry
	if a.sessionsByID == nil {
		a.sessionsByID = make(map[uintptr]*linuxWebSession)
	}
	a.sessionsByID[entry.id] = entry
	return entry, nil
}

// releaseSession 递减共享WebKit会话引用，归零后释放原生对象与共享过滤器
// 入参: entry 共享会话
func (a *nativeApp) releaseSession(entry *linuxWebSession) {
	if entry == nil {
		return
	}
	entry.refs--
	if entry.refs > 0 {
		return
	}
	delete(a.sessions, entry.dir)
	delete(a.sessionsByID, entry.id)
	releaseSessionNative(entry)
}

// quit 请求退出应用主循环
// 返回: error 投递错误
func (a *nativeApp) quit() error {
	return a.enqueue(a.shutdown)
}

// listWindows 返回当前活动窗口快照
// 返回: []*Window 活动窗口列表
func (a *nativeApp) listWindows() []*Window {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || len(a.windows) == 0 {
		return nil
	}
	result := make([]*Window, 0, len(a.windows))
	for _, w := range a.windows {
		if w.delivered.Load() && !w.isClosed() {
			result = append(result, w.handle)
		}
	}
	return result
}

// newWindow 在固定原生线程创建新的GTK与WebKitGTK窗口并返回句柄
// 入参: ctx 创建上下文, o 窗口选项
// 返回: *Window 窗口句柄, error 创建错误
func (a *nativeApp) newWindow(ctx context.Context, o WindowOptions) (*Window, error) {
	dir, err := resolveUserDataDir(o.UserDataDir, a.options.UserDataDir, a.options.AppID)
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
	o.UserDataDir = dir
	o.LibraryPath = libraryPath
	type windowResult struct {
		win *Window
		err error
	}
	done := make(chan windowResult, 1)
	var state atomic.Int32
	if err = a.enqueueCleanup(func() {
		if state.Load() != 0 {
			return
		}
		fail := func(err error) {
			state.CompareAndSwap(0, 2)
			done <- windowResult{err: err}
		}
		if a.closed || a.quitting {
			fail(ErrClosed)
			return
		}
		if err := ctx.Err(); err != nil {
			fail(err)
			return
		}
		if err := a.ensureWebKit(o.LibraryPath); err != nil {
			fail(err)
			return
		}
		sessionEntry, err := a.acquireSession(dir)
		if err != nil {
			fail(err)
			return
		}
		receiveToken := rand.Text()
		n := &nativeWindow{
			app:            a,
			options:        o,
			windowID:       uintptr(linuxWindowIDs.Add(1)),
			titleBarColors: o.TitleBarColors,
			bridgeToken:    rand.Text(),
			receiveToken:   receiveToken,
			receivePrefix:  "window.__guigoReceive?.(" + bridgeScriptQuoted(receiveToken) + ",",
			done:           make(chan struct{}),
			resources:      make(map[uintptr]bool),
			sessionEntry:   sessionEntry,
			iconData:       iconBytes,
			hidden:         o.Hidden,
		}
		n.handle = &Window{native: n}
		n.ctx, n.cancel = context.WithCancel(a.ctx)
		if err := n.setup(dir); err != nil {
			n.destroy()
			fail(err)
			return
		}
		if a.closed || a.quitting {
			n.destroy()
			fail(ErrClosed)
			return
		}
		if err := ctx.Err(); err != nil {
			n.destroy()
			fail(err)
			return
		}
		if !state.CompareAndSwap(0, 1) {
			n.destroy()
			return
		}
		n.delivered.Store(true)
		n.startTitleCallbacks()
		n.maybeLoadEntry()
		done <- windowResult{win: n.handle}
	}, func() {
		if state.CompareAndSwap(0, 2) {
			done <- windowResult{err: ErrClosed}
		}
	}); err != nil {
		return nil, err
	}
	select {
	case res := <-done:
		return res.win, res.err
	case <-ctx.Done():
		if state.CompareAndSwap(0, 2) {
			return nil, ctx.Err()
		}
		select {
		case res := <-done:
			return res.win, res.err
		case <-a.done:
			return nil, ErrClosed
		}
	case <-a.done:
		if state.CompareAndSwap(0, 2) {
			return nil, ErrClosed
		}
		select {
		case res := <-done:
			return res.win, res.err
		default:
			return nil, ErrClosed
		}
	}
}

// isClosed 查询应用是否已关闭
// 返回: bool 是否已关闭
func (a *nativeApp) isClosed() bool {
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	return closed
}

// enqueue 将操作交给固定原生线程
// 入参: fn 原生操作
// 返回: error 关闭错误
func (a *nativeApp) enqueue(fn func()) error {
	return a.enqueueCleanup(fn, nil)
}

// enqueueCleanup 将操作及资源释放函数交给固定原生线程
// 入参: fn 原生操作, discard 关闭时的清理操作
// 返回: error 关闭错误
func (a *nativeApp) enqueueCleanup(fn, discard func()) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return ErrClosed
	}
	a.queue.push(linuxJob{run: fn, discard: discard})
	if a.source == 0 {
		a.source = glib.Idle(0, linuxCallbacks.tick, a.appID, 0)
	}
	return nil
}

// invoke 同步等待固定原生线程执行操作并返回结果
// 入参: fn 原生操作
// 返回: error 执行或关闭错误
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

// fail 在原生主线程记录首个致命错误并退出应用循环
// 入参: err 致命错误
func (a *nativeApp) fail(err error) {
	if a.err == nil {
		a.err = err
	}
	a.shutdown()
}

// shutdown 释放全部托管托盘、窗口与对话框，在模态结束后退出应用主循环
func (a *nativeApp) shutdown() {
	a.mu.Lock()
	first := !a.closed
	a.closed = true
	a.quitting = true
	work := a.queue.drainAll()
	a.drain = nil
	source := a.source
	a.source = 0
	var live []*nativeWindow
	for _, w := range a.windows {
		live = append(live, w)
	}
	a.mu.Unlock()
	if source != 0 {
		glib.SourceRemove(source)
	}
	for _, job := range work {
		if job.discard != nil {
			job.discard()
		}
	}
	if first {
		for _, tray := range a.trays {
			tray.release()
		}
		for _, w := range live {
			w.destroy()
		}
		a.cancel()
		close(a.done)
		for _, d := range a.dialogsPending {
			glib.Cancel(d.cancel)
		}
	}
	if a.printModalDepth > 0 {
		a.quitPending = true
		return
	}
	if len(a.dialogsPending) == 0 {
		if a.dialogShutdownTimer != 0 {
			glib.SourceRemove(a.dialogShutdownTimer)
			a.dialogShutdownTimer = 0
		}
		if a.gtkReady {
			for range 64 {
				if glib.ContextIteration(0, 0) == 0 {
					break
				}
			}
		}
		glib.LoopQuit(a.loop)
		return
	}
	if a.dialogShutdownTimer == 0 {
		a.dialogShutdownTimer = glib.Timeout(0, 1500, linuxCallbacks.dialogShutdown, a.appID, 0)
	}
}

// handleSystemThemeChanged 排队在原生主线程同步窗口深浅色外观并通知应用主题监听回调
func (a *nativeApp) handleSystemThemeChanged() {
	_ = a.enqueue(a.syncSystemTheme)
}

// syncGTKPreferDark 按当前活动窗口明暗状态按需同步GTK全局深色偏好，混合明暗时回退跟随系统
// 入参: sysDark 系统深色外观偏好
func (a *nativeApp) syncGTKPreferDark(sysDark bool) {
	if !a.gtkReady || gtk.SettingsDefault == nil || glib.ValueInit == nil || glib.ValueBool == nil || glib.SetProperty == nil || glib.ValueUnset == nil {
		return
	}
	var darkCount, lightCount int
	for _, w := range a.windows {
		if w.isClosed() || w.window == 0 {
			continue
		}
		dark := sysDark
		if w.titleBarColors != (TitleBarColors{}) {
			dark = titleBarColorsDark(w.titleBarColors)
		}
		if dark {
			darkCount++
		} else {
			lightCount++
		}
	}
	preferDark := sysDark
	if darkCount > 0 && lightCount == 0 {
		preferDark = true
	} else if lightCount > 0 && darkCount == 0 {
		preferDark = false
	}
	if a.preferDarkApplied && a.preferDarkValue == preferDark {
		return
	}
	settings := gtk.SettingsDefault()
	if settings == 0 {
		return
	}
	var value nativeValue
	glib.ValueInit(&value, glibTypeBoolean)
	glib.ValueBool(&value, linuxBool(preferDark))
	glib.SetProperty(settings, "gtk-application-prefer-dark-theme", &value)
	glib.ValueUnset(&value)
	a.preferDarkApplied = true
	a.preferDarkValue = preferDark
}

// syncSystemTheme 刷新跟随系统配色的GTK窗口设置并在深浅色状态变化时异步触发回调
func (a *nativeApp) syncSystemTheme() {
	if a.isClosed() {
		return
	}
	dark := systemDark()
	if a.gtkReady {
		for _, w := range a.windows {
			if !w.isClosed() && w.titleBarColors == (TitleBarColors{}) {
				w.titleMetricsValid = false
				w.applyWindowTheme(dark)
				w.queueTitleInfo()
			}
		}
		a.syncGTKPreferDark(dark)
	}
	if a.systemThemeKnown && dark == a.lastSystemDark {
		return
	}
	a.lastSystemDark = dark
	a.systemThemeKnown = true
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
// 入参: err 异步错误
func (a *nativeApp) reportError(err error) {
	if err != nil && a.options.OnError != nil {
		go func() {
			defer func() { _ = recover() }()
			a.options.OnError(err)
		}()
	}
}

// startExternalFilter 为共享会话启动一次性外网拦截过滤器加载，缺失加载接口时回退编译保存
func (s *linuxWebSession) startExternalFilter() {
	s.filterStore = webkit.FilterStoreNew(filepath.Join(s.dir, "filters"))
	if s.filterStore == 0 {
		s.finishFilter(0, nil)
		return
	}
	s.filterLoading = true
	s.filterCancel = glib.CancelNew()
	if webkit.FilterLoad != nil && webkit.FilterLoadFinish != nil {
		webkit.FilterLoad(s.filterStore, linuxBlockExternalFilterID, s.filterCancel, linuxCallbacks.filterLoaded, s.id)
		return
	}
	s.saveExternalFilter()
}

// saveExternalFilter 编译并持久化会话级外网拦截规则过滤器
func (s *linuxWebSession) saveExternalFilter() {
	rules := []byte(linuxBlockExternalRules)
	bytesObj := glib.BytesNew(unsafe.Pointer(&rules[0]), uintptr(len(rules)))
	runtime.KeepAlive(rules)
	if bytesObj == 0 {
		s.finishFilter(0, nil)
		return
	}
	webkit.FilterSave(s.filterStore, linuxBlockExternalFilterID, bytesObj, s.filterCancel, linuxCallbacks.filterSaved, s.id)
	glib.BytesUnref(bytesObj)
}

// finishFilter 保存会话级共享过滤器并无缝挂接到所有等待中的活动窗口
// 入参: filter 已就绪的过滤器对象, err 非取消失败错误
func (s *linuxWebSession) finishFilter(filter uintptr, err error) {
	s.filterLoading = false
	s.filterReady = true
	if filter != 0 {
		if s.filter != 0 {
			webkit.FilterUnref(s.filter)
		}
		s.filter = filter
	}
	if s.filterCancel != 0 {
		glib.Unref(s.filterCancel)
		s.filterCancel = 0
	}
	if s.filterStore != 0 {
		glib.Unref(s.filterStore)
		s.filterStore = 0
	}
	waiters := s.filterWaiters
	s.filterWaiters = nil
	for _, w := range waiters {
		if w.isClosed() {
			continue
		}
		if s.filter != 0 && w.manager != 0 {
			webkit.AddFilter(w.manager, s.filter)
		} else if err != nil {
			w.reportError(err)
		}
	}
}

// push 非阻塞追加原始页面消息并按需拉起窗口专属FIFO解码工作Goroutine
// 入参: item 原始消息载荷, runner 后台解码与路由回调
// 返回: bool 是否成功入队
func (q *linuxWebMessageQueue) push(item linuxWebMessageItem, runner func(linuxWebMessageItem)) bool {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		releaseLinuxMsgBuffer(item.buf)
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
func (q *linuxWebMessageQueue) loop(runner func(linuxWebMessageItem)) {
	for {
		q.mu.Lock()
		if q.closed {
			leftover := q.items
			q.items = nil
			q.drain = nil
			q.mu.Unlock()
			for _, item := range leftover {
				releaseLinuxMsgBuffer(item.buf)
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
func (q *linuxWebMessageQueue) close() {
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
		releaseLinuxMsgBuffer(item.buf)
	}
}

// setup 在固定原生线程构建GTK窗口、WebKit视图、外网拦截及事件路由
// 入参: dir 数据目录绝对路径
// 返回: error 创建错误
func (n *nativeWindow) setup(dir string) error {
	a := n.app
	n.manager = webkit.ManagerNew()
	glib.Connect(n.manager, "script-message-received::guigo", linuxCallbacks.message, 0, 0, 0)
	if webkit.RegisterMessage(n.manager, "guigo", 0) == 0 {
		return errors.New("register script message handler")
	}
	script := webkit.ScriptNew(linuxBridgeScript(n.bridgeToken, n.receiveToken), 1, 0, 0, 0)
	webkit.AddScript(n.manager, script)
	webkit.ScriptUnref(script)
	if !n.options.DevTools {
		shortcutScript := webkit.ScriptNew(linuxDesktopShortcutScript, 0, 0, 0, 0)
		webkit.AddScript(n.manager, shortcutScript)
		webkit.ScriptUnref(shortcutScript)
	}
	n.view = n.newView()
	if n.view == 0 {
		return errors.New("create WebKitGTK view")
	}
	glib.Sink(n.view)
	n.configureViewSettings()
	n.applyBackgroundColor()
	n.window = gtk.WindowNew()
	glib.Ref(n.window)
	gtk.Title(n.window, n.options.Title)
	gtk.Size(n.window, int32(n.options.Width), int32(n.options.Height))
	gtk.Minimum(n.view, int32(n.options.MinWidth), int32(n.options.MinHeight))
	gtk.Resizable(n.window, linuxBool(!n.options.FixedSize))
	a.mu.Lock()
	a.windows[n.windowID] = n
	a.mu.Unlock()
	a.windowsByWidget[n.window] = n
	a.windowsByView[n.view] = n
	a.windowsByManager[n.manager] = n
	n.initTitleBar()
	if len(n.iconData) != 0 {
		var err error
		n.iconDir, err = linuxIconDirectory()
		if err != nil {
			return err
		}
		iconName := filepath.Base(n.iconDir)
		if err = os.WriteFile(filepath.Join(n.iconDir, iconName+".png"), n.iconData, 0600); err != nil {
			return err
		}
		gtk.IconPath(gtk.IconTheme(gtk.Display(n.window)), n.iconDir)
		gtk.IconName(n.window, iconName)
	}
	glib.Connect(n.window, "close-request", linuxCallbacks.closing, 0, 0, 0)
	glib.Connect(n.view, "close", linuxCallbacks.closed, 0, 0, 0)
	glib.Connect(n.view, "load-changed", linuxCallbacks.loaded, 0, 0, 0)
	glib.Connect(n.view, "load-failed", linuxCallbacks.loadFailed, 0, 0, 0)
	glib.Connect(n.view, "decide-policy", linuxCallbacks.policy, 0, 0, 0)
	glib.Connect(n.view, "web-process-terminated", linuxCallbacks.failed, 0, 0, 0)
	glib.Connect(n.view, "notify::is-web-process-responsive", linuxCallbacks.responsive, 0, 0, 0)
	if !n.options.DevTools {
		glib.Connect(n.view, "context-menu", linuxCallbacks.contextMenu, 0, 0, 0)
	}
	if n.options.OnDrop != nil {
		target := gtk.DropNew(gtk.DropType(), 1)
		n.dropTarget = target
		a.windowsByDrop[target] = n
		gtk.ControllerPhase(target, 1)
		glib.Connect(target, "drop", linuxCallbacks.drop, 0, 0, 0)
		gtk.AddController(n.view, target)
	}
	n.newPage()
	n.attachExternalFilter()
	return nil
}

// attachExternalFilter 绑定会话级共享外网拦截过滤器，已就绪时零IO零编译直接安装
func (n *nativeWindow) attachExternalFilter() {
	s := n.sessionEntry
	if s == nil {
		return
	}
	if s.filterReady {
		if s.filter != 0 {
			webkit.AddFilter(n.manager, s.filter)
		}
		return
	}
	s.filterWaiters = append(s.filterWaiters, n)
	if !s.filterLoading {
		s.startExternalFilter()
	}
}

// destroy 在固定原生线程释放单个窗口及其GTK与WebKit资源，不影响应用和其他窗口
func (n *nativeWindow) destroy() {
	n.mu.Lock()
	first := !n.closed
	n.closed = true
	n.mu.Unlock()
	a := n.app
	if first {
		n.clearCloseTimer()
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
		linuxPrintOperations.Range(func(key, value any) bool {
			if value.(*linuxPrintOperation).owner == n {
				linuxEndPrint(key.(uintptr), ErrClosed)
			}
			return true
		})
		n.printTrack.closeAll()
		if n.startupTimer != 0 {
			glib.SourceRemove(n.startupTimer)
			n.startupTimer = 0
		}
		for _, d := range a.dialogsPending {
			if d.owner == n {
				glib.Cancel(d.cancel)
			}
		}
		for request := range n.resources {
			n.finishResponse(request, 499, nil)
		}
	}
	if n.printModalDepth > 0 {
		n.destroyPending = true
		return
	}
	if n.window != 0 || n.view != 0 || n.manager != 0 || n.sessionEntry != nil {
		a.mu.Lock()
		delete(a.windows, n.windowID)
		a.mu.Unlock()
		if n.window != 0 {
			delete(a.windowsByWidget, n.window)
		}
		if n.view != 0 {
			delete(a.windowsByView, n.view)
		}
		if n.manager != 0 {
			delete(a.windowsByManager, n.manager)
		}
		if n.dropTarget != 0 {
			delete(a.windowsByDrop, n.dropTarget)
			n.dropTarget = 0
		}
		if n.captionOverlay != 0 {
			delete(a.windowsByOverlay, n.captionOverlay)
			n.captionOverlay = 0
		}
		if n.dragOverlay != 0 {
			delete(a.windowsByOverlay, n.dragOverlay)
			n.dragOverlay = 0
		}
		for i, controls := range n.captionControls {
			if controls != 0 {
				delete(a.windowsByControl, controls)
				n.captionControls[i] = 0
			}
		}
		n.freeTitleBarColors()
		n.freeThemeStyle()
		if n.window != 0 {
			gtk.Destroy(n.window)
			glib.Unref(n.window)
			n.window = 0
		}
		if a.gtkReady && !a.isClosed() {
			a.syncGTKPreferDark(systemDark())
		}
		if n.view != 0 {
			glib.Unref(n.view)
			n.view = 0
		}
		if n.manager != 0 {
			glib.Unref(n.manager)
			n.manager = 0
		}
		if n.iconDir != "" {
			_ = os.RemoveAll(n.iconDir)
			n.iconDir = ""
		}
		sessionEntry := n.sessionEntry
		n.sessionEntry = nil
		a.releaseSession(sessionEntry)
		if n.delivered.Load() && !n.onCloseSent && n.options.OnClose != nil {
			n.onCloseSent = true
			onClose := n.options.OnClose
			a.closeWG.Add(1)
			go func() {
				defer a.closeWG.Done()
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
}

// maybeLoadEntry 立即启动本地同源入口页导航，不串行等待外网过滤规则异步加载或编译
func (n *nativeWindow) maybeLoadEntry() {
	if n.isClosed() || n.entryLoaded || n.view == 0 {
		return
	}
	n.entryLoaded = true
	entryURL := resourceURL(n.options.EntryPath)
	n.navigating = true
	n.navigatingURI = stripFragment(entryURL)
	n.startupTimer = glib.Timeout(0, 30000, linuxCallbacks.startup, n.windowID, 0)
	webkit.Load(n.view, entryURL)
}

// applyBackgroundColor 将已校验的CSS十六进制底色应用至WebKit视图以消除冷启动闪白
func (n *nativeWindow) applyBackgroundColor() {
	if n.options.BackgroundColor == "" || n.view == 0 || webkit.SetBackgroundColor == nil {
		return
	}
	c, ok := parseHexColor(n.options.BackgroundColor)
	if !ok {
		return
	}
	rgba := linuxRGBA{
		Red:   float32(c.r) / 255,
		Green: float32(c.g) / 255,
		Blue:  float32(c.b) / 255,
		Alpha: float32(c.a) / 255,
	}
	webkit.SetBackgroundColor(n.view, &rgba)
}

// configureViewSettings 配置WebKitGTK桌面应用设置，关闭滑动导航、按安全策略配置硬件加速并按选项控制开发者工具
func (n *nativeWindow) configureViewSettings() {
	settings := webkit.ViewSettings(n.view)
	if settings == 0 {
		return
	}
	webkit.SetDevTools(settings, linuxBool(n.options.DevTools))
	if webkit.SetSwipeNav != nil {
		webkit.SetSwipeNav(settings, 0)
	}
	if webkit.SetHardwareAccel != nil {
		webkit.SetHardwareAccel(settings, linuxHardwareAccelPolicy())
	}
}

// newView 使用固定参数属性接口创建浏览器对象
// 返回: uintptr 浏览器对象
func (n *nativeWindow) newView() uintptr {
	names := [][]byte{[]byte("web-context\x00"), []byte("network-session\x00"), []byte("user-content-manager\x00")}
	pointers := [3]*byte{&names[0][0], &names[1][0], &names[2][0]}
	objects := [3]uintptr{n.sessionEntry.webContext, n.sessionEntry.session, n.manager}
	var values [3]nativeValue
	for i := range values {
		glib.ValueInit(&values[i], 80)
		glib.ValueObject(&values[i], objects[i])
		defer glib.ValueUnset(&values[i])
	}
	return glib.ObjectNew(webkit.ViewType(), 3, &pointers[0], &values[0])
}

// isClosed 查询窗口是否已关闭
// 返回: bool 是否已关闭
func (n *nativeWindow) isClosed() bool {
	n.mu.Lock()
	closed := n.closed
	n.mu.Unlock()
	return closed
}

// enqueue 将窗口操作交给固定原生线程
// 入参: fn 原生操作
// 返回: error 关闭错误
func (n *nativeWindow) enqueue(fn func()) error {
	return n.enqueueCleanup(fn, nil)
}

// enqueueCleanup 将带有取消清理的窗口操作交给固定原生线程
// 入参: fn 原生操作, discard 关闭时的清理操作
// 返回: error 关闭错误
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

// invoke 同步等待窗口操作在原生主线程执行完成
// 入参: fn 原生操作
// 返回: error 执行或关闭错误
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

// newPage 更新页面上下文及调用队列
func (n *nativeWindow) newPage() {
	if n.pageCancel != nil {
		n.pageCancel()
	}
	n.pageCtx, n.pageCancel = context.WithCancel(n.ctx)
	n.calls = newCallQueue(n.pageCtx)
	n.generation++
	n.ready = false
	n.events.setReady(false)
}

// setUnresponsive 在GTK主线程同步更新窗口无响应状态及其原子镜像
// 入参: value 是否无响应
func (n *nativeWindow) setUnresponsive(value bool) {
	n.unresponsive = value
	n.unresponsiveFlag.Store(value)
}

// markResponsiveAsync 在后台Goroutine完成鉴权后按需投递至GTK主线程复位无响应状态
func (n *nativeWindow) markResponsiveAsync() {
	if !n.unresponsiveFlag.Load() {
		return
	}
	if n.app == nil {
		n.unresponsiveFlag.Store(false)
		return
	}
	_ = n.enqueue(func() {
		n.setUnresponsive(false)
	})
}

// acquireReceiveScript 复用池化缓冲构造以零结尾的页面消息投递脚本字节，免purego堆复制
// 入参: raw JSON消息字节
// 返回: *linuxByteBuffer 池化脚本缓冲，末尾附带零终止符
func (n *nativeWindow) acquireReceiveScript(raw []byte) *linuxByteBuffer {
	prefix := n.receivePrefix
	if prefix == "" {
		prefix = "window.__guigoReceive?.(" + bridgeScriptQuoted(n.receiveToken) + ","
	}
	buf := acquireLinuxScriptBuffer()
	need := len(prefix) + len(raw) + 2
	if cap(buf.data) < need {
		buf.data = make([]byte, 0, need)
	}
	buf.data = append(buf.data, prefix...)
	buf.data = append(buf.data, raw...)
	buf.data = append(buf.data, ')', 0)
	return buf
}

// evaluateBuffer 在原生主线程以零字符串拷贝指针方式执行池化脚本缓冲
// 入参: buf 末尾含零终止符的池化脚本缓冲
func (n *nativeWindow) evaluateBuffer(buf *linuxByteBuffer) {
	if buf == nil || len(buf.data) <= 1 || n.view == 0 {
		return
	}
	webkit.Evaluate(n.view, &buf.data[0], int64(len(buf.data)-1), 0, 0, 0, 0, 0)
	runtime.KeepAlive(buf)
}

// enqueueReply 将已编码的RPC响应压入窗口微批合包队列（小回复写入连续环形字节Arena）并唤醒后台双缓冲预编码循环
// 入参: generation 页面代际, jb 池化JSON编码缓冲, raw 已编码JSON字节, cancelQueue 失败待取消调用队列, cancelID 失败待取消调用标识
func (n *nativeWindow) enqueueReply(generation uint64, jb *jsonBuffer, raw []byte, cancelQueue *callQueue, cancelID string) {
	if n.isClosed() {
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

// flushReplies 在后台Goroutine微批合并并发RPC响应、预拼装脚本缓冲并串行投递GTK主线程，释放GTK主线程开销
// 入参: notify 入队唤醒通道, posted GTK投递完成回执通道, stop 窗口关闭停止通道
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
			if n.isClosed() {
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
			scriptBuf := n.acquireReceiveScript(raw)
			releaseJSONBuffer(jb)
			n.replies.releaseBatch(batch, false)
			if err := n.enqueueCleanup(func() {
				defer releaseLinuxScriptBuffer(scriptBuf)
				defer signalPosted()
				if !n.isClosed() && n.view != 0 && generation == n.generation && n.pageCtx != nil && n.pageCtx.Err() == nil {
					n.evaluateBuffer(scriptBuf)
				} else {
					cancelAcks(acks)
				}
			}, func() {
				releaseLinuxScriptBuffer(scriptBuf)
				cancelAcks(acks)
				signalPosted()
			}); err != nil {
				releaseLinuxScriptBuffer(scriptBuf)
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

// evaluateEnvelopeAsync 在后台完成信封JSON编码，reply类型接入微批合包，其余控制信封直接拼接脚本投递GTK主线程执行
// 入参: generation 页面代际, reply 待发送信封, cancelQueue 失败待取消调用队列, cancelID 失败待取消调用标识
func (n *nativeWindow) evaluateEnvelopeAsync(generation uint64, reply envelope, cancelQueue *callQueue, cancelID string) {
	jb, raw, _ := marshalReplyBuffer(reply)
	if reply.Type == "reply" {
		n.enqueueReply(generation, jb, raw, cancelQueue, cancelID)
		return
	}
	scriptBuf := n.acquireReceiveScript(raw)
	releaseJSONBuffer(jb)
	err := n.enqueueCleanup(func() {
		defer releaseLinuxScriptBuffer(scriptBuf)
		if !n.isClosed() && generation == n.generation && n.pageCtx != nil && n.pageCtx.Err() == nil {
			n.evaluateBuffer(scriptBuf)
		} else if cancelQueue != nil {
			cancelQueue.remove(cancelID)
		}
	}, func() {
		releaseLinuxScriptBuffer(scriptBuf)
		if cancelQueue != nil {
			cancelQueue.remove(cancelID)
		}
	})
	if err != nil {
		releaseLinuxScriptBuffer(scriptBuf)
		if cancelQueue != nil {
			cancelQueue.remove(cancelID)
		}
	}
}

// runWebMessageCall 在后台Goroutine执行业务调用并将结果池化编码后接入微批合包队列投递GTK主线程发送
// 入参: calls 页面调用队列, call 待执行调用, generation 页面代际, id 调用标识
func (n *nativeWindow) runWebMessageCall(calls *callQueue, call *pendingCall, generation uint64, id string) {
	reply := calls.run(call, n.options.Bindings, nil, 0)
	var cancelQueue *callQueue
	jb, raw, ok := marshalReplyBuffer(reply)
	if reply.NeedAck {
		if !ok {
			calls.finish(call)
		} else {
			cancelQueue = calls
		}
	}
	n.enqueueReply(generation, jb, raw, cancelQueue, id)
}

// handleWebMessage 在后台工作Goroutine执行JSON反序列化、凭据校验与命令路由
// 入参: item 原始页面消息项
func (n *nativeWindow) handleWebMessage(item linuxWebMessageItem) {
	var received struct {
		envelope
		Token string `json:"token"`
	}
	unmarshalErr := json.Unmarshal(item.buf.data, &received)
	releaseLinuxMsgBuffer(item.buf)
	if unmarshalErr != nil {
		n.reportError(unmarshalErr)
		return
	}
	if subtle.ConstantTimeCompare([]byte(received.Token), []byte(n.bridgeToken)) != 1 {
		return
	}
	if n.isClosed() {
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
			n.evaluateEnvelopeAsync(item.generation, envelope{Type: "reply", ID: message.ID, Error: err.Error()}, nil, "")
			return
		}
		if message.Binary {
			n.evaluateEnvelopeAsync(item.generation, envelope{Type: "upload", ID: message.ID}, calls, message.ID)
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

// flushEvents 在后台Goroutine合并事件批、预拼装脚本缓冲并串行投递GTK主线程，释放GTK主线程开销
// 入参: notify 入队唤醒通道, posted GTK投递完成回执通道, stop 窗口关闭停止通道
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
			if n.isClosed() {
				return
			}
			batch, generation := n.events.drainBatchGen()
			if len(batch) == 0 {
				break
			}
			jb, raw := buildEventBatchBuffer(batch)
			scriptBuf := n.acquireReceiveScript(raw)
			releaseJSONBuffer(jb)
			n.events.recycleBatch(batch)
			if err := n.enqueueCleanup(func() {
				defer releaseLinuxScriptBuffer(scriptBuf)
				defer signalPosted()
				if !n.isClosed() && n.view != 0 && n.ready && generation == n.generation {
					n.evaluateBuffer(scriptBuf)
				}
			}, func() {
				releaseLinuxScriptBuffer(scriptBuf)
				signalPosted()
			}); err != nil {
				releaseLinuxScriptBuffer(scriptBuf)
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

// activate 首次显示后请求桌面恢复最小化窗口并激活
// 返回: error 请求投递错误
func (n *nativeWindow) activate() error {
	return n.enqueue(func() {
		n.hidden = false
		if !n.shown {
			return
		}
		gtk.Unminimize(n.window)
		gtk.Present(n.window)
	})
}

// hide 隐藏窗口并保留首次加载前的显隐意图
// 返回: error 请求投递错误
func (n *nativeWindow) hide() error {
	return n.enqueue(func() {
		n.hidden = true
		gtk.Visible(n.window, 0)
	})
}

// close 请求执行窗口关闭检查
// 返回: error 关闭错误
func (n *nativeWindow) close() error {
	return n.enqueue(n.requestClose)
}

// clearCloseTimer 取消并清空TryClose超时兜底定时器
func (n *nativeWindow) clearCloseTimer() {
	if n.closeTimer != 0 {
		if glib.SourceRemove != nil {
			glib.SourceRemove(n.closeTimer)
		}
		n.closeTimer = 0
	}
}

// handleProcessFailed 报告渲染进程异常终止，在销毁窗口前先同步完成OnProcessFailed且避免主线程重入死锁
// 入参: err 进程异常错误
func (n *nativeWindow) handleProcessFailed(err error) {
	if n.isClosed() || n.processFailing {
		return
	}
	n.processFailing = true
	n.clearCloseTimer()
	n.closeRequested = false
	if n.pageCancel != nil {
		n.pageCancel()
	}
	n.reportError(err)
	onProcessFailed := n.options.OnProcessFailed
	if onProcessFailed == nil {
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
		_ = n.enqueue(n.destroy)
	}()
}

// tryClose 触发WebKit关闭检查并安装超时状态检查定时器，确认无响应时立即销毁
func (n *nativeWindow) tryClose() {
	if n.isClosed() {
		return
	}
	if n.view == 0 || n.processFailing || n.unresponsive || (webkit.Responsive != nil && webkit.Responsive(n.view) == 0) {
		n.clearCloseTimer()
		n.closeRequested = false
		n.destroy()
		return
	}
	n.clearCloseTimer()
	n.closeRequested = true
	if glib.Timeout != nil {
		n.closeTimer = glib.Timeout(0, linuxCloseTimeoutMS, linuxCallbacks.closeTimeout, n.windowID, 0)
	}
	webkit.TryClose(n.view)
}

// requestClose 异步检查业务关闭回调，无响应或进程异常时直接销毁，否则触发beforeunload并限时检查响应状态
func (n *nativeWindow) requestClose() {
	if n.isClosed() {
		return
	}
	if n.ctx.Err() != nil || n.view == 0 || n.processFailing {
		n.destroy()
		return
	}
	if n.closing {
		n.closePending = true
		return
	}
	if webkit.Responsive != nil {
		n.setUnresponsive(webkit.Responsive(n.view) == 0)
	}
	if n.closeRequested {
		if n.unresponsive {
			n.clearCloseTimer()
			n.closeRequested = false
			n.destroy()
		}
		return
	}
	if n.unresponsive {
		n.destroy()
		return
	}
	if n.options.OnClosing == nil {
		n.tryClose()
		return
	}
	n.closing = true
	go func() {
		allow := true
		func() {
			defer func() {
				if v := recover(); v != nil {
					allow = false
					n.reportError(fmt.Errorf("OnClosing panic: %v", v))
				}
			}()
			allow = n.options.OnClosing(n.ctx)
		}()
		_ = n.enqueue(func() {
			n.closing = false
			if n.isClosed() {
				return
			}
			pending := n.closePending
			n.closePending = false
			if !allow {
				if pending {
					n.requestClose()
				}
				return
			}
			n.tryClose()
		})
	}()
}

// setTitle 修改原生窗口标题
// 入参: title 标题
// 返回: error 关闭错误
func (n *nativeWindow) setTitle(title string) error {
	return n.invoke(func() error {
		gtk.Title(n.window, title)
		return nil
	})
}

// setSize 按约束设置窗口尺寸
// 入参: width 宽度, height 高度
// 返回: error 关闭错误
func (n *nativeWindow) setSize(width, height int) error {
	width, height = clampWindowSize(n.options, width, height)
	return n.invoke(func() error {
		gtk.Size(n.window, int32(width), int32(height))
		return nil
	})
}

// initTitleBar 在单个WebView上方叠放原生控件并保留GTK客户区装饰
func (n *nativeWindow) initTitleBar() {
	a := n.app
	if n.options.TitleBar == TitleBarContent {
		titlebar := gtk.BoxNew(0, 0)
		gtk.Titlebar(n.window, titlebar)
		gtk.Visible(titlebar, 0)
		n.dragOverlay = gtk.OverlayNew()
		a.windowsByOverlay[n.dragOverlay] = n
		gtk.OverlayChild(n.dragOverlay, n.view)
		n.captionOverlay = gtk.OverlayNew()
		a.windowsByOverlay[n.captionOverlay] = n
		gtk.OverlayChild(n.captionOverlay, n.dragOverlay)
		for side := range n.captionControls {
			controls := gtk.WindowControls(int32(side))
			n.captionControls[side] = controls
			a.windowsByControl[controls] = n
			gtk.OverlayAdd(n.captionOverlay, controls)
			glib.Connect(controls, "notify::empty", linuxCallbacks.titleChanged, 0, 0, 0)
		}
		n.initTitleBarColors()
		glib.Connect(n.captionOverlay, "get-child-position", linuxCallbacks.titlePosition, 0, 0, 0)
		glib.Connect(n.dragOverlay, "get-child-position", linuxCallbacks.dragPosition, 0, 0, 0)
		gtk.Child(n.window, n.captionOverlay)
	} else {
		gtk.Child(n.window, n.view)
		n.syncDarkTheme()
	}
	glib.Connect(n.window, "notify::is-active", linuxCallbacks.titleChanged, 0, 0, 0)
	glib.Connect(n.window, "notify::maximized", linuxCallbacks.titleChanged, 0, 0, 0)
	glib.Connect(n.window, "notify::scale-factor", linuxCallbacks.titleChanged, 0, 0, 0)
	n.updateTitleInfo()
}

// applyWindowTheme 为当前窗口维护专属明暗CSS类并注入完整窗口级配色规则
// 入参: sysDark 系统深色外观偏好
func (n *nativeWindow) applyWindowTheme(sysDark bool) {
	if n.window == 0 {
		return
	}
	dark := sysDark
	if n.titleBarColors != (TitleBarColors{}) {
		dark = titleBarColorsDark(n.titleBarColors)
	}
	winClass := fmt.Sprintf("guigo-window-%x", n.window)
	if gtk.CSSClass != nil {
		gtk.CSSClass(n.window, winClass)
		if dark {
			if gtk.CSSRemoveClass != nil {
				gtk.CSSRemoveClass(n.window, "guigo-light")
			}
			gtk.CSSClass(n.window, "guigo-dark")
		} else {
			if gtk.CSSRemoveClass != nil {
				gtk.CSSRemoveClass(n.window, "guigo-dark")
			}
			gtk.CSSClass(n.window, "guigo-light")
		}
	}
	n.freeThemeStyle()
	if gtk.CSSProviderNew == nil || gtk.CSSLoad == nil || gtk.CSSAdd == nil || gtk.Display == nil {
		return
	}
	display := gtk.Display(n.window)
	if display == 0 {
		return
	}
	provider := gtk.CSSProviderNew()
	if provider == 0 {
		return
	}
	css := linuxWindowThemeCSS(winClass, n.titleBarColors, dark)
	gtk.CSSLoad(provider, css, int64(len(css)))
	gtk.CSSAdd(display, provider, 600)
	n.themeStyle, n.themeDisplay = provider, display
}

// syncDarkTheme 同步当前窗口级深浅色CSS规则并按需协调应用级GTK深色偏好
func (n *nativeWindow) syncDarkTheme() {
	if n.window == 0 {
		return
	}
	sysDark := systemDark()
	n.applyWindowTheme(sysDark)
	if n.app != nil {
		n.app.syncGTKPreferDark(sysDark)
	}
}

// freeThemeStyle 移除当前窗口专属的局部主题样式提供者并释放引用
func (n *nativeWindow) freeThemeStyle() {
	if n.themeStyle != 0 {
		if gtk.CSSRemove != nil && n.themeDisplay != 0 {
			gtk.CSSRemove(n.themeDisplay, n.themeStyle)
		}
		if glib.Unref != nil {
			glib.Unref(n.themeStyle)
		}
		n.themeStyle, n.themeDisplay = 0, 0
	}
}

// initTitleBarColors 同步当前窗口深浅色局部样式并为窗口按钮附加配色，不改动主题按钮的尺寸和交互状态
func (n *nativeWindow) initTitleBarColors() {
	n.syncDarkTheme()
	colors := n.titleBarColors
	if colors == (TitleBarColors{}) {
		return
	}
	n.captionStyle, n.captionDisplay = gtk.CSSProviderNew(), gtk.Display(n.window)
	class := fmt.Sprintf("guigo-caption-%x", n.window)
	css := fmt.Sprintf(".%s { background-color: %s; color: %s; } .%s:backdrop { background-color: %s; color: %s; } .%s button:not(:hover):not(:active) { color: inherit; }", class, colors.Background, colors.Foreground, class, colors.InactiveBackground, colors.InactiveForeground, class)
	gtk.CSSLoad(n.captionStyle, css, int64(len(css)))
	gtk.CSSAdd(n.captionDisplay, n.captionStyle, 600)
	for _, controls := range n.captionControls {
		if controls != 0 && gtk.CSSClass != nil {
			gtk.CSSClass(controls, class)
		}
	}
}

// freeTitleBarColors 移除显示器上的临时样式并释放当前窗口持有的引用
func (n *nativeWindow) freeTitleBarColors() {
	if n.captionStyle != 0 {
		if n.window != 0 && gtk.CSSRemoveClass != nil {
			class := fmt.Sprintf("guigo-caption-%x", n.window)
			for _, controls := range n.captionControls {
				if controls != 0 {
					gtk.CSSRemoveClass(controls, class)
				}
			}
		}
		gtk.CSSRemove(n.captionDisplay, n.captionStyle)
		glib.Unref(n.captionStyle)
		n.captionStyle, n.captionDisplay = 0, 0
	}
}

// titleBarInfo 读取最后一次GTK布局及窗口状态，不跨线程访问原生对象
// 返回: TitleBarInfo 标题栏信息, error 关闭错误
func (n *nativeWindow) titleBarInfo() (TitleBarInfo, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return TitleBarInfo{}, ErrClosed
	}
	return n.titleInfo, nil
}

// setTitleBarColors 在原生线程更新当前窗口配色并发布标题栏状态
// 入参: colors 已校验的标题栏配色
// 返回: error 模式或调度错误
func (n *nativeWindow) setTitleBarColors(colors TitleBarColors) error {
	return n.invoke(func() error {
		if n.options.TitleBar != TitleBarContent {
			return errors.New("title bar colors require content title bar")
		}
		if n.titleBarColors == colors {
			return nil
		}
		n.freeTitleBarColors()
		n.titleBarColors = colors
		n.titleMetricsValid = false
		n.initTitleBarColors()
		n.updateTitleInfo()
		return nil
	})
}

// setWindowMaterial 保持GTK窗口的纯色背景
// 入参: material 已校验的平台可用材质
// 返回: error 调度错误
func (n *nativeWindow) setWindowMaterial(material WindowMaterial) error {
	return n.invoke(func() error { return nil })
}

// setBackgroundColor 在GTK主线程更新WebKit视图背景色，空值恢复默认纯白底色
// 入参: color 已校验的CSS十六进制颜色或空值
// 返回: error 调度错误
func (n *nativeWindow) setBackgroundColor(color string) error {
	return n.invoke(func() error {
		if n.options.BackgroundColor == color {
			return nil
		}
		n.options.BackgroundColor = color
		if color == "" {
			if n.view != 0 && webkit.SetBackgroundColor != nil {
				rgba := linuxRGBA{Red: 1, Green: 1, Blue: 1, Alpha: 1}
				webkit.SetBackgroundColor(n.view, &rgba)
			}
			return nil
		}
		n.applyBackgroundColor()
		return nil
	})
}

// setDragRegions 将已校验的逻辑像素区域交给GTK原生WindowHandle处理真实输入事件，区域未变直接短路并复用已有控件
// 入参: regions 客户区拖动矩形，空切片清除全部区域
// 返回: error 模式或关闭错误
func (n *nativeWindow) setDragRegions(regions []Rect) error {
	return n.invoke(func() error {
		if n.options.TitleBar != TitleBarContent {
			return errors.New("drag regions require content title bar")
		}
		if slices.Equal(n.dragRegions, regions) {
			return nil
		}
		n.dragRegions = regions
		reused := false
		index := 0
		for _, region := range regions {
			if region.Width == 0 || region.Height == 0 {
				continue
			}
			if index < len(n.dragHandles) {
				if n.dragHandles[index].region != region {
					n.dragHandles[index].region = region
					reused = true
				}
			} else {
				handle := gtk.WindowHandle()
				n.dragHandles = append(n.dragHandles, linuxDragHandle{widget: handle, region: region})
				gtk.OverlayAdd(n.dragOverlay, handle)
			}
			index++
		}
		for i := index; i < len(n.dragHandles); i++ {
			gtk.OverlayRemove(n.dragOverlay, n.dragHandles[i].widget)
		}
		clear(n.dragHandles[index:])
		n.dragHandles = n.dragHandles[:index]
		if reused && n.dragOverlay != 0 && gtk.QueueAllocate != nil {
			gtk.QueueAllocate(n.dragOverlay)
		}
		return nil
	})
}

// measureTitleControls 测量主题和系统按钮布局决定的标题栏逻辑尺寸
// 返回: int32 高度, [2]int32 左右原生控件宽度
func (n *nativeWindow) measureTitleControls() (int32, [2]int32) {
	height := int32(32)
	var widths [2]int32
	for side, controls := range n.captionControls {
		if controls == 0 || gtk.ControlsEmpty(controls) != 0 {
			continue
		}
		var minimum, natural int32
		gtk.Measure(controls, 0, -1, &minimum, &natural, nil, nil)
		widths[side] = max(minimum, natural)
		gtk.Measure(controls, 1, widths[side], &minimum, &natural, nil, nil)
		height = max(height, minimum, natural)
	}
	return height, widths
}

// cachedTitleControls 优先返回缓存的标题栏按钮测量结果，仅在首次或状态变更失效时重新测量
// 返回: int32 高度, [2]int32 左右原生控件宽度
func (n *nativeWindow) cachedTitleControls() (int32, [2]int32) {
	if !n.titleMetricsValid {
		n.titleControlsHeight, n.titleControlsWidths = n.measureTitleControls()
		n.titleMetricsValid = true
	}
	return n.titleControlsHeight, n.titleControlsWidths
}

// titleMetricsDiffer 判断当前测得的标题栏按钮几何是否与已记录状态不同
// 入参: height 按钮栏高度, widths 左右按钮宽度
// 返回: bool 几何是否发生变化
func (n *nativeWindow) titleMetricsDiffer(height int32, widths [2]int32) bool {
	return !n.titleInfoSet || n.titleInfo.Height != float64(height) || n.titleInfo.Left != float64(widths[0]) || n.titleInfo.Right != float64(widths[1])
}

// updateTitleInfo 更新缓存并在后台发送变化通知，避免业务回调阻塞原生线程与无意义重设最小尺寸
func (n *nativeWindow) updateTitleInfo() {
	n.titleUpdatePending = false
	scale := gtk.ScaleFactor(n.window)
	info := TitleBarInfo{Active: gtk.IsActive(n.window) != 0, Maximized: gtk.IsMaximized(n.window) != 0, Material: WindowSolid}
	if n.options.TitleBar == TitleBarContent {
		info.Colors = n.titleBarColors
		height, widths := n.cachedTitleControls()
		info.Height, info.Left, info.Right = float64(height), float64(widths[0]), float64(widths[1])
		minW := widths[0] + widths[1]
		if n.captionOverlay != 0 && (!n.captionMinSet || n.captionMinWidth != minW || n.captionMinHeight != height) {
			gtk.Minimum(n.captionOverlay, minW, height)
			n.captionMinSet = true
			n.captionMinWidth = minW
			n.captionMinHeight = height
		}
	}
	n.mu.Lock()
	if n.closed || n.titleInfoSet && n.titleInfo == info && n.titleScale == scale {
		n.mu.Unlock()
		return
	}
	n.titleInfo, n.titleInfoSet, n.titleScale = info, true, scale
	start := false
	if n.options.OnTitleBarChanged != nil {
		n.titleCallbackPending = true
		start = n.titleCallbacksReady && !n.titleCallbackRunning
		if start {
			n.titleCallbackRunning = true
			n.titleBarWG.Add(1)
		}
	}
	n.mu.Unlock()
	if start {
		go n.deliverTitleInfo()
	}
}

// startTitleCallbacks 开放初始标题栏通知及后续状态的串行投递
func (n *nativeWindow) startTitleCallbacks() {
	n.mu.Lock()
	n.titleCallbacksReady = true
	start := !n.closed && n.titleCallbackPending && !n.titleCallbackRunning
	if start {
		n.titleCallbackRunning = true
		n.titleBarWG.Add(1)
	}
	n.mu.Unlock()
	if start {
		go n.deliverTitleInfo()
	}
}

// deliverTitleInfo 串行通知最新标题栏状态并隔离业务异常，关闭后丢弃未交付状态
func (n *nativeWindow) deliverTitleInfo() {
	defer n.titleBarWG.Done()
	for {
		n.mu.Lock()
		if n.closed || !n.titleCallbackPending || n.ctx.Err() != nil {
			n.titleCallbackRunning = false
			n.titleCallbackPending = false
			n.mu.Unlock()
			return
		}
		info := n.titleInfo
		n.titleCallbackPending = false
		n.mu.Unlock()
		func() {
			defer func() {
				if v := recover(); v != nil {
					n.reportError(fmt.Errorf("OnTitleBarChanged panic: %v", v))
				}
			}()
			n.options.OnTitleBarChanged(info)
		}()
	}
}

// queueTitleInfo 合并同一轮原生状态及布局变化通知
func (n *nativeWindow) queueTitleInfo() {
	if !n.titleUpdatePending {
		n.titleUpdatePending = true
		_ = n.enqueue(n.updateTitleInfo)
	}
}

// reportError 异步报告非致命运行错误并隔离用户回调异常
// 入参: err 异步错误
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
