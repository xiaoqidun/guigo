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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Linux三层按需动态库入口、加载状态与默认浏览器启动入口
var (
	glib               glibAPI
	gtk                gtkAPI
	webkit             webkitAPI
	linuxLoadMu        sync.Mutex
	glibLoaded         bool
	gtkLoaded          bool
	webkitLoaded       bool
	webkitLoadedPath   string
	linuxOpenOnce      sync.Once
	linuxOpenErr       error
	linuxLaunchURI     func(string, uintptr, **linuxError) int32
	linuxOpenErrorFree func(*linuxError)
)

// linuxError 对应GLib错误结构的原生布局
type linuxError struct {
	Domain  uint32
	Code    int32
	Message *byte
}

// linuxList 对应GLib单向链表的原生布局
type linuxList struct {
	Data uintptr
	Next *linuxList
}

// nativeValue 对应GObject属性值的原生布局
type nativeValue struct {
	Type uintptr
	Data [2]uintptr
}

// linuxRectangle 对应GTK分配区域的原生布局
type linuxRectangle struct {
	X, Y, Width, Height int32
}

// linuxRGBA 对应GdkRGBA颜色结构的原生布局
type linuxRGBA struct {
	Red, Green, Blue, Alpha float32
}

// linuxSigAction 对应Linux内核rt_sigaction系统调用的处理器布局
type linuxSigAction struct {
	handler  uintptr
	flags    uintptr
	restorer uintptr
	mask     uint64
}

// glibAPI 保存事件循环、对象模型及GIO基础入口，不依赖GTK或WebKitGTK
type glibAPI struct {
	SignalDisconnect     func(uintptr, uint64)                                               `symbol:"g_signal_handler_disconnect"`
	Prgname              func(*byte)                                                         `symbol:"g_set_prgname"`
	GetPrgname           func() *byte                                                        `symbol:"g_get_prgname"`
	ValueInit            func(*nativeValue, uintptr) *nativeValue                            `symbol:"g_value_init"`
	ValueBool            func(*nativeValue, int32)                                           `symbol:"g_value_set_boolean" optional:"true"`
	ValueObject          func(*nativeValue, uintptr)                                         `symbol:"g_value_set_object"`
	ValueBoxed           func(uintptr) uintptr                                               `symbol:"g_value_get_boxed"`
	ValueUnset           func(*nativeValue)                                                  `symbol:"g_value_unset"`
	SetProperty          func(uintptr, string, *nativeValue)                                 `symbol:"g_object_set_property" optional:"true"`
	Idle                 func(int32, uintptr, uintptr, uintptr) uint32                       `symbol:"g_idle_add_full"`
	IOErrorQuark         func() uint32                                                       `symbol:"g_io_error_quark"`
	UnixInput            func(int32, int32) uintptr                                          `symbol:"g_unix_input_stream_new"`
	Connect              func(uintptr, string, uintptr, uintptr, uintptr, uint32) uint64     `symbol:"g_signal_connect_data"`
	Ref                  func(uintptr) uintptr                                               `symbol:"g_object_ref"`
	Sink                 func(uintptr) uintptr                                               `symbol:"g_object_ref_sink"`
	Unref                func(uintptr)                                                       `symbol:"g_object_unref"`
	ObjectNew            func(uintptr, uint32, **byte, *nativeValue) uintptr                 `symbol:"g_object_new_with_properties"`
	Free                 func(unsafe.Pointer)                                                `symbol:"g_free"`
	ErrorFree            func(*linuxError)                                                   `symbol:"g_error_free"`
	BytesNew             func(unsafe.Pointer, uintptr) uintptr                               `symbol:"g_bytes_new"`
	BytesNewWithFreeFunc func(unsafe.Pointer, uintptr, uintptr, uintptr) uintptr             `symbol:"g_bytes_new_with_free_func" optional:"true"`
	BytesUnref           func(uintptr)                                                       `symbol:"g_bytes_unref"`
	LoopNew              func(uintptr, int32) uintptr                                        `symbol:"g_main_loop_new"`
	LoopRun              func(uintptr)                                                       `symbol:"g_main_loop_run"`
	LoopQuit             func(uintptr)                                                       `symbol:"g_main_loop_quit"`
	LoopUnref            func(uintptr)                                                       `symbol:"g_main_loop_unref"`
	ContextIteration     func(uintptr, int32) int32                                          `symbol:"g_main_context_iteration"`
	Timeout              func(int32, uint32, uintptr, uintptr, uintptr) uint32               `symbol:"g_timeout_add_full"`
	SourceRemove         func(uint32) int32                                                  `symbol:"g_source_remove"`
	InputRead            func(uintptr, unsafe.Pointer, uintptr, uintptr, **linuxError) int64 `symbol:"g_input_stream_read"`
	MemoryInput          func() uintptr                                                      `symbol:"g_memory_input_stream_new"`
	MemoryInputFromBytes func(uintptr) uintptr                                               `symbol:"g_memory_input_stream_new_from_bytes"`
	MemoryInputAddBytes  func(uintptr, uintptr)                                              `symbol:"g_memory_input_stream_add_bytes" optional:"true"`
	FileNew              func(string) uintptr                                                `symbol:"g_file_new_for_path"`
	FileRead             func(uintptr, uintptr, **linuxError) uintptr                        `symbol:"g_file_read" optional:"true"`
	FilePath             func(uintptr) *byte                                                 `symbol:"g_file_get_path"`
	ObjectSetDataFull    func(uintptr, string, uintptr, uintptr)                             `symbol:"g_object_set_data_full" optional:"true"`
	CancelNew            func() uintptr                                                      `symbol:"g_cancellable_new"`
	Cancel               func(uintptr)                                                       `symbol:"g_cancellable_cancel"`
	ListNew              func(uintptr) uintptr                                               `symbol:"g_list_store_new"`
	ListAppend           func(uintptr, uintptr)                                              `symbol:"g_list_store_append"`
	ListCount            func(uintptr) uint32                                                `symbol:"g_list_model_get_n_items"`
	ListItem             func(uintptr, uint32) uintptr                                       `symbol:"g_list_model_get_item"`
	ListFree             func(*linuxList)                                                    `symbol:"g_slist_free"`
}

