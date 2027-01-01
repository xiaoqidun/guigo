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
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// guid 解析系统接口标识
// 入参: text 标识文本
// 返回: syscall.GUID 接口标识
func guid(text string) syscall.GUID {
	var value syscall.GUID
	ole32.NewProc("CLSIDFromString").Call(uintptr(unsafe.Pointer(wide(text))), uintptr(unsafe.Pointer(&value)))
	return value
}

// dialogDefaultLocation 归一化对话框默认目录与文件名，忽略不存在的目录
// 入参: defaultPath 默认路径, defaultName 默认文件名
// 返回: string 存在的绝对目录, string 默认文件名
func dialogDefaultLocation(defaultPath, defaultName string) (string, string) {
	if defaultPath == "" {
		return "", defaultName
	}
	abs, err := filepath.Abs(defaultPath)
	if err != nil {
		return "", defaultName
	}
	if info, err := os.Stat(abs); err == nil && info.IsDir() {
		return abs, defaultName
	}
	name := defaultName
	if name == "" {
		if base := filepath.Base(abs); base != "" && base != "." && base != string(filepath.Separator) {
			name = base
		}
	}
	parent := filepath.Dir(abs)
	if info, err := os.Stat(parent); err == nil && info.IsDir() {
		return parent, name
	}
	return "", name
}

// dialogDefaultExtension 从首个有效过滤器中提取不含通配符的默认扩展名
// 入参: filters 文件类型过滤列表
// 返回: string 不含前导点的默认扩展名，无有效模式时为空
func dialogDefaultExtension(filters []FileFilter) string {
	for _, f := range filters {
		valid := false
		for _, part := range strings.Split(f.Pattern, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			valid = true
			if ext, ok := strings.CutPrefix(part, "*."); ok && ext != "" && !strings.ContainsAny(ext, "*?/\\") && !strings.HasPrefix(ext, ".") {
				return ext
			}
		}
		if valid {
			return ""
		}
	}
	return ""
}

// dialogFilterIndex 将IFileDialog返回的1基过滤器序号映射为DialogOptions.Filters的0基下标
// 入参: selected 1基过滤器序号, mapping 有效过滤器到原始下标的映射
// 返回: int 原始过滤器下标，未命中时返回-1
func dialogFilterIndex(selected uint32, mapping []int) int {
	if selected == 0 || int(selected) > len(mapping) {
		return -1
	}
	return mapping[selected-1]
}

// shellPath 获取原生文件系统路径
// 入参: item 文件系统对象
// 返回: string 文件路径, error 读取错误
func shellPath(item *comObject) (string, error) {
	var value *uint16
	if err := hresult(com(item, 5, 0x80058000, uintptr(unsafe.Pointer(&value)))); err != nil {
		return "", err
	}
	defer ole32.NewProc("CoTaskMemFree").Call(uintptr(unsafe.Pointer(value)))
	return windows.UTF16PtrToString(value), nil
}

// closeFileDialog 关闭活动文件对话框，兼顾原生接口与对话框窗口关闭消息
// 入参: dialog 原生文件对话框接口
func closeFileDialog(dialog *comObject) {
	if dialog == nil {
		return
	}
	com(dialog, 23, 0x800704c7)
	iid := guid("{00000114-0000-0000-C000-000000000046}")
	var oleWindow *comObject
	if hresult(com(dialog, 0, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&oleWindow)))) == nil && oleWindow != nil {
		var hwnd uintptr
		if hresult(com(oleWindow, 3, uintptr(unsafe.Pointer(&hwnd)))) == nil && hwnd != 0 {
			user32.NewProc("PostMessageW").Call(hwnd, 0x10, 0, 0)
		}
		release(oleWindow)
	}
}

// dialog 在应用STA线程运行单结果原生对话框，owner为空时作为独立顶层窗口显示
// 入参: ctx 调用上下文, owner 所属窗口, o 对话框选项, mode 对话框类型
// 返回: string 文件路径, error 对话框错误
func (a *nativeApp) dialog(ctx context.Context, owner *nativeWindow, o DialogOptions, mode int) (string, error) {
	paths, _, err := a.dialogsWithFilter(ctx, owner, o, mode)
	if err != nil {
		return "", err
	}
	return paths[0], nil
}

