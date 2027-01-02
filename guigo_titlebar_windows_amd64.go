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
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// titleBarRecheckTimerID 跨显示器DPI切换后的标题栏复测定时器标识
const titleBarRecheckTimerID = 0x5002

// DWM与GDI延迟加载库、预缓存过程入口及内容标题栏子窗口回调
var (
	dwmapi                           = windows.NewLazySystemDLL("dwmapi.dll")
	gdi32                            = windows.NewLazySystemDLL("gdi32.dll")
	procCreateRectRgn                = gdi32.NewProc("CreateRectRgn")
	procCombineRgn                   = gdi32.NewProc("CombineRgn")
	procDeleteObject                 = gdi32.NewProc("DeleteObject")
	procDwmIsCompositionEnabled      = dwmapi.NewProc("DwmIsCompositionEnabled")
	procDwmExtendFrameIntoClientArea = dwmapi.NewProc("DwmExtendFrameIntoClientArea")
	procDwmSetWindowAttribute        = dwmapi.NewProc("DwmSetWindowAttribute")
	procDwmDefWindowProc             = dwmapi.NewProc("DwmDefWindowProc")
	procSetWindowRgn                 = user32.NewProc("SetWindowRgn")
	procBeginDeferWindowPos          = user32.NewProc("BeginDeferWindowPos")
	procDeferWindowPos               = user32.NewProc("DeferWindowPos")
	procEndDeferWindowPos            = user32.NewProc("EndDeferWindowPos")
	procGetSystemMetricsForDpi       = user32.NewProc("GetSystemMetricsForDpi")
	procGetSystemMetrics             = user32.NewProc("GetSystemMetrics")
	procIsZoomed                     = user32.NewProc("IsZoomed")
	procClientToScreen               = user32.NewProc("ClientToScreen")
	procScreenToClient               = user32.NewProc("ScreenToClient")
	procIsWindowVisible              = user32.NewProc("IsWindowVisible")
	procGetForegroundWindow          = user32.NewProc("GetForegroundWindow")
	procSetLayeredWindowAttributes   = user32.NewProc("SetLayeredWindowAttributes")
	procRedrawWindow                 = user32.NewProc("RedrawWindow")
	procGetSystemMenu                = user32.NewProc("GetSystemMenu")
	procEnableMenuItem               = user32.NewProc("EnableMenuItem")
	procTrackPopupMenuEx             = user32.NewProc("TrackPopupMenuEx")
	procSetTimer                     = user32.NewProc("SetTimer")
	procKillTimer                    = user32.NewProc("KillTimer")
	titleBarCallback                 = syscall.NewCallback(titleBarChildProc)
	titleBarButtonHits               = [4]uintptr{8, 9, 21, 20}
)

// titleBarButtonInfo 保存系统标题栏各元素的状态及屏幕坐标
type titleBarButtonInfo struct {
	Size   uint32
	Bounds rect
	States [6]uint32
	Rects  [6]rect
}

// titleBarColor 将已校验的RGB颜色转换为Win32的COLORREF
// 入参: value #RRGGBB颜色
// 返回: uint32 Win32颜色值
func titleBarColor(value string) uint32 {
	rgb, _ := strconv.ParseUint(value[1:], 16, 24)
	return uint32(rgb&0xff)<<16 | uint32(rgb&0xff00) | uint32(rgb>>16)
}

// titleBarRegion 创建物理像素GDI区域
// 入参: r 物理像素矩形
// 返回: uintptr 区域句柄, error 创建错误
func titleBarRegion(r rect) (uintptr, error) {
	region, _, err := procCreateRectRgn.Call(uintptr(r.Left), uintptr(r.Top), uintptr(r.Right), uintptr(r.Bottom))
	if region == 0 {
		return 0, err
	}
	return region, nil
}

// combineTitleBarRegion 合并区域并释放临时矩形句柄
// 入参: region 目标区域, r 物理矩形, mode 合并方式
// 返回: error 合并错误
func combineTitleBarRegion(region uintptr, r rect, mode uintptr) error {
	part, err := titleBarRegion(r)
	if err != nil {
		return err
	}
	defer procDeleteObject.Call(part)
	ok, _, err := procCombineRgn.Call(region, region, part, mode)
	if ok == 0 {
		return err
	}
	return nil
}

// applyTitleBarRegion 将区域所有权转交给窗口，失败时释放句柄
// 入参: hwnd 自有窗口, region 区域句柄, redraw 是否立即触发窗口重绘
// 返回: error 应用错误
func applyTitleBarRegion(hwnd, region uintptr, redraw bool) error {
	flag := uintptr(0)
	if redraw {
		flag = 1
	}
	ok, _, err := procSetWindowRgn.Call(hwnd, region, flag)
	if ok == 0 {
		procDeleteObject.Call(region)
		return err
	}
	return nil
}

// dragRegionPixels 先裁剪再向内取整，防止坐标溢出及命中范围扩展到相邻控件
// 入参: r 逻辑矩形, bounds 物理客户区, dpi 当前显示器DPI
// 返回: rect 裁剪后的物理矩形
func dragRegionPixels(r Rect, bounds rect, dpi uint32) rect {
	scale := float64(dpi) / 96
	width, height := float64(bounds.Right)/scale, float64(bounds.Bottom)/scale
	left, top := min(width, max(0, r.X)), min(height, max(0, r.Y))
	right, bottom := min(width, max(0, r.X+r.Width)), min(height, max(0, r.Y+r.Height))
	if r.Width == 0 || r.Height == 0 || right <= left || bottom <= top {
		return rect{}
	}
	pixels := rect{Left: int32(math.Ceil(left * scale)), Top: int32(math.Ceil(top * scale)), Right: min(bounds.Right, int32(math.Floor(right*scale))), Bottom: min(bounds.Bottom, int32(math.Floor(bottom*scale)))}
	if pixels.Right <= pixels.Left || pixels.Bottom <= pixels.Top {
		return rect{}
	}
	return pixels
}

// titleBarChildProc 将自有命中层的非客户区输入交给顶层窗口的系统处理
// 入参: hwnd 子窗口, msg 消息类型, wparam 消息参数, lparam 消息参数
// 返回: uintptr 消息处理结果
func titleBarChildProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	var n *nativeWindow
	if a := activeApp.Load(); a != nil {
		n = a.dragWindows[hwnd]
	}
	if n != nil && hwnd == n.dragWindow {
		switch {
		case msg == 0x84:
			result, _, _ := procSendMessageW.Call(n.hwnd, msg, wparam, lparam)
			return result
		case msg >= 0xa0 && msg <= 0xad || msg == 0x7b:
			result, _, _ := procSendMessageW.Call(n.hwnd, msg, wparam, lparam)
			return result
		case msg == 0x20:
			result, _, _ := procSendMessageW.Call(n.hwnd, msg, n.hwnd, lparam)
			return result
		}
	}
	result, _, _ := procDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return result
}

