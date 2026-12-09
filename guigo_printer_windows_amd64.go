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
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// winspool、线程窗口枚举状态及原生回调入口
var (
	winspool                  = windows.NewLazySystemDLL("winspool.drv")
	threadWindowSearches      sync.Map
	enumThreadWindowsCallback = syscall.NewCallback(func(hwnd, lparam uintptr) (result uintptr) {
		defer func() {
			if recover() != nil {
				result = 1
			}
		}()
		if value, ok := threadWindowSearches.Load(lparam); ok {
			list := value.(*[]uintptr)
			*list = append(*list, hwnd)
		}
		return 1
	})
)

// printerInfo4 对应快速枚举打印队列的PRINTER_INFO_4W
type printerInfo4 struct {
	Name, Server *uint16
	Attributes   uint32
}

// windowsDefaultPrinter 获取当前用户默认队列名称
// 返回: string 默认队列名称，查询失败或未设置时为空
func windowsDefaultPrinter() string {
	var size uint32
	proc := winspool.NewProc("GetDefaultPrinterW")
	proc.Call(0, uintptr(unsafe.Pointer(&size)))
	if size == 0 || size > 32768 {
		return ""
	}
	buffer := make([]uint16, size)
	ok, _, _ := proc.Call(uintptr(unsafe.Pointer(&buffer[0])), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		return ""
	}
	return syscall.UTF16ToString(buffer)
}

// wrapPrinterError 将未知打印机系统错误包装为ErrPrinterNotFound
// 入参: name 队列名称, err 系统错误
// 返回: error 包装后的错误
func wrapPrinterError(name string, err error) error {
	if errors.Is(err, syscall.Errno(1801)) {
		return fmt.Errorf("%w: %s", ErrPrinterNotFound, name)
	}
	return err
}

// windowsPrintMode 取得驱动完整DEVMODE，不改变系统默认值
// 入参: name 系统队列名称
// 返回: []byte 完整DEVMODE数据, uintptr 待关闭打印机句柄, error 驱动读取错误
func windowsPrintMode(name string) ([]byte, uintptr, error) {
	var printer uintptr
	ok, _, err := winspool.NewProc("OpenPrinterW").Call(uintptr(unsafe.Pointer(wide(name))), uintptr(unsafe.Pointer(&printer)), 0)
	if ok == 0 {
		return nil, 0, wrapPrinterError(name, err)
	}
	proc := winspool.NewProc("DocumentPropertiesW")
	size, _, _ := proc.Call(0, printer, uintptr(unsafe.Pointer(wide(name))), 0, 0, 0)
	if int32(size) < 220 || size > 1<<20 {
		winspool.NewProc("ClosePrinter").Call(printer)
		return nil, 0, fmt.Errorf("invalid printer settings size")
	}
	data := make([]byte, size)
	status, _, _ := proc.Call(0, printer, uintptr(unsafe.Pointer(wide(name))), uintptr(unsafe.Pointer(&data[0])), 0, 2)
	if int32(status) != 1 {
		winspool.NewProc("ClosePrinter").Call(printer)
		return nil, 0, fmt.Errorf("read printer settings")
	}
	return data, printer, nil
}

