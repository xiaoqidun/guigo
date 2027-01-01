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
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// trayMessage 接收通知区域图标消息
const trayMessage = 0x8031

// 任务栏重建通知消息编号的惰性初始化状态
var (
	taskbarCreatedOnce sync.Once
	taskbarCreatedID   uintptr
)

// notifyIconData 对应Windows通知区域图标结构
type notifyIconData struct {
	Size                uint32
	Window              uintptr
	ID, Flags, Callback uint32
	Icon                uintptr
	Tip                 [128]uint16
	State, StateMask    uint32
	Info                [256]uint16
	Version             uint32
	InfoTitle           [64]uint16
	InfoFlags           uint32
	GUID                syscall.GUID
	BalloonIcon         uintptr
}

// windowsTray 的配置与原生图标仅由STA线程访问，绑定到应用隐藏宿主窗口
type windowsTray struct {
	owner       *nativeApp
	handle      *Tray
	options     TrayOptions
	data        notifyIconData
	revision    uint64
	menuPending atomic.Bool
}

// taskbarCreatedMessage 惰性注册系统任务栏重建通知消息编号，避免纯命令行导入加载user32
// 返回: uintptr 消息编号
func taskbarCreatedMessage() uintptr {
	taskbarCreatedOnce.Do(func() {
		taskbarCreatedID, _, _ = user32.NewProc("RegisterWindowMessageW").Call(uintptr(unsafe.Pointer(wide("TaskbarCreated"))))
	})
	return taskbarCreatedID
}