// validateTitleBarButtons 校验系统标题栏按钮测量矩形在当前DPI与窗口状态下是否合理，并在提供DWM按钮区时执行双向交叉核验
// 入参: visW 可见客户区宽度, border 顶边框厚度, offset 最大化纵向偏移, caption 标题栏基础高度, minBtnW 单按钮最小宽度, maxBtnW 单按钮最大宽度, visibleCount 可见按钮数, left 最左按钮左缘, right 最右按钮右缘, bottom 按钮底缘, zoomed 是否最大化, dwmBtns DWM按钮区矩形, hasDWM 是否提供DWM按钮区
// 返回: bool 测量矩形是否有效
func validateTitleBarButtons(visW, border, offset, caption, minBtnW, maxBtnW int32, visibleCount int, left, right, bottom int32, zoomed bool, dwmBtns rect, hasDWM bool) bool {
	if visibleCount <= 0 || left < 0 || left >= visW || right < visW-border || right > visW+border {
		return false
	}
	measuredW := visW - left
	minW := min(int32(visibleCount)*minBtnW, visW)
	maxW := int32(visibleCount) * maxBtnW
	if measuredW < minW || measuredW > maxW {
		return false
	}
	minH := max(int32(1), caption-2)
	maxH := caption + border + max(int32(2), border/2)
	if zoomed {
		maxH = caption + max(int32(2), border)
	}
	if bottom < minH || bottom > maxH {
		return false
	}
	if hasDWM && dwmBtns.Right > dwmBtns.Left && dwmBtns.Bottom > dwmBtns.Top {
		dwmW := dwmBtns.Right - dwmBtns.Left
		dwmH := dwmBtns.Bottom - dwmBtns.Top
		tolH := max(int32(4), border/2)
		matchH := bottom >= dwmH-tolH && bottom <= dwmH+tolH
		if !matchH && zoomed && dwmH > offset {
			adjH := dwmH - offset
			matchH = bottom >= adjH-tolH && bottom <= adjH+tolH
		}
		if !matchH {
			return false
		}
		tolW := max(border, minBtnW/4)
		if measuredW < dwmW-tolW || measuredW > dwmW+tolW {
			return false
		}
	}
	return true
}

// scaleMetricForDPI 按目标DPI与基准系统DPI比例四舍五入换算系统度量尺寸
// 入参: base 基准系统度量值, targetDPI 目标窗口DPI, baseDPI 系统基准DPI
// 返回: int32 换算后的物理像素尺寸
func scaleMetricForDPI(base int32, targetDPI, baseDPI uint32) int32 {
	if base == 0 || targetDPI == 0 || baseDPI == 0 || targetDPI == baseDPI {
		return base
	}
	if base > 0 {
		scaled := int32((int64(base)*int64(targetDPI) + int64(baseDPI)/2) / int64(baseDPI))
		if scaled < 1 {
			return 1
		}
		return scaled
	}
	return int32((int64(base)*int64(targetDPI) - int64(baseDPI)/2) / int64(baseDPI))
}

// resolveSystemMetricForDPI 按DPI专用接口或旧版GetSystemMetrics按比例换算系统尺寸
// 入参: index 系统尺寸索引, targetDPI 目标窗口DPI, baseDPI 系统基准DPI, getForDPI Win10+度量回调, getLegacy 旧版度量回调
// 返回: int32 物理像素尺寸
func resolveSystemMetricForDPI(index uintptr, targetDPI, baseDPI uint32, getForDPI func(uintptr, uint32) int32, getLegacy func(uintptr) int32) int32 {
	if targetDPI == 0 {
		if baseDPI != 0 {
			targetDPI = baseDPI
		} else {
			targetDPI = 96
		}
	}
	if getForDPI != nil {
		return getForDPI(index, targetDPI)
	}
	if getLegacy == nil {
		return 0
	}
	if baseDPI == 0 {
		baseDPI = 96
	}
	return scaleMetricForDPI(getLegacy(index), targetDPI, baseDPI)
}

// initializeTitleBarZoom 禁止内容标题栏模式的浏览器缩放和捏合缩放，保持网页与原生按钮对齐
// 入参: settings 当前WebView2设置接口
// 返回: error WebView接口或缩放设置错误
func (n *nativeWindow) initializeTitleBarZoom(settings *comObject) error {
	if n.options.TitleBar != TitleBarContent {
		return nil
	}
	if err := hresult(com1(settings, 18, 0)); err != nil {
		return err
	}
	iid := guid("{183E7052-1D03-43A0-AB99-98E043B66B39}")
	var settings5 *comObject
	if err := hresult(com2(settings, 0, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&settings5)))); err != nil {
		return err
	}
	defer release(settings5)
	return hresult(com1(settings5, 30, 0))
}

// storeTitleBarSnapshot 写入可供后台Goroutine无STA切换读取的标题栏状态快照
// 入参: info 最新标题栏信息
func (n *nativeWindow) storeTitleBarSnapshot(info TitleBarInfo) {
	n.titleBarMu.Lock()
	n.titleBarSnapshot = info
	n.titleBarSnapshotSet = true
	n.titleBarMu.Unlock()
}

// invalidateTitleBarCache 失效标题栏几何测量与已应用窗口布局缓存
func (n *nativeWindow) invalidateTitleBarCache() {
	n.titleBarCacheValid = false
	n.titleBarApplied = false
	n.cachedButtonsExact = false
	n.cachedButtonsRetried = false
}

// titleBarInfo 优先通过短读锁返回标题栏缓存快照免切STA线程，未就绪时回退STA查询
// 返回: TitleBarInfo 标题栏信息, error 查询错误
func (n *nativeWindow) titleBarInfo() (info TitleBarInfo, err error) {
	if n.isClosed() {
		return TitleBarInfo{}, ErrClosed
	}
	n.titleBarMu.RLock()
	info, ok := n.titleBarSnapshot, n.titleBarSnapshotSet
	n.titleBarMu.RUnlock()
	if ok {
		return info, nil
	}
	err = n.invoke(func() error {
		info = n.currentTitleBarInfo()
		n.storeTitleBarSnapshot(info)
		return nil
	})
	return
}