// enumWindowsPrinters 枚举已安装本地和连接队列，缓冲区不足时自动重试并检查边界
// 返回: []PrinterInfo 系统打印队列, error 查询错误
func enumWindowsPrinters() ([]PrinterInfo, error) {
	proc := winspool.NewProc("EnumPrintersW")
	var size, count uint32
	ok, _, err := proc.Call(6, 0, 4, 0, 0, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)))
	if ok != 0 {
		return []PrinterInfo{}, nil
	}
	if !errors.Is(err, syscall.Errno(122)) {
		return nil, err
	}
	if size == 0 {
		return []PrinterInfo{}, nil
	}
	for range 3 {
		if size > 64<<20 {
			return nil, fmt.Errorf("printer list too large")
		}
		buffer := make([]uint64, (size+7)/8)
		var needed uint32
		ok, _, err := proc.Call(6, 0, 4, uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)*8), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&count)))
		if ok == 0 {
			if errors.Is(err, syscall.Errno(122)) && needed > 0 {
				size = needed
				continue
			}
			return nil, err
		}
		if count == 0 {
			return []PrinterInfo{}, nil
		}
		if uint64(count)*uint64(unsafe.Sizeof(printerInfo4{})) > uint64(len(buffer)*8) {
			return nil, fmt.Errorf("invalid printer list")
		}
		defaultName := windowsDefaultPrinter()
		result := make([]PrinterInfo, 0, count)
		for _, item := range unsafe.Slice((*printerInfo4)(unsafe.Pointer(&buffer[0])), count) {
			name := windows.UTF16PtrToString(item.Name)
			result = append(result, PrinterInfo{Name: name, Default: name == defaultName})
		}
		runtime.KeepAlive(buffer)
		return result, nil
	}
	return nil, fmt.Errorf("printer list changed during enumeration")
}

// windowsPrinterPapers 读取Windows打印驱动支持的纸张列表
// 入参: name 系统队列名称, data 驱动DEVMODE数据
// 返回: []PrintPaper 支持的纸张列表, error 驱动查询错误
func windowsPrinterPapers(name string, data []byte) ([]PrintPaper, error) {
	capability := func(code int, output unsafe.Pointer) int {
		value, _, _ := winspool.NewProc("DeviceCapabilitiesW").Call(uintptr(unsafe.Pointer(wide(name))), 0, uintptr(code), uintptr(output), uintptr(unsafe.Pointer(&data[0])))
		return int(int32(value))
	}
	papers := []PrintPaper{}
	idCount, sizeCount, nameCount := capability(2, nil), capability(3, nil), capability(16, nil)
	if idCount > 0 && idCount < 4096 && sizeCount > 0 && sizeCount < 4096 && nameCount > 0 && nameCount < 4096 && idCount == sizeCount && idCount == nameCount {
		ids := make([]uint16, idCount)
		sizes := make([]point, sizeCount)
		names := make([]uint16, nameCount*64)
		if capability(2, unsafe.Pointer(&ids[0])) != idCount || capability(3, unsafe.Pointer(&sizes[0])) != sizeCount || capability(16, unsafe.Pointer(&names[0])) != nameCount {
			return nil, fmt.Errorf("printer paper capabilities changed")
		}
		for i, id := range ids {
			if id > 0 && sizes[i].X > 0 && sizes[i].Y > 0 {
				papers = append(papers, PrintPaper{ID: strconv.Itoa(int(id)), Name: syscall.UTF16ToString(names[i*64 : (i+1)*64]), Width: float64(sizes[i].X) / 10, Height: float64(sizes[i].Y) / 10})
			}
		}
	}
	runtime.KeepAlive(data)
	return papers, nil
}

// windowsResolvePaper 按驱动纸张标识精确解析Windows打印机纸张规格
// 入参: printer 队列名称，为空使用默认打印机, paperID 目标纸张标识
// 返回: PrintPaper 匹配到的纸张, error 查询或未找到错误
func windowsResolvePaper(printer, paperID string) (PrintPaper, error) {
	name := printer
	if name == "" {
		name = windowsDefaultPrinter()
	}
	if name == "" {
		return PrintPaper{}, fmt.Errorf("%w: no default printer", ErrPrinterNotFound)
	}
	data, handle, err := windowsPrintMode(name)
	if err != nil {
		return PrintPaper{}, err
	}
	defer winspool.NewProc("ClosePrinter").Call(handle)
	papers, err := windowsPrinterPapers(name, data)
	if err != nil {
		return PrintPaper{}, err
	}
	paper, ok := findPaperByID(papers, paperID)
	if !ok {
		return PrintPaper{}, fmt.Errorf("%w: paper id %s", ErrPrintUnsupported, paperID)
	}
	return paper, nil
}

