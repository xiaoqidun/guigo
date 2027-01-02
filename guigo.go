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

// Package guigo 轻量、基于系统 WebView 的 Go 语言图形界面库
package guigo

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 窗口标题栏显示模式常量
const (
	// TitleBarSystem 使用系统标题栏，为默认值
	TitleBarSystem TitleBarMode = "system"
	// TitleBarContent 将内容延伸到标题栏，保留系统窗口按钮
	TitleBarContent TitleBarMode = "content"
)

// 窗口背景材质常量
const (
	// WindowSolid 使用纯色窗口材质，为默认值
	WindowSolid WindowMaterial = "solid"
	// WindowMicaAlt 使用云母Alt窗口材质
	WindowMicaAlt WindowMaterial = "micaAlt"
	// WindowAcrylic 使用亚克力窗口材质
	WindowAcrylic WindowMaterial = "acrylic"
)

// 内部缓冲池上限、主线程单批调度预算、RPC响应微批与连续环形字节Arena常量
const (
	maxPooledJSONBuffer   = 4 << 20
	maxQueuedDrainBatch   = 64
	maxQueuedDrainTime    = 4 * time.Millisecond
	maxRetainedRingCap    = 1024
	maxReplyBatchCount    = 64
	maxReplyBatchBytes    = 2 << 20
	replyCopyThreshold    = 64 << 10
	replyArenaInitCap     = 64 << 10
	maxRetainedReplyArena = 1 << 20
)

// 宿主公开错误值与内部复用对象池
var (
	// ErrUnsupportedPlatform 表示当前平台没有可用宿主实现
	ErrUnsupportedPlatform = errors.New("unsupported platform")
	// ErrCanceled 表示用户取消操作
	ErrCanceled = errors.New("canceled")
	// ErrClosed 表示应用、窗口、托盘或实例已经关闭
	ErrClosed = errors.New("closed")
	// ErrAlreadyRunning 表示当前进程已有活动应用循环
	ErrAlreadyRunning = errors.New("another Run is active")
	// ErrDialogBusy 表示当前宿主已有活动文件对话框
	ErrDialogBusy = errors.New("another dialog is active")
	// ErrRuntimeUnavailable 表示系统原生浏览器或窗口运行时不可用
	ErrRuntimeUnavailable = errors.New("native runtime unavailable")
	// jsonBufferPool 复用关闭HTML转义的JSON编码缓冲
	jsonBufferPool = sync.Pool{
		New: func() any {
			jb := &jsonBuffer{}
			jb.buf.Grow(4096)
			jb.enc = json.NewEncoder(&jb.buf)
			jb.enc.SetEscapeHTML(false)
			return jb
		},
	}
	// invokeResultPool 复用主线程同步调用结果Channel
	invokeResultPool = sync.Pool{
		New: func() any {
			return make(chan error, 1)
		},
	}
)

// HandlerFunc 异步处理页面通过window.guigo.call(name, args, {signal})与window.guigo.callRaw(name, args, {signal})发起的调用
// 支持Blob/ArrayBuffer/TypedArray二进制直传与BridgeError结构化错误，调用结束、取消或页面退出时取消上下文
// call返回带Discard的Result时上下文保持到页面确认接收或取消；callRaw返回带RawBytes或RawParts的Result时以单次HTTP响应直出并在写完后触发Discard
// 入参: ctx 调用上下文, args 已解码参数，二进制为[]byte
// 返回: any 可JSON编码的值或Result, error 错误信息
type HandlerFunc func(context.Context, any) (any, error)

// Result 保存调用结果，RawBytes或RawParts非空时供callRaw单次HTTP响应零拷贝直出原始JSON或二进制载荷，Discard在未交付或原始响应写完后释放资源
type Result struct {
	Value       any
	RawBytes    []byte
	RawParts    [][]byte
	ContentType string
	Header      http.Header
	Discard     func()
}

// TitleBarMode 定义窗口标题栏的显示方式
type TitleBarMode string

// WindowMaterial 定义窗口的背景材质
type WindowMaterial string

// TitleBarColors 定义内容标题栏激活与失焦的前景色及背景色，颜色使用#RRGGBB格式
type TitleBarColors struct {
	Background         string `json:"background"`
	Foreground         string `json:"foreground"`
	InactiveBackground string `json:"inactiveBackground"`
	InactiveForeground string `json:"inactiveForeground"`
}

// Rect 定义二维平面矩形区域，用于逻辑像素拖动区或毫米可打印区域，零宽高表示空矩形
type Rect struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// TitleBarInfo 保存逻辑像素标题栏布局和窗口状态
// Height在系统模式下为零，Left/Right为系统窗口按钮保留宽度，非纯色Material需页面使用透明背景
type TitleBarInfo struct {
	Height    float64        `json:"height"`
	Left      float64        `json:"left"`
	Right     float64        `json:"right"`
	Active    bool           `json:"active"`
	Maximized bool           `json:"maximized"`
	Colors    TitleBarColors `json:"colors"`
	Material  WindowMaterial `json:"material"`
}

// AppOptions 定义应用级原生事件循环宿主、默认资源、单实例入口及生命周期回调
// Run启动时不加载WebView运行时也不创建数据目录，仅在首次创建窗口时按需解析UserDataDir或AppID
// Icon与IconPath互斥，均要求正方形PNG，作为托盘与窗口默认图标
// Instance传入OpenInstance返回的入口并由调用方关闭；OnReady在事件循环就绪后于后台执行，OnClose在宿主退出后执行
// OnSystemThemeChanged在系统深浅色外观切换时异步通知
type AppOptions struct {
	AppID                string
	UserDataDir          string
	LibraryPath          string
	Icon                 []byte
	IconPath             string
	Instance             *Instance
	OnReady              func(*App)
	OnSystemThemeChanged func(bool)
	OnError              func(error)
	OnClose              func()
}

// WindowOptions 定义单个WebView窗口的几何、外观、内容资源及生命周期回调，路径前缀/__guigo/由宿主保留
// UserDataDir与LibraryPath为空时沿用AppOptions配置，若均为空则按AppID使用默认数据目录
// TitleBarColors非零时需启用TitleBarContent并提供全部四种颜色；WindowMaterial非纯色需系统支持，否则返回ErrUnsupportedPlatform
// BackgroundColor使用CSS十六进制颜色(#RGB/#RGBA/#RRGGBB/#RRGGBBAA)预设原生背景色以消除冷启动闪白，运行期可用SetBackgroundColor更新
// Icon与IconPath互斥且为空时沿用应用默认图标；Hidden为真时首屏加载完成后保持隐藏，可用Activate恢复
// Width/Height零值默认1024x768，Min/Max零值不限，FixedSize生效时忽略Maximized
// Handler非空时忽略FS；FastResourceHandler在原生UI线程同步调用，不可阻塞或重入窗口方法，可经FastResourceRequest.Header按需定向查询请求头，命中纯内存或无体响应时免后台调度直出，未命中时依次回退ResourceHandler、Handler或FS
// DevTools为假时按桌面应用关闭开发者工具、浏览器状态条、滑动导航、浏览器快捷键并仅保留编辑区右键菜单
// OnNotify异步保序处理页面通过window.guigo.notify(name, args)发出的单向无回包通知
// OnProcessFailed在浏览器或渲染进程异常终止导致窗口销毁前触发，允许宿主记录或提示后再销毁窗口
type WindowOptions struct {
	Title               string
	TitleBar            TitleBarMode
	TitleBarColors      TitleBarColors
	WindowMaterial      WindowMaterial
	BackgroundColor     string
	Icon                []byte
	IconPath            string
	Width               int
	Height              int
	MinWidth            int
	MinHeight           int
	MaxWidth            int
	MaxHeight           int
	FixedSize           bool
	Center              bool
	Maximized           bool
	Hidden              bool
	DevTools            bool
	UserDataDir         string
	LibraryPath         string
	EntryPath           string
	FS                  fs.FS
	Handler             http.Handler
	FastResourceHandler func(*FastResourceRequest) (*Resource, bool)
	ResourceHandler     func(*http.Request) (*Resource, error)
	Bindings            map[string]HandlerFunc
	OnNotify            func(ctx context.Context, name string, value any)
	OnTitleBarChanged   func(TitleBarInfo)
	OnClosing           func(context.Context) bool
	OnClose             func()
	OnDrop              func([]string)
	OnProcessFailed     func(error)
	OnError             func(error)
}

