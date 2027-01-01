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

//go:build !(windows && amd64) && !(linux && !android && (amd64 || arm64))

package guigo

import "context"

// nativeApp 提供未适配平台的应用宿主占位类型
type nativeApp struct{}

// nativeWindow 提供未适配平台的窗口宿主占位类型
type nativeWindow struct{}

// fastResourceHeaders 提供未适配平台的同步快路径请求头占位类型
type fastResourceHeaders struct{}

// supportsWindowMaterial 查询当前平台是否提供指定窗口材质
// 入参: material 窗口材质
// 返回: bool 未适配平台返回false
func supportsWindowMaterial(material WindowMaterial) bool {
	return false
}

// systemDark 返回未适配平台的默认浅色外观
// 返回: bool 未适配平台返回false
func systemDark() bool {
	return false
}

// openURL 返回平台不支持错误
// 入参: raw 外部地址
// 返回: error 平台错误
func openURL(raw string) error {
	return ErrUnsupportedPlatform
}

// listPrinters 返回未适配平台的设备查询错误
// 入参: ctx 查询上下文
// 返回: []PrinterInfo 空队列, error 平台错误
func listPrinters(ctx context.Context) ([]PrinterInfo, error) {
	return nil, ErrUnsupportedPlatform
}

// queryPrinter 返回未适配平台的设备查询错误
// 入参: ctx 查询上下文, o 设备打印选项
// 返回: PrinterProfile 空设备信息, error 平台错误
func queryPrinter(ctx context.Context, o PrintOptions) (PrinterProfile, error) {
	return PrinterProfile{}, ErrUnsupportedPlatform
}

// runApp 返回平台不支持错误
// 入参: parent 运行上下文, o 应用选项
// 返回: error 平台错误
func runApp(parent context.Context, o AppOptions) error {
	return ErrUnsupportedPlatform
}

// quit 返回未适配平台错误
// 返回: error 平台错误
func (a *nativeApp) quit() error {
	return ErrUnsupportedPlatform
}

// listWindows 返回未适配平台的空窗口列表
// 返回: []*Window 空列表
func (a *nativeApp) listWindows() []*Window {
	return nil
}

// newTray 返回未适配平台错误
// 入参: ctx 调用上下文, options 托盘配置
// 返回: *Tray 空句柄, error 平台错误
func (a *nativeApp) newTray(ctx context.Context, options TrayOptions) (*Tray, error) {
	return nil, ErrUnsupportedPlatform
}

// newWindow 返回未适配平台错误
// 入参: ctx 创建上下文, options 窗口选项
// 返回: *Window 空句柄, error 平台错误
func (a *nativeApp) newWindow(ctx context.Context, options WindowOptions) (*Window, error) {
	return nil, ErrUnsupportedPlatform
}

// dialog 返回平台不支持错误
// 入参: ctx 调用上下文, owner 所属窗口, o 对话框选项, mode 对话框类型
// 返回: string 空路径, error 平台错误
func (a *nativeApp) dialog(ctx context.Context, owner *nativeWindow, o DialogOptions, mode int) (string, error) {
	return "", ErrUnsupportedPlatform
}

// saveDialog 返回平台不支持错误
// 入参: ctx 调用上下文, owner 所属窗口, o 对话框选项
// 返回: SaveResult 空保存结果, error 平台错误
func (a *nativeApp) saveDialog(ctx context.Context, owner *nativeWindow, o DialogOptions) (SaveResult, error) {
	return SaveResult{}, ErrUnsupportedPlatform
}

// dialogs 返回平台不支持错误
// 入参: ctx 调用上下文, owner 所属窗口, o 对话框选项, mode 对话框类型
// 返回: []string 空路径列表, error 平台错误
func (a *nativeApp) dialogs(ctx context.Context, owner *nativeWindow, o DialogOptions, mode int) ([]string, error) {
	return nil, ErrUnsupportedPlatform
}

// showPrinterProperties 返回未适配平台的设备属性错误
// 入参: ctx 调用上下文, owner 所属窗口, name 系统队列名称
// 返回: error 平台错误
func (a *nativeApp) showPrinterProperties(ctx context.Context, owner *nativeWindow, name string) error {
	return ErrUnsupportedPlatform
}

// activate 返回未适配平台错误
// 返回: error 平台错误
func (n *nativeWindow) activate() error {
	return ErrUnsupportedPlatform
}

// hide 返回未适配平台错误
// 返回: error 平台错误
func (n *nativeWindow) hide() error {
	return ErrUnsupportedPlatform
}

// showPrinterProperties 返回未适配平台的设备属性错误
// 入参: ctx 调用上下文, name 系统队列名称
// 返回: error 平台错误
func (n *nativeWindow) showPrinterProperties(ctx context.Context, name string) error {
	return ErrUnsupportedPlatform
}

