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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"
)

var (
	// linuxDialogIDs 为原生异步对话框分配进程级递增标识
	linuxDialogIDs atomic.Uint64
	// linuxDialogCancelTimeout 为取消后等待原生清理的超时上限
	linuxDialogCancelTimeout = 1500 * time.Millisecond
)

// linuxDialog 保存异步对话框状态及所属窗口
type linuxDialog struct {
	owner          *nativeWindow
	object, cancel uintptr
	mode           int
	ctx            context.Context
	stop           func() bool
	result         chan linuxDialogResult
	canceled       bool
}

// linuxDialogResult 保存文件路径及结束原因
type linuxDialogResult struct {
	paths []string
	err   error
}

// linuxDialogFinished 完成原生异步对话框并读取本地路径
// 入参: object 对话框对象, result 异步结果, id 对话框标识
func linuxDialogFinished(object, result, id uintptr) {
	a := activeApp.Load()
	if a == nil {
		return
	}
	dialog := a.dialogsPending[id]
	if dialog == nil || dialog.object != object {
		return
	}
	finish := gtk.OpenFinish
	switch dialog.mode {
	case 1:
		finish = gtk.SaveFinish
	case 2:
		finish = gtk.DirectoryFinish
	case 3:
		finish = gtk.MultipleFinish
	}
	var nativeErr *linuxError
	value := finish(object, result, &nativeErr)
	if value == 0 {
		canceled := false
		if nativeErr != nil {
			domain := nativeErr.Domain
			code := nativeErr.Code
			canceled = domain == gtk.DialogErrorQuark() && (code == 1 || code == 2) || domain == glib.IOErrorQuark() && code == 19
		}
		err := nativeError(nativeErr)
		if dialog.ctx.Err() != nil {
			err = dialog.ctx.Err()
		} else if a.ctx.Err() != nil || dialog.owner != nil && dialog.owner.isClosed() {
			err = ErrClosed
		} else if dialog.canceled || err == nil || canceled {
			err = ErrCanceled
		}
		a.finishDialog(id, nil, err)
		return
	}
	defer glib.Unref(value)
	if dialog.canceled {
		a.finishDialog(id, nil, ErrCanceled)
		return
	}
	if err := dialog.ctx.Err(); err != nil {
		a.finishDialog(id, nil, err)
		return
	}
	if a.ctx.Err() != nil || dialog.owner != nil && dialog.owner.isClosed() {
		a.finishDialog(id, nil, ErrClosed)
		return
	}
	var paths []string
	var err error
	appendFile := func(file uintptr) {
		path := glib.FilePath(file)
		if path == nil {
			err = errors.New("selected file has no local path")
			return
		}
		paths = append(paths, nativeString(path))
		glib.Free(unsafe.Pointer(path))
	}
	if dialog.mode == 3 {
		count := glib.ListCount(value)
		for i := uint32(0); i < count && err == nil; i++ {
			file := glib.ListItem(value, i)
			appendFile(file)
			glib.Unref(file)
		}
	} else {
		appendFile(value)
	}
	if err != nil {
		paths = nil
	} else if len(paths) == 0 {
		err = ErrCanceled
	}
	a.finishDialog(id, paths, err)
}

