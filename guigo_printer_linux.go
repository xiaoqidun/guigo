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
	"bytes"
	"context"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// 按需加载的CUPS查询接口及初始化状态
var (
	cups      cupsAPI
	cupsOnce  sync.Once
	cupsError error
)

// cupsDestination 对应CUPS队列及当前用户保存的选项
type cupsDestination struct {
	Name, Instance *byte
	Default, Count int32
	Options        uintptr
}

// cupsMedia 对应cups_size_t，尺寸及硬件边距均为百分之一毫米
type cupsMedia struct {
	Name                                    [128]byte
	Width, Height, Bottom, Left, Right, Top int32
}

// cupsAPI 按需加载队列发现与IPP能力查询，不在GTK主线程等待网络
type cupsAPI struct {
	Dests         func(uintptr, **cupsDestination) int32                                           `symbol:"cupsGetDests2"`
	FreeDests     func(int32, *cupsDestination)                                                    `symbol:"cupsFreeDests"`
	Info          func(uintptr, *cupsDestination) uintptr                                          `symbol:"cupsCopyDestInfo"`
	FreeInfo      func(uintptr)                                                                    `symbol:"cupsFreeDestInfo"`
	Option        func(string, int32, uintptr) *byte                                               `symbol:"cupsGetOption"`
	Supported     func(uintptr, *cupsDestination, uintptr, string, string) int32                   `symbol:"cupsCheckDestSupported"`
	FindDefault   func(uintptr, *cupsDestination, uintptr, string) uintptr                         `symbol:"cupsFindDestDefault"`
	FindSupported func(uintptr, *cupsDestination, uintptr, string) uintptr                         `symbol:"cupsFindDestSupported"`
	Count         func(uintptr) int32                                                              `symbol:"ippGetCount"`
	ValueTag      func(uintptr) int32                                                              `symbol:"ippGetValueTag"`
	Collection    func(uintptr, int32) uintptr                                                     `symbol:"ippGetCollection"`
	FindAttribute func(uintptr, string, int32) uintptr                                             `symbol:"ippFindAttribute"`
	Integer       func(uintptr, int32) int32                                                       `symbol:"ippGetInteger"`
	Range         func(uintptr, int32, *int32) int32                                               `symbol:"ippGetRange"`
	String        func(uintptr, int32, uintptr) *byte                                              `symbol:"ippGetString"`
	MediaCount    func(uintptr, *cupsDestination, uintptr, uint32) int32                           `symbol:"cupsGetDestMediaCount"`
	MediaIndex    func(uintptr, *cupsDestination, uintptr, int32, uint32, *cupsMedia) int32        `symbol:"cupsGetDestMediaByIndex"`
	MediaDefault  func(uintptr, *cupsDestination, uintptr, uint32, *cupsMedia) int32               `symbol:"cupsGetDestMediaDefault"`
	MediaName     func(uintptr, *cupsDestination, uintptr, string, uint32, *cupsMedia) int32       `symbol:"cupsGetDestMediaByName"`
	MediaSize     func(uintptr, *cupsDestination, uintptr, int32, int32, uint32, *cupsMedia) int32 `symbol:"cupsGetDestMediaBySize"`
}

// loadCUPS 将可选设备查询与WebKitGTK基本打印能力分开，缺少CUPS时返回明确错误
// 返回: error 设备查询库加载错误
func loadCUPS() error {
	cupsOnce.Do(func() {
		handle, err := purego.Dlopen("libcups.so.2", purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			cupsError = fmt.Errorf("%w: %w", ErrPrintUnsupported, err)
			return
		}
		var api cupsAPI
		value := reflect.ValueOf(&api).Elem()
		for i := 0; i < value.NumField(); i++ {
			address, err := purego.Dlsym(handle, value.Type().Field(i).Tag.Get("symbol"))
			if err != nil {
				cupsError = fmt.Errorf("%w: %w", ErrPrintUnsupported, err)
				purego.Dlclose(handle)
				return
			}
			purego.RegisterFunc(value.Field(i).Addr().Interface(), address)
		}
		cups = api
	})
	return cupsError
}