// gtkAPI 保存GTK4原生对话框、窗口装饰及打印设置入口，按需加载且不依赖WebKitGTK
type gtkAPI struct {
	PrintSettingsNew    func() uintptr                                              `symbol:"gtk_print_settings_new"`
	PrintSet            func(uintptr, string, string)                               `symbol:"gtk_print_settings_set"`
	PrintRanges         func(uintptr, unsafe.Pointer, int32)                        `symbol:"gtk_print_settings_set_page_ranges"`
	PageSetupNew        func() uintptr                                              `symbol:"gtk_page_setup_new"`
	PaperStandard       func(string) uintptr                                        `symbol:"gtk_paper_size_new"`
	PaperNew            func(string, string, float64, float64, int32) uintptr       `symbol:"gtk_paper_size_new_custom"`
	PaperFree           func(uintptr)                                               `symbol:"gtk_paper_size_free"`
	PagePaper           func(uintptr, uintptr)                                      `symbol:"gtk_page_setup_set_paper_size"`
	PageOrientation     func(uintptr, int32)                                        `symbol:"gtk_page_setup_set_orientation"`
	PageTop             func(uintptr, float64, int32)                               `symbol:"gtk_page_setup_set_top_margin"`
	PageBottom          func(uintptr, float64, int32)                               `symbol:"gtk_page_setup_set_bottom_margin"`
	PageLeft            func(uintptr, float64, int32)                               `symbol:"gtk_page_setup_set_left_margin"`
	PageRight           func(uintptr, float64, int32)                               `symbol:"gtk_page_setup_set_right_margin"`
	ScaleFactor         func(uintptr) int32                                         `symbol:"gtk_widget_get_scale_factor"`
	DialogErrorQuark    func() uint32                                               `symbol:"gtk_dialog_error_quark"`
	Init                func() int32                                                `symbol:"gtk_init_check"`
	Major               func() uint32                                               `symbol:"gtk_get_major_version"`
	Minor               func() uint32                                               `symbol:"gtk_get_minor_version"`
	WindowNew           func() uintptr                                              `symbol:"gtk_window_new"`
	Title               func(uintptr, string)                                       `symbol:"gtk_window_set_title"`
	Size                func(uintptr, int32, int32)                                 `symbol:"gtk_window_set_default_size"`
	Minimum             func(uintptr, int32, int32)                                 `symbol:"gtk_widget_set_size_request"`
	Resizable           func(uintptr, int32)                                        `symbol:"gtk_window_set_resizable"`
	Child               func(uintptr, uintptr)                                      `symbol:"gtk_window_set_child"`
	Titlebar            func(uintptr, uintptr)                                      `symbol:"gtk_window_set_titlebar"`
	BoxNew              func(int32, int32) uintptr                                  `symbol:"gtk_box_new"`
	Visible             func(uintptr, int32)                                        `symbol:"gtk_widget_set_visible"`
	OverlayNew          func() uintptr                                              `symbol:"gtk_overlay_new"`
	OverlayChild        func(uintptr, uintptr)                                      `symbol:"gtk_overlay_set_child"`
	OverlayAdd          func(uintptr, uintptr)                                      `symbol:"gtk_overlay_add_overlay"`
	OverlayRemove       func(uintptr, uintptr)                                      `symbol:"gtk_overlay_remove_overlay"`
	WindowControls      func(int32) uintptr                                         `symbol:"gtk_window_controls_new"`
	ControlsEmpty       func(uintptr) int32                                         `symbol:"gtk_window_controls_get_empty"`
	CSSProviderNew      func() uintptr                                              `symbol:"gtk_css_provider_new"`
	CSSLoad             func(uintptr, string, int64)                                `symbol:"gtk_css_provider_load_from_data"`
	CSSAdd              func(uintptr, uintptr, uint32)                              `symbol:"gtk_style_context_add_provider_for_display"`
	CSSRemove           func(uintptr, uintptr)                                      `symbol:"gtk_style_context_remove_provider_for_display"`
	CSSClass            func(uintptr, string)                                       `symbol:"gtk_widget_add_css_class"`
	CSSRemoveClass      func(uintptr, string)                                       `symbol:"gtk_widget_remove_css_class" optional:"true"`
	SettingsDefault     func() uintptr                                              `symbol:"gtk_settings_get_default" optional:"true"`
	WindowHandle        func() uintptr                                              `symbol:"gtk_window_handle_new"`
	QueueAllocate       func(uintptr)                                               `symbol:"gtk_widget_queue_allocate"`
	WidgetWidth         func(uintptr) int32                                         `symbol:"gtk_widget_get_width"`
	WidgetHeight        func(uintptr) int32                                         `symbol:"gtk_widget_get_height"`
	Measure             func(uintptr, int32, int32, *int32, *int32, *int32, *int32) `symbol:"gtk_widget_measure"`
	IsActive            func(uintptr) int32                                         `symbol:"gtk_window_is_active"`
	IsMaximized         func(uintptr) int32                                         `symbol:"gtk_window_is_maximized"`
	Present             func(uintptr)                                               `symbol:"gtk_window_present"`
	Unminimize          func(uintptr)                                               `symbol:"gtk_window_unminimize"`
	Maximize            func(uintptr)                                               `symbol:"gtk_window_maximize"`
	Destroy             func(uintptr)                                               `symbol:"gtk_window_destroy"`
	IconName            func(uintptr, string)                                       `symbol:"gtk_window_set_icon_name"`
	Display             func(uintptr) uintptr                                       `symbol:"gtk_widget_get_display"`
	IconTheme           func(uintptr) uintptr                                       `symbol:"gtk_icon_theme_get_for_display"`
	IconPath            func(uintptr, string)                                       `symbol:"gtk_icon_theme_add_search_path"`
	DialogNew           func() uintptr                                              `symbol:"gtk_file_dialog_new"`
	DialogTitle         func(uintptr, string)                                       `symbol:"gtk_file_dialog_set_title"`
	DialogModal         func(uintptr, int32)                                        `symbol:"gtk_file_dialog_set_modal"`
	DialogFolder        func(uintptr, uintptr)                                      `symbol:"gtk_file_dialog_set_initial_folder"`
	DialogFile          func(uintptr, uintptr)                                      `symbol:"gtk_file_dialog_set_initial_file"`
	DialogName          func(uintptr, string)                                       `symbol:"gtk_file_dialog_set_initial_name"`
	DialogFilters       func(uintptr, uintptr)                                      `symbol:"gtk_file_dialog_set_filters"`
	DialogDefaultFilter func(uintptr, uintptr)                                      `symbol:"gtk_file_dialog_set_default_filter"`
	DialogOpen          func(uintptr, uintptr, uintptr, uintptr, uintptr)           `symbol:"gtk_file_dialog_open"`
	DialogSave          func(uintptr, uintptr, uintptr, uintptr, uintptr)           `symbol:"gtk_file_dialog_save"`
	DialogDirectory     func(uintptr, uintptr, uintptr, uintptr, uintptr)           `symbol:"gtk_file_dialog_select_folder"`
	DialogMultiple      func(uintptr, uintptr, uintptr, uintptr, uintptr)           `symbol:"gtk_file_dialog_open_multiple"`
	OpenFinish          func(uintptr, uintptr, **linuxError) uintptr                `symbol:"gtk_file_dialog_open_finish"`
	SaveFinish          func(uintptr, uintptr, **linuxError) uintptr                `symbol:"gtk_file_dialog_save_finish"`
	DirectoryFinish     func(uintptr, uintptr, **linuxError) uintptr                `symbol:"gtk_file_dialog_select_folder_finish"`
	MultipleFinish      func(uintptr, uintptr, **linuxError) uintptr                `symbol:"gtk_file_dialog_open_multiple_finish"`
	FilterType          func() uintptr                                              `symbol:"gtk_file_filter_get_type"`
	FilterNew           func() uintptr                                              `symbol:"gtk_file_filter_new"`
	FilterName          func(uintptr, string)                                       `symbol:"gtk_file_filter_set_name"`
	FilterPattern       func(uintptr, string)                                       `symbol:"gtk_file_filter_add_pattern"`
	FilterSuffix        func(uintptr, string)                                       `symbol:"gtk_file_filter_add_suffix"`
	DropNew             func(uintptr, uint32) uintptr                               `symbol:"gtk_drop_target_new"`
	DropType            func() uintptr                                              `symbol:"gdk_file_list_get_type"`
	DropFiles           func(uintptr) *linuxList                                    `symbol:"gdk_file_list_get_files"`
	ControllerPhase     func(uintptr, int32)                                        `symbol:"gtk_event_controller_set_propagation_phase"`
	AddController       func(uintptr, uintptr)                                      `symbol:"gtk_widget_add_controller"`
}