// setTitleBarColors 在宿主线程更新系统标题栏并通知内容区域
// 入参: colors 已校验的标题栏配色
// 返回: error 模式或系统配色错误
func (n *nativeWindow) setTitleBarColors(colors TitleBarColors) error {
	return n.invoke(func() error {
		if n.options.TitleBar != TitleBarContent {
			return errors.New("title bar colors require content title bar")
		}
		if n.options.TitleBarColors == colors {
			return nil
		}
		previous := n.options.TitleBarColors
		n.options.TitleBarColors = colors
		if err := n.applyTitleBarColors(n.isActive()); err != nil {
			n.options.TitleBarColors = previous
			_ = n.applyTitleBarColors(n.isActive())
			return err
		}
		n.publishTitleBarChange(false)
		return nil
	})
}

// setDragRegions 在宿主线程替换拖动区域
// 入参: regions 已复制并校验的逻辑像素矩形
// 返回: error 设置错误
func (n *nativeWindow) setDragRegions(regions []Rect) error {
	return n.invoke(func() error {
		if n.options.TitleBar != TitleBarContent {
			return errors.New("drag regions require content title bar")
		}
		if slices.Equal(n.dragRegions, regions) {
			return nil
		}
		previous := n.dragRegions
		prevValid := n.dragRgnValid
		n.dragRegions = regions
		n.dragRgnValid = false
		if err := n.layoutDragRegions(); err != nil {
			n.dragRegions = previous
			n.dragRgnValid = prevValid
			return err
		}
		return nil
	})
}

// titleBarMetric 返回当前DPI下的系统尺寸，缺失新版接口时降级调用GetSystemMetrics并按DPI比例换算
// 入参: index 系统尺寸索引
// 返回: int32 物理像素尺寸
func (n *nativeWindow) titleBarMetric(index uintptr) int32 {
	var getForDPI func(uintptr, uint32) int32
	if procGetSystemMetricsForDpi.Find() == nil {
		getForDPI = func(idx uintptr, dpi uint32) int32 {
			value, _, _ := procGetSystemMetricsForDpi.Call(idx, uintptr(dpi))
			return int32(value)
		}
	}
	var getLegacy func(uintptr) int32
	if procGetSystemMetrics.Find() == nil {
		getLegacy = func(idx uintptr) int32 {
			value, _, _ := procGetSystemMetrics.Call(idx)
			return int32(value)
		}
	}
	var baseDPI uint32 = 96
	if n.app != nil && n.app.dpi != 0 {
		baseDPI = n.app.dpi
	}
	return resolveSystemMetricForDPI(index, n.dpi, baseDPI, getForDPI, getLegacy)
}

// titleBarBorder 返回系统调整大小边缘的物理高度
// 返回: int32 物理像素高度
func (n *nativeWindow) titleBarBorder() int32 {
	return n.titleBarMetric(33) + n.titleBarMetric(92)
}

// titleBarOffset 返回最大化时移出屏幕的顶部边框高度
// 返回: int32 内容区域的物理纵向偏移
func (n *nativeWindow) titleBarOffset() int32 {
	zoomed, _, _ := procIsZoomed.Call(n.hwnd)
	if zoomed != 0 {
		return n.titleBarBorder()
	}
	return 0
}

// isActive 返回顶层窗口当前是否为系统前台激活窗口
// 返回: bool 是否处于激活态
func (n *nativeWindow) isActive() bool {
	if n.hwnd == 0 {
		return false
	}
	foreground, _, _ := procGetForegroundWindow.Call()
	return foreground == n.hwnd
}

// computeTitleBarMetrics 一次测算标题栏高度、按钮保留区及各系统按钮的相对客户区矩形
// 入参: client 顶层窗口客户区, zoomed 是否最大化, visible 是否可见
// 返回: int32 标题栏高度, int32 顶边框厚度, int32 最大化纵向偏移, rect 按钮保留区, [4]rect 按钮相对矩形, bool 是否精确测量
func (n *nativeWindow) computeTitleBarMetrics(client rect, zoomed, visible bool) (int32, int32, int32, rect, [4]rect, bool) {
	border := n.titleBarBorder()
	offset := int32(0)
	if zoomed {
		offset = border
	}
	visW := max(0, client.Right)
	visH := max(0, client.Bottom-offset)
	caption := n.titleBarMetric(4)
	height := caption + border
	cxSize := n.titleBarMetric(30)
	width := 3 * max(n.pixels(46), cxSize)
	var buttonRects [4]rect
	exact := false
	if visible {
		origin := point{}
		procClientToScreen.Call(n.hwnd, uintptr(unsafe.Pointer(&origin)))
		origin.Y += offset
		var buttons titleBarButtonInfo
		buttons.Size = uint32(unsafe.Sizeof(buttons))
		procDefWindowProcW.Call(n.hwnd, 0x33f, 0, uintptr(unsafe.Pointer(&buttons)))
		left, right, bottom, visibleCount := visW, int32(0), int32(0), 0
		for slot, index := range [4]int{2, 3, 4, 5} {
			r := buttons.Rects[index]
			if buttons.States[index]&0x18000 == 0 && r.Right > r.Left && r.Bottom > r.Top {
				rel := rect{Left: r.Left - origin.X, Top: r.Top - origin.Y, Right: r.Right - origin.X, Bottom: r.Bottom - origin.Y}
				left = min(left, rel.Left)
				right = max(right, rel.Right)
				bottom = max(bottom, rel.Bottom)
				visibleCount++
				if buttons.States[index]&0x18001 == 0 {
					buttonRects[slot] = rel
				}
			}
		}
		minBtnW := min(n.pixels(36), cxSize)
		maxBtnW := max(n.pixels(54), cxSize+border)
		measuredW := visW - left
		var dwmBtns rect
		hasDWM := false
		if validateTitleBarButtons(visW, border, offset, caption, minBtnW, maxBtnW, visibleCount, left, right, bottom, zoomed, rect{}, false) {
			needDWM := n.titleBarDPIDirty || !n.titleBarCacheValid || !n.cachedButtonsExact || n.lastDPI != n.dpi || n.lastZoomed != zoomed || n.lastVisible != visible || bottom != n.cachedTitleHeight || measuredW != n.cachedButtonsRect.Right-n.cachedButtonsRect.Left
			if needDWM {
				if hr, _, _ := procDwmGetWindowAttribute.Call(n.hwnd, 5, uintptr(unsafe.Pointer(&dwmBtns)), unsafe.Sizeof(dwmBtns)); hresult(hr) == nil {
					hasDWM = true
				}
			}
			if !hasDWM || validateTitleBarButtons(visW, border, offset, caption, minBtnW, maxBtnW, visibleCount, left, right, bottom, zoomed, dwmBtns, true) {
				height, width = bottom, measuredW
				exact = true
			} else {
				buttonRects = [4]rect{}
			}
		} else {
			buttonRects = [4]rect{}
		}
	}
	height = min(visH, height)
	return height, border, offset, rect{Left: max(0, visW-width), Right: visW, Bottom: height}, buttonRects, exact
}