// Resource 提供已就绪的响应内容，Bytes与Parts优先于Body走纯内存快路径且调用方保证只读不可变，零关闭开销
// ContentType、CacheControl、ETag与RawHeaders允许免分配http.Header映射直接输出响应头，与Header并存时以Header同名键优先
// StatusCode零值默认200，为204或304时允许Bytes、Parts与Body均为空，非空Body所有权交给宿主并由宿主关闭
// ResourceHandler返回nil, nil时回退到Handler或FS，范围请求需由处理器提供对应状态与区间内容
type Resource struct {
	StatusCode   int
	Header       http.Header
	ContentType  string
	CacheControl string
	ETag         string
	RawHeaders   string
	Bytes        []byte
	Parts        [][]byte
	Body         io.ReadSeekCloser
	onDone       func()
	onFail       func()
}

// FileFilter 定义文件类型显示名及分号分隔的通配符模式，如*.txt;*.md
type FileFilter struct {
	Name    string
	Pattern string
}

// DialogOptions 定义原生文件对话框标题、初始路径、默认文件名及文件类型过滤，OpenDirectory忽略DefaultName与Filters
type DialogOptions struct {
	Title       string
	DefaultPath string
	DefaultName string
	Filters     []FileFilter
}

// SaveResult 描述保存文件对话框的选择结果，FilterIndex为选中过滤器在DialogOptions.Filters中的下标，不支持或未命中时为-1
type SaveResult struct {
	Path        string
	FilterIndex int
}

// BridgeError 定义传递给JavaScript的结构化错误，Name为空时默认Error，Code为空时不传递
type BridgeError struct {
	Name    string
	Code    string
	Message string
}

// App 持有进程级原生事件循环宿主，用于托管托盘、原生对话框及多窗口，所有公开方法可由后台Goroutine调用
type App struct {
	native *nativeApp
}

// Window 持有单个WebView窗口宿主，所有公开方法可由后台Goroutine调用
type Window struct {
	native *nativeWindow
}

// envelope 表示双向消息信封
type envelope struct {
	ID        string          `json:"id,omitempty"`
	Type      string          `json:"type"`
	Name      string          `json:"name,omitempty"`
	Args      json.RawMessage `json:"args,omitempty"`
	Binary    bool            `json:"binary,omitempty"`
	NeedAck   bool            `json:"ack,omitempty"`
	Value     any             `json:"value"`
	Error     string          `json:"error,omitempty"`
	ErrorName string          `json:"errorName,omitempty"`
	Code      string          `json:"code,omitempty"`
}

// eventItem 表示单条待合并发送的页面事件载荷
type eventItem struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

// eventQueue 管理窗口待发事件队列与合并唤醒状态
type eventQueue struct {
	mu         sync.Mutex
	items      [][]byte
	drain      [][]byte
	generation uint64
	ready      bool
	scheduled  bool
	closed     bool
}

// eventFlusher 管理窗口专属后台合包预编码工作Goroutine，仅允许单批在途进入UI主线程
type eventFlusher struct {
	mu      sync.Mutex
	notify  chan struct{}
	posted  chan struct{}
	stop    chan struct{}
	started bool
	closed  bool
}

// ringQueue 实现支持O(1)头尾推进、超时逆推留队首及有界缩容的环形队列
type ringQueue[T any] struct {
	buf   []T
	head  int
	tail  int
	count int
}

// replyArena 管理小RPC回复的连续环形字节缓冲，消除每条小回复独立堆分配
type replyArena struct {
	buf      []byte
	gen      uint64
	freeHead int
	tail     int
	wrap     int
	inUse    int
}

// replyItem 保存待微批合包发送的单条RPC响应载荷、Arena回收坐标、页面代际及失败取消回调信息
type replyItem struct {
	raw          []byte
	jb           *jsonBuffer
	arenaGen     uint64
	arenaEnd     int
	arenaWrapped bool
	inArena      bool
	generation   uint64
	cancelQueue  *callQueue
	cancelID     string
}

// replyQueue 管理窗口RPC响应微批队列、连续环形字节Arena与单次合并唤醒状态
type replyQueue struct {
	mu        sync.Mutex
	items     ringQueue[replyItem]
	arena     replyArena
	scheduled bool
	closed    bool
}

// jsonBuffer 绑定池化字节缓冲与关闭HTML转义的JSON编码器
type jsonBuffer struct {
	buf bytes.Buffer
	enc *json.Encoder
}

// contextMenuEntry 描述待过滤原生右键菜单项的保留标记与分隔符属性
type contextMenuEntry struct {
	keep      bool
	separator bool
}

// rgbaColor 保存已解析的RGBA颜色通道值
type rgbaColor struct {
	r uint8
	g uint8
	b uint8
	a uint8
}

// SupportsWindowMaterial 查询当前平台是否提供指定窗口材质，空值视为WindowSolid
// 入参: material 窗口材质
// 返回: bool 是否支持
func SupportsWindowMaterial(material WindowMaterial) bool {
	if material == "" {
		material = WindowSolid
	}
	return supportsWindowMaterial(material)
}

// SystemDark 返回系统当前是否偏好深色外观，未适配平台或查询失败时返回false
// 返回: bool 是否偏好深色外观
func SystemDark() bool {
	return systemDark()
}

