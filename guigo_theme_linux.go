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
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// XDG桌面门户深浅色查询总线参数与超时配置
const (
	linuxPortalBusName      = "org.freedesktop.portal.Desktop"
	linuxPortalObjectPath   = "/org/freedesktop/portal/desktop"
	linuxPortalSettings     = "org.freedesktop.portal.Settings"
	linuxPortalAppearanceNS = "org.freedesktop.appearance"
	linuxPortalColorScheme  = "color-scheme"
	linuxThemeCallTimeout   = 150 * time.Millisecond
	linuxThemeRetryInterval = 5 * time.Second
)

// 系统外观探测所需的GIO与GLib函数入口、加载状态与共享监听实例
var (
	linuxTheme      linuxThemeAPI
	linuxThemeOnce  sync.Once
	linuxThemeErr   error
	linuxThemeState linuxThemeMonitor
)

// linuxThemeAPI 保存通过门户读取及监听外观偏好的定长参数入口
type linuxThemeAPI struct {
	Address          func(int32, uintptr, **linuxError) *byte                                                                      `symbol:"g_dbus_address_get_for_bus_sync"`
	Connect          func(string, uint32, uintptr, uintptr, **linuxError) uintptr                                                  `symbol:"g_dbus_connection_new_for_address_sync"`
	ExitOnClose      func(uintptr, int32)                                                                                          `symbol:"g_dbus_connection_set_exit_on_close"`
	Closed           func(uintptr) int32                                                                                           `symbol:"g_dbus_connection_is_closed"`
	CloseAsync       func(uintptr, uintptr, uintptr, uintptr)                                                                      `symbol:"g_dbus_connection_close"`
	Call             func(uintptr, string, string, string, string, uintptr, uintptr, uint32, int32, uintptr, **linuxError) uintptr `symbol:"g_dbus_connection_call_sync"`
	Subscribe        func(uintptr, string, string, string, string, *byte, uint32, uintptr, uintptr, uintptr) uint32                `symbol:"g_dbus_connection_signal_subscribe"`
	Unsubscribe      func(uintptr, uint32)                                                                                         `symbol:"g_dbus_connection_signal_unsubscribe"`
	SignalConnect    func(uintptr, string, uintptr, uintptr, uintptr, uint32) uint64                                               `symbol:"g_signal_connect_data"`
	SignalDisconnect func(uintptr, uint64)                                                                                         `symbol:"g_signal_handler_disconnect"`
	CancelNew        func() uintptr                                                                                                `symbol:"g_cancellable_new"`
	Cancel           func(uintptr)                                                                                                 `symbol:"g_cancellable_cancel"`
	ObjectRef        func(uintptr) uintptr                                                                                         `symbol:"g_object_ref"`
	ObjectUnref      func(uintptr)                                                                                                 `symbol:"g_object_unref"`
	Free             func(unsafe.Pointer)                                                                                          `symbol:"g_free"`
	ErrorFree        func(*linuxError)                                                                                             `symbol:"g_error_free"`
	Parse            func(uintptr, string, uintptr, uintptr, **linuxError) uintptr                                                 `symbol:"g_variant_parse"`
	VariantUnref     func(uintptr)                                                                                                 `symbol:"g_variant_unref"`
	IsContainer      func(uintptr) int32                                                                                           `symbol:"g_variant_is_container"`
	Count            func(uintptr) uintptr                                                                                         `symbol:"g_variant_n_children"`
	Child            func(uintptr, uintptr) uintptr                                                                                `symbol:"g_variant_get_child_value"`
	Variant          func(uintptr) uintptr                                                                                         `symbol:"g_variant_get_variant"`
	TypeString       func(uintptr) *byte                                                                                           `symbol:"g_variant_get_type_string"`
	String           func(uintptr, uintptr) *byte                                                                                  `symbol:"g_variant_get_string"`
	Uint32           func(uintptr) uint32                                                                                          `symbol:"g_variant_get_uint32"`
}