// resolveWindowsPaper 在后台精确解析驱动纸张并响应上下文取消
// 入参: ctx 调用上下文, printer 队列名称, paperID 目标纸张标识
// 返回: PrintPaper 匹配到的纸张, error 查询、取消或未找到错误
func resolveWindowsPaper(ctx context.Context, printer, paperID string) (PrintPaper, error) {
	type response struct {
		paper PrintPaper
		err   error
	}
	done := make(chan response, 1)
	go func() {
		paper, err := windowsResolvePaper(printer, paperID)
		done <- response{paper: paper, err: err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return PrintPaper{}, r.err
		}
		if err := ctx.Err(); err != nil {
			return PrintPaper{}, err
		}
		return r.paper, nil
	case <-ctx.Done():
		return PrintPaper{}, ctx.Err()
	}
}

// queryWindowsPrinter 读取打印机纸张、可打印区域与能力快照，分别校验各项驱动数组长度
// 入参: o 待核对设备设置
// 返回: PrinterProfile 设备能力及当前纸面, error 配置或查询错误
func queryWindowsPrinter(o PrintOptions) (PrinterProfile, error) {
	name := o.Printer
	if name == "" {
		name = windowsDefaultPrinter()
	}
	if name == "" {
		return PrinterProfile{}, fmt.Errorf("%w: no default printer", ErrPrinterNotFound)
	}
	data, printer, err := windowsPrintMode(name)
	if err != nil {
		return PrinterProfile{}, err
	}
	defer winspool.NewProc("ClosePrinter").Call(printer)
	get := func(offset int) int { return int(int16(binary.LittleEndian.Uint16(data[offset:]))) }
	set := func(offset, value int) { binary.LittleEndian.PutUint16(data[offset:], uint16(value)) }
	rawCapability := func(code int, output unsafe.Pointer) uint32 {
		value, _, _ := winspool.NewProc("DeviceCapabilitiesW").Call(uintptr(unsafe.Pointer(wide(name))), 0, uintptr(code), uintptr(output), uintptr(unsafe.Pointer(&data[0])))
		return uint32(value)
	}
	capability := func(code int, output unsafe.Pointer) int {
		return int(int32(rawCapability(code, output)))
	}
	p := PrinterProfile{Printer: PrinterInfo{Name: name, Default: name == windowsDefaultPrinter()}, Papers: []PrintPaper{}, Color: capability(32, nil) == 1, Duplex: capability(7, nil) == 1, MaxCopies: min(999, max(1, capability(18, nil))), Properties: true}
	papers, err := windowsPrinterPapers(name, data)
	if err != nil {
		return p, err
	}
	p.Papers = papers
	minimum, maximum := rawCapability(4, nil), rawCapability(5, nil)
	p.CustomPaper = minimum != 0 && minimum != 0xffffffff && maximum != 0 && maximum != 0xffffffff && minimum != maximum
	paperID := 0
	if o.PaperID != "" {
		paper, ok := findPaperByID(p.Papers, o.PaperID)
		if !ok {
			return p, fmt.Errorf("%w: paper id %s", ErrPrintUnsupported, o.PaperID)
		}
		paperID, _ = strconv.Atoi(paper.ID)
		o.Width, o.Height = paper.Width, paper.Height
	} else {
		if o.Width == 0 {
			if paper, ok := findPaperByID(p.Papers, strconv.Itoa(get(78))); ok {
				paperID, _ = strconv.Atoi(paper.ID)
				o.PaperID = paper.ID
				o.Width, o.Height = paper.Width, paper.Height
			} else {
				o.Width, o.Height = float64(get(82))/10, float64(get(80))/10
			}
		}
		if o.Width <= 0 || o.Height <= 0 {
			return p, fmt.Errorf("printer has no usable default paper")
		}
		if paperID == 0 {
			for _, paper := range p.Papers {
				if math.Abs(paper.Width-o.Width) < 0.2 && math.Abs(paper.Height-o.Height) < 0.2 {
					paperID, _ = strconv.Atoi(paper.ID)
					o.PaperID = paper.ID
					break
				}
			}
		}
		if paperID == 0 {
			o.PaperID = ""
			if !p.CustomPaper || o.Width > 3276 || o.Height > 3276 {
				return p, fmt.Errorf("%w: paper size", ErrPrintUnsupported)
			}
			if o.Width < float64(minimum&65535)/10 || o.Height < float64(minimum>>16)/10 || o.Width > float64(maximum&65535)/10 || o.Height > float64(maximum>>16)/10 {
				return p, fmt.Errorf("%w: custom paper size", ErrPrintUnsupported)
			}
		}
	}
	if o.Orientation == "" {
		o.Orientation = PrintOrientationPortrait
		if get(76) == 2 {
			o.Orientation = PrintOrientationLandscape
		}
	}
	if o.Copies == 0 {
		o.Copies = max(1, get(86))
	}
	requestedDuplex := o.Duplex
	if o.Duplex == "" {
		if p.Duplex {
			o.Duplex = map[int]PrintDuplex{2: PrintDuplexLongEdge, 3: PrintDuplexShortEdge}[get(94)]
		}
		if o.Duplex == "" {
			o.Duplex = PrintDuplexSimplex
		}
	}
	if o.Color == "" {
		o.Color = PrintColorModeGrayscale
		if p.Color && get(92) == 2 {
			o.Color = PrintColorModeColor
		}
	}
	if o.Collation == "" {
		o.Collation = PrintCollationUncollated
		if get(100) == 1 {
			o.Collation = PrintCollationCollated
		}
	}
	o.Printer = name
	setDuplex := p.Duplex && (requestedDuplex != "" || o.Duplex != PrintDuplexSimplex)
	fields := (binary.LittleEndian.Uint32(data[72:]) | 1 | 2 | 0x10 | 0x100 | 0x800 | 0x8000) &^ 0x10000
	set(78, paperID)
	if paperID == 0 {
		fields = (fields &^ 2) | 4 | 8
		set(80, int(math.Round(o.Height*10)))
		set(82, int(math.Round(o.Width*10)))
	} else {
		fields &^= 4 | 8
	}
	set(76, 1)
	if o.Orientation == PrintOrientationLandscape {
		set(76, 2)
	}
	set(84, 100)
	set(86, o.Copies)
	if setDuplex {
		fields |= 0x1000
		set(94, map[PrintDuplex]int{PrintDuplexSimplex: 1, PrintDuplexLongEdge: 2, PrintDuplexShortEdge: 3}[o.Duplex])
	}
	set(92, 1)
	if o.Color == PrintColorModeColor {
		set(92, 2)
	}
	set(100, 0)
	if o.Collation == PrintCollationCollated {
		set(100, 1)
	}
	binary.LittleEndian.PutUint32(data[72:], fields)
	p.Options = o
	p.Width, p.Height = o.Width, o.Height
	if o.Orientation == PrintOrientationLandscape {
		p.Width, p.Height = p.Height, p.Width
	}
	if o.Color == PrintColorModeColor && !p.Color || o.Duplex != PrintDuplexSimplex && !p.Duplex || o.Copies > p.MaxCopies {
		return p, fmt.Errorf("%w: device settings", ErrPrintUnsupported)
	}
	status, _, _ := winspool.NewProc("DocumentPropertiesW").Call(0, printer, uintptr(unsafe.Pointer(wide(name))), uintptr(unsafe.Pointer(&data[0])), uintptr(unsafe.Pointer(&data[0])), 10)
	if int32(status) != 1 {
		return p, fmt.Errorf("validate printer settings")
	}
	if get(76) != (map[PrintOrientation]int{PrintOrientationPortrait: 1, PrintOrientationLandscape: 2}[o.Orientation]) || setDuplex && get(94) != (map[PrintDuplex]int{PrintDuplexSimplex: 1, PrintDuplexLongEdge: 2, PrintDuplexShortEdge: 3}[o.Duplex]) {
		return p, fmt.Errorf("%w: driver changed device settings", ErrPrintUnsupported)
	}
	dc, _, err := gdi32.NewProc("CreateICW").Call(uintptr(unsafe.Pointer(wide("WINSPOOL"))), uintptr(unsafe.Pointer(wide(name))), 0, uintptr(unsafe.Pointer(&data[0])))
	if dc == 0 {
		return p, err
	}
	defer gdi32.NewProc("DeleteDC").Call(dc)
	device := func(index int) float64 {
		value, _, _ := gdi32.NewProc("GetDeviceCaps").Call(dc, uintptr(index))
		return float64(int32(value))
	}
	dx, dy := device(88), device(90)
	if dx <= 0 || dy <= 0 || math.Abs(device(110)*25.4/dx-p.Width) > 1 || math.Abs(device(111)*25.4/dy-p.Height) > 1 {
		return p, fmt.Errorf("%w: driver changed paper size", ErrPrintUnsupported)
	}
	x, y := math.Max(0, device(112)*25.4/dx), math.Max(0, device(113)*25.4/dy)
	p.PrintableArea = Rect{X: x, Y: y, Width: math.Min(p.Width-x, device(8)*25.4/dx), Height: math.Min(p.Height-y, device(10)*25.4/dy)}
	runtime.KeepAlive(data)
	return p, nil
}