// applyTitleBarMetricsSnapshot 将测算结果写入标题栏布局快照缓存
// 入参: client 客户区, zoomed 最大化标记, visible 可见标记, height 标题栏高度, border 顶边框, offset 纵向偏移, buttons 按钮保留区, buttonRects 各按钮矩形, exact 是否精确
func (n *nativeWindow) applyTitleBarMetricsSnapshot(client rect, zoomed, visible bool, height, border, offset int32, buttons rect, buttonRects [4]rect, exact bool) {
	n.lastClientRect = client
	n.lastDPI = n.dpi
	n.lastZoomed = zoomed
	n.lastVisible = visible
	n.cachedTitleHeight = height
	if visH := max(0, client.Bottom-offset); visH >= height || n.cachedRawTitleHeight == 0 {
		n.cachedRawTitleHeight = height
	}
	n.cachedTitleBorder = border
	n.cachedTitleOffset = offset
	n.cachedButtonsRect = buttons
	n.cachedButtonsWidth = buttons.Right - buttons.Left
	n.cachedButtonRects = buttonRects
	n.cachedButtonsExact = exact
	n.titleBarCacheValid = true
}

// refreshTitleBarCache 从系统重新测量并更新标题栏布局缓存，最小化期间保留已有有效测量值
func (n *nativeWindow) refreshTitleBarCache() {
	iconicVal, _, _ := procIsIconic.Call(n.hwnd)
	if iconicVal != 0 {
		return
	}
	var client rect
	procGetClientRect.Call(n.hwnd, uintptr(unsafe.Pointer(&client)))
	zoomedVal, _, _ := procIsZoomed.Call(n.hwnd)
	visibleVal, _, _ := procIsWindowVisible.Call(n.hwnd)
	zoomed := zoomedVal != 0
	visible := visibleVal != 0
	height, border, offset, buttons, buttonRects, exact := n.computeTitleBarMetrics(client, zoomed, visible)
	n.applyTitleBarMetricsSnapshot(client, zoomed, visible, height, border, offset, buttons, buttonRects, exact)
}

// cachedButtonHit 直接查询缓存的按钮相对矩形返回原生命中代码，零WM_GETTITLEBARINFOEX调用
// 入参: p 内容客户区物理像素坐标
// 返回: uintptr 原生按钮命中代码，未命中返回HTCLIENT
func (n *nativeWindow) cachedButtonHit(p point) uintptr {
	for i, r := range n.cachedButtonRects {
		if r.Right > r.Left && r.Bottom > r.Top && p.X >= r.Left && p.X < r.Right && p.Y >= r.Top && p.Y < r.Bottom {
			return titleBarButtonHits[i]
		}
	}
	return 1
}

// currentTitleBarInfo 读取当前系统状态并复用标题栏几何缓存换算逻辑尺寸
// 返回: TitleBarInfo 标题栏信息
func (n *nativeWindow) currentTitleBarInfo() TitleBarInfo {
	zoomedVal, _, _ := procIsZoomed.Call(n.hwnd)
	zoomed := zoomedVal != 0
	info := TitleBarInfo{Active: n.isActive(), Maximized: zoomed, Material: n.options.WindowMaterial}
	if n.options.TitleBar == TitleBarContent {
		info.Colors = n.options.TitleBarColors
		if !n.titleBarCacheValid || n.lastDPI != n.dpi || n.lastZoomed != zoomed {
			n.refreshTitleBarCache()
		}
		scaleDPI := n.lastDPI
		if scaleDPI == 0 {
			scaleDPI = n.dpi
		}
		scale := float64(scaleDPI) / 96
		info.Height = float64(n.cachedTitleHeight) / scale
		info.Right = float64(n.cachedButtonsRect.Right-n.cachedButtonsRect.Left) / scale
	}
	return info
}

// initializeTitleBar 创建自有WebView容器及半透明原生命中层，不访问浏览器内部窗口
// 命中层使用1/255不透明度，零不透明度会使Windows跳过鼠标命中
// 返回: error 初始化错误
func (n *nativeWindow) initializeTitleBar() error {
	if n.options.TitleBar != TitleBarContent {
		return nil
	}
	var composition int32
	hr, _, _ := procDwmIsCompositionEnabled.Call(uintptr(unsafe.Pointer(&composition)))
	if err := hresult(hr); err != nil {
		return err
	}
	if composition == 0 {
		return errors.New("content title bar requires desktop composition")
	}
	if supportsWindowMaterial(WindowMicaAlt) {
		if err := n.applyWindowBackdrop(); err != nil && n.options.WindowMaterial != WindowSolid {
			return err
		}
	}
	if err := n.applyTitleBarColors(n.isActive()); err != nil {
		return err
	}
	className, err := n.app.ensureTitleClass()
	if err != nil {
		return err
	}
	n.contentWindow, _, err = procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(className)), 0, 0x52000000, 0, 0, 1, 1, n.hwnd, 0, n.app.instanceHandle, 0)
	if n.contentWindow == 0 {
		runtime.KeepAlive(className)
		return err
	}
	n.dragWindow, _, err = procCreateWindowExW.Call(0x08080000, uintptr(unsafe.Pointer(className)), 0, 0x54000000, 0, 0, 1, 1, n.hwnd, 0, n.app.instanceHandle, 0)
	runtime.KeepAlive(className)
	if n.dragWindow == 0 {
		return err
	}
	n.app.dragWindows[n.dragWindow] = n
	ok, _, err := procSetLayeredWindowAttributes.Call(n.dragWindow, 0, 1, 2)
	if ok == 0 {
		return err
	}
	ok, _, err = procSetWindowPos.Call(n.hwnd, 0, 0, 0, 0, 0, 0x37)
	if ok == 0 {
		return err
	}
	return n.layoutTitleBar()
}