// linuxThemeMonitor 维护懒初始化复用的会话总线连接、信号订阅及深浅色偏好缓存
type linuxThemeMonitor struct {
	mu             sync.Mutex
	conn           uintptr
	subscription   uint32
	closedHandler  uint64
	signalSeq      uint64
	cacheValid     bool
	cacheKnown     bool
	cacheDark      bool
	lastReadFailed time.Time
	signalCallback uintptr
	closedCallback uintptr
	callbacksOnce  sync.Once
}

// systemDark 检测Linux桌面环境是否偏好深色外观
// 返回: bool 是否偏好深色外观
func systemDark() bool {
	if theme := strings.ToLower(strings.TrimSpace(os.Getenv("GTK_THEME"))); theme != "" {
		if strings.Contains(theme, ":light") {
			return false
		}
		if strings.Contains(theme, "dark") {
			return true
		}
	}
	if dark, ok := linuxPortalDark(); ok {
		return dark
	}
	return linuxGTKSettingsDark()
}

// loadLinuxTheme 按需加载GIO与GLib符号供系统外观查询与动态监听使用
// 返回: error 动态库或符号加载错误
func loadLinuxTheme() error {
	linuxThemeOnce.Do(func() {
		var api linuxThemeAPI
		if err := bindLinuxSymbols([]string{"libgio-2.0.so.0", "libgobject-2.0.so.0", "libglib-2.0.so.0"}, purego.RTLD_NOW|purego.RTLD_LOCAL, &api); err != nil {
			linuxThemeErr = err
			return
		}
		linuxTheme = api
	})
	return linuxThemeErr
}

// linuxPortalAvailable 检测当前会话是否具备可用的D-Bus会话总线入口
// 返回: bool 是否可用
func linuxPortalAvailable() bool {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" {
		return true
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(runtimeDir, "bus"))
	return err == nil && !info.IsDir()
}

// parseLinuxColorScheme 将XDG门户color-scheme枚举值转换为深浅色偏好
// 入参: scheme 门户色彩偏好编号
// 返回: bool 是否深色, bool 是否明确指定
func parseLinuxColorScheme(scheme uint32) (bool, bool) {
	if scheme == 1 {
		return true, true
	}
	if scheme == 2 {
		return false, true
	}
	return false, false
}

// parseLinuxThemeVariant 解包最多四层变体并读取color-scheme无符号整数
// 入参: api 原生主题接口, value 已持有的变体句柄，调用后由此函数释放
// 返回: bool 是否深色, bool 是否明确指定, bool 是否解析成功
func parseLinuxThemeVariant(api *linuxThemeAPI, value uintptr) (bool, bool, bool) {
	if value == 0 {
		return false, false, false
	}
	cur := value
	for range 4 {
		if nativeString(api.TypeString(cur)) != "v" {
			break
		}
		next := api.Variant(cur)
		api.VariantUnref(cur)
		if next == 0 {
			return false, false, false
		}
		cur = next
	}
	defer api.VariantUnref(cur)
	if nativeString(api.TypeString(cur)) != "u" {
		return false, false, false
	}
	dark, known := parseLinuxColorScheme(api.Uint32(cur))
	return dark, known, true
}

// parseLinuxSettingChanged 解析SettingChanged信号参数，命中color-scheme时返回深浅色结果
// 入参: api 原生主题接口, params 信号参数元组
// 返回: bool 是否深色, bool 是否明确指定, bool 是否命中color-scheme
func parseLinuxSettingChanged(api *linuxThemeAPI, params uintptr) (bool, bool, bool) {
	if params == 0 || api.IsContainer(params) == 0 || api.Count(params) < 3 {
		return false, false, false
	}
	nsVar := api.Child(params, 0)
	if nsVar == 0 {
		return false, false, false
	}
	nsMatch := nativeString(api.TypeString(nsVar)) == "s" && nativeString(api.String(nsVar, 0)) == linuxPortalAppearanceNS
	api.VariantUnref(nsVar)
	if !nsMatch {
		return false, false, false
	}
	keyVar := api.Child(params, 1)
	if keyVar == 0 {
		return false, false, false
	}
	keyMatch := nativeString(api.TypeString(keyVar)) == "s" && nativeString(api.String(keyVar, 0)) == linuxPortalColorScheme
	api.VariantUnref(keyVar)
	if !keyMatch {
		return false, false, false
	}
	valVar := api.Child(params, 2)
	dark, known, ok := parseLinuxThemeVariant(api, valVar)
	return dark, known, ok
}