// webkitAPI 保存WebKitGTK6渲染、脚本桥接、资源协议及打印入口，仅在创建窗口时加载
type webkitAPI struct {
	PrintNew           func(uintptr) uintptr                                                     `symbol:"webkit_print_operation_new"`
	PrintDialog        func(uintptr, uintptr) int32                                              `symbol:"webkit_print_operation_run_dialog"`
	PrintRun           func(uintptr)                                                             `symbol:"webkit_print_operation_print"`
	PrintCancel        func(uintptr)                                                             `symbol:"webkit_print_operation_cancel" optional:"true"`
	PrintSettings      func(uintptr, uintptr)                                                    `symbol:"webkit_print_operation_set_print_settings"`
	PrintPageSetup     func(uintptr, uintptr)                                                    `symbol:"webkit_print_operation_set_page_setup"`
	RequestView        func(uintptr) uintptr                                                     `symbol:"webkit_uri_scheme_request_get_web_view"`
	NetworkErrorQuark  func() uint32                                                             `symbol:"webkit_network_error_quark"`
	PolicyErrorQuark   func() uint32                                                             `symbol:"webkit_policy_error_quark"`
	PrintErrorQuark    func() uint32                                                             `symbol:"webkit_print_error_quark"`
	ContextNew         func() uintptr                                                            `symbol:"webkit_web_context_new"`
	SetCacheModel      func(uintptr, int32)                                                      `symbol:"webkit_web_context_set_cache_model" optional:"true"`
	SessionNew         func(string, string) uintptr                                              `symbol:"webkit_network_session_new"`
	ProxyNew           func(string, uintptr) uintptr                                             `symbol:"webkit_network_proxy_settings_new"`
	ProxyFree          func(uintptr)                                                             `symbol:"webkit_network_proxy_settings_free"`
	SessionProxy       func(uintptr, int32, uintptr)                                             `symbol:"webkit_network_session_set_proxy_settings"`
	ViewType           func() uintptr                                                            `symbol:"webkit_web_view_get_type"`
	ManagerNew         func() uintptr                                                            `symbol:"webkit_user_content_manager_new"`
	RegisterMessage    func(uintptr, string, uintptr) int32                                      `symbol:"webkit_user_content_manager_register_script_message_handler"`
	ScriptNew          func(string, int32, int32, uintptr, uintptr) uintptr                      `symbol:"webkit_user_script_new"`
	AddScript          func(uintptr, uintptr)                                                    `symbol:"webkit_user_content_manager_add_script"`
	ScriptUnref        func(uintptr)                                                             `symbol:"webkit_user_script_unref"`
	FilterStoreNew     func(string) uintptr                                                      `symbol:"webkit_user_content_filter_store_new"`
	FilterLoad         func(uintptr, string, uintptr, uintptr, uintptr)                          `symbol:"webkit_user_content_filter_store_load" optional:"true"`
	FilterLoadFinish   func(uintptr, uintptr, **linuxError) uintptr                              `symbol:"webkit_user_content_filter_store_load_finish" optional:"true"`
	FilterSave         func(uintptr, string, uintptr, uintptr, uintptr, uintptr)                 `symbol:"webkit_user_content_filter_store_save"`
	FilterSaveFinish   func(uintptr, uintptr, **linuxError) uintptr                              `symbol:"webkit_user_content_filter_store_save_finish"`
	FilterUnref        func(uintptr)                                                             `symbol:"webkit_user_content_filter_unref"`
	AddFilter          func(uintptr, uintptr)                                                    `symbol:"webkit_user_content_manager_add_filter"`
	Security           func(uintptr) uintptr                                                     `symbol:"webkit_web_context_get_security_manager"`
	SecureScheme       func(uintptr, string)                                                     `symbol:"webkit_security_manager_register_uri_scheme_as_secure"`
	CorsScheme         func(uintptr, string)                                                     `symbol:"webkit_security_manager_register_uri_scheme_as_cors_enabled"`
	RegisterScheme     func(uintptr, string, uintptr, uintptr, uintptr)                          `symbol:"webkit_web_context_register_uri_scheme"`
	Load               func(uintptr, string)                                                     `symbol:"webkit_web_view_load_uri"`
	URI                func(uintptr) string                                                      `symbol:"webkit_web_view_get_uri"`
	Evaluate           func(uintptr, string, int64, uintptr, uintptr, uintptr, uintptr, uintptr) `symbol:"webkit_web_view_evaluate_javascript"`
	TryClose           func(uintptr)                                                             `symbol:"webkit_web_view_try_close"`
	Responsive         func(uintptr) int32                                                       `symbol:"webkit_web_view_get_is_web_process_responsive"`
	JSText             func(uintptr) *byte                                                       `symbol:"jsc_value_to_string"`
	RequestURI         func(uintptr) string                                                      `symbol:"webkit_uri_scheme_request_get_uri"`
	RequestMethod      func(uintptr) string                                                      `symbol:"webkit_uri_scheme_request_get_http_method"`
	RequestHeaders     func(uintptr) uintptr                                                     `symbol:"webkit_uri_scheme_request_get_http_headers"`
	RequestBody        func(uintptr) uintptr                                                     `symbol:"webkit_uri_scheme_request_get_http_body"`
	ResponseNew        func(uintptr, int64) uintptr                                              `symbol:"webkit_uri_scheme_response_new"`
	ResponseStatus     func(uintptr, uint32, string)                                             `symbol:"webkit_uri_scheme_response_set_status"`
	ResponseType       func(uintptr, string)                                                     `symbol:"webkit_uri_scheme_response_set_content_type"`
	ResponseHeaders    func(uintptr, uintptr)                                                    `symbol:"webkit_uri_scheme_response_set_http_headers"`
	FinishResponse     func(uintptr, uintptr)                                                    `symbol:"webkit_uri_scheme_request_finish_with_response"`
	HeadersNew         func(int32) uintptr                                                       `symbol:"soup_message_headers_new"`
	HeadersAppend      func(uintptr, string, string)                                             `symbol:"soup_message_headers_append"`
	HeadersEach        func(uintptr, uintptr, uintptr)                                           `symbol:"soup_message_headers_foreach"`
	HeadersGetOne      func(uintptr, string) *byte                                               `symbol:"soup_message_headers_get_one" optional:"true"`
	NavigationAction   func(uintptr) uintptr                                                     `symbol:"webkit_navigation_policy_decision_get_navigation_action"`
	ActionRequest      func(uintptr) uintptr                                                     `symbol:"webkit_navigation_action_get_request"`
	ActionFrameName    func(uintptr) *byte                                                       `symbol:"webkit_navigation_action_get_frame_name"`
	NavigationURI      func(uintptr) string                                                      `symbol:"webkit_uri_request_get_uri"`
	PolicyIgnore       func(uintptr)                                                             `symbol:"webkit_policy_decision_ignore"`
	ViewSettings       func(uintptr) uintptr                                                     `symbol:"webkit_web_view_get_settings"`
	SetBackgroundColor func(uintptr, *linuxRGBA)                                                 `symbol:"webkit_web_view_set_background_color" optional:"true"`
	SetDevTools        func(uintptr, int32)                                                      `symbol:"webkit_settings_set_enable_developer_extras"`
	SetSwipeNav        func(uintptr, int32)                                                      `symbol:"webkit_settings_set_enable_back_forward_navigation_gestures" optional:"true"`
	SetHardwareAccel   func(uintptr, int32)                                                      `symbol:"webkit_settings_set_hardware_acceleration_policy" optional:"true"`
	MenuCount          func(uintptr) uint32                                                      `symbol:"webkit_context_menu_get_n_items"`
	MenuItemAt         func(uintptr, uint32) uintptr                                             `symbol:"webkit_context_menu_get_item_at_position"`
	MenuRemove         func(uintptr, uintptr)                                                    `symbol:"webkit_context_menu_remove"`
	MenuItemAction     func(uintptr) int32                                                       `symbol:"webkit_context_menu_item_get_stock_action"`
	MenuItemSeparator  func(uintptr) int32                                                       `symbol:"webkit_context_menu_item_is_separator"`
	HitEditable        func(uintptr) int32                                                       `symbol:"webkit_hit_test_result_context_is_editable"`
	HitSelection       func(uintptr) int32                                                       `symbol:"webkit_hit_test_result_context_is_selection"`
}