// cupsMediaName 提取cupsMedia中的零结尾纸张名称
// 入参: media CUPS纸张结构
// 返回: string 纸张标识
func cupsMediaName(media *cupsMedia) string {
	nameBytes := media.Name[:]
	if zero := bytes.IndexByte(nameBytes, 0); zero >= 0 {
		nameBytes = nameBytes[:zero]
	}
	return string(nameBytes)
}

// cupsSupportsCustomPaper 解析CUPS的media-size-supported范围集合以判断是否支持自定义纸张尺寸
// 入参: selected 目标队列, info 能力快照, cups 已加载的CUPS接口
// 返回: bool 是否支持自定义纸张
func cupsSupportsCustomPaper(selected *cupsDestination, info uintptr, cups cupsAPI) bool {
	attr := cups.FindSupported(0, selected, info, "media-size-supported")
	if attr == 0 || cups.ValueTag(attr) != 0x34 {
		return false
	}
	count := cups.Count(attr)
	for i := int32(0); i < count; i++ {
		col := cups.Collection(attr, i)
		if col == 0 {
			continue
		}
		xAttr := cups.FindAttribute(col, "x-dimension", 0x33)
		yAttr := cups.FindAttribute(col, "y-dimension", 0x33)
		if xAttr != 0 && yAttr != 0 {
			var xMax, yMax int32
			xMin := cups.Range(xAttr, 0, &xMax)
			yMin := cups.Range(yAttr, 0, &yMax)
			if xMin > 0 && xMax > xMin && yMin > 0 && yMax > yMin {
				return true
			}
		}
	}
	return false
}

// selectCUPSDestination 从CUPS目标列表中按队列名称或默认标记选择主队列
// 入参: destinations 队列数组首地址, count 队列数量, printer 指定队列名称
// 返回: *cupsDestination 选中的队列, string 默认队列名称
func selectCUPSDestination(destinations *cupsDestination, count int32, printer string) (*cupsDestination, string) {
	var selected, fallback *cupsDestination
	defaultName := ""
	for i := range int(count) {
		item := (*cupsDestination)(unsafe.Add(unsafe.Pointer(destinations), uintptr(i)*unsafe.Sizeof(cupsDestination{})))
		name := nativeString(item.Name)
		if item.Default != 0 && (defaultName == "" || item.Instance == nil) {
			defaultName = name
		}
		if printer != "" {
			if item.Instance == nil && name == printer {
				selected = item
			} else if fallback == nil && name == printer {
				fallback = item
			}
		} else if item.Default != 0 {
			if item.Instance == nil {
				selected = item
			} else if fallback == nil {
				fallback = item
			}
		}
	}
	if selected == nil {
		selected = fallback
	}
	return selected, defaultName
}

// cupsResolvePaper 仅按驱动纸张标识解析CUPS打印机纸张真实毫米尺寸
// 入参: ctx 查询上下文, printer 队列名称，为空使用默认打印机, paperID 目标纸张标识, cups 已加载的CUPS接口
// 返回: PrintPaper 匹配到的纸张, error 查询、取消或未找到错误
func cupsResolvePaper(ctx context.Context, printer, paperID string, cups cupsAPI) (PrintPaper, error) {
	if err := ctx.Err(); err != nil {
		return PrintPaper{}, err
	}
	var destinations *cupsDestination
	count := cups.Dests(0, &destinations)
	if count > 0 && destinations != nil {
		defer cups.FreeDests(count, destinations)
	}
	if count < 0 || int64(count) > maxCallSliceSize/int64(unsafe.Sizeof(cupsDestination{})) || count > 0 && destinations == nil {
		return PrintPaper{}, fmt.Errorf("invalid CUPS destinations")
	}
	selected, _ := selectCUPSDestination(destinations, count, printer)
	if selected == nil {
		if printer == "" {
			return PrintPaper{}, fmt.Errorf("%w: no default printer", ErrPrinterNotFound)
		}
		return PrintPaper{}, fmt.Errorf("%w: %s", ErrPrinterNotFound, printer)
	}
	info := cups.Info(0, selected)
	if info == 0 {
		return PrintPaper{}, fmt.Errorf("printer capabilities unavailable")
	}
	defer cups.FreeInfo(info)
	mediaCount := cups.MediaCount(0, selected, info, 0)
	if mediaCount < 0 {
		return PrintPaper{}, fmt.Errorf("invalid CUPS paper count")
	}
	for i := int32(0); i < mediaCount; i++ {
		if err := ctx.Err(); err != nil {
			return PrintPaper{}, err
		}
		var media cupsMedia
		if cups.MediaIndex(0, selected, info, i, 0, &media) != 0 && media.Width > 0 && media.Height > 0 && cupsMediaName(&media) == paperID {
			return PrintPaper{ID: paperID, Name: pwgPaperDisplayName(paperID), Width: float64(media.Width) / 100, Height: float64(media.Height) / 100}, nil
		}
	}
	return PrintPaper{}, fmt.Errorf("%w: paper id %s", ErrPrintUnsupported, paperID)
}