// applyTitleBarColors 同步系统标题栏配色，零值跟随系统深浅色外观，状态未变时直接跳过DWM设置与重绘
// 入参: focused 窗口是否激活
// 返回: error 系统配色错误，不支持配色属性的系统保留原生绘制
func (n *nativeWindow) applyTitleBarColors(focused bool) error {
	colors := n.options.TitleBarColors
	if n.hwnd == 0 {
		return nil
	}
	background, foreground, dark := uint32(0xffffffff), uint32(0xffffffff), uint32(0)
	if colors == (TitleBarColors{}) {
		if systemDark() {
			dark = 1
		}
	} else {
		bg, fg := colors.Background, colors.Foreground
		if !focused {
			bg, fg = colors.InactiveBackground, colors.InactiveForeground
		}
		background, foreground = titleBarColor(bg), titleBarColor(fg)
		if (background&0xff)*299+((background>>8)&0xff)*587+((background>>16)&0xff)*114 < 128000 {
			dark = 1
		}
	}
	if n.options.WindowMaterial != WindowSolid {
		background = 0xffffffff
	}
	if n.titleBarColorApplied && n.appliedTitleDark == dark && n.appliedTitleBg == background && n.appliedTitleFg == foreground {
		return nil
	}
	n.titleBarColorApplied = false
	for _, attribute := range []struct {
		id    uintptr
		color uint32
	}{{20, dark}, {35, background}, {36, foreground}} {
		hr, _, _ := procDwmSetWindowAttribute.Call(n.hwnd, attribute.id, uintptr(unsafe.Pointer(&attribute.color)), unsafe.Sizeof(attribute.color))
		if uint32(hr) != 0x80070057 && uint32(hr) != 0x80004001 {
			if err := hresult(hr); err != nil {
				return err
			}
		}
	}
	n.appliedTitleDark = dark
	n.appliedTitleBg = background
	n.appliedTitleFg = foreground
	n.titleBarColorApplied = true
	procRedrawWindow.Call(n.hwnd, 0, 0, 0x401)
	return nil
}

// layoutTitleBar 更新自有窗口的裁剪、层次和DWM原生按钮区域，尺寸DPI与状态未变时直接短路
// 返回: error 布局错误
func (n *nativeWindow) layoutTitleBar() error {
	return n.layoutTitleBarWith(false)
}

// layoutTitleBarWith 更新自有窗口的裁剪、层次和DWM原生按钮区域，recheck为真时复测系统按钮以修正最大化过渡帧误差
// 入参: recheck 是否强制复测系统标题栏几何
// 返回: error 布局错误
func (n *nativeWindow) layoutTitleBarWith(recheck bool) error {
	if n.contentWindow == 0 || n.dragWindow == 0 || n.titleBarLayout {
		return nil
	}
	n.titleBarLayout = true
	defer func() { n.titleBarLayout = false }()
	iconic, _, _ := procIsIconic.Call(n.hwnd)
	if iconic != 0 {
		return nil
	}
	var client rect
	procGetClientRect.Call(n.hwnd, uintptr(unsafe.Pointer(&client)))
	zoomedVal, _, _ := procIsZoomed.Call(n.hwnd)
	visibleVal, _, _ := procIsWindowVisible.Call(n.hwnd)
	zoomed := zoomedVal != 0
	visible := visibleVal != 0
	if !recheck && n.titleBarApplied && n.appliedClientRect == client && n.appliedDPI == n.dpi && n.appliedZoomed == zoomed && n.appliedVisible == visible {
		return nil
	}
	if recheck || !n.titleBarCacheValid || n.lastClientRect != client || n.lastDPI != n.dpi || n.lastZoomed != zoomed || n.lastVisible != visible {
		if n.titleBarInSizeMove && !recheck && n.titleBarCacheValid && n.lastDPI == n.dpi && n.lastZoomed == zoomed && n.lastVisible == visible {
			visW := max(0, client.Right)
			visH := max(0, client.Bottom-n.cachedTitleOffset)
			rawH := n.cachedRawTitleHeight
			if rawH == 0 {
				rawH = n.cachedTitleHeight
			}
			height := min(visH, rawH)
			dx := visW - max(0, n.lastClientRect.Right)
			buttons := rect{Left: max(0, visW-n.cachedButtonsWidth), Right: visW, Bottom: height}
			buttonRects := n.cachedButtonRects
			if dx != 0 {
				for i := range buttonRects {
					if buttonRects[i].Right > buttonRects[i].Left {
						buttonRects[i].Left += dx
						buttonRects[i].Right += dx
					}
				}
			}
			n.lastClientRect = client
			n.cachedTitleHeight = height
			n.cachedButtonsRect = buttons
			n.cachedButtonRects = buttonRects
		} else {
			if !n.titleBarApplied || n.appliedDPI != n.dpi || n.appliedZoomed != zoomed {
				border := n.titleBarBorder()
				offset := int32(0)
				if zoomed {
					offset = border
				}
				if err := n.extendWindowFrameWith(offset, border); err != nil {
					return err
				}
			}
			n.cachedButtonsRetried = false
			height, border, offset, buttons, buttonRects, exact := n.computeTitleBarMetrics(client, zoomed, visible)
			n.applyTitleBarMetricsSnapshot(client, zoomed, visible, height, border, offset, buttons, buttonRects, exact)
		}
	}
	if n.titleBarApplied && n.appliedClientRect == client && n.appliedDPI == n.dpi && n.appliedZoomed == zoomed && n.appliedVisible == visible && n.appliedTitleHeight == n.cachedTitleHeight && n.appliedButtonsRect == n.cachedButtonsRect {
		return nil
	}
	n.titleBarApplied = false
	border, offset, buttons := n.cachedTitleBorder, n.cachedTitleOffset, n.cachedButtonsRect
	bounds := rect{Right: max(0, client.Right), Bottom: max(0, client.Bottom-offset)}
	if err := n.extendWindowFrameWith(offset, border); err != nil {
		return err
	}
	if !n.titleBarPosApplied || n.appliedSubOffset != offset || n.appliedSubBounds != bounds {
		if err := n.positionTitleBarWindows(offset, bounds); err != nil {
			return err
		}
		n.appliedSubOffset = offset
		n.appliedSubBounds = bounds
		n.titleBarPosApplied = true
	}
	if err := n.applyContentWindowRegion(bounds, buttons); err != nil {
		return err
	}
	if err := n.layoutDragRegionsWith(bounds, buttons, zoomed, border); err != nil {
		return err
	}
	if n.controller != nil {
		var r rect
		procGetClientRect.Call(n.contentWindow, uintptr(unsafe.Pointer(&r)))
		com1(n.controller, 6, uintptr(unsafe.Pointer(&r)))
	}
	n.appliedClientRect = client
	n.appliedDPI = n.dpi
	n.appliedZoomed = zoomed
	n.appliedVisible = visible
	n.appliedTitleHeight = n.cachedTitleHeight
	n.appliedButtonsRect = n.cachedButtonsRect
	n.titleBarApplied = true
	return nil
}