// linuxBool 将Go布尔值转换为GLib的gboolean整数
// 入参: value 布尔值
// 返回: int32 原生布尔整数
func linuxBool(value bool) int32 {
	if value {
		return 1
	}
	return 0
}

// bindLinuxSymbols 加载指定动态库集合并按结构体标签绑定全部符号，任一失败自动卸载
// 入参: names 动态库名列表, flags dlopen标志, target 结构体指针
// 返回: error 加载或缺失符号错误
func bindLinuxSymbols(names []string, flags int, target any) error {
	var handles []uintptr
	complete := false
	defer func() {
		if !complete {
			for i := len(handles) - 1; i >= 0; i-- {
				_ = purego.Dlclose(handles[i])
			}
		}
	}()
	for _, name := range names {
		handle, err := purego.Dlopen(name, flags)
		if err != nil {
			return fmt.Errorf("%w: load %s: %w", ErrRuntimeUnavailable, name, err)
		}
		handles = append(handles, handle)
	}
	value := reflect.ValueOf(target).Elem()
	for i := 0; i < value.NumField(); i++ {
		field := value.Type().Field(i)
		symbol := field.Tag.Get("symbol")
		var address uintptr
		for _, handle := range handles {
			address, _ = purego.Dlsym(handle, symbol)
			if address != 0 {
				break
			}
		}
		if address == 0 {
			if field.Tag.Get("optional") == "true" {
				continue
			}
			return fmt.Errorf("%w: missing %s", ErrRuntimeUnavailable, symbol)
		}
		purego.RegisterFunc(value.Field(i).Addr().Interface(), address)
	}
	complete = true
	return nil
}