// linuxThemeSettingChanged 响应XDG门户外观变更信号并刷新缓存及活动应用
// 入参: connection 总线连接, sender 发送者, path 对象路径, iface 接口, signal 信号名, params 信号参数, data 用户数据
func linuxThemeSettingChanged(connection uintptr, sender, path, iface, signal *byte, params, data uintptr) {
	linuxThemeState.handleSignal(&linuxTheme, connection, params)
}

// linuxThemeConnClosed 在共享会话总线断开时清理连接与缓存，下次查询自动重连
// 入参: connection 总线连接, vanished 远端断开标志, failure 原生错误, data 用户数据
func linuxThemeConnClosed(connection uintptr, vanished int32, failure, data uintptr) {
	linuxThemeState.handleClosed(&linuxTheme, connection)
}

// linuxThemeCancellable 创建带超时自动取消的原生取消对象与清理闭包
// 入参: api 原生主题接口, timeout 超时时长
// 返回: uintptr 原生取消对象, func() 清理函数
func linuxThemeCancellable(api *linuxThemeAPI, timeout time.Duration) (uintptr, func()) {
	cancel := api.CancelNew()
	if cancel == 0 {
		return 0, func() {}
	}
	var mu sync.Mutex
	done := false
	timer := time.AfterFunc(timeout, func() {
		mu.Lock()
		if !done {
			api.Cancel(cancel)
		}
		mu.Unlock()
	})
	return cancel, func() {
		timer.Stop()
		mu.Lock()
		done = true
		mu.Unlock()
		api.ObjectUnref(cancel)
	}
}

// releaseDetached 在锁外注销信号监听并释放分离出的会话总线连接
// 入参: api 原生主题接口, conn 连接句柄, sub 信号订阅标识, closedHandler 断连信号标识
func releaseDetached(api *linuxThemeAPI, conn uintptr, sub uint32, closedHandler uint64) {
	if conn == 0 {
		return
	}
	if closedHandler != 0 {
		api.SignalDisconnect(conn, closedHandler)
	}
	if sub != 0 {
		api.Unsubscribe(conn, sub)
	}
	api.ObjectUnref(conn)
}

// linuxPortalDark 通过复用的XDG桌面门户连接查询并缓存系统色彩偏好
// 返回: bool 是否偏好深色外观, bool 是否获得明确结果
func linuxPortalDark() (bool, bool) {
	if !linuxPortalAvailable() {
		return false, false
	}
	if err := loadLinuxTheme(); err != nil {
		return false, false
	}
	return linuxThemeState.query(&linuxTheme, activeApp.Load() != nil)
}

// linuxGTKSettingsDark 读取用户GTK配置文件回退判断深色偏好
// 返回: bool 是否偏好深色外观
func linuxGTKSettingsDark() bool {
	configDir := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if configDir == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return false
		}
		configDir = dir
	}
	for _, sub := range []string{"gtk-4.0", "gtk-3.0"} {
		data, err := os.ReadFile(filepath.Join(configDir, sub, "settings.ini"))
		if err != nil {
			continue
		}
		inSettings := false
		hasPreferDark := false
		preferDark := false
		hasTheme := false
		themeDark := false
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
				continue
			}
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				inSettings = strings.EqualFold(strings.TrimSpace(line[1:len(line)-1]), "settings")
				continue
			}
			if !inSettings {
				continue
			}
			key, val, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			key = strings.ToLower(strings.TrimSpace(key))
			val = strings.ToLower(strings.TrimSpace(val))
			if key == "gtk-application-prefer-dark-theme" {
				hasPreferDark = true
				preferDark = val == "1" || val == "true"
			} else if key == "gtk-theme-name" && val != "" {
				hasTheme = true
				if strings.Contains(val, ":light") {
					themeDark = false
				} else {
					themeDark = strings.Contains(val, "dark")
				}
			}
		}
		if hasPreferDark {
			return preferDark
		}
		if hasTheme {
			return themeDark
		}
	}
	return false
}