// DefaultUserDataDir 返回应用的默认浏览器数据目录，不创建或删除目录
// 目录位于os.UserCacheDir返回的位置下，使用guigo/应用标识作为子目录，Windows使用GUIGo目录名
// 入参: appID 稳定的应用标识
// 返回: string 绝对目录路径, error 参数或路径错误
func DefaultUserDataDir(appID string) (string, error) {
	if err := validateAppID(appID); err != nil {
		return "", err
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	name := "guigo"
	if runtime.GOOS == "windows" {
		name = "GUIGo"
	}
	return filepath.Abs(filepath.Join(base, name, appID))
}

// OpenURL 使用系统默认浏览器打开http或https地址
// 入参: rawURL 外部地址
// 返回: error 错误信息
func OpenURL(rawURL string) error {
	if !externalURL(rawURL) {
		return errors.New("external URL must use http or https")
	}
	return openURL(rawURL)
}

// Run 运行应用原生事件循环，退出后返回，同一进程不支持同时运行多个实例
// 当前实现支持windows/amd64及linux/amd64、linux/arm64，其他平台返回ErrUnsupportedPlatform
// Windows使用调用线程，Linux使用进程内固定的原生主线程
// 退出由调用App.Quit或取消上下文触发，不会因所有窗口关闭而自动退出
// 入参: ctx 运行上下文, options 应用选项
// 返回: error 启动、运行或上下文错误
func Run(ctx context.Context, options AppOptions) error {
	if ctx == nil {
		return errors.New("nil context")
	}
	if err := validateApp(&options); err != nil {
		return err
	}
	return runApp(ctx, options)
}

// hexNibble 解码单个ASCII十六进制字符为四位数值
// 入参: c ASCII字节
// 返回: uint8 数值, bool 是否为合法十六进制字符
func hexNibble(c byte) (uint8, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// parseHexColor 解析通用CSS十六进制颜色(#RGB/#RGBA/#RRGGBB/#RRGGBBAA)
// 入参: value CSS十六进制颜色文本
// 返回: rgbaColor RGBA分量, bool 是否解析成功
func parseHexColor(value string) (rgbaColor, bool) {
	if len(value) == 0 || value[0] != '#' {
		return rgbaColor{}, false
	}
	hexPart := value[1:]
	switch len(hexPart) {
	case 3, 4:
		r, okR := hexNibble(hexPart[0])
		g, okG := hexNibble(hexPart[1])
		b, okB := hexNibble(hexPart[2])
		if !okR || !okG || !okB {
			return rgbaColor{}, false
		}
		a := uint8(0xff)
		if len(hexPart) == 4 {
			an, okA := hexNibble(hexPart[3])
			if !okA {
				return rgbaColor{}, false
			}
			a = an<<4 | an
		}
		return rgbaColor{r: r<<4 | r, g: g<<4 | g, b: b<<4 | b, a: a}, true
	case 6, 8:
		r1, ok1 := hexNibble(hexPart[0])
		r2, ok2 := hexNibble(hexPart[1])
		g1, ok3 := hexNibble(hexPart[2])
		g2, ok4 := hexNibble(hexPart[3])
		b1, ok5 := hexNibble(hexPart[4])
		b2, ok6 := hexNibble(hexPart[5])
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
			return rgbaColor{}, false
		}
		a := uint8(0xff)
		if len(hexPart) == 8 {
			a1, ok7 := hexNibble(hexPart[6])
			a2, ok8 := hexNibble(hexPart[7])
			if !ok7 || !ok8 {
				return rgbaColor{}, false
			}
			a = a1<<4 | a2
		}
		return rgbaColor{r: r1<<4 | r2, g: g1<<4 | g2, b: b1<<4 | b2, a: a}, true
	default:
		return rgbaColor{}, false
	}
}

// validateBackgroundColor 校验窗口预设底色是否为合法CSS十六进制颜色或空值
// 入参: value 窗口背景色文本
// 返回: error 配色错误
func validateBackgroundColor(value string) error {
	if value == "" {
		return nil
	}
	if _, ok := parseHexColor(value); !ok {
		return errors.New("background color must use CSS hex format")
	}
	return nil
}

// validateTitleBarColors 校验内容标题栏的完整配色或系统默认值
// 入参: colors 标题栏配色
// 返回: error 配色错误
func validateTitleBarColors(colors TitleBarColors) error {
	if colors == (TitleBarColors{}) {
		return nil
	}
	for _, value := range []string{colors.Background, colors.Foreground, colors.InactiveBackground, colors.InactiveForeground} {
		if len(value) != 7 || value[0] != '#' {
			return errors.New("title bar color must use #RRGGBB")
		}
		if _, err := hex.DecodeString(value[1:]); err != nil {
			return errors.New("title bar color must use #RRGGBB")
		}
	}
	return nil
}

// titleBarColorsDark 根据标题栏激活背景色亮度判断是否偏向深色外观
// 入参: colors 已校验的标题栏配色
// 返回: bool 是否偏向深色外观
func titleBarColorsDark(colors TitleBarColors) bool {
	if len(colors.Background) != 7 || colors.Background[0] != '#' {
		return false
	}
	rgb, err := strconv.ParseUint(colors.Background[1:], 16, 24)
	if err != nil {
		return false
	}
	return ((rgb>>16)&0xff)*299+((rgb>>8)&0xff)*587+(rgb&0xff)*114 < 128000
}

// validateDialog 检查传入原生对话框的字符串
// 入参: o 对话框选项
// 返回: error 校验错误
func validateDialog(o DialogOptions) error {
	values := []string{o.Title, o.DefaultPath, o.DefaultName}
	for _, filter := range o.Filters {
		values = append(values, filter.Name, filter.Pattern)
	}
	for _, value := range values {
		if strings.ContainsRune(value, 0) {
			return errors.New("dialog option contains NUL")
		}
	}
	return nil
}

// dispatchWithArgs 使用已解码参数调用业务处理器并隔离异常
// 入参: ctx 调用上下文, bindings 方法集合, call 请求头信封, args 已解码参数
// 返回: envelope 调用结果
func dispatchWithArgs(ctx context.Context, bindings map[string]HandlerFunc, call envelope, args any) (reply envelope) {
	reply.Type = "reply"
	defer func() {
		if recover() != nil {
			reply.Error = "handler panic"
			reply.Value = nil
		}
	}()
	reply.ID = call.ID
	if err := ctx.Err(); err != nil {
		reply.Error, reply.ErrorName, reply.Code = err.Error(), "AbortError", "canceled"
		return
	}
	if call.Type != "call" || call.ID == "" || call.Name == "" {
		reply.Error = "invalid call"
		return
	}
	handler := bindings[call.Name]
	if handler == nil {
		reply.Error = "unknown method: " + call.Name
		return
	}
	value, err := handler(ctx, args)
	if err != nil {
		reply.Error = err.Error()
		if reply.Error == "" {
			reply.Error = "handler failed"
		}
		var bridge *BridgeError
		if errors.As(err, &bridge) && bridge != nil {
			reply.ErrorName = bridge.Name
			reply.Code = bridge.Code
		}
		if errors.Is(err, ErrCanceled) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			reply.ErrorName = "AbortError"
			reply.Code = "canceled"
		}
		return
	}
	reply.Value = value
	return
}

// acquireInvokeChan 从对象池获取用于主线程同步调用的结果Channel
// 返回: chan error 单元素结果Channel
func acquireInvokeChan() chan error {
	return invokeResultPool.Get().(chan error)
}

// releaseInvokeChan 排空并归还主线程同步调用的结果Channel
// 入参: ch 结果Channel
func releaseInvokeChan(ch chan error) {
	select {
	case <-ch:
	default:
	}
	invokeResultPool.Put(ch)
}

// encodeEventItem 将命名事件编码为紧凑JSON对象字节，供非阻塞队列批合并使用
// 入参: name 非空事件名称, value 事件载荷
// 返回: []byte JSON字节副本, error 编码错误
func encodeEventItem(name string, value any) ([]byte, error) {
	jb, raw, err := marshalJSONBuffer(eventItem{Name: name, Value: value})
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	releaseJSONBuffer(jb)
	return out, nil
}