// loadLinuxOpenURL 仅按需加载GIO和GLib启动默认浏览器，不触发GTK或WebKitGTK加载
// 返回: error 动态库或符号加载错误
func loadLinuxOpenURL() error {
	linuxOpenOnce.Do(func() {
		gioHandle, err := purego.Dlopen("libgio-2.0.so.0", purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			linuxOpenErr = fmt.Errorf("%w: load libgio-2.0.so.0: %w", ErrRuntimeUnavailable, err)
			return
		}
		glibHandle, err := purego.Dlopen("libglib-2.0.so.0", purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			_ = purego.Dlclose(gioHandle)
			linuxOpenErr = fmt.Errorf("%w: load libglib-2.0.so.0: %w", ErrRuntimeUnavailable, err)
			return
		}
		launchAddr, err := purego.Dlsym(gioHandle, "g_app_info_launch_default_for_uri")
		if err != nil {
			_ = purego.Dlclose(glibHandle)
			_ = purego.Dlclose(gioHandle)
			linuxOpenErr = fmt.Errorf("%w: missing g_app_info_launch_default_for_uri: %w", ErrRuntimeUnavailable, err)
			return
		}
		freeAddr, err := purego.Dlsym(glibHandle, "g_error_free")
		if err != nil {
			_ = purego.Dlclose(glibHandle)
			_ = purego.Dlclose(gioHandle)
			linuxOpenErr = fmt.Errorf("%w: missing g_error_free: %w", ErrRuntimeUnavailable, err)
			return
		}
		purego.RegisterFunc(&linuxLaunchURI, launchAddr)
		purego.RegisterFunc(&linuxOpenErrorFree, freeAddr)
	})
	return linuxOpenErr
}