// newTray 在应用STA线程创建独立托盘，不依赖WebView窗口
// 入参: ctx 调用上下文, options 托盘配置
// 返回: *Tray 托盘句柄, error 创建错误
func (a *nativeApp) newTray(ctx context.Context, options TrayOptions) (*Tray, error) {
	if taskbarCreatedMessage() == 0 {
		return nil, errors.New("cannot register taskbar notification")
	}
	options, err := prepareTray(options, a.options.AppID, a.iconData)
	if err != nil {
		return nil, err
	}
	t := &windowsTray{owner: a, options: options}
	t.handle = &Tray{setOptions: t.setOptions, close: func() error {
		return a.invoke(func() error {
			t.release()
			return nil
		})
	}}
	err = a.invoke(func() error {
		if a.quitting {
			return ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.trays == nil {
			a.trays = make(map[uint32]*windowsTray)
		}
		for range 0xffff {
			a.nextTrayID = a.nextTrayID%0xffff + 1
			if a.trays[a.nextTrayID] == nil {
				break
			}
		}
		if a.trays[a.nextTrayID] != nil {
			return errors.New("notification icon ID space exhausted")
		}
		icon, err := a.trayIcon(options.Icon)
		if err != nil {
			return err
		}
		t.data = notifyIconData{Window: a.hostHWND, ID: a.nextTrayID, Flags: 0x87, Callback: trayMessage, Icon: icon, Version: 4}
		t.data.Size = uint32(unsafe.Sizeof(t.data))
		t.setTip(options.Title)
		if !t.register() {
			user32.NewProc("DestroyIcon").Call(icon)
			return ErrTrayUnavailable
		}
		a.trays[t.data.ID] = t
		t.handle.available.Store(true)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return t.handle, nil
}

// trayIcon 按当前系统DPI创建独占托盘图标，空数据回退为系统默认应用图标副本
// 入参: data PNG图标数据
// 返回: uintptr 独占图标句柄, error 创建错误
func (a *nativeApp) trayIcon(data []byte) (uintptr, error) {
	dpi := a.dpi
	if proc := user32.NewProc("GetDpiForSystem"); proc.Find() == nil {
		if current, _, _ := proc.Call(); current != 0 {
			dpi = uint32(current)
		}
	}
	size, _, _ := user32.NewProc("GetSystemMetricsForDpi").Call(49, uintptr(dpi))
	if size == 0 {
		size = 16
	}
	if len(data) != 0 {
		icon, _, err := user32.NewProc("CreateIconFromResourceEx").Call(uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), 1, 0x00030000, size, size, 0)
		runtime.KeepAlive(data)
		if icon == 0 {
			return 0, err
		}
		return icon, nil
	}
	shared, _, err := user32.NewProc("LoadIconW").Call(0, 32512)
	if shared == 0 {
		return 0, err
	}
	icon, _, err := user32.NewProc("CopyIcon").Call(shared)
	if icon == 0 {
		return 0, err
	}
	return icon, nil
}

// trayProc 处理任务栏恢复、激活及菜单选择，回调交给后台Goroutine
// 入参: msg 窗口消息, wparam 坐标参数, lparam 通知数据
// 返回: bool 是否已处理
func (a *nativeApp) trayProc(msg, wparam, lparam uintptr) bool {
	if len(a.trays) > 0 && msg == taskbarCreatedMessage() {
		for _, t := range a.trays {
			available := t.register()
			t.handle.available.Store(available)
			if !available {
				t.notifyUnavailable()
			}
		}
		return true
	}
	if msg != trayMessage {
		return false
	}
	t := a.trays[uint32(lparam>>16)]
	if t == nil || !t.handle.Available() {
		return true
	}
	switch lparam & 0xffff {
	case 0x400, 0x401:
		if t.options.MenuOnActivate {
			t.queueMenu(wparam)
		} else if fn := t.options.OnActivate; fn != nil {
			t.runTrayCallback(fn)
		}
	case 0x208:
		if fn := t.options.OnSecondaryActivate; fn != nil {
			t.runTrayCallback(fn)
		}
	case 0x7b:
		t.queueMenu(wparam)
	}
	return true
}

// setTip 写入悬停提示，按UTF-16编码单元截断并保留结尾零，不切分代理对
// 入参: title 悬停文本
func (t *windowsTray) setTip(title string) {
	t.data.Tip = [128]uint16{}
	encoded, _ := syscall.UTF16FromString(title)
	if len(encoded) > len(t.data.Tip) {
		limit := len(t.data.Tip) - 1
		if encoded[limit-1] >= 0xd800 && encoded[limit-1] <= 0xdbff {
			limit--
		}
		encoded = append(encoded[:limit], 0)
	}
	copy(t.data.Tip[:], encoded)
}

// register 向系统通知区域注册托盘并启用版本4消息协议，失败时清理半注册项
// 返回: bool 是否注册成功
func (t *windowsTray) register() bool {
	if ok, _, _ := shell32.NewProc("Shell_NotifyIconW").Call(0, uintptr(unsafe.Pointer(&t.data))); ok == 0 {
		return false
	}
	if ok, _, _ := shell32.NewProc("Shell_NotifyIconW").Call(4, uintptr(unsafe.Pointer(&t.data))); ok == 0 {
		shell32.NewProc("Shell_NotifyIconW").Call(2, uintptr(unsafe.Pointer(&t.data)))
		return false
	}
	return true
}

// notifyUnavailable 异步通知调用方托盘宿主已不可用
func (t *windowsTray) notifyUnavailable() {
	if fn := t.options.OnUnavailable; fn != nil {
		t.runTrayCallback(fn)
	}
}

// setOptions 在STA线程更新托盘图标、提示及菜单，失败时保留旧配置并回滚状态
// 入参: ctx 调用上下文, options 完整新配置
// 返回: error 配置或系统错误
func (t *windowsTray) setOptions(ctx context.Context, options TrayOptions) error {
	options, err := prepareTray(options, t.owner.options.AppID, t.owner.iconData)
	if err != nil {
		return err
	}
	return t.owner.invoke(func() error {
		if t.owner.quitting {
			return ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if t.owner.trays[t.data.ID] != t {
			return ErrClosed
		}
		icon, err := t.owner.trayIcon(options.Icon)
		if err != nil {
			return err
		}
		old := t.data
		t.data.Icon = icon
		t.setTip(options.Title)
		ok, _, _ := shell32.NewProc("Shell_NotifyIconW").Call(1, uintptr(unsafe.Pointer(&t.data)))
		if ok == 0 {
			t.data = old
			user32.NewProc("DestroyIcon").Call(icon)
			t.handle.available.Store(false)
			t.notifyUnavailable()
			return ErrTrayUnavailable
		}
		t.options = options
		t.handle.available.Store(true)
		t.revision++
		t.endMenu()
		user32.NewProc("DestroyIcon").Call(old.Icon)
		return nil
	})
}

// release 移除托盘并释放独占图标，应用退出时同样调用
func (t *windowsTray) release() {
	if t.owner.trays[t.data.ID] != t {
		return
	}
	t.endMenu()
	delete(t.owner.trays, t.data.ID)
	t.handle.closed.Store(true)
	shell32.NewProc("Shell_NotifyIconW").Call(2, uintptr(unsafe.Pointer(&t.data)))
	user32.NewProc("DestroyIcon").Call(t.data.Icon)
	t.handle.available.Store(false)
}

// endMenu 结束当前托盘拥有的原生菜单，避免更新或关闭后提交旧选项
func (t *windowsTray) endMenu() {
	if t.owner.activeTrayMenu == t {
		user32.NewProc("EndMenu").Call()
	}
}

// runTrayCallback 在后台Goroutine执行托盘回调并隔离异常
// 入参: fn 业务回调
func (t *windowsTray) runTrayCallback(fn func()) {
	a := t.owner
	go func() {
		defer func() {
			if v := recover(); v != nil {
				a.reportError(fmt.Errorf("tray callback panic: %v", v))
			}
		}()
		fn()
	}()
}

// queueMenu 将菜单显示排到最外层消息循环，合并尚未执行的打开请求并确保释放标志
// 入参: position 通知消息携带的屏幕坐标
func (t *windowsTray) queueMenu(position uintptr) {
	a := t.owner
	if a.activeTrayMenu != nil || !t.menuPending.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer t.menuPending.Store(false)
		if err := a.invokeTop(nil, func() error {
			return t.showMenu(position)
		}); err != nil && !errors.Is(err, ErrClosed) {
			a.reportError(err)
		}
	}()
}