// buildEventBatchBuffer 将一批已编码事件项合并为单条事件或事件批信封并写入池化缓冲
// 入参: items 非空已编码事件对象切片
// 返回: *jsonBuffer 池化缓冲, []byte 合并后的JSON字节
func buildEventBatchBuffer(items [][]byte) (*jsonBuffer, []byte) {
	jb := acquireJSONBuffer()
	if len(items) == 1 && len(items[0]) >= 2 && items[0][0] == '{' {
		jb.buf.Grow(len(items[0]) + 16)
		jb.buf.WriteString(`{"type":"event",`)
		jb.buf.Write(items[0][1:])
		return jb, jb.buf.Bytes()
	}
	total := 28
	for _, item := range items {
		total += len(item) + 1
	}
	jb.buf.Grow(total)
	jb.buf.WriteString(`{"type":"events","items":[`)
	for i, item := range items {
		if i > 0 {
			jb.buf.WriteByte(',')
		}
		jb.buf.Write(item)
	}
	jb.buf.WriteString(`]}`)
	return jb, jb.buf.Bytes()
}

// buildReplyBatchBuffer 将单条或多条RPC响应载荷写入池化缓冲，多条时合并为replies微批信封
// 入参: items 非空RPC响应项切片
// 返回: *jsonBuffer 池化缓冲, []byte 合并后的JSON字节
func buildReplyBatchBuffer(items []replyItem) (*jsonBuffer, []byte) {
	if len(items) == 1 {
		item := items[0]
		if item.jb != nil {
			return nil, item.raw
		}
		jb := acquireJSONBuffer()
		jb.buf.Grow(len(item.raw))
		jb.buf.Write(item.raw)
		return jb, jb.buf.Bytes()
	}
	total := 30
	for i := range items {
		total += len(items[i].raw) + 1
	}
	jb := acquireJSONBuffer()
	jb.buf.Grow(total)
	jb.buf.WriteString(`{"type":"replies","items":[`)
	for i := range items {
		if i > 0 {
			jb.buf.WriteByte(',')
		}
		jb.buf.Write(items[i].raw)
	}
	jb.buf.WriteString(`]}`)
	return jb, jb.buf.Bytes()
}

// releaseReplyItems 归还批内附带的池化JSON编码缓冲并按需触发失败取消
// 入参: items 响应项切片, cancel 是否触发待确认调用取消
func releaseReplyItems(items []replyItem, cancel bool) {
	for i := range items {
		if items[i].jb != nil {
			releaseJSONBuffer(items[i].jb)
			items[i].jb = nil
		}
		if cancel && items[i].cancelQueue != nil {
			items[i].cancelQueue.remove(items[i].cancelID)
		}
		items[i] = replyItem{}
	}
}

// acquireJSONBuffer 从缓冲池取出已复位的JSON编码缓冲与编码器
// 返回: *jsonBuffer 池化编码缓冲
func acquireJSONBuffer() *jsonBuffer {
	jb := jsonBufferPool.Get().(*jsonBuffer)
	jb.buf.Reset()
	return jb
}

// releaseJSONBuffer 将不超过容量上限的JSON编码缓冲归还缓冲池
// 入参: jb 池化编码缓冲
func releaseJSONBuffer(jb *jsonBuffer) {
	if jb == nil || jb.buf.Cap() > maxPooledJSONBuffer {
		return
	}
	jb.buf.Reset()
	jsonBufferPool.Put(jb)
}

// marshalJSONBuffer 以不转义HTML的方式将值编码到池化缓冲区并去除末尾换行
// 入参: value 待编码值
// 返回: *jsonBuffer 池化编码缓冲, []byte 编码切片, error 编码错误
func marshalJSONBuffer(value any) (*jsonBuffer, []byte, error) {
	jb := acquireJSONBuffer()
	if err := jb.enc.Encode(value); err != nil {
		releaseJSONBuffer(jb)
		return nil, nil, err
	}
	raw := jb.buf.Bytes()
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
	}
	return jb, raw, nil
}

// marshalReplyBuffer 将调用结果编码到池化缓冲区并保留编码错误的响应标识
// 入参: reply 调用结果
// 返回: *jsonBuffer 池化编码缓冲, []byte 响应切片, bool 是否正常编码而未触发错误降级
func marshalReplyBuffer(reply envelope) (jb *jsonBuffer, data []byte, ok bool) {
	defer func() {
		if recover() != nil {
			releaseJSONBuffer(jb)
			reply.Value = nil
			reply.NeedAck = false
			reply.Error = "result is not JSON encodable"
			jb, data, _ = marshalJSONBuffer(reply)
			ok = false
		}
	}()
	var err error
	jb, data, err = marshalJSONBuffer(reply)
	if err == nil {
		return jb, data, true
	}
	reply.Value = nil
	reply.NeedAck = false
	reply.Error = "result is not JSON encodable"
	jb, data, _ = marshalJSONBuffer(reply)
	return jb, data, false
}

// validateAppID 检查应用标识及目录字符限制
// 入参: appID 应用标识
// 返回: error 校验错误
func validateAppID(appID string) error {
	if len(appID) == 0 || len(appID) > 128 || !(appID[0] >= 'a' && appID[0] <= 'z' || appID[0] >= 'A' && appID[0] <= 'Z') || strings.HasSuffix(appID, ".") {
		return errors.New("invalid application ID")
	}
	for _, c := range appID {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return errors.New("invalid application ID")
		}
	}
	return nil
}

// clampWindowSize 按最小最大约束限制客户区逻辑尺寸
// 入参: o 窗口选项, width 目标宽度, height 目标高度
// 返回: int 限制后宽度, int 限制后高度
func clampWindowSize(o WindowOptions, width, height int) (int, int) {
	width = max(width, o.MinWidth)
	height = max(height, o.MinHeight)
	if o.MaxWidth > 0 {
		width = min(width, o.MaxWidth)
	}
	if o.MaxHeight > 0 {
		height = min(height, o.MaxHeight)
	}
	return width, height
}

// validateApp 校验并复制应用级配置
// 入参: o 应用选项
// 返回: error 校验错误
func validateApp(o *AppOptions) error {
	if o.Instance != nil && (o.Instance.listener == nil || o.Instance.closed.Load()) {
		return ErrClosed
	}
	if o.AppID != "" {
		if err := validateAppID(o.AppID); err != nil {
			return err
		}
	}
	for _, value := range []string{o.UserDataDir, o.LibraryPath, o.IconPath} {
		if strings.ContainsRune(value, 0) {
			return errors.New("option contains NUL")
		}
	}
	if len(o.Icon) > 0 && o.IconPath != "" {
		return errors.New("icon data and path are mutually exclusive")
	}
	o.Icon = append([]byte(nil), o.Icon...)
	return nil
}