// positionTitleBarWindows 使用DeferWindowPos原子化同步标题栏命中层与WebView宿主子窗口位置及层次
// 入参: offset 最大化纵向偏移, bounds 内容客户区物理尺寸
// 返回: error 定位错误
func (n *nativeWindow) positionTitleBarWindows(offset int32, bounds rect) error {
	hdwp, _, err := procBeginDeferWindowPos.Call(2)
	if hdwp == 0 {
		return err
	}
	hdwp, _, err = procDeferWindowPos.Call(hdwp, n.contentWindow, 0, 0, uintptr(offset), uintptr(bounds.Right), uintptr(bounds.Bottom), 0x14)
	if hdwp == 0 {
		return err
	}
	hdwp, _, err = procDeferWindowPos.Call(hdwp, n.dragWindow, 0, 0, uintptr(offset), uintptr(bounds.Right), uintptr(bounds.Bottom), 0x10)
	if hdwp == 0 {
		return err
	}
	ok, _, err := procEndDeferWindowPos.Call(hdwp)
	if ok == 0 {
		return err
	}
	return nil
}

// applyContentWindowRegion 仅在内容区或系统按钮几何实际变化时重建并应用WebView宿主窗口区域，拖拽缩放中按钮坐标未变且缩小时延迟GDI重建
// 入参: bounds 内容客户区, buttons 系统按钮保留区
// 返回: error 区域错误
func (n *nativeWindow) applyContentWindowRegion(bounds, buttons rect) error {
	if n.contentRgnApplied {
		if n.contentRgnBounds == bounds && n.contentRgnButtons == buttons {
			n.contentRgnDeferred = false
			return nil
		}
		if n.titleBarInSizeMove && n.contentRgnButtons == buttons && bounds.Right <= n.contentRgnBounds.Right && bounds.Bottom <= n.contentRgnBounds.Bottom {
			n.contentRgnDeferred = true
			return nil
		}
	}
	content, err := titleBarRegion(bounds)
	if err != nil {
		return err
	}
	if err := combineTitleBarRegion(content, buttons, 4); err != nil {
		procDeleteObject.Call(content)
		return err
	}
	if err := applyTitleBarRegion(n.contentWindow, content, !n.titleBarInSizeMove); err != nil {
		return err
	}
	n.contentRgnBounds = bounds
	n.contentRgnButtons = buttons
	n.contentRgnApplied = true
	n.contentRgnDeferred = false
	return nil
}

// layoutDragRegions 更新命中层区域，优先复用当前标题栏几何快照
// 返回: error 区域错误
func (n *nativeWindow) layoutDragRegions() error {
	if n.dragWindow == 0 {
		return nil
	}
	if !n.titleBarCacheValid || n.lastDPI != n.dpi {
		n.refreshTitleBarCache()
	}
	bounds := rect{Right: max(0, n.lastClientRect.Right), Bottom: max(0, n.lastClientRect.Bottom-n.cachedTitleOffset)}
	return n.layoutDragRegionsWith(bounds, n.cachedButtonsRect, n.lastZoomed, n.cachedTitleBorder)
}

// layoutDragRegionsWith 使用已测算的几何参数重建拖动命中区，几何未变或拖拽缩放中跳过SetWindowRgn
// 入参: bounds 内容客户区, buttons 系统按钮保留区, zoomed 是否最大化, border 顶边框厚度
// 返回: error 区域错误
func (n *nativeWindow) layoutDragRegionsWith(bounds, buttons rect, zoomed bool, border int32) error {
	if n.dragWindow == 0 {
		return nil
	}
	if n.titleBarInSizeMove {
		n.dragRgnDeferred = true
		n.dragRgnValid = false
		return nil
	}
	top := rect{Right: bounds.Right}
	if !zoomed && !n.options.FixedSize {
		top.Bottom = min(bounds.Bottom, border)
	}
	n.dragRgnScratch = n.dragRgnScratch[:0]
	for _, r := range n.dragRegions {
		px := dragRegionPixels(r, bounds, n.dpi)
		if px.Right > px.Left && px.Bottom > px.Top {
			n.dragRgnScratch = append(n.dragRgnScratch, px)
		}
	}
	if n.dragRgnApplied && n.dragRgnTop == top && n.dragRgnButtons == buttons && slices.Equal(n.dragRgnRects, n.dragRgnScratch) {
		n.dragRgnBounds = bounds
		n.dragRgnDPI = n.dpi
		n.dragRgnValid = true
		n.dragRgnDeferred = false
		return nil
	}
	drag, err := titleBarRegion(top)
	if err != nil {
		return err
	}
	for _, px := range n.dragRgnScratch {
		if err := combineTitleBarRegion(drag, px, 2); err != nil {
			procDeleteObject.Call(drag)
			return err
		}
	}
	if err := combineTitleBarRegion(drag, buttons, 4); err != nil {
		procDeleteObject.Call(drag)
		return err
	}
	if err := applyTitleBarRegion(n.dragWindow, drag, false); err != nil {
		return err
	}
	n.dragRgnTop = top
	n.dragRgnButtons = buttons
	n.dragRgnBounds = bounds
	n.dragRgnDPI = n.dpi
	n.dragRgnRects = append(n.dragRgnRects[:0], n.dragRgnScratch...)
	n.dragRgnApplied = true
	n.dragRgnValid = true
	n.dragRgnDeferred = false
	return nil
}

// hitTestDragRegion 判断内容客户区物理坐标是否命中拖动区域，优先纯整数比对预计算的dragRgnRects
// 入参: p 内容客户区物理像素坐标, client 内容客户区物理尺寸
// 返回: bool 是否命中拖动区域
func (n *nativeWindow) hitTestDragRegion(p point, client rect) bool {
	if n.dragRgnValid && n.dragRgnBounds == client && n.dragRgnDPI == n.dpi {
		for _, r := range n.dragRgnRects {
			if p.X >= r.Left && p.X < r.Right && p.Y >= r.Top && p.Y < r.Bottom {
				return true
			}
		}
		return false
	}
	for _, region := range n.dragRegions {
		r := dragRegionPixels(region, client, n.dpi)
		if p.X >= r.Left && p.X < r.Right && p.Y >= r.Top && p.Y < r.Bottom {
			return true
		}
	}
	return false
}