// initCallbacks 延迟初始化进程复用的GDBus信号与断连回调入口
func (m *linuxThemeMonitor) initCallbacks() {
	m.callbacksOnce.Do(func() {
		m.signalCallback = purego.NewCallback(linuxThemeSettingChanged)
		m.closedCallback = purego.NewCallback(linuxThemeConnClosed)
	})
}

// detachLocked 取出连接与监听句柄并清空状态，由调用方在锁外释放原生资源
// 入参: expected 仅当匹配指定连接时清理，为0表示强制清理
// 返回: uintptr 连接句柄, uint32 信号订阅标识, uint64 断连信号标识
func (m *linuxThemeMonitor) detachLocked(expected uintptr) (uintptr, uint32, uint64) {
	if expected != 0 && m.conn != expected {
		return 0, 0, 0
	}
	conn, sub, closedHandler := m.conn, m.subscription, m.closedHandler
	m.conn, m.subscription, m.closedHandler = 0, 0, 0
	m.cacheValid, m.cacheKnown, m.cacheDark = false, false, false
	m.lastReadFailed = time.Time{}
	return conn, sub, closedHandler
}

// ensureConnection 懒初始化并复用会话总线连接，同时订阅SettingChanged信号
// 入参: api 原生主题接口
// 返回: uintptr 增加引用后的连接句柄, bool 是否可用
func (m *linuxThemeMonitor) ensureConnection(api *linuxThemeAPI) (uintptr, bool) {
	m.mu.Lock()
	var staleConn uintptr
	var staleSub uint32
	var staleClosed uint64
	if m.conn != 0 {
		if api.Closed(m.conn) == 0 {
			ref := api.ObjectRef(m.conn)
			m.mu.Unlock()
			return ref, true
		}
		staleConn, staleSub, staleClosed = m.detachLocked(m.conn)
	}
	m.mu.Unlock()
	releaseDetached(api, staleConn, staleSub, staleClosed)
	cancel, cleanup := linuxThemeCancellable(api, linuxThemeCallTimeout)
	if cancel == 0 {
		return 0, false
	}
	defer cleanup()
	var failure *linuxError
	address := api.Address(2, cancel, &failure)
	if address == nil {
		if failure != nil {
			api.ErrorFree(failure)
		}
		return 0, false
	}
	addr := nativeString(address)
	api.Free(unsafe.Pointer(address))
	conn := api.Connect(addr, 9, 0, cancel, &failure)
	if conn == 0 {
		if failure != nil {
			api.ErrorFree(failure)
		}
		return 0, false
	}
	api.ExitOnClose(conn, 0)
	m.initCallbacks()
	m.mu.Lock()
	if m.conn != 0 && api.Closed(m.conn) == 0 {
		ref := api.ObjectRef(m.conn)
		m.mu.Unlock()
		api.CloseAsync(conn, 0, 0, 0)
		api.ObjectUnref(conn)
		return ref, true
	}
	staleConn, staleSub, staleClosed = m.detachLocked(0)
	ns := append([]byte(linuxPortalAppearanceNS), 0)
	sub := api.Subscribe(conn, linuxPortalBusName, linuxPortalSettings, "SettingChanged", linuxPortalObjectPath, &ns[0], 0, m.signalCallback, 0, 0)
	runtime.KeepAlive(ns)
	closedHandler := api.SignalConnect(conn, "closed", m.closedCallback, 0, 0, 0)
	m.conn = conn
	m.subscription = sub
	m.closedHandler = closedHandler
	m.cacheValid = false
	ref := api.ObjectRef(conn)
	m.mu.Unlock()
	releaseDetached(api, staleConn, staleSub, staleClosed)
	return ref, true
}