// validateWindow 补全默认尺寸并检查窗口配置约束
// 入参: o 窗口选项
// 返回: error 校验错误
func validateWindow(o *WindowOptions) error {
	if o.TitleBar == "" {
		o.TitleBar = TitleBarSystem
	}
	if o.TitleBar != TitleBarSystem && o.TitleBar != TitleBarContent {
		return errors.New("invalid title bar mode")
	}
	if o.WindowMaterial == "" {
		o.WindowMaterial = WindowSolid
	}
	if o.WindowMaterial != WindowSolid && o.WindowMaterial != WindowMicaAlt && o.WindowMaterial != WindowAcrylic {
		return errors.New("invalid window material")
	}
	if o.WindowMaterial != WindowSolid && !SupportsWindowMaterial(o.WindowMaterial) {
		return ErrUnsupportedPlatform
	}
	if o.TitleBarColors != (TitleBarColors{}) {
		if o.TitleBar != TitleBarContent {
			return errors.New("title bar colors require content title bar")
		}
		if err := validateTitleBarColors(o.TitleBarColors); err != nil {
			return err
		}
	}
	if err := validateBackgroundColor(o.BackgroundColor); err != nil {
		return err
	}
	for _, value := range []string{o.Title, o.IconPath, o.EntryPath, o.LibraryPath, o.UserDataDir} {
		if strings.ContainsRune(value, 0) {
			return errors.New("option contains NUL")
		}
	}
	if o.EntryPath != "" && isReservedPath(strings.SplitN(strings.SplitN(o.EntryPath, "?", 2)[0], "#", 2)[0]) {
		return errors.New("entry path uses reserved prefix")
	}
	if len(o.Icon) > 0 && o.IconPath != "" {
		return errors.New("icon data and path are mutually exclusive")
	}
	o.Icon = append([]byte(nil), o.Icon...)
	for _, value := range []int{o.Width, o.Height, o.MinWidth, o.MinHeight, o.MaxWidth, o.MaxHeight} {
		if value > 32767 {
			return errors.New("window dimension exceeds 32767")
		}
	}
	if o.Width == 0 {
		o.Width = 1024
	}
	if o.Height == 0 {
		o.Height = 768
	}
	if o.Width < 1 || o.Height < 1 || o.MinWidth < 0 || o.MinHeight < 0 || o.MaxWidth < 0 || o.MaxHeight < 0 {
		return errors.New("invalid window dimensions")
	}
	if o.MaxWidth > 0 && o.MinWidth > o.MaxWidth || o.MaxHeight > 0 && o.MinHeight > o.MaxHeight {
		return errors.New("invalid size constraints")
	}
	o.Width, o.Height = clampWindowSize(*o, o.Width, o.Height)
	if o.Handler == nil {
		if o.FS != nil {
			o.Handler = fileHandler{Handler: http.FileServerFS(o.FS), fsys: o.FS}
		} else {
			o.Handler = http.NotFoundHandler()
		}
	}
	bindings := make(map[string]HandlerFunc, len(o.Bindings))
	for k, v := range o.Bindings {
		if k == "" || v == nil {
			return errors.New("invalid binding")
		}
		bindings[k] = v
	}
	o.Bindings = bindings
	return nil
}

// resolveUserDataDir 按窗口配置、应用配置及AppID顺序解析浏览器数据目录绝对路径
// 入参: windowDir 窗口指定目录, appDir 应用默认目录, appID 应用标识
// 返回: string 绝对目录路径, error 配置或路径错误
func resolveUserDataDir(windowDir, appDir, appID string) (string, error) {
	dir := windowDir
	if dir == "" {
		dir = appDir
	}
	if dir == "" {
		if appID == "" {
			return "", errors.New("AppID or UserDataDir is required")
		}
		return DefaultUserDataDir(appID)
	}
	return filepath.Abs(dir)
}

// contextMenuRetention 计算桌面应用过滤后应保留的原生右键菜单项掩码，自动去除首尾及连续分隔符
// 入参: entries 原菜单项的命令保留标记与分隔符属性
// 返回: []bool 各位置保留掩码, int 保留的命令项总数
func contextMenuRetention(entries []contextMenuEntry) ([]bool, int) {
	keep := make([]bool, len(entries))
	commands := 0
	pendingSep := -1
	for i, entry := range entries {
		if entry.separator {
			if commands > 0 && pendingSep < 0 {
				pendingSep = i
			}
			continue
		}
		if !entry.keep {
			continue
		}
		if pendingSep >= 0 {
			keep[pendingSep] = true
			pendingSep = -1
		}
		keep[i] = true
		commands++
	}
	return keep, commands
}

// Quit 请求关闭全部托管组件并退出应用事件循环
// 返回: error 请求投递错误
func (a *App) Quit() error {
	if a == nil || a.native == nil {
		return ErrClosed
	}
	return a.native.quit()
}

// Windows 返回当前尚未关闭的窗口快照
// 返回: []*Window 活动窗口列表
func (a *App) Windows() []*Window {
	if a == nil || a.native == nil {
		return nil
	}
	return a.native.listWindows()
}