// linuxOpenURL 按需通过GIO启动系统默认浏览器，不影响后续应用配置
// 入参: raw 外部地址
// 返回: error 启动错误
func linuxOpenURL(raw string) error {
	if err := loadLinuxOpenURL(); err != nil {
		return err
	}
	var nativeErr *linuxError
	if linuxLaunchURI(raw, 0, &nativeErr) == 0 {
		if nativeErr != nil {
			msg := nativeString(nativeErr.Message)
			linuxOpenErrorFree(nativeErr)
			if msg != "" {
				return errors.New(msg)
			}
		}
		return errors.New("could not launch default URI handler")
	}
	return nil
}

// loadGLib 按需加载GLib/GIO/GObject基础层，供事件循环与DBus托盘使用
// 返回: error 动态库加载错误
func loadGLib() error {
	linuxLoadMu.Lock()
	defer linuxLoadMu.Unlock()
	if glibLoaded {
		return nil
	}
	var api glibAPI
	if err := bindLinuxSymbols([]string{"libgobject-2.0.so.0", "libgio-2.0.so.0", "libglib-2.0.so.0"}, purego.RTLD_NOW|purego.RTLD_GLOBAL, &api); err != nil {
		return err
	}
	glib = api
	glibLoaded = true
	return nil
}

// loadGTK 按需加载GTK4组件层并校验版本，仅在文件对话框或窗口创建时触发
// 返回: error 动态库或版本错误
func loadGTK() error {
	if err := loadGLib(); err != nil {
		return err
	}
	linuxLoadMu.Lock()
	defer linuxLoadMu.Unlock()
	if gtkLoaded {
		return nil
	}
	var api gtkAPI
	if err := bindLinuxSymbols([]string{"libgtk-4.so.1"}, purego.RTLD_NOW|purego.RTLD_GLOBAL, &api); err != nil {
		return err
	}
	if api.Major() != 4 || api.Minor() < 10 {
		return fmt.Errorf("%w: GTK >= 4.10 required", ErrRuntimeUnavailable)
	}
	gtk = api
	gtkLoaded = true
	return nil
}