// queryCUPSPrinter 将独立CUPS能力快照转换为跨平台设备数据
// 入参: ctx 查询上下文, o 待核对设备设置, cups 已加载的CUPS接口
// 返回: PrinterProfile 设备能力及当前纸面, error 配置、查询或取消错误
func queryCUPSPrinter(ctx context.Context, o PrintOptions, cups cupsAPI) (PrinterProfile, error) {
	if err := ctx.Err(); err != nil {
		return PrinterProfile{}, err
	}
	var destinations *cupsDestination
	count := cups.Dests(0, &destinations)
	if count > 0 && destinations != nil {
		defer cups.FreeDests(count, destinations)
	}
	if count < 0 || int64(count) > maxCallSliceSize/int64(unsafe.Sizeof(cupsDestination{})) || count > 0 && destinations == nil {
		return PrinterProfile{}, fmt.Errorf("invalid CUPS destinations")
	}
	selected, defaultName := selectCUPSDestination(destinations, count, o.Printer)
	if selected == nil {
		if o.Printer == "" {
			return PrinterProfile{}, fmt.Errorf("%w: no default printer", ErrPrinterNotFound)
		}
		return PrinterProfile{}, fmt.Errorf("%w: %s", ErrPrinterNotFound, o.Printer)
	}
	info := cups.Info(0, selected)
	if info == 0 {
		return PrinterProfile{}, fmt.Errorf("printer capabilities unavailable")
	}
	defer cups.FreeInfo(info)
	option := func(key string) string { return nativeString(cups.Option(key, selected.Count, selected.Options)) }
	defaultString := func(key string) string {
		if v := option(key); v != "" {
			return v
		}
		return nativeString(cups.String(cups.FindDefault(0, selected, info, key), 0, 0))
	}
	selectedName := nativeString(selected.Name)
	p := PrinterProfile{Printer: PrinterInfo{Name: selectedName, Default: selected.Default != 0 || selectedName == defaultName}, Papers: []PrintPaper{}, Color: cups.Supported(0, selected, info, "print-color-mode", "color") != 0, Duplex: cups.Supported(0, selected, info, "sides", "two-sided-long-edge") != 0 || cups.Supported(0, selected, info, "sides", "two-sided-short-edge") != 0, MaxCopies: 1, CustomPaper: cupsSupportsCustomPaper(selected, info, cups)}
	if attr := cups.FindSupported(0, selected, info, "copies"); attr != 0 {
		var upper int32
		cups.Range(attr, 0, &upper)
		p.MaxCopies = max(1, min(999, int(upper)))
	}
	mediaCount := cups.MediaCount(0, selected, info, 0)
	if mediaCount < 0 {
		return p, fmt.Errorf("invalid CUPS paper count")
	}
	for i := int32(0); i < mediaCount; i++ {
		if err := ctx.Err(); err != nil {
			return p, err
		}
		var media cupsMedia
		if cups.MediaIndex(0, selected, info, i, 0, &media) != 0 && media.Width > 0 && media.Height > 0 {
			id := cupsMediaName(&media)
			p.Papers = append(p.Papers, PrintPaper{ID: id, Name: pwgPaperDisplayName(id), Width: float64(media.Width) / 100, Height: float64(media.Height) / 100})
		}
	}
	flags := uint32(4)
	if o.Duplex == "" {
		o.Duplex = map[string]PrintDuplex{"two-sided-long-edge": PrintDuplexLongEdge, "two-sided-short-edge": PrintDuplexShortEdge}[defaultString("sides")]
		if o.Duplex == "" {
			o.Duplex = PrintDuplexSimplex
		}
	}
	if o.Duplex != PrintDuplexSimplex {
		if cups.Supported(0, selected, info, "sides", map[PrintDuplex]string{PrintDuplexLongEdge: "two-sided-long-edge", PrintDuplexShortEdge: "two-sided-short-edge"}[o.Duplex]) == 0 {
			return p, fmt.Errorf("%w: duplex mode", ErrPrintUnsupported)
		}
		flags |= 2
	}
	var media cupsMedia
	if o.PaperID != "" {
		if _, ok := findPaperByID(p.Papers, o.PaperID); !ok || cups.MediaName(0, selected, info, o.PaperID, flags, &media) == 0 || media.Width <= 0 || media.Height <= 0 {
			return p, fmt.Errorf("%w: paper id %s", ErrPrintUnsupported, o.PaperID)
		}
		o.Width, o.Height = float64(media.Width)/100, float64(media.Height)/100
	} else {
		if o.Width == 0 {
			if cups.MediaDefault(0, selected, info, 0, &media) == 0 {
				return p, fmt.Errorf("printer has no default media")
			}
			o.Width, o.Height = float64(media.Width)/100, float64(media.Height)/100
			defaultID := cupsMediaName(&media)
			if _, ok := findPaperByID(p.Papers, defaultID); ok {
				if cups.MediaName(0, selected, info, defaultID, flags, &media) == 0 || media.Width <= 0 || media.Height <= 0 {
					return p, fmt.Errorf("%w: paper size", ErrPrintUnsupported)
				}
				o.PaperID = defaultID
				o.Width, o.Height = float64(media.Width)/100, float64(media.Height)/100
			}
		}
		if o.PaperID == "" {
			if o.Width > 21474836 || o.Height > 21474836 || cups.MediaSize(0, selected, info, int32(math.Round(o.Width*100)), int32(math.Round(o.Height*100)), flags, &media) == 0 || math.Abs(float64(media.Width)/100-o.Width) > 0.1 || math.Abs(float64(media.Height)/100-o.Height) > 0.1 {
				return p, fmt.Errorf("%w: paper size", ErrPrintUnsupported)
			}
			if matchedID := cupsMediaName(&media); matchedID != "" {
				if _, ok := findPaperByID(p.Papers, matchedID); ok {
					o.PaperID = matchedID
				}
			}
		}
	}
	if o.Orientation == "" {
		o.Orientation = PrintOrientationPortrait
		orientation := option("orientation-requested")
		if orientation == "4" || orientation == "5" {
			o.Orientation = PrintOrientationLandscape
		} else if orientation == "" {
			defaultOrientation := cups.Integer(cups.FindDefault(0, selected, info, "orientation-requested"), 0)
			if defaultOrientation == 4 || defaultOrientation == 5 {
				o.Orientation = PrintOrientationLandscape
			}
		}
	}
	if o.Copies == 0 {
		o.Copies, _ = strconv.Atoi(option("copies"))
		if o.Copies < 1 {
			o.Copies = int(cups.Integer(cups.FindDefault(0, selected, info, "copies"), 0))
		}
		if o.Copies < 1 {
			o.Copies = 1
		}
	}
	if o.Color == "" {
		o.Color = PrintColorModeGrayscale
		if p.Color && defaultString("print-color-mode") != "monochrome" {
			o.Color = PrintColorModeColor
		}
	}
	if o.Collation == "" {
		o.Collation = PrintCollationCollated
	}
	o.Printer = p.Printer.Name
	p.Options = o
	p.Width, p.Height = o.Width, o.Height
	left, top, right, bottom := float64(media.Left)/100, float64(media.Top)/100, float64(media.Right)/100, float64(media.Bottom)/100
	if o.Orientation == PrintOrientationLandscape {
		p.Width, p.Height = p.Height, p.Width
		left, top, right, bottom = top, right, bottom, left
	}
	p.PrintableArea = Rect{X: left, Y: top, Width: p.Width - left - right, Height: p.Height - top - bottom}
	return p, ctx.Err()
}

