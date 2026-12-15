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
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// supportsWindowMaterial 查询当前平台是否提供指定窗口材质，实际效果由系统外观设置决定
// 入参: material 窗口材质
// 返回: bool 是否支持
func supportsWindowMaterial(material WindowMaterial) bool {
	return material == WindowSolid || (material == WindowMicaAlt || material == WindowAcrylic) && windows.RtlGetVersion().BuildNumber >= 22621
}

// systemDark 读取Windows个性化设置判断是否偏好深色应用外观
// 返回: bool 是否偏好深色外观
func systemDark() bool {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()
	value, _, err := key.GetIntegerValue("AppsUseLightTheme")
	return err == nil && value == 0
}

// setWindowMaterial 在宿主线程切换材质，失败时恢复当前窗口外观
// 入参: material 已校验的窗口材质
// 返回: error 系统材质或WebView错误
func (n *nativeWindow) setWindowMaterial(material WindowMaterial) error {
	return n.invoke(func() error {
		if n.options.WindowMaterial == material {
			return nil
		}
		previous := n.options.WindowMaterial
		n.options.WindowMaterial = material
		n.invalidateTitleBarCache()
		if err := n.applyWindowMaterial(); err != nil {
			n.options.WindowMaterial = previous
			n.invalidateTitleBarCache()
			return errors.Join(err, n.applyWindowMaterial())
		}
		n.publishTitleBarChange(false)
		return nil
	})
}

// applyWindowBackdrop 设置当前窗口的DWM背景材质
// 返回: error 系统材质设置错误
func (n *nativeWindow) applyWindowBackdrop() error {
	material := uint32(1)
	switch n.options.WindowMaterial {
	case WindowMicaAlt:
		material = 4
	case WindowAcrylic:
		material = 3
	}
	hr, _, _ := procDwmSetWindowAttribute.Call(n.hwnd, 38, uintptr(unsafe.Pointer(&material)), unsafe.Sizeof(material))
	return hresult(hr)
}

// applyWindowMaterial 同步窗口材质、系统配色及WebView底色
// 返回: error 系统或WebView设置错误
func (n *nativeWindow) applyWindowMaterial() error {
	if err := n.applyWindowBackdrop(); err != nil {
		return err
	}
	if err := n.extendWindowFrame(); err != nil {
		return err
	}
	if err := n.applyWindowBackground(); err != nil {
		return err
	}
	return n.applyTitleBarColors(n.currentTitleBarInfo().Active)
}

// windowsBackgroundColor 将已校验的CSS十六进制底色编码为COREWEBVIEW2_COLOR寄存器值
// 入参: raw CSS十六进制颜色，空值返回纯白
// 返回: uintptr WebView2背景色值
func windowsBackgroundColor(raw string) uintptr {
	if raw == "" {
		return 0xffffffff
	}
	c, ok := parseHexColor(raw)
	if !ok {
		return 0xffffffff
	}
	a := uint8(0xff)
	if c.a == 0 {
		a = 0
	}
	return uintptr(a) | uintptr(c.r)<<8 | uintptr(c.g)<<16 | uintptr(c.b)<<24
}

// initializeWindowMaterial 在非纯色模式下初始化窗口材质与透明底色，纯色模式按需预设WebView背景色
// 返回: error WebView接口或背景设置错误
func (n *nativeWindow) initializeWindowMaterial() error {
	if n.options.WindowMaterial == WindowSolid {
		if n.options.BackgroundColor != "" {
			return n.applyWindowBackground()
		}
		return nil
	}
	return n.applyWindowMaterial()
}

// applyWindowBackground 根据当前材质与预设底色设置WebView默认背景色
// 返回: error WebView接口或背景设置错误
func (n *nativeWindow) applyWindowBackground() error {
	iid := guid("{C979903E-D4CA-4228-92EB-47EE3FA96EAB}")
	var controller *comObject
	if err := hresult(com(n.controller, 0, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&controller)))); err != nil {
		return err
	}
	defer release(controller)
	color := uintptr(0)
	if n.options.WindowMaterial == WindowSolid {
		color = windowsBackgroundColor(n.options.BackgroundColor)
	}
	return hresult(com1(controller, 27, color))
}

// extendWindowFrame 将系统材质延伸到客户区，纯色模式恢复原有标题栏范围
// 返回: error 系统边框设置错误
func (n *nativeWindow) extendWindowFrame() error {
	return n.extendWindowFrameWith(n.titleBarOffset(), n.titleBarBorder())
}

// extendWindowFrameWith 使用已测算的偏移与顶边框厚度延伸系统窗口边框
// 入参: offset 最大化纵向偏移, border 顶边框厚度
// 返回: error 系统边框设置错误
func (n *nativeWindow) extendWindowFrameWith(offset, border int32) error {
	var margins [4]int32
	if n.options.WindowMaterial != WindowSolid {
		margins = [4]int32{-1, -1, -1, -1}
	} else if n.options.TitleBar == TitleBarContent {
		margins[2] = n.titleBarMetric(4) + border + offset
	}
	hr, _, _ := procDwmExtendFrameIntoClientArea.Call(n.hwnd, uintptr(unsafe.Pointer(&margins)))
	return hresult(hr)
}