// printCapabilities 返回未适配平台的打印错误
// 入参: ctx 查询上下文
// 返回: PrintCapabilities 空能力信息, error 平台错误
func (n *nativeWindow) printCapabilities(ctx context.Context) (PrintCapabilities, error) {
	return PrintCapabilities{}, ErrUnsupportedPlatform
}

// showPrintDialog 返回未适配平台的打印错误
// 入参: ctx 调用上下文, kind 打印窗口类型
// 返回: error 平台错误
func (n *nativeWindow) showPrintDialog(ctx context.Context, kind PrintDialogKind) error {
	return ErrUnsupportedPlatform
}

// print 返回未适配平台的打印错误
// 入参: ctx 调用上下文, o 设备打印选项
// 返回: PrintResult 空提交结果, error 平台错误
func (n *nativeWindow) print(ctx context.Context, o PrintOptions) (PrintResult, error) {
	return PrintResult{}, ErrUnsupportedPlatform
}

// printing 返回未适配平台的打印状态
// 返回: bool 未适配平台返回false
func (n *nativeWindow) printing() bool {
	return false
}

// waitPrint 返回未适配平台的打印等待错误
// 入参: ctx 等待上下文
// 返回: error 平台错误
func (n *nativeWindow) waitPrint(ctx context.Context) error {
	return ErrUnsupportedPlatform
}

// emit 返回平台不支持错误
// 入参: raw 消息字节
// 返回: error 平台错误
func (n *nativeWindow) emit(raw []byte) error {
	return ErrUnsupportedPlatform
}

// emitContext 返回平台不支持错误
// 入参: ctx 等待上下文, raw 消息字节
// 返回: error 平台错误
func (n *nativeWindow) emitContext(ctx context.Context, raw []byte) error {
	return ErrUnsupportedPlatform
}

// close 返回平台不支持错误
// 返回: error 平台错误
func (n *nativeWindow) close() error {
	return ErrUnsupportedPlatform
}

// setTitle 返回平台不支持错误
// 入参: title 窗口标题
// 返回: error 平台错误
func (n *nativeWindow) setTitle(title string) error {
	return ErrUnsupportedPlatform
}

// titleBarInfo 返回平台不支持错误
// 返回: TitleBarInfo 空标题栏信息, error 平台错误
func (n *nativeWindow) titleBarInfo() (TitleBarInfo, error) {
	return TitleBarInfo{}, ErrUnsupportedPlatform
}

// setDragRegions 返回平台不支持错误
// 入参: regions 拖动矩形集合
// 返回: error 平台错误
func (n *nativeWindow) setDragRegions(regions []Rect) error {
	return ErrUnsupportedPlatform
}

// setSize 返回平台不支持错误
// 入参: w 客户区宽度, h 客户区高度
// 返回: error 平台错误
func (n *nativeWindow) setSize(w, h int) error {
	return ErrUnsupportedPlatform
}

// dialog 返回平台不支持错误
// 入参: ctx 调用上下文, o 对话框选项, mode 对话框类型
// 返回: string 空路径, error 平台错误
func (n *nativeWindow) dialog(ctx context.Context, o DialogOptions, mode int) (string, error) {
	return "", ErrUnsupportedPlatform
}

// saveDialog 返回平台不支持错误
// 入参: ctx 调用上下文, o 对话框选项
// 返回: SaveResult 空保存结果, error 平台错误
func (n *nativeWindow) saveDialog(ctx context.Context, o DialogOptions) (SaveResult, error) {
	return SaveResult{}, ErrUnsupportedPlatform
}

// dialogs 返回平台不支持错误
// 入参: ctx 调用上下文, o 对话框选项, mode 对话框类型
// 返回: []string 空路径列表, error 平台错误
func (n *nativeWindow) dialogs(ctx context.Context, o DialogOptions, mode int) ([]string, error) {
	return nil, ErrUnsupportedPlatform
}

// setTitleBarColors 返回未适配平台错误
// 入参: colors 标题栏配色
// 返回: error 平台错误
func (n *nativeWindow) setTitleBarColors(colors TitleBarColors) error {
	return ErrUnsupportedPlatform
}

// setWindowMaterial 返回未适配平台错误
// 入参: material 窗口材质
// 返回: error 平台错误
func (n *nativeWindow) setWindowMaterial(material WindowMaterial) error {
	return ErrUnsupportedPlatform
}

// setBackgroundColor 返回未适配平台错误
// 入参: color 窗口背景色
// 返回: error 平台错误
func (n *nativeWindow) setBackgroundColor(color string) error {
	return ErrUnsupportedPlatform
}

// active 返回未适配平台的原生请求头可用状态
// 返回: bool 固定返回false
func (h *fastResourceHeaders) active() bool {
	return false
}

// header 返回未适配平台的空请求头值
// 入参: name 请求头名称
// 返回: string 空字符串
func (h *fastResourceHeaders) header(name string) string {
	return ""
}

// close 释放未适配平台的占位请求头状态
func (h *fastResourceHeaders) close() {}