// flushDeferredTitleBarRegions 在拖拽缩放结束后按最新几何补应用推迟的窗口区域
func (n *nativeWindow) flushDeferredTitleBarRegions() {
	if !n.contentRgnDeferred && !n.dragRgnDeferred {
		return
	}
	iconic, _, _ := procIsIconic.Call(n.hwnd)
	if iconic != 0 {
		n.titleBarApplied = false
		n.contentRgnDeferred = false
		n.dragRgnDeferred = false
		return
	}
	if !n.titleBarCacheValid || n.lastDPI != n.dpi {
		n.refreshTitleBarCache()
	}
	bounds := rect{Right: max(0, n.lastClientRect.Right), Bottom: max(0, n.lastClientRect.Bottom-n.cachedTitleOffset)}
	if n.contentRgnDeferred {
		n.contentRgnDeferred = false
		if n.contentWindow != 0 {
			if err := n.applyContentWindowRegion(bounds, n.cachedButtonsRect); err != nil {
				n.reportError(err)
			}
		}
	}
	if n.dragRgnDeferred {
		n.dragRgnDeferred = false
		if err := n.layoutDragRegionsWith(bounds, n.cachedButtonsRect, n.lastZoomed, n.cachedTitleBorder); err != nil {
			n.reportError(err)
		}
	}
}

// titleBarProc 处理自定义非客户区和合并后的布局通知
// 入参: hwnd 顶层窗口, msg 消息类型, wparam 消息参数, lparam 消息参数
// 返回: uintptr 消息结果, bool 是否已经处理
func (n *nativeWindow) titleBarProc(hwnd, msg, wparam, lparam uintptr) (uintptr, bool) {
	if msg == 0x8003 {
		n.titleBarPending = false
		iconic, _, _ := procIsIconic.Call(hwnd)
		if iconic != 0 {
			n.publishTitleBarChange(false)
			return 0, true
		}
		recheck := n.titleBarNeedsRecheck || n.titleBarDPIDirty
		n.titleBarNeedsRecheck = false
		if n.syncDPI() {
			n.titleBarDPIDirty = true
			n.invalidateTitleBarCache()
			recheck = true
		}
		if err := n.layoutTitleBarWith(recheck); err != nil {
			n.reportError(err)
		}
		if n.titleBarDPIDirty {
			n.syncControllerBounds()
			if !n.titleBarInSizeMove {
				n.titleBarDPIDirty = false
				n.armTitleBarRecheckTimer()
			}
		} else if n.options.TitleBar == TitleBarContent && !n.cachedButtonsExact && !n.titleBarInSizeMove {
			n.armTitleBarRecheckTimer()
		}
		n.publishTitleBarChange(false)
		return 0, true
	}
	if msg == 0x0113 && wparam == titleBarRecheckTimerID {
		n.clearTitleBarRecheckTimer()
		iconic, _, _ := procIsIconic.Call(hwnd)
		visible, _, _ := procIsWindowVisible.Call(hwnd)
		if iconic != 0 || visible == 0 || n.titleBarInSizeMove {
			return 0, true
		}
		if n.syncDPI() {
			n.invalidateTitleBarCache()
			if n.options.TitleBar == TitleBarContent {
				procSetWindowPos.Call(hwnd, 0, 0, 0, 0, 0, 0x37)
				n.titleBarColorApplied = false
				if err := n.applyTitleBarColors(n.isActive()); err != nil {
					n.reportError(err)
				}
			}
		}
		if err := n.layoutTitleBarWith(true); err != nil {
			n.reportError(err)
		}
		n.syncControllerBounds()
		n.publishTitleBarChange(false)
		return 0, true
	}
	if msg == 0x231 {
		n.titleBarInSizeMove = true
		n.clearTitleBarRecheckTimer()
	}
	if msg == 0x232 {
		n.titleBarInSizeMove = false
		if n.moveNotifyPending || n.moveNotifyTimerArmed {
			n.flushMoveNotify()
		}
		if n.syncDPI() {
			n.titleBarDPIDirty = true
		}
		if n.titleBarDPIDirty || (n.options.TitleBar == TitleBarContent && !n.cachedButtonsExact) {
			n.invalidateTitleBarCache()
			if n.titleBarDPIDirty && n.options.TitleBar == TitleBarContent {
				procSetWindowPos.Call(hwnd, 0, 0, 0, 0, 0, 0x37)
				n.titleBarColorApplied = false
				if err := n.applyTitleBarColors(n.isActive()); err != nil {
					n.reportError(err)
				}
			}
			n.scheduleTitleBarChangeWith(true)
			if !n.titleBarReady {
				n.flushDeferredTitleBarRegions()
			} else {
				n.contentRgnDeferred = false
				n.dragRgnDeferred = false
			}
		} else if n.contentRgnDeferred || n.dragRgnDeferred {
			n.flushDeferredTitleBarRegions()
		}
	}
	if msg == 0x18 && wparam == 0 {
		n.titleBarInSizeMove = false
		n.titleBarApplied = false
		n.contentRgnDeferred = false
		n.dragRgnDeferred = false
		n.clearTitleBarRecheckTimer()
	}
	if msg == 0x1a || msg == 0x31a {
		n.app.checkSystemTheme()
	}
	if msg == 0x31a || msg == 0x31e {
		n.frameMarginsApplied = false
		n.titleBarColorApplied = false
	}
	if msg == 0x18 || msg == 0x1a || msg == 0x31a || msg == 0x31e {
		n.invalidateTitleBarCache()
		n.scheduleTitleBarChangeWith(true)
	} else if msg == 6 {
		n.scheduleTitleBarChangeWith(false)
	}
	if n.hwnd != 0 && n.options.WindowMaterial != WindowSolid {
		if msg == 0x31a || msg == 0x31e {
			if err := n.extendWindowFrame(); err != nil {
				n.reportError(err)
			}
		}
		if n.options.TitleBar == TitleBarSystem && (msg == 0x1a || msg == 0x31a || msg == 0x31e) {
			if err := n.applyTitleBarColors(n.isActive()); err != nil {
				n.reportError(err)
			}
		}
	}
	if n.options.TitleBar != TitleBarContent {
		return 0, false
	}
	if n.hwnd != 0 {
		if n.options.TitleBarColors != (TitleBarColors{}) && (msg == 0x86 || msg == 0x31a || msg == 0x31e) {
			var focused bool
			if msg == 0x86 {
				focused = wparam != 0
			} else {
				focused = n.isActive()
			}
			if err := n.applyTitleBarColors(focused); err != nil {
				n.reportError(err)
			}
		} else if n.options.TitleBarColors == (TitleBarColors{}) && (msg == 0x1a || msg == 0x31a || msg == 0x31e) {
			if err := n.applyTitleBarColors(n.isActive()); err != nil {
				n.reportError(err)
			}
		}
	}
	if msg == 0xa5 && wparam == 2 {
		if n.app.activeTrayMenu == nil && n.titleMenuPending.CompareAndSwap(false, true) {
			go func() {
				defer n.titleMenuPending.Store(false)
				_ = n.app.invokeTop(nil, func() error {
					n.showTitleBarMenu(lparam)
					return nil
				})
			}()
		}
		return 0, true
	}
	if msg == 0x83 && lparam != 0 {
		r := *(**rect)(unsafe.Pointer(&lparam))
		top := r.Top
		procDefWindowProcW.Call(hwnd, msg, wparam, lparam)
		r.Top = top
		return 0, true
	}
	var result uintptr
	handled, _, _ := procDwmDefWindowProc.Call(hwnd, msg, wparam, lparam, uintptr(unsafe.Pointer(&result)))
	if handled != 0 {
		return result, true
	}
	if msg == 0x84 {
		if !n.titleBarCacheValid || n.lastDPI != n.dpi {
			n.refreshTitleBarCache()
		}
		p := point{X: int32(int16(lparam)), Y: int32(int16(lparam >> 16))}
		procScreenToClient.Call(hwnd, uintptr(unsafe.Pointer(&p)))
		p.Y -= n.cachedTitleOffset
		client := rect{Right: max(0, n.lastClientRect.Right), Bottom: max(0, n.lastClientRect.Bottom-n.cachedTitleOffset)}
		if p.X >= 0 && p.X < client.Right && p.Y >= 0 && p.Y < client.Bottom {
			border := n.cachedTitleBorder
			if !n.lastZoomed && !n.options.FixedSize && p.Y < border {
				if p.X < border {
					return 13, true
				}
				if p.X >= client.Right-border {
					return 14, true
				}
				return 12, true
			}
			buttons := n.cachedButtonsRect
			if p.X >= buttons.Left && p.Y < buttons.Bottom {
				if !n.cachedButtonsExact && !n.cachedButtonsRetried {
					n.cachedButtonsRetried = true
					n.refreshTitleBarCache()
				}
				return n.cachedButtonHit(p), true
			}
			if n.hitTestDragRegion(p, client) {
				return 2, true
			}
			return 1, true
		}
	}
	return 0, false
}