// NewWindow 创建并初始化新的WebView窗口，窗口桥接就绪后返回句柄，支持多窗口并存
// 入参: ctx 创建上下文, options 窗口选项
// 返回: *Window 窗口句柄, error 创建或配置错误
func (a *App) NewWindow(ctx context.Context, options WindowOptions) (*Window, error) {
	if ctx == nil {
		return nil, errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a == nil || a.native == nil {
		return nil, ErrClosed
	}
	if err := validateWindow(&options); err != nil {
		return nil, err
	}
	return a.native.newWindow(ctx, options)
}

// OpenFile 打开不依附窗口的单文件选择对话框
// 入参: ctx 调用上下文, options 对话框选项
// 返回: string 文件路径, error 错误信息，用户取消返回ErrCanceled，并发调用返回ErrDialogBusy
func (a *App) OpenFile(ctx context.Context, options DialogOptions) (string, error) {
	if ctx == nil {
		return "", errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if a == nil || a.native == nil {
		return "", ErrClosed
	}
	if err := validateDialog(options); err != nil {
		return "", err
	}
	return a.native.dialog(ctx, nil, options, 0)
}

// OpenFiles 打开不依附窗口的多文件选择对话框
// 入参: ctx 调用上下文, options 对话框选项
// 返回: []string 文件路径, error 错误信息，用户取消返回ErrCanceled，并发调用返回ErrDialogBusy
func (a *App) OpenFiles(ctx context.Context, options DialogOptions) ([]string, error) {
	if ctx == nil {
		return nil, errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a == nil || a.native == nil {
		return nil, ErrClosed
	}
	if err := validateDialog(options); err != nil {
		return nil, err
	}
	return a.native.dialogs(ctx, nil, options, 3)
}

// SaveFile 打开不依附窗口的保存文件对话框并提示覆盖已有文件
// 入参: ctx 调用上下文, options 对话框选项
// 返回: SaveResult 保存路径及选中过滤器下标, error 错误信息，用户取消返回ErrCanceled，并发调用返回ErrDialogBusy
func (a *App) SaveFile(ctx context.Context, options DialogOptions) (SaveResult, error) {
	if ctx == nil {
		return SaveResult{}, errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return SaveResult{}, err
	}
	if a == nil || a.native == nil {
		return SaveResult{}, ErrClosed
	}
	if err := validateDialog(options); err != nil {
		return SaveResult{}, err
	}
	return a.native.saveDialog(ctx, nil, options)
}

// OpenDirectory 打开不依附窗口的目录选择对话框
// 入参: ctx 调用上下文, options 对话框选项
// 返回: string 目录路径, error 错误信息，用户取消返回ErrCanceled，并发调用返回ErrDialogBusy
func (a *App) OpenDirectory(ctx context.Context, options DialogOptions) (string, error) {
	if ctx == nil {
		return "", errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if a == nil || a.native == nil {
		return "", ErrClosed
	}
	if err := validateDialog(options); err != nil {
		return "", err
	}
	return a.native.dialog(ctx, nil, options, 2)
}

// Error 返回错误说明，nil接收者安全返回空字符串
// 返回: string 错误信息
func (e *BridgeError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// Emit 非阻塞向页面事件队列投递命名事件，前端通过window.guigo.on(name, listener)订阅
// UI线程按帧批合并发送，窗口关闭返回ErrClosed
// 入参: name 非空事件名称, value 可JSON编码的数据
// 返回: error 错误信息
func (w *Window) Emit(name string, value any) error {
	if w == nil || w.native == nil {
		return ErrClosed
	}
	if name == "" {
		return errors.New("empty event name")
	}
	item, err := encodeEventItem(name, value)
	if err != nil {
		return err
	}
	return w.native.emit(item)
}

// EmitContext 带上下文向页面事件队列投递命名事件，上下文取消返回ctx.Err()，窗口关闭返回ErrClosed
// 入参: ctx 调用上下文, name 非空事件名称, value 可JSON编码的数据
// 返回: error 错误信息
func (w *Window) EmitContext(ctx context.Context, name string, value any) error {
	if ctx == nil {
		return errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil || w.native == nil {
		return ErrClosed
	}
	if name == "" {
		return errors.New("empty event name")
	}
	item, err := encodeEventItem(name, value)
	if err != nil {
		return err
	}
	return w.native.emitContext(ctx, item)
}

// Close 请求关闭窗口，OnClosing和页面beforeunload可以取消此次请求
// 返回: error 请求投递错误
func (w *Window) Close() error {
	if w == nil || w.native == nil {
		return ErrClosed
	}
	return w.native.close()
}

// Hide 隐藏窗口但保留宿主，首次页面加载完成后仍保持隐藏，可用Activate恢复
// 返回: error 请求投递错误
func (w *Window) Hide() error {
	if w == nil || w.native == nil {
		return ErrClosed
	}
	return w.native.hide()
}

// Activate 请求恢复并显示窗口，是否获得焦点由桌面系统决定
// 首屏加载完成前调用时，窗口仍按正常启动流程显示
// 返回: error 请求投递错误
func (w *Window) Activate() error {
	if w == nil || w.native == nil {
		return ErrClosed
	}
	return w.native.activate()
}

// SetTitle 修改窗口标题
// 入参: title 窗口标题
// 返回: error 错误信息
func (w *Window) SetTitle(title string) error {
	if w == nil || w.native == nil {
		return ErrClosed
	}
	if strings.ContainsRune(title, 0) {
		return errors.New("title contains NUL")
	}
	return w.native.setTitle(title)
}

// TitleBarInfo 返回当前标题栏布局和窗口状态
// 返回: TitleBarInfo 标题栏信息, error 查询错误
func (w *Window) TitleBarInfo() (TitleBarInfo, error) {
	if w == nil || w.native == nil {
		return TitleBarInfo{}, ErrClosed
	}
	return w.native.titleBarInfo()
}

// SetTitleBarColors 更新内容标题栏配色，零值恢复系统外观，系统标题栏模式返回错误
// 入参: colors 激活及失焦配色，非零值必须完整提供四种#RRGGBB颜色
// 返回: error 配色、模式或窗口错误
func (w *Window) SetTitleBarColors(colors TitleBarColors) error {
	if w == nil || w.native == nil {
		return ErrClosed
	}
	if err := validateTitleBarColors(colors); err != nil {
		return err
	}
	return w.native.setTitleBarColors(colors)
}

// SetWindowMaterial 更新窗口背景材质，空值视为WindowSolid，不支持的材质返回ErrUnsupportedPlatform
// 入参: material 窗口材质，纯色关闭系统背景材质
// 返回: error 材质或窗口错误
func (w *Window) SetWindowMaterial(material WindowMaterial) error {
	if w == nil || w.native == nil {
		return ErrClosed
	}
	if material == "" {
		material = WindowSolid
	}
	if material != WindowSolid && material != WindowMicaAlt && material != WindowAcrylic {
		return errors.New("invalid window material")
	}
	if !SupportsWindowMaterial(material) {
		return ErrUnsupportedPlatform
	}
	return w.native.setWindowMaterial(material)
}

// SetBackgroundColor 更新窗口纯色模式原生背景色，空值恢复默认底色，非纯色材质下仅记录配置并在切回纯色时生效
// 入参: color CSS十六进制颜色(#RGB/#RGBA/#RRGGBB/#RRGGBBAA)或空值
// 返回: error 颜色校验或窗口错误
func (w *Window) SetBackgroundColor(color string) error {
	if w == nil || w.native == nil {
		return ErrClosed
	}
	if err := validateBackgroundColor(color); err != nil {
		return err
	}
	return w.native.setBackgroundColor(color)
}

// SetDragRegions 替换内容标题栏的原生拖动区域，空切片清除区域，系统模式返回错误
// 区域使用客户区逻辑像素，不随页面缩放变化，调用方负责排除交互控件并随布局更新
// 超出客户区的部分裁剪，系统按钮及调整大小的边缘优先，不改变页面内容或注入JS接口
// 入参: regions 拖动矩形集合，调用时复制，坐标和尺寸必须有限且尺寸非负
// 返回: error 设置错误
func (w *Window) SetDragRegions(regions []Rect) error {
	if w == nil || w.native == nil {
		return ErrClosed
	}
	regions = append([]Rect(nil), regions...)
	for _, r := range regions {
		for _, v := range []float64{r.X, r.Y, r.Width, r.Height, r.X + r.Width, r.Y + r.Height} {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return errors.New("drag region must be finite")
			}
		}
		if r.Width < 0 || r.Height < 0 {
			return errors.New("invalid drag region dimensions")
		}
	}
	return w.native.setDragRegions(regions)
}

// SetSize 修改客户区尺寸并遵循约束
// 入参: width 客户区宽度, height 客户区高度
// 返回: error 错误信息
func (w *Window) SetSize(width, height int) error {
	if w == nil || w.native == nil {
		return ErrClosed
	}
	if width < 1 || height < 1 || width > 32767 || height > 32767 {
		return errors.New("invalid window dimensions")
	}
	return w.native.setSize(width, height)
}

// OpenFile 选择单个已有文件
// 入参: ctx 调用上下文, options 对话框选项
// 返回: string 文件路径, error 错误信息，用户取消返回ErrCanceled，并发调用返回ErrDialogBusy
func (w *Window) OpenFile(ctx context.Context, options DialogOptions) (string, error) {
	if ctx == nil {
		return "", errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if w == nil || w.native == nil {
		return "", ErrClosed
	}
	if err := validateDialog(options); err != nil {
		return "", err
	}
	return w.native.dialog(ctx, options, 0)
}

// OpenFiles 选择多个已有文件
// 入参: ctx 调用上下文, options 对话框选项
// 返回: []string 文件路径, error 错误信息，用户取消返回ErrCanceled，并发调用返回ErrDialogBusy
func (w *Window) OpenFiles(ctx context.Context, options DialogOptions) ([]string, error) {
	if ctx == nil {
		return nil, errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if w == nil || w.native == nil {
		return nil, ErrClosed
	}
	if err := validateDialog(options); err != nil {
		return nil, err
	}
	return w.native.dialogs(ctx, options, 3)
}

// SaveFile 选择保存路径并提示覆盖已有文件
// 入参: ctx 调用上下文, options 对话框选项
// 返回: SaveResult 保存路径及选中过滤器下标, error 错误信息，用户取消返回ErrCanceled，并发调用返回ErrDialogBusy
func (w *Window) SaveFile(ctx context.Context, options DialogOptions) (SaveResult, error) {
	if ctx == nil {
		return SaveResult{}, errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return SaveResult{}, err
	}
	if w == nil || w.native == nil {
		return SaveResult{}, ErrClosed
	}
	if err := validateDialog(options); err != nil {
		return SaveResult{}, err
	}
	return w.native.saveDialog(ctx, options)
}

// OpenDirectory 选择已有目录
// 入参: ctx 调用上下文, options 对话框选项
// 返回: string 目录路径, error 错误信息，用户取消返回ErrCanceled，并发调用返回ErrDialogBusy
func (w *Window) OpenDirectory(ctx context.Context, options DialogOptions) (string, error) {
	if ctx == nil {
		return "", errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if w == nil || w.native == nil {
		return "", ErrClosed
	}
	if err := validateDialog(options); err != nil {
		return "", err
	}
	return w.native.dialog(ctx, options, 2)
}

// push 向事件队列追加单条事件并返回是否需要唤醒主线程
// 入参: item 已编码事件字节
// 返回: bool 是否需要投递唤醒, error 已关闭错误
func (q *eventQueue) push(item []byte) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false, ErrClosed
	}
	q.items = append(q.items, item)
	if q.ready && !q.scheduled {
		q.scheduled = true
		return true, nil
	}
	return false, nil
}

// clearScheduled 在主线程唤醒投递失败时复位调度标记
func (q *eventQueue) clearScheduled() {
	q.mu.Lock()
	q.scheduled = false
	q.mu.Unlock()
}

// setReady 切换页面就绪状态并在由未就绪转为就绪时移交全部积压事件独占所有权
// 入参: ready 页面是否已就绪
// 返回: [][]byte 待发送事件批，仅在转为就绪且存在积压时非空
func (q *eventQueue) setReady(ready bool) [][]byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ready = ready
	if !ready || q.closed || len(q.items) == 0 {
		q.scheduled = false
		return nil
	}
	q.scheduled = false
	batch := q.items
	q.items = q.drain[:0]
	q.drain = nil
	return batch
}

// markReady 标记页面就绪并更新代际，存在未调度积压事件时置位调度标记并返回true
// 入参: generation 页面代际
// 返回: bool 是否需要唤醒事件发送循环
func (q *eventQueue) markReady(generation uint64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.generation = generation
	q.ready = true
	if q.closed || len(q.items) == 0 || q.scheduled {
		return false
	}
	q.scheduled = true
	return true
}

// drainBatchGen 移交当前全部待发事件独占所有权及所属页面代际，消费后通过recycleBatch归还复用
// 返回: [][]byte 待发送事件批, uint64 所属页面代际
func (q *eventQueue) drainBatchGen() ([][]byte, uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.scheduled = false
	if q.closed || !q.ready || len(q.items) == 0 {
		return nil, q.generation
	}
	batch := q.items
	q.items = q.drain[:0]
	q.drain = nil
	return batch, q.generation
}

// recycleBatch 清空已消费事件批引用并在队列未关闭且容量未超驻留上限时归还复用槽
// 入参: batch 已消费完毕的事件批
func (q *eventQueue) recycleBatch(batch [][]byte) {
	if batch == nil {
		return
	}
	q.mu.Lock()
	clear(batch)
	if !q.closed && q.drain == nil && cap(batch) <= maxRetainedRingCap {
		q.drain = batch[:0]
	}
	q.mu.Unlock()
}

// close 关闭事件队列并释放所有缓存字节引用
func (q *eventQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.ready = false
	q.scheduled = false
	clear(q.items)
	q.items = nil
	clear(q.drain)
	q.drain = nil
	q.mu.Unlock()
}

// wake 非阻塞唤醒后台合包预编码Goroutine并按需拉起专属循环
// 入参: run 后台合包预编码循环
// 返回: error 已关闭返回ErrClosed
func (f *eventFlusher) wake(run func(notify, posted, stop chan struct{})) error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return ErrClosed
	}
	if !f.started {
		f.started = true
		f.notify = make(chan struct{}, 1)
		f.posted = make(chan struct{}, 1)
		f.stop = make(chan struct{})
		go run(f.notify, f.posted, f.stop)
	}
	select {
	case f.notify <- struct{}{}:
	default:
	}
	f.mu.Unlock()
	return nil
}

// close 停止并唤醒后台合包预编码Goroutine退出
func (f *eventFlusher) close() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	stop := f.stop
	f.mu.Unlock()
	if stop != nil {
		close(stop)
	}
}

// len 返回环形队列当前元素数量
// 返回: int 元素数量
func (q *ringQueue[T]) len() int {
	return q.count
}

// cap 返回环形队列当前底层数组容量
// 返回: int 数组容量
func (q *ringQueue[T]) cap() int {
	return len(q.buf)
}

// grow 扩容环形缓冲为不小于minCap的2的幂并保持元素FIFO顺序
// 入参: minCap 所需最小容量
func (q *ringQueue[T]) grow(minCap int) {
	newCap := len(q.buf)
	if newCap == 0 {
		newCap = maxQueuedDrainBatch
	}
	for newCap < minCap {
		newCap <<= 1
	}
	next := make([]T, newCap)
	if q.count > 0 {
		first := min(q.count, len(q.buf)-q.head)
		copy(next, q.buf[q.head:q.head+first])
		if first < q.count {
			copy(next[first:], q.buf[:q.count-first])
		}
	}
	q.buf = next
	q.head = 0
	q.tail = q.count
}

// push 在队尾O(1)追加单个元素，满容时按2的幂扩容
// 入参: item 待入队元素
func (q *ringQueue[T]) push(item T) {
	if q.count == len(q.buf) {
		q.grow(q.count + 1)
	}
	q.buf[q.tail] = item
	q.tail = (q.tail + 1) & (len(q.buf) - 1)
	q.count++
}

// popBack 在队尾O(1)回滚刚追加的元素并清零槽位
func (q *ringQueue[T]) popBack() {
	if q.count == 0 {
		return
	}
	mask := len(q.buf) - 1
	q.tail = (q.tail - 1) & mask
	var zero T
	q.buf[q.tail] = zero
	q.count--
}

// popBatch 从队首O(batch)弹出不超过limit个元素至目标切片并清零已弹出槽位
// 入参: dst 可复用的目标切片, limit 单批最大条数
// 返回: []T 弹出的元素批次
func (q *ringQueue[T]) popBatch(dst []T, limit int) []T {
	n := min(q.count, limit)
	if n <= 0 {
		return dst[:0]
	}
	if cap(dst) < n {
		dst = make([]T, n)
	} else {
		dst = dst[:n]
	}
	first := min(n, len(q.buf)-q.head)
	copy(dst, q.buf[q.head:q.head+first])
	clear(q.buf[q.head : q.head+first])
	if first < n {
		rest := n - first
		copy(dst[first:], q.buf[:rest])
		clear(q.buf[:rest])
	}
	q.head = (q.head + n) & (len(q.buf) - 1)
	q.count -= n
	return dst
}

// pushFrontSlice 将超时未执行的剩余批次以O(len(items))逆推head游标归还队首，免O(N)平移
// 入参: items 按原FIFO顺序排列的剩余任务切片
func (q *ringQueue[T]) pushFrontSlice(items []T) {
	n := len(items)
	if n == 0 {
		return
	}
	if q.count+n > len(q.buf) {
		q.grow(q.count + n)
	}
	mask := len(q.buf) - 1
	q.head = (q.head - n) & mask
	first := min(n, len(q.buf)-q.head)
	copy(q.buf[q.head:q.head+first], items[:first])
	if first < n {
		copy(q.buf[:n-first], items[first:])
	}
	q.count += n
}

// drainAll 按FIFO顺序线性取出全部剩余元素并彻底释放底层数组
// 返回: []T 全部剩余元素
func (q *ringQueue[T]) drainAll() []T {
	if q.count == 0 {
		q.buf = nil
		q.head = 0
		q.tail = 0
		return nil
	}
	out := make([]T, q.count)
	first := min(q.count, len(q.buf)-q.head)
	copy(out, q.buf[q.head:q.head+first])
	if first < q.count {
		copy(out[first:], q.buf[:q.count-first])
	}
	clear(q.buf)
	q.buf = nil
	q.head = 0
	q.tail = 0
	q.count = 0
	return out
}

// shrink 在队列排空且容量超过驻留上限时释放超大底层数组，避免长期占用堆内存
// 入参: maxCap 允许长期驻留的最大容量
func (q *ringQueue[T]) shrink(maxCap int) {
	if q.count == 0 && len(q.buf) > maxCap {
		q.buf = nil
		q.head = 0
		q.tail = 0
	}
}

// alloc 在连续环形字节Arena中分配一段连续空间并拷贝源数据，满时按2的幂扩容换代以保证在途批次零竞态
// 入参: src 源字节切片
// 返回: []byte 目标连续切片, uint64 所属Arena代际, int 结束偏移, bool 是否从头部回绕分配
func (a *replyArena) alloc(src []byte) ([]byte, uint64, int, bool) {
	n := len(src)
	if n == 0 {
		return nil, a.gen, a.tail, false
	}
	var start int
	wrapped := false
	if a.wrap == 0 {
		if len(a.buf)-a.tail >= n {
			start = a.tail
			a.tail += n
		} else if a.inUse > 0 && a.freeHead >= n {
			a.wrap = a.tail
			start = 0
			a.tail = n
			wrapped = true
		} else {
			newCap := max(replyArenaInitCap, len(a.buf)*2)
			for newCap < n {
				newCap <<= 1
			}
			a.buf = make([]byte, newCap)
			a.gen++
			a.freeHead = 0
			a.wrap = 0
			a.inUse = 0
			start = 0
			a.tail = n
		}
	} else {
		if a.freeHead-a.tail >= n {
			start = a.tail
			a.tail += n
		} else {
			newCap := max(replyArenaInitCap, len(a.buf)*2)
			for newCap < n {
				newCap <<= 1
			}
			a.buf = make([]byte, newCap)
			a.gen++
			a.freeHead = 0
			a.wrap = 0
			a.inUse = 0
			start = 0
			a.tail = n
		}
	}
	dst := a.buf[start : start+n : start+n]
	copy(dst, src)
	a.inUse++
	return dst, a.gen, start + n, wrapped
}

// release 按FIFO顺序归还单条Arena分配并在全部排空时复位游标及收缩超大缓冲
// 入参: gen 所属Arena代际, end 条目结束偏移, wrapped 是否从头部回绕分配
func (a *replyArena) release(gen uint64, end int, wrapped bool) {
	if gen != a.gen || a.inUse <= 0 {
		return
	}
	a.inUse--
	if a.inUse == 0 {
		a.freeHead = 0
		a.tail = 0
		a.wrap = 0
		if len(a.buf) > maxRetainedReplyArena {
			a.buf = nil
			a.gen++
		}
		return
	}
	if wrapped {
		a.wrap = 0
	}
	a.freeHead = end
	if a.wrap > 0 && a.freeHead >= a.wrap {
		a.freeHead = 0
		a.wrap = 0
	}
}

// reset 清空并释放连续环形字节Arena底层缓冲
func (a *replyArena) reset() {
	a.buf = nil
	a.gen++
	a.freeHead = 0
	a.tail = 0
	a.wrap = 0
	a.inUse = 0
}

// pushBytes 将已编码RPC响应入队，小回复直接写入连续环形字节Arena并立即归还池化JSON缓冲，大回复零拷贝入队
// 入参: generation 页面代际, jb 池化JSON编码缓冲, raw 已编码JSON字节, cancelQueue 失败待取消调用队列, cancelID 失败待取消调用标识
// 返回: bool 是否需要唤醒发送器, bool 是否入队成功
func (q *replyQueue) pushBytes(generation uint64, jb *jsonBuffer, raw []byte, cancelQueue *callQueue, cancelID string) (bool, bool) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		releaseJSONBuffer(jb)
		return false, false
	}
	item := replyItem{generation: generation, cancelQueue: cancelQueue, cancelID: cancelID}
	releaseJB := false
	if len(raw) <= replyCopyThreshold {
		if len(raw) > 0 {
			item.raw, item.arenaGen, item.arenaEnd, item.arenaWrapped = q.arena.alloc(raw)
			item.inArena = true
		}
		releaseJB = true
	} else {
		item.raw = raw
		item.jb = jb
	}
	q.items.push(item)
	needWake := !q.scheduled
	if needWake {
		q.scheduled = true
	}
	q.mu.Unlock()
	if releaseJB {
		releaseJSONBuffer(jb)
	}
	return needWake, true
}