// saveDialog 在应用STA线程运行保存对话框并返回路径与所选过滤器下标
// 入参: ctx 调用上下文, owner 所属窗口, o 对话框选项
// 返回: SaveResult 保存结果, error 对话框错误
func (a *nativeApp) saveDialog(ctx context.Context, owner *nativeWindow, o DialogOptions) (SaveResult, error) {
	paths, filterIndex, err := a.dialogsWithFilter(ctx, owner, o, 1)
	if err != nil {
		return SaveResult{}, err
	}
	return SaveResult{Path: paths[0], FilterIndex: filterIndex}, nil
}

// dialogs 在应用STA线程显示IFileDialog并返回多选路径
// 入参: ctx 调用上下文, owner 所属窗口, o 对话框选项, mode 对话框类型
// 返回: []string 文件路径, error 对话框错误
func (a *nativeApp) dialogs(ctx context.Context, owner *nativeWindow, o DialogOptions, mode int) ([]string, error) {
	paths, _, err := a.dialogsWithFilter(ctx, owner, o, mode)
	return paths, err
}

// dialogsWithFilter 在应用STA线程显示IFileDialog并响应上下文及所属窗口关闭
// 入参: ctx 调用上下文, owner 所属窗口, o 对话框选项, mode 对话框类型
// 返回: []string 文件路径, int 选中过滤器下标，未命中为-1, error 对话框错误
func (a *nativeApp) dialogsWithFilter(ctx context.Context, owner *nativeWindow, o DialogOptions, mode int) (paths []string, filterIndex int, err error) {
	filterIndex = -1
	if owner != nil && owner.isClosed() {
		return nil, -1, ErrClosed
	}
	if !a.dialogActive.CompareAndSwap(false, true) {
		return nil, -1, ErrDialogBusy
	}
	defer a.dialogActive.Store(false)
	err = a.invokeTop(ctx, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.ctx.Err() != nil || a.quitting || a.closed {
			return ErrClosed
		}
		var ownerHWND uintptr
		if owner != nil {
			if owner.isClosed() || owner.ctx.Err() != nil {
				return ErrClosed
			}
			ownerHWND = owner.hwnd
		}
		clsid := guid("{DC1C5A9C-E88A-4DDE-A5A1-60F82A20AEF7}")
		iid := guid("{D57C7288-D4AD-4768-BE02-9D969532D960}")
		if mode == 1 {
			clsid = guid("{C0B4E2F3-BA21-4773-8DBA-335EC946EB8B}")
			iid = guid("{84BCCD23-5FDE-4CDB-AEA4-AF64B83D78AB}")
		}
		var dialog *comObject
		hr, _, _ := ole32.NewProc("CoCreateInstance").Call(uintptr(unsafe.Pointer(&clsid)), 0, 1, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&dialog)))
		if err := hresult(hr); err != nil {
			return err
		}
		defer release(dialog)
		flags := uintptr(0x40 | 0x800 | 0x02000000 | 8)
		switch mode {
		case 0:
			flags |= 0x1000
		case 1:
			flags |= 2
		case 2:
			flags |= 0x20
		case 3:
			flags |= 0x1000 | 0x200
		}
		if err := hresult(com(dialog, 9, flags)); err != nil {
			return err
		}
		if o.Title != "" {
			if err := hresult(com(dialog, 17, uintptr(unsafe.Pointer(wide(o.Title))))); err != nil {
				return err
			}
		}
		type filter struct {
			Name    *uint16
			Pattern *uint16
		}
		var filters []filter
		var filterIndexes []int
		if mode != 2 {
			for idx, f := range o.Filters {
				var patterns []string
				for _, part := range strings.Split(f.Pattern, ";") {
					if part = strings.TrimSpace(part); part != "" {
						patterns = append(patterns, part)
					}
				}
				if len(patterns) == 0 {
					continue
				}
				pattern := strings.Join(patterns, ";")
				name := f.Name
				if name == "" {
					name = pattern
				}
				filters = append(filters, filter{wide(name), wide(pattern)})
				filterIndexes = append(filterIndexes, idx)
			}
		}
		if len(filters) > 0 {
			if err := hresult(com(dialog, 4, uintptr(len(filters)), uintptr(unsafe.Pointer(&filters[0])))); err != nil {
				return err
			}
			if mode == 1 {
				if ext := dialogDefaultExtension(o.Filters); ext != "" {
					extPtr := wide(ext)
					if err := hresult(com(dialog, 22, uintptr(unsafe.Pointer(extPtr)))); err != nil {
						return err
					}
					runtime.KeepAlive(extPtr)
				}
			}
		}
		folder, name := dialogDefaultLocation(o.DefaultPath, o.DefaultName)
		if name != "" && mode != 2 {
			if err := hresult(com(dialog, 15, uintptr(unsafe.Pointer(wide(name))))); err != nil {
				return err
			}
		}
		if folder != "" {
			var item *comObject
			iid := guid("{43826D1E-E718-42EE-BC55-A1E261C37BFE}")
			hr, _, _ := shell32.NewProc("SHCreateItemFromParsingName").Call(uintptr(unsafe.Pointer(wide(folder))), 0, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&item)))
			if hresult(hr) == nil && item != nil {
				_ = com(dialog, 12, uintptr(unsafe.Pointer(item)))
				release(item)
			}
		}
		if a.ctx.Err() != nil || a.quitting || a.closed || owner != nil && owner.isClosed() {
			return ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		a.activeDialog = dialog
		a.activeDialogOwner = ownerHWND
		a.modalActive++
		stop := context.AfterFunc(ctx, func() {
			_ = a.enqueue(func() {
				if a.activeDialog == dialog {
					closeFileDialog(dialog)
				}
			})
		})
		defer func() {
			stop()
			a.activeDialog = nil
			a.activeDialogOwner = 0
			a.leaveModal()
		}()
		hr = com(dialog, 3, ownerHWND)
		runtime.KeepAlive(filters)
		if uint32(hr) == 0x800704c7 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if a.ctx.Err() != nil || a.quitting || a.closed || owner != nil && owner.isClosed() {
				return ErrClosed
			}
			return ErrCanceled
		}
		if err := hresult(hr); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if mode == 3 {
			var array *comObject
			if err := hresult(com(dialog, 27, uintptr(unsafe.Pointer(&array)))); err != nil {
				return err
			}
			defer release(array)
			var count uint32
			if err := hresult(com(array, 7, uintptr(unsafe.Pointer(&count)))); err != nil {
				return err
			}
			if count == 0 {
				return ErrCanceled
			}
			for i := uint32(0); i < count; i++ {
				var item *comObject
				if err := hresult(com(array, 8, uintptr(i), uintptr(unsafe.Pointer(&item)))); err != nil {
					return err
				}
				path, err := shellPath(item)
				release(item)
				if err != nil {
					return err
				}
				paths = append(paths, path)
			}
		} else {
			var item *comObject
			if err := hresult(com(dialog, 20, uintptr(unsafe.Pointer(&item)))); err != nil {
				return err
			}
			defer release(item)
			path, err := shellPath(item)
			if err != nil {
				return err
			}
			paths = []string{path}
			if mode == 1 && len(filterIndexes) > 0 {
				var selected uint32
				if hresult(com(dialog, 6, uintptr(unsafe.Pointer(&selected)))) == nil {
					filterIndex = dialogFilterIndex(selected, filterIndexes)
				}
			}
		}
		return nil
	})
	return
}

// dialog 运行依附当前窗口的单结果原生对话框
// 入参: ctx 调用上下文, o 对话框选项, mode 对话框类型
// 返回: string 文件路径, error 对话框错误
func (n *nativeWindow) dialog(ctx context.Context, o DialogOptions, mode int) (string, error) {
	return n.app.dialog(ctx, n, o, mode)
}

// saveDialog 运行依附当前窗口的保存对话框并返回路径与所选过滤器下标
// 入参: ctx 调用上下文, o 对话框选项
// 返回: SaveResult 保存结果, error 对话框错误
func (n *nativeWindow) saveDialog(ctx context.Context, o DialogOptions) (SaveResult, error) {
	return n.app.saveDialog(ctx, n, o)
}

// dialogs 运行依附当前窗口的多结果原生对话框
// 入参: ctx 调用上下文, o 对话框选项, mode 对话框类型
// 返回: []string 文件路径, error 对话框错误
func (n *nativeWindow) dialogs(ctx context.Context, o DialogOptions, mode int) ([]string, error) {
	return n.app.dialogs(ctx, n, o, mode)
}