// showTitleBarMenu 在最外层消息循环显示拖动区域的原生窗口菜单并交回系统命令处理
// 入参: position 屏幕坐标组成的消息参数
func (n *nativeWindow) showTitleBarMenu(position uintptr) {
	if n.closed.Load() || n.app.quitting || n.ctx.Err() != nil || n.app.activeTrayMenu != nil {
		return
	}
	menu, _, _ := procGetSystemMenu.Call(n.hwnd, 0)
	if menu == 0 {
		return
	}
	zoomed, _, _ := procIsZoomed.Call(n.hwnd)
	iconic, _, _ := procIsIconic.Call(n.hwnd)
	for _, item := range []struct {
		command uintptr
		enabled bool
	}{
		{0xf120, zoomed != 0 || iconic != 0},
		{0xf010, zoomed == 0 && iconic == 0},
		{0xf000, zoomed == 0 && iconic == 0 && !n.options.FixedSize},
		{0xf020, iconic == 0},
		{0xf030, zoomed == 0 && !n.options.FixedSize},
	} {
		flags := uintptr(0)
		if !item.enabled {
			flags = 1
		}
		procEnableMenuItem.Call(menu, item.command, flags)
	}
	n.app.modalActive++
	defer n.app.leaveModal()
	x, y := int32(int16(position)), int32(int16(position>>16))
	procSetForegroundWindow.Call(n.hwnd)
	command, _, _ := procTrackPopupMenuEx.Call(menu, 0x102, uintptr(x), uintptr(y), n.hwnd, 0)
	procPostMessageW.Call(n.hwnd, 0, 0, 0)
	if command != 0 && !n.closed.Load() && !n.app.quitting {
		procSendMessageW.Call(n.hwnd, 0x112, command, position)
	}
}

// armTitleBarRecheckTimer 挂起或重置一次性短定时器以在DPI过渡稳定后复测标题栏与视口
func (n *nativeWindow) armTitleBarRecheckTimer() {
	if n.hwnd == 0 || !n.titleBarReady {
		return
	}
	if id, _, _ := procSetTimer.Call(n.hwnd, titleBarRecheckTimerID, 50, 0); id != 0 {
		n.titleBarRecheckArmed = true
	}
}

// clearTitleBarRecheckTimer 停止并清除标题栏延迟复测定时器
func (n *nativeWindow) clearTitleBarRecheckTimer() {
	if !n.titleBarRecheckArmed {
		return
	}
	n.titleBarRecheckArmed = false
	if n.hwnd != 0 {
		procKillTimer.Call(n.hwnd, titleBarRecheckTimerID)
	}
}

// scheduleTitleBarChangeWith 合并宿主消息循环中的布局变化并按需升级为复测通知
// 入参: recheck 是否在后续异步通知中强制复测系统标题栏几何
func (n *nativeWindow) scheduleTitleBarChangeWith(recheck bool) {
	if recheck {
		n.titleBarNeedsRecheck = true
	}
	if n.hwnd != 0 && n.titleBarReady && !n.titleBarPending {
		n.titleBarPending = true
		ok, _, _ := procPostMessageW.Call(n.hwnd, 0x8003, 0, 0)
		if ok == 0 {
			n.titleBarPending = false
		}
	}
}

// publishTitleBarChange 在窗口初始化完成后更新快照并发布变化后的最新布局，避免后台回调阻塞宿主线程
// 入参: initial 是否强制发送初始状态
func (n *nativeWindow) publishTitleBarChange(initial bool) {
	if !initial && !n.titleBarReady {
		return
	}
	info := n.currentTitleBarInfo()
	n.storeTitleBarSnapshot(info)
	if !initial && info == n.titleBarState && n.dpi == n.titleBarDPI {
		return
	}
	n.titleBarState = info
	n.titleBarDPI = n.dpi
	if n.titleBarEvents == nil {
		return
	}
	select {
	case n.titleBarEvents <- info:
	default:
		select {
		case <-n.titleBarEvents:
		default:
		}
		n.titleBarEvents <- info
	}
}

// deliverTitleBarChanges 串行执行业务回调并隔离异常
func (n *nativeWindow) deliverTitleBarChanges() {
	defer n.titleBarWG.Done()
	for {
		select {
		case <-n.ctx.Done():
			return
		case info := <-n.titleBarEvents:
			if n.ctx.Err() != nil {
				return
			}
			func() {
				defer func() {
					if value := recover(); value != nil {
						n.reportError(fmt.Errorf("title bar callback panic: %v", value))
					}
				}()
				n.options.OnTitleBarChanged(info)
			}()
		}
	}
}