// releaseBatch 归还已消费批次占用的Arena字节空间与池化JSON缓冲并按需触发失败取消
// 入参: items 已消费响应项切片, cancel 是否触发待确认调用取消
func (q *replyQueue) releaseBatch(items []replyItem, cancel bool) {
	if len(items) == 0 {
		return
	}
	q.mu.Lock()
	for i := range items {
		if items[i].inArena {
			q.arena.release(items[i].arenaGen, items[i].arenaEnd, items[i].arenaWrapped)
		}
	}
	q.mu.Unlock()
	releaseReplyItems(items, cancel)
}

// clearScheduled 在唤醒投递失败时复位调度标记
func (q *replyQueue) clearScheduled() {
	q.mu.Lock()
	q.scheduled = false
	q.mu.Unlock()
}

// drainBatch 取出同页面代际且受条数与字节预算限制的一批RPC响应，仅在队列真正排空时复位调度标记
// 入参: dst 可复用的目标切片
// 返回: []replyItem 待发送批次, uint64 所属页面代际
func (q *replyQueue) drainBatch(dst []replyItem) ([]replyItem, uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.items.len() == 0 {
		q.scheduled = false
		q.items.shrink(maxRetainedRingCap)
		return dst[:0], 0
	}
	dst = dst[:0]
	mask := len(q.items.buf) - 1
	gen := q.items.buf[q.items.head].generation
	bytes := 0
	for q.items.count > 0 && len(dst) < maxReplyBatchCount {
		cur := q.items.buf[q.items.head]
		if cur.generation != gen {
			break
		}
		if len(dst) > 0 && bytes+len(cur.raw) > maxReplyBatchBytes {
			break
		}
		dst = append(dst, cur)
		q.items.buf[q.items.head] = replyItem{}
		q.items.head = (q.items.head + 1) & mask
		q.items.count--
		bytes += len(cur.raw)
		if len(cur.raw) >= maxReplyBatchBytes {
			break
		}
	}
	return dst, gen
}

// close 关闭RPC响应微批队列并释放全部尚未发送的Arena缓冲、JSON缓冲与待确认调用
func (q *replyQueue) close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	q.scheduled = false
	q.arena.reset()
	leftover := q.items.drainAll()
	q.mu.Unlock()
	releaseReplyItems(leftover, true)
}