// resetWebKitGCSignal 在未显式指定JSC_SIGNAL_FOR_GC且SIGUSR1非默认处理时重置为SIG_DFL避免WebKitGTK覆盖告警
// 返回: linuxSigAction 原信号处理器, bool 是否已重置
func resetWebKitGCSignal() (linuxSigAction, bool) {
	if os.Getenv("JSC_SIGNAL_FOR_GC") != "" {
		return linuxSigAction{}, false
	}
	var prev linuxSigAction
	_, _, errno := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(syscall.SIGUSR1), 0, uintptr(unsafe.Pointer(&prev)), 8, 0, 0)
	if errno != 0 || prev.handler == 0 {
		return prev, false
	}
	var dfl linuxSigAction
	_, _, errno = syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(syscall.SIGUSR1), uintptr(unsafe.Pointer(&dfl)), uintptr(unsafe.Pointer(&prev)), 8, 0, 0)
	return prev, errno == 0
}

// restoreWebKitGCSignal 在WebKitGTK加载失败时恢复原SIGUSR1信号处理器
// 入参: prev 原信号处理器
func restoreWebKitGCSignal(prev linuxSigAction) {
	_, _, _ = syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(syscall.SIGUSR1), uintptr(unsafe.Pointer(&prev)), 0, 8, 0, 0)
}