// linuxExistingDir 沿路径向上查找首个存在的目录
// 入参: path 起始绝对路径
// 返回: string 已存在的目录路径，未找到返回空字符串
func linuxExistingDir(path string) string {
	current := filepath.Clean(path)
	for {
		if info, err := os.Stat(current); err == nil && info.IsDir() {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

// linuxFilterSuffix 提取简单通配符模式中的文件扩展名后缀
// 入参: pattern 单个通配符模式
// 返回: string 扩展名后缀, bool 是否为简单扩展名模式
func linuxFilterSuffix(pattern string) (string, bool) {
	suffix, ok := strings.CutPrefix(pattern, "*.")
	if !ok || suffix == "" || strings.ContainsAny(suffix, "*?[]/\\.") {
		return "", false
	}
	return suffix, true
}

// dialog 在应用原生主线程运行单结果原生对话框，按需懒加载GTK4
// 入参: ctx 调用上下文, owner 所属窗口, o 对话框选项, mode 对话框类型
// 返回: string 文件路径, error 对话框错误
func (a *nativeApp) dialog(ctx context.Context, owner *nativeWindow, o DialogOptions, mode int) (string, error) {
	paths, err := a.dialogs(ctx, owner, o, mode)
	if err != nil {
		return "", err
	}
	return paths[0], nil
}

// saveDialog 在应用原生主线程运行保存对话框并返回路径与占位过滤器下标
// 入参: ctx 调用上下文, owner 所属窗口, o 对话框选项
// 返回: SaveResult 保存结果, error 对话框错误
func (a *nativeApp) saveDialog(ctx context.Context, owner *nativeWindow, o DialogOptions) (SaveResult, error) {
	path, err := a.dialog(ctx, owner, o, 1)
	if err != nil {
		return SaveResult{}, err
	}
	return SaveResult{Path: path, FilterIndex: -1}, nil
}

// dialogs 在原生主线程按需加载GTK4并显示异步文件对话框，同时限制单一活动对话框并响应上下文与关闭
// 入参: ctx 调用上下文, owner 所属窗口, o 对话框选项, mode 对话框类型
// 返回: []string 文件路径, error 对话框错误
func (a *nativeApp) dialogs(ctx context.Context, owner *nativeWindow, o DialogOptions, mode int) ([]string, error) {
	if a.isClosed() || a.ctx.Err() != nil || owner != nil && owner.isClosed() {
		return nil, ErrClosed
	}
	result := make(chan linuxDialogResult, 1)
	var dialogID atomic.Uintptr
	err := a.enqueueCleanup(func() {
		if err := ctx.Err(); err != nil {
			result <- linuxDialogResult{err: err}
			return
		}
		if a.ctx.Err() != nil || owner != nil && owner.isClosed() {
			result <- linuxDialogResult{err: ErrClosed}
			return
		}
		if len(a.dialogsPending) > 0 {
			result <- linuxDialogResult{err: ErrDialogBusy}
			return
		}
		if err := a.ensureGTK(); err != nil {
			result <- linuxDialogResult{err: err}
			return
		}
		id := uintptr(linuxDialogIDs.Add(1))
		dialog := &linuxDialog{owner: owner, object: gtk.DialogNew(), cancel: glib.CancelNew(), mode: mode, ctx: ctx, result: result}
		dialog.stop = context.AfterFunc(ctx, func() {
			_ = a.enqueue(func() {
				if activeDialog := a.dialogsPending[id]; activeDialog == dialog {
					glib.Cancel(activeDialog.cancel)
				}
			})
		})
		a.dialogsPending[id] = dialog
		dialogID.Store(id)
		gtk.DialogModal(dialog.object, linuxBool(owner != nil))
		if o.Title != "" {
			gtk.DialogTitle(dialog.object, o.Title)
		}
		if o.DefaultPath != "" {
			path, err := filepath.Abs(o.DefaultPath)
			if err != nil {
				a.finishDialog(id, nil, err)
				return
			}
			info, statErr := os.Stat(path)
			if mode == 2 {
				if dir := linuxExistingDir(path); dir != "" {
					folder := glib.FileNew(dir)
					gtk.DialogFolder(dialog.object, folder)
					glib.Unref(folder)
				}
			} else if statErr == nil && info.IsDir() {
				folder := glib.FileNew(path)
				gtk.DialogFolder(dialog.object, folder)
				glib.Unref(folder)
			} else if mode == 1 {
				if dir := linuxExistingDir(filepath.Dir(path)); dir != "" {
					parent := glib.FileNew(dir)
					gtk.DialogFolder(dialog.object, parent)
					glib.Unref(parent)
				}
				if o.DefaultName == "" {
					gtk.DialogName(dialog.object, filepath.Base(path))
				}
			} else {
				file := glib.FileNew(path)
				gtk.DialogFile(dialog.object, file)
				glib.Unref(file)
			}
		}
		if o.DefaultName != "" && mode != 2 {
			gtk.DialogName(dialog.object, o.DefaultName)
		}
		if len(o.Filters) > 0 && mode != 2 {
			list := glib.ListNew(gtk.FilterType())
			var firstFilter uintptr
			for _, f := range o.Filters {
				filter := gtk.FilterNew()
				added := 0
				for _, pattern := range strings.Split(f.Pattern, ";") {
					if pattern = strings.TrimSpace(pattern); pattern == "" {
						continue
					}
					if suffix, ok := linuxFilterSuffix(pattern); ok {
						gtk.FilterSuffix(filter, suffix)
					} else {
						gtk.FilterPattern(filter, pattern)
					}
					added++
				}
				if added == 0 {
					glib.Unref(filter)
					continue
				}
				if f.Name != "" {
					gtk.FilterName(filter, f.Name)
				}
				glib.ListAppend(list, filter)
				if firstFilter == 0 {
					firstFilter = glib.Ref(filter)
				}
				glib.Unref(filter)
			}
			if firstFilter != 0 {
				gtk.DialogFilters(dialog.object, list)
				gtk.DialogDefaultFilter(dialog.object, firstFilter)
				glib.Unref(firstFilter)
			}
			glib.Unref(list)
		}
		launch := gtk.DialogOpen
		switch mode {
		case 1:
			launch = gtk.DialogSave
		case 2:
			launch = gtk.DialogDirectory
		case 3:
			launch = gtk.DialogMultiple
		}
		if err := ctx.Err(); err != nil {
			a.finishDialog(id, nil, err)
			return
		}
		if a.ctx.Err() != nil || owner != nil && owner.isClosed() {
			a.finishDialog(id, nil, ErrClosed)
			return
		}
		var parentWindow uintptr
		if owner != nil {
			parentWindow = owner.window
		}
		launch(dialog.object, parentWindow, dialog.cancel, linuxCallbacks.dialog, id)
	}, func() { result <- linuxDialogResult{err: ErrClosed} })
	if err != nil {
		return nil, err
	}
	var ownerDone <-chan struct{}
	if owner != nil {
		ownerDone = owner.done
	}
	waitCancel := func(retErr error) ([]string, error) {
		timer := time.NewTimer(linuxDialogCancelTimeout)
		defer timer.Stop()
		select {
		case <-result:
			return nil, retErr
		case <-a.done:
			return nil, ErrClosed
		case <-timer.C:
			if id := dialogID.Load(); id != 0 {
				_ = a.enqueue(func() {
					if activeDialog := a.dialogsPending[id]; activeDialog != nil {
						activeDialog.canceled = true
						if activeDialog.stop != nil {
							activeDialog.stop()
							activeDialog.stop = nil
						}
						glib.Cancel(activeDialog.cancel)
					}
				})
			}
			return nil, retErr
		}
	}
	select {
	case value := <-result:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if a.ctx.Err() != nil || owner != nil && owner.isClosed() {
			return nil, ErrClosed
		}
		return value.paths, value.err
	case <-ctx.Done():
		return waitCancel(ctx.Err())
	case <-ownerDone:
		return waitCancel(ErrClosed)
	case <-a.done:
		return nil, ErrClosed
	}
}

// finishDialog 回收对话框资源并通知等待方
// 入参: id 对话框标识, paths 选择路径, err 完成错误
func (a *nativeApp) finishDialog(id uintptr, paths []string, err error) {
	dialog := a.dialogsPending[id]
	if dialog == nil {
		return
	}
	delete(a.dialogsPending, id)
	if dialog.stop != nil {
		dialog.stop()
		dialog.stop = nil
	}
	glib.Unref(dialog.object)
	glib.Unref(dialog.cancel)
	select {
	case dialog.result <- linuxDialogResult{paths: paths, err: err}:
	default:
	}
	if a.closed && len(a.dialogsPending) == 0 {
		a.shutdown()
	}
}

// dialog 选择依附当前窗口的单个文件或目录
// 入参: ctx 调用上下文, o 对话框选项, mode 对话框类型
// 返回: string 文件路径, error 对话框错误
func (n *nativeWindow) dialog(ctx context.Context, o DialogOptions, mode int) (string, error) {
	return n.app.dialog(ctx, n, o, mode)
}

// saveDialog 选择依附当前窗口的保存路径并返回占位过滤器下标
// 入参: ctx 调用上下文, o 对话框选项
// 返回: SaveResult 保存结果, error 对话框错误
func (n *nativeWindow) saveDialog(ctx context.Context, o DialogOptions) (SaveResult, error) {
	return n.app.saveDialog(ctx, n, o)
}

// dialogs 选择依附当前窗口的多个文件
// 入参: ctx 调用上下文, o 对话框选项, mode 对话框类型
// 返回: []string 文件路径, error 对话框错误
func (n *nativeWindow) dialogs(ctx context.Context, o DialogOptions, mode int) ([]string, error) {
	return n.app.dialogs(ctx, n, o, mode)
}