// query 使用复用连接查询系统深浅色偏好，事件循环活跃时优先命中信号维护的缓存
// 入参: api 原生主题接口, loopActive 是否存在运行中的GLib主循环
// 返回: bool 是否深色, bool 是否明确指定
func (m *linuxThemeMonitor) query(api *linuxThemeAPI, loopActive bool) (bool, bool) {
	m.mu.Lock()
	if loopActive && m.conn != 0 && api.Closed(m.conn) == 0 {
		if m.cacheValid {
			dark, known := m.cacheDark, m.cacheKnown
			m.mu.Unlock()
			return dark, known
		}
		if !m.lastReadFailed.IsZero() && time.Since(m.lastReadFailed) < linuxThemeRetryInterval {
			m.mu.Unlock()
			return false, false
		}
	}
	m.mu.Unlock()
	conn, ok := m.ensureConnection(api)
	if !ok {
		return false, false
	}
	defer api.ObjectUnref(conn)
	m.mu.Lock()
	if loopActive && m.conn == conn && m.cacheValid {
		dark, known := m.cacheDark, m.cacheKnown
		m.mu.Unlock()
		return dark, known
	}
	seq := m.signalSeq
	m.mu.Unlock()
	cancel, cleanup := linuxThemeCancellable(api, linuxThemeCallTimeout)
	if cancel == 0 {
		return false, false
	}
	defer cleanup()
	var failure *linuxError
	params := api.Parse(0, `("org.freedesktop.appearance", "color-scheme")`, 0, 0, &failure)
	if params == 0 {
		if failure != nil {
			api.ErrorFree(failure)
		}
		return false, false
	}
	defer api.VariantUnref(params)
	reply := api.Call(conn, linuxPortalBusName, linuxPortalObjectPath, linuxPortalSettings, "Read", params, 0, 0, int32(linuxThemeCallTimeout/time.Millisecond), cancel, &failure)
	if reply == 0 {
		if failure != nil {
			api.ErrorFree(failure)
		}
		var staleConn uintptr
		var staleSub uint32
		var staleClosed uint64
		m.mu.Lock()
		if api.Closed(conn) != 0 {
			staleConn, staleSub, staleClosed = m.detachLocked(conn)
		} else if m.conn == conn {
			m.lastReadFailed = time.Now()
		}
		m.mu.Unlock()
		releaseDetached(api, staleConn, staleSub, staleClosed)
		return false, false
	}
	defer api.VariantUnref(reply)
	if api.Count(reply) == 0 {
		return false, false
	}
	dark, known, parsed := parseLinuxThemeVariant(api, api.Child(reply, 0))
	if !parsed {
		return false, false
	}
	m.mu.Lock()
	if m.conn == conn {
		if m.signalSeq == seq {
			m.cacheValid = true
			m.cacheKnown = known
			m.cacheDark = dark
			m.lastReadFailed = time.Time{}
		} else if m.cacheValid {
			dark, known = m.cacheDark, m.cacheKnown
		}
	}
	m.mu.Unlock()
	return dark, known
}

// handleSignal 处理SettingChanged信号更新缓存，并通知活动应用同步深浅色外观
// 入参: api 原生主题接口, conn 触发信号的总线连接, params 信号参数
func (m *linuxThemeMonitor) handleSignal(api *linuxThemeAPI, conn, params uintptr) {
	dark, known, matched := parseLinuxSettingChanged(api, params)
	if !matched {
		return
	}
	m.mu.Lock()
	if m.conn == conn {
		m.signalSeq++
		m.cacheValid = true
		m.cacheKnown = known
		m.cacheDark = dark
		m.lastReadFailed = time.Time{}
	}
	m.mu.Unlock()
	if a := activeApp.Load(); a != nil {
		a.handleSystemThemeChanged()
	}
}

// handleClosed 清理已断开的共享会话总线连接和缓存
// 入参: api 原生主题接口, conn 已断开连接句柄
func (m *linuxThemeMonitor) handleClosed(api *linuxThemeAPI, conn uintptr) {
	m.mu.Lock()
	staleConn, staleSub, staleClosed := m.detachLocked(conn)
	m.mu.Unlock()
	releaseDetached(api, staleConn, staleSub, staleClosed)
}