// loadWebKit 按需加载WebKitGTK6渲染层，仅在创建WebView窗口时触发
// 入参: path 显式指定的WebKitGTK动态库路径
// 返回: error 动态库或路径冲突错误
func loadWebKit(path string) error {
	if err := loadGTK(); err != nil {
		return err
	}
	if strings.Contains(path, "/") {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
	}
	linuxLoadMu.Lock()
	defer linuxLoadMu.Unlock()
	if webkitLoaded {
		if path != webkitLoadedPath {
			return fmt.Errorf("%w: native runtime already loaded from a different path", ErrRuntimeUnavailable)
		}
		return nil
	}
	prevSig, sigReset := resetWebKitGCSignal()
	library := path
	if library == "" {
		library = "libwebkitgtk-6.0.so.4"
	}
	var api webkitAPI
	if err := bindLinuxSymbols([]string{library, "libsoup-3.0.so.0", "libjavascriptcoregtk-6.0.so.1"}, purego.RTLD_NOW|purego.RTLD_GLOBAL, &api); err != nil {
		if sigReset {
			restoreWebKitGCSignal(prevSig)
		}
		return err
	}
	webkit = api
	webkitLoadedPath, webkitLoaded = path, true
	return nil
}

// nativeString 一次扫描长度后复制原生零结尾字符串
// 入参: p 原生字符指针
// 返回: string 字符串副本
func nativeString(p *byte) string {
	if p == nil {
		return ""
	}
	var length uintptr
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), length)) != 0 {
		length++
	}
	if length == 0 {
		return ""
	}
	return string(unsafe.Slice(p, length))
}

// nativeError 复制并释放GError
// 入参: p 原生错误指针
// 返回: error 错误副本
func nativeError(p *linuxError) error {
	if p == nil {
		return nil
	}
	defer glib.ErrorFree(p)
	return fmt.Errorf("%s", nativeString(p.Message))
}