// listPrinters 在后台执行队列枚举并及时响应上下文取消
// 入参: ctx 查询上下文
// 返回: []PrinterInfo 系统打印队列, error 查询或取消错误
func listPrinters(ctx context.Context) ([]PrinterInfo, error) {
	type response struct {
		printers []PrinterInfo
		err      error
	}
	done := make(chan response, 1)
	go func() {
		printers, err := enumWindowsPrinters()
		done <- response{printers: printers, err: err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, r.err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return r.printers, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// queryPrinter 在后台执行设备能力查询并及时响应上下文取消
// 入参: ctx 查询上下文, o 待核对设备设置
// 返回: PrinterProfile 设备能力及当前纸面, error 配置、查询或取消错误
func queryPrinter(ctx context.Context, o PrintOptions) (PrinterProfile, error) {
	type response struct {
		profile PrinterProfile
		err     error
	}
	done := make(chan response, 1)
	go func() {
		profile, err := queryWindowsPrinter(o)
		done <- response{profile: profile, err: err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return PrinterProfile{}, r.err
		}
		if err := ctx.Err(); err != nil {
			return PrinterProfile{}, err
		}
		return r.profile, nil
	case <-ctx.Done():
		return PrinterProfile{}, ctx.Err()
	}
}

// enumThreadWindows 枚举指定Win32线程当前持有的全部顶层窗口句柄
// 入参: threadID 线程标识
// 返回: []uintptr 顶层窗口句柄列表
func enumThreadWindows(threadID uint32) []uintptr {
	var list []uintptr
	key := uintptr(unsafe.Pointer(&list))
	threadWindowSearches.Store(key, &list)
	user32.NewProc("EnumThreadWindows").Call(uintptr(threadID), enumThreadWindowsCallback, key)
	threadWindowSearches.Delete(key)
	return list
}

// closePrinterProperties 在STA线程向当前活动的打印属性弹窗投递取消与关闭消息
func (a *nativeApp) closePrinterProperties() {
	if !a.activePrinterProps {
		return
	}
	targets := make(map[uintptr]struct{})
	addTarget := func(hwnd uintptr) {
		if hwnd == 0 || hwnd == a.hostHWND || a.windows[hwnd] != nil {
			return
		}
		if _, existing := a.activePrinterPropsBase[hwnd]; existing {
			return
		}
		vis, _, _ := user32.NewProc("IsWindowVisible").Call(hwnd)
		if vis == 0 {
			return
		}
		targets[hwnd] = struct{}{}
	}
	for _, hwnd := range enumThreadWindows(a.threadID) {
		addTarget(hwnd)
	}
	if a.activePrinterPropsOwner != 0 {
		popup, _, _ := user32.NewProc("GetLastActivePopup").Call(a.activePrinterPropsOwner)
		if popup != a.activePrinterPropsOwner {
			addTarget(popup)
		}
	}
	active, _, _ := user32.NewProc("GetActiveWindow").Call()
	addTarget(active)
	for hwnd := range targets {
		user32.NewProc("PostMessageW").Call(hwnd, 0x0111, 2, 0)
		user32.NewProc("PostMessageW").Call(hwnd, 0x0010, 0, 0)
	}
}

// cancelPrinterProperties 在STA线程立即并周期性尝试关闭活动打印属性窗口，避免退出挂死
func (a *nativeApp) cancelPrinterProperties() {
	if !a.activePrinterProps {
		return
	}
	a.closePrinterProperties()
	if !a.activePrinterPropsClosing {
		a.activePrinterPropsClosing = true
		user32.NewProc("SetTimer").Call(a.hostHWND, printerPropsTimerID, 50, 0)
	}
}

// showPrinterProperties 在应用STA最外层消息循环打开系统设备属性，owner为空时独立弹出
// 入参: ctx 调用上下文, owner 所属窗口, name 系统队列名称
// 返回: error 不支持、取消或属性窗口错误
func (a *nativeApp) showPrinterProperties(ctx context.Context, owner *nativeWindow, name string) error {
	if owner != nil && owner.isClosed() {
		return ErrClosed
	}
	return a.invokeTop(ctx, func() error {
		if a.closed || a.quitting || a.ctx.Err() != nil {
			return ErrClosed
		}
		var ownerHWND uintptr
		if owner != nil {
			if owner.isClosed() || owner.ctx.Err() != nil {
				return ErrClosed
			}
			ownerHWND = owner.hwnd
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var printer uintptr
		ok, _, err := winspool.NewProc("OpenPrinterW").Call(uintptr(unsafe.Pointer(wide(name))), uintptr(unsafe.Pointer(&printer)), 0)
		if ok == 0 {
			return wrapPrinterError(name, err)
		}
		defer winspool.NewProc("ClosePrinter").Call(printer)
		if a.closed || a.quitting || a.ctx.Err() != nil || owner != nil && owner.isClosed() {
			return ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		base := make(map[uintptr]struct{})
		for _, hwnd := range enumThreadWindows(a.threadID) {
			base[hwnd] = struct{}{}
		}
		a.activePrinterPropsID++
		id := a.activePrinterPropsID
		a.activePrinterProps = true
		a.activePrinterPropsClosing = false
		a.activePrinterPropsOwner = ownerHWND
		a.activePrinterPropsBase = base
		a.modalActive++
		stop := context.AfterFunc(ctx, func() {
			_ = a.enqueue(func() {
				if a.activePrinterProps && a.activePrinterPropsID == id {
					a.cancelPrinterProperties()
				}
			})
		})
		defer func() {
			stop()
			if a.activePrinterPropsClosing {
				user32.NewProc("KillTimer").Call(a.hostHWND, printerPropsTimerID)
			}
			a.activePrinterProps = false
			a.activePrinterPropsClosing = false
			a.activePrinterPropsOwner = 0
			a.activePrinterPropsBase = nil
			a.leaveModal()
		}()
		ok, _, err = winspool.NewProc("PrinterProperties").Call(ownerHWND, printer)
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.ctx.Err() != nil || a.quitting || a.closed || owner != nil && owner.isClosed() {
			return ErrClosed
		}
		if ok == 0 {
			if errors.Is(err, syscall.Errno(0)) || errors.Is(err, syscall.Errno(1223)) {
				return ErrCanceled
			}
			return err
		}
		return nil
	})
}

// showPrinterProperties 打开依附当前窗口的系统设备属性
// 入参: ctx 调用上下文, name 系统队列名称
// 返回: error 不支持、取消或属性窗口错误
func (n *nativeWindow) showPrinterProperties(ctx context.Context, name string) error {
	return n.app.showPrinterProperties(ctx, n, name)
}