// listCUPSPrinters 读取CUPS队列，按队列名称排除保存的重复实例
// 返回: []PrinterInfo 系统打印队列, error 查询错误
func listCUPSPrinters() ([]PrinterInfo, error) {
	if err := loadCUPS(); err != nil {
		return nil, err
	}
	var destinations *cupsDestination
	count := cups.Dests(0, &destinations)
	if count > 0 && destinations != nil {
		defer cups.FreeDests(count, destinations)
	}
	if count < 0 || int64(count) > maxCallSliceSize/int64(unsafe.Sizeof(cupsDestination{})) || count > 0 && destinations == nil {
		return nil, fmt.Errorf("invalid CUPS destinations")
	}
	result := []PrinterInfo{}
	if count > 0 {
		items := unsafe.Slice(destinations, count)
		defaultName := ""
		for _, item := range items {
			if item.Default != 0 && (defaultName == "" || item.Instance == nil) {
				defaultName = nativeString(item.Name)
			}
		}
		seen := make(map[string]bool, len(items))
		for _, item := range items {
			if item.Instance != nil {
				continue
			}
			name := nativeString(item.Name)
			seen[name] = true
			result = append(result, PrinterInfo{Name: name, Default: item.Default != 0 || name == defaultName})
		}
		if defaultName != "" && !seen[defaultName] {
			result = append(result, PrinterInfo{Name: defaultName, Default: true})
		}
	}
	return result, nil
}

