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
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 窗口单实例激活属性名与绑定等待上限
const (
	instanceActiveProperty = "GUIGo.Instance.Active"
	maxWindowBindHold      = 5 * time.Second
)

// 窗口单实例序列号、枚举上下文表及原生枚举回调
var (
	windowInstanceSequence atomic.Uint32
	instanceWindowSearches sync.Map
	enumInstanceWindows    = syscall.NewCallback(func(hwnd, parameter uintptr) (result uintptr) {
		defer func() {
			if recover() != nil {
				result = 1
			}
		}()
		value, ok := instanceWindowSearches.Load(parameter)
		if !ok {
			return 1
		}
		search := value.(*instanceWindowSearch)
		id, _, _ := user32.NewProc("GetPropW").Call(hwnd, uintptr(unsafe.Pointer(search.property)))
		if id == 0 || !instanceOnCurrentDesktop(search.manager, hwnd) {
			return 1
		}
		var pid uint32
		user32.NewProc("GetWindowThreadProcessId").Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		activated, _, _ := user32.NewProc("GetPropW").Call(hwnd, uintptr(unsafe.Pointer(search.activeProperty)))
		search.windows = append(search.windows, instanceWindow{hwnd: hwnd, id: id, address: fmt.Sprintf("%s.%d.%d", search.address, pid, id), activated: activated})
		return 1
	})
)

// windowInstance 将管道入口与实时应用及多窗口绑定，不保存启动时的虚拟桌面编号
type windowInstance struct {
	instanceListener
	property string
	id       uintptr
	bound    chan struct{}
	once     sync.Once
	mu       sync.Mutex
	app      *nativeApp
	windows  map[*nativeWindow]bool
	closed   bool
}

// instanceWindow 保存候选窗口的入口地址及最近激活时间
type instanceWindow struct {
	hwnd      uintptr
	id        uintptr
	address   string
	activated uintptr
}

// instanceWindowSearch 保存一次窗口枚举的参数和结果
type instanceWindowSearch struct {
	property       *uint16
	activeProperty *uint16
	address        string
	manager        *comObject
	windows        []instanceWindow
}

// openWindowInstance 串行选择当前桌面的接收端，新入口在有界时间窗内等待登记后释放选择锁
// 入参: ctx 生命周期上下文, options 归一化实例配置, receive 接收回调
// 返回: *Instance 新窗口入口或nil, error 创建或转交错误
func openWindowInstance(ctx context.Context, options InstanceOptions, receive func(context.Context, []byte) error) (*Instance, error) {
	address, err := instanceAddress(options.Key)
	if err != nil {
		return nil, err
	}
	address += ".window"
	type result struct {
		instance *Instance
		err      error
	}
	done := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		request, cancel := context.WithTimeout(ctx, options.Timeout)
		defer cancel()
		unlock, err := lockWindowInstances(request, address)
		if err != nil {
			done <- result{err: err}
			return
		}
		defer unlock()
		instance, err := selectWindowInstance(ctx, request, address, options, receive)
		done <- result{instance: instance, err: err}
		if instance != nil {
			hold := min(options.Timeout, maxWindowBindHold)
			timer := time.NewTimer(hold)
			defer timer.Stop()
			select {
			case <-instance.listener.(*windowInstance).bound:
			case <-timer.C:
			case <-ctx.Done():
			}
		}
	}()
	r := <-done
	return r.instance, r.err
}