// listPrinters 在后台执行CUPS队列读取并及时响应上下文取消
// 入参: ctx 查询上下文
// 返回: []PrinterInfo 系统打印队列, error 查询或取消错误
func listPrinters(ctx context.Context) ([]PrinterInfo, error) {
	type response struct {
		printers []PrinterInfo
		err      error
	}
	done := make(chan response, 1)
	go func() {
		printers, err := listCUPSPrinters()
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

// resolveCUPSPaper 在后台仅按纸张标识解析CUPS驱动纸张尺寸并响应上下文取消
// 入参: ctx 查询上下文, printer 队列名称, paperID 目标纸张标识
// 返回: PrintPaper 匹配到的纸张, error 查询、取消或未找到错误
func resolveCUPSPaper(ctx context.Context, printer, paperID string) (PrintPaper, error) {
	if err := loadCUPS(); err != nil {
		return PrintPaper{}, err
	}
	type response struct {
		paper PrintPaper
		err   error
	}
	done := make(chan response, 1)
	go func() {
		paper, err := cupsResolvePaper(ctx, printer, paperID, cups)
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

// queryPrinter 在后台查询IPP纸张及边距，及时响应上下文取消
// 入参: ctx 查询上下文, o 待核对设备设置
// 返回: PrinterProfile 设备能力及当前纸面, error 配置、查询或取消错误
func queryPrinter(ctx context.Context, o PrintOptions) (PrinterProfile, error) {
	if err := loadCUPS(); err != nil {
		return PrinterProfile{}, err
	}
	type response struct {
		profile PrinterProfile
		err     error
	}
	done := make(chan response, 1)
	go func() {
		profile, err := queryCUPSPrinter(ctx, o, cups)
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

// showPrinterProperties 保留不支持平台属性窗口的明确能力边界
// 入参: ctx 调用上下文, owner 所属窗口, name 系统队列名称
// 返回: error 关闭或平台不支持错误
func (a *nativeApp) showPrinterProperties(ctx context.Context, owner *nativeWindow, name string) error {
	if a.isClosed() || owner != nil && owner.isClosed() {
		return ErrClosed
	}
	return ErrPrintUnsupported
}

// showPrinterProperties 保留不支持平台属性窗口的明确能力边界
// 入参: ctx 调用上下文, name 系统队列名称
// 返回: error 关闭或平台不支持错误
func (n *nativeWindow) showPrinterProperties(ctx context.Context, name string) error {
	return n.app.showPrinterProperties(ctx, n, name)
}