// lockWindowInstances 在当前线程取得同组选择锁，异常退出由系统释放
// 入参: ctx 等待上下文, address 同组入口前缀
// 返回: func() 同线程释放操作, error 加锁错误
func lockWindowInstances(ctx context.Context, address string) (func(), error) {
	identity, err := windowsInstanceIdentity(windows.GetCurrentProcessId())
	if err != nil {
		return nil, err
	}
	security, err := instanceSecurityDescriptor(identity)
	if err != nil {
		return nil, err
	}
	attributes := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: security}
	name, _ := windows.UTF16PtrFromString(`Local\` + strings.TrimPrefix(address, `\\.\pipe\`))
	mutex, err := windows.CreateMutex(&attributes, false, name)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			windows.CloseHandle(mutex)
			return nil, err
		}
		state, err := windows.WaitForSingleObject(mutex, 50)
		if err != nil {
			windows.CloseHandle(mutex)
			return nil, err
		}
		if state == windows.WAIT_OBJECT_0 || state == windows.WAIT_ABANDONED {
			return func() { windows.ReleaseMutex(mutex); windows.CloseHandle(mutex) }, nil
		}
	}
}

// selectWindowInstance 按实际桌面和最近激活时间转交，接收端迁移后重新选择
// 入参: ctx 生命周期上下文, request 转交上下文, address 同组入口前缀, options 实例配置, receive 接收回调
// 返回: *Instance 新入口或nil, error 创建或转交错误
func selectWindowInstance(ctx, request context.Context, address string, options InstanceOptions, receive func(context.Context, []byte) error) (*Instance, error) {
	hr, _, _ := ole32.NewProc("CoInitializeEx").Call(0, 2)
	if err := hresult(hr); err != nil {
		return nil, err
	}
	defer ole32.NewProc("CoUninitialize").Call()
	manager := instanceDesktopManager()
	defer release(manager)
	property := strings.TrimPrefix(address, `\\.\pipe\`)
	for {
		if err := request.Err(); err != nil {
			return nil, err
		}
		search := instanceWindowSearch{property: wide(property), activeProperty: wide(instanceActiveProperty), address: address, manager: manager}
		parameter := uintptr(unsafe.Pointer(&search))
		instanceWindowSearches.Store(parameter, &search)
		user32.NewProc("EnumWindows").Call(enumInstanceWindows, parameter)
		instanceWindowSearches.Delete(parameter)
		slices.SortStableFunc(search.windows, func(a, b instanceWindow) int {
			if a.activated > b.activated {
				return -1
			}
			if a.activated < b.activated {
				return 1
			}
			return 0
		})
		retry := false
		for _, candidate := range search.windows {
			dialCtx, cancelDial := context.WithTimeout(request, 300*time.Millisecond)
			conn, err := dialWindowInstance(dialCtx, candidate, search.property, manager)
			cancelDial()
			if err != nil {
				if errors.Is(err, errInstanceWindow) {
					retry = true
					break
				}
				if errors.Is(err, os.ErrPermission) || errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, context.DeadlineExceeded) && request.Err() == nil {
					continue
				}
				return nil, err
			}
			err = forwardInstance(request, conn, options.Payload, options.MaxPayloadBytes)
			if errors.Is(err, errInstanceWindow) {
				retry = true
				break
			}
			if errors.Is(err, ErrClosed) {
				continue
			}
			return nil, err
		}
		if retry {
			continue
		}
		return newWindowInstance(ctx, address, options, receive)
	}
}

// newWindowInstance 创建独立窗口入口，并在接收消息前复核窗口所属桌面
// 入参: ctx 生命周期上下文, address 同组入口前缀, options 实例配置, receive 接收回调
// 返回: *Instance 新入口, error 创建错误
func newWindowInstance(ctx context.Context, address string, options InstanceOptions, receive func(context.Context, []byte) error) (*Instance, error) {
	id := uintptr(windowInstanceSequence.Add(1))
	listener, err := listenInstance(fmt.Sprintf("%s.%d.%d", address, windows.GetCurrentProcessId(), id))
	if err != nil {
		return nil, err
	}
	if listener == nil {
		return nil, errors.New("instance window entry already exists")
	}
	entry := &windowInstance{instanceListener: listener, property: strings.TrimPrefix(address, `\\.\pipe\`), id: id, bound: make(chan struct{}), windows: make(map[*nativeWindow]bool)}
	return startInstance(ctx, entry, options.Timeout, options.MaxPayloadBytes, func(ctx context.Context, data []byte) error {
		entry.mu.Lock()
		app, closed := entry.app, entry.closed
		windows := make([]*nativeWindow, 0, len(entry.windows))
		for w := range entry.windows {
			windows = append(windows, w)
		}
		entry.mu.Unlock()
		if closed || app == nil {
			return ErrClosed
		}
		if len(windows) > 0 {
			var current bool
			if err := app.invoke(func() error {
				manager := instanceDesktopManager()
				defer release(manager)
				for _, w := range windows {
					if !w.isClosed() && w.hwnd != 0 && instanceOnCurrentDesktop(manager, w.hwnd) {
						current = true
						return nil
					}
				}
				return nil
			}); err != nil {
				return err
			}
			if !current {
				return errInstanceWindow
			}
		}
		return receive(ctx, data)
	}), nil
}

// dialWindowInstance 等待已登记入口就绪，窗口退出或移桌面时重新选择
// 入参: ctx 请求上下文, candidate 候选窗口, property 同组窗口属性, manager 桌面查询接口
// 返回: instanceConn 连接, error 连接或重新选择原因
func dialWindowInstance(ctx context.Context, candidate instanceWindow, property *uint16, manager *comObject) (instanceConn, error) {
	for {
		id, _, _ := user32.NewProc("GetPropW").Call(candidate.hwnd, uintptr(unsafe.Pointer(property)))
		runtime.KeepAlive(property)
		if id != candidate.id || !instanceOnCurrentDesktop(manager, candidate.hwnd) {
			return nil, errInstanceWindow
		}
		conn, err := dialInstance(ctx, candidate.address)
		if err == nil || !instanceUnavailable(err) {
			return conn, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// instanceDesktopManager 创建公开的虚拟桌面查询接口，系统不支持时返回nil
// 返回: *comObject 查询接口或nil
func instanceDesktopManager() *comObject {
	class := guid("{AA509086-5CA9-4C25-8F95-589D3C07B48A}")
	iid := guid("{A5CD92FF-29BE-454C-8D04-D82879FB3F1B}")
	var manager *comObject
	hr, _, _ := ole32.NewProc("CoCreateInstance").Call(uintptr(unsafe.Pointer(&class)), 0, 1, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&manager)))
	if hresult(hr) != nil {
		return nil
	}
	return manager
}

// instanceOnCurrentDesktop 查询窗口是否属于当前虚拟桌面，无虚拟桌面接口、隐藏或未登记桌面状态的窗口均允许匹配
// 入参: manager 查询接口, hwnd 窗口句柄
// 返回: bool 是否允许按当前桌面匹配
func instanceOnCurrentDesktop(manager *comObject, hwnd uintptr) bool {
	if manager == nil {
		return true
	}
	visible, _, _ := user32.NewProc("IsWindowVisible").Call(hwnd)
	if visible == 0 {
		return true
	}
	var current int32
	hr := com(manager, 3, hwnd, uintptr(unsafe.Pointer(&current)))
	if uint32(hr) == 0x8002802b {
		return true
	}
	return hresult(hr) == nil && current != 0
}

// removeWindowProps 在窗口所属STA线程移除登记属性
// 入参: hwnd 窗口句柄, property 同组窗口属性, id 入口编号
func removeWindowProps(hwnd uintptr, property string, id uintptr) {
	prop := wide(property)
	current, _, _ := user32.NewProc("GetPropW").Call(hwnd, uintptr(unsafe.Pointer(prop)))
	if current == id {
		user32.NewProc("RemovePropW").Call(hwnd, uintptr(unsafe.Pointer(prop)))
		user32.NewProc("RemovePropW").Call(hwnd, uintptr(unsafe.Pointer(wide(instanceActiveProperty))))
	}
	runtime.KeepAlive(prop)
}

// attachApp 绑定应用宿主，供后续窗口与接收回调查询桌面状态
// 入参: app 原生应用宿主
func (l *windowInstance) attachApp(app *nativeApp) {
	l.mu.Lock()
	if !l.closed {
		l.app = app
	}
	l.mu.Unlock()
}

// detachApp 在应用退出前解绑应用宿主
// 入参: app 原生应用宿主
func (l *windowInstance) detachApp(app *nativeApp) {
	l.mu.Lock()
	if l.app == app {
		l.app = nil
	}
	l.mu.Unlock()
	l.once.Do(func() { close(l.bound) })
}

// recordActivation 在窗口STA线程更新最近激活时间，关闭后忽略
// 入参: hwnd 窗口句柄
func (l *windowInstance) recordActivation(hwnd uintptr) {
	l.mu.Lock()
	matched := false
	if !l.closed {
		for w := range l.windows {
			if w.hwnd == hwnd {
				matched = true
				break
			}
		}
	}
	l.mu.Unlock()
	if !matched {
		return
	}
	now, _, _ := kernel32.NewProc("GetTickCount64").Call()
	user32.NewProc("SetPropW").Call(hwnd, uintptr(unsafe.Pointer(wide(instanceActiveProperty))), max(now, 1))
}

// attachWindow 登记同组窗口并结束启动等待，在STA线程执行
// 入参: window 原生窗口
// 返回: error 登记错误
func (l *windowInstance) attachWindow(window *nativeWindow) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	ok, _, err := user32.NewProc("SetPropW").Call(window.hwnd, uintptr(unsafe.Pointer(wide(l.property))), l.id)
	if ok == 0 {
		return err
	}
	l.windows[window] = true
	now, _, _ := kernel32.NewProc("GetTickCount64").Call()
	user32.NewProc("SetPropW").Call(window.hwnd, uintptr(unsafe.Pointer(wide(instanceActiveProperty))), max(now, 1))
	l.once.Do(func() { close(l.bound) })
	return nil
}

// detachWindow 在窗口销毁前由STA线程安全移除窗口属性并解绑窗口
// 入参: window 原生窗口
func (l *windowInstance) detachWindow(window *nativeWindow) {
	l.mu.Lock()
	matched := l.windows[window]
	if matched {
		delete(l.windows, window)
	}
	l.mu.Unlock()
	if matched {
		removeWindowProps(window.hwnd, l.property, l.id)
	}
}

// stop 移除全部窗口登记属性、结束启动等待并停止接收新连接
// 返回: error 停止错误
func (l *windowInstance) stop() error {
	l.mu.Lock()
	var app *nativeApp
	var windows []*nativeWindow
	if !l.closed {
		l.closed = true
		app = l.app
		l.app = nil
		for w := range l.windows {
			windows = append(windows, w)
		}
		l.windows = make(map[*nativeWindow]bool)
	}
	l.mu.Unlock()
	if app != nil && len(windows) > 0 {
		clearProps := func() {
			for _, w := range windows {
				if w.hwnd != 0 {
					removeWindowProps(w.hwnd, l.property, l.id)
				}
			}
		}
		tid, _, _ := kernel32.NewProc("GetCurrentThreadId").Call()
		if uint32(tid) == app.threadID {
			clearProps()
		} else {
			_ = app.invoke(func() error {
				clearProps()
				return nil
			})
		}
	}
	l.once.Do(func() { close(l.bound) })
	return l.instanceListener.stop()
}

// Close 移除窗口登记属性并关闭入口，释放尚未完成的启动等待
// 返回: error 关闭错误
func (l *windowInstance) Close() error {
	_ = l.stop()
	return l.instanceListener.Close()
}
