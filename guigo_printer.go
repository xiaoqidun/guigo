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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

// pwgPaperNames 保存常见IPP/PWG纸张基础名到人类可读名称的映射
var pwgPaperNames = map[string]string{
	"iso_a0":         "A0",
	"iso_a1":         "A1",
	"iso_a2":         "A2",
	"iso_a3":         "A3",
	"iso_a4":         "A4",
	"iso_a5":         "A5",
	"iso_a6":         "A6",
	"iso_a7":         "A7",
	"iso_a8":         "A8",
	"iso_a9":         "A9",
	"iso_a10":        "A10",
	"iso_ra3":        "RA3",
	"iso_ra4":        "RA4",
	"iso_sra3":       "SRA3",
	"iso_sra4":       "SRA4",
	"iso_b0":         "ISO B0",
	"iso_b1":         "ISO B1",
	"iso_b2":         "ISO B2",
	"iso_b3":         "ISO B3",
	"iso_b4":         "ISO B4",
	"iso_b5":         "ISO B5",
	"iso_b6":         "ISO B6",
	"iso_b7":         "ISO B7",
	"iso_b8":         "ISO B8",
	"iso_b9":         "ISO B9",
	"iso_b10":        "ISO B10",
	"iso_c3":         "C3",
	"iso_c4":         "C4",
	"iso_c5":         "C5",
	"iso_c6":         "C6",
	"iso_dl":         "DL",
	"jis_b0":         "JIS B0",
	"jis_b1":         "JIS B1",
	"jis_b2":         "JIS B2",
	"jis_b3":         "JIS B3",
	"jis_b4":         "JIS B4",
	"jis_b5":         "JIS B5",
	"jis_b6":         "JIS B6",
	"jis_b7":         "JIS B7",
	"jis_b8":         "JIS B8",
	"jis_b9":         "JIS B9",
	"jis_b10":        "JIS B10",
	"na_letter":      "Letter",
	"na_legal":       "Legal",
	"na_executive":   "Executive",
	"na_ledger":      "Ledger",
	"na_tabloid":     "Tabloid",
	"na_invoice":     "Statement",
	"na_govt-letter": "Government Letter",
	"na_govt-legal":  "Government Legal",
	"na_foolscap":    "Foolscap",
	"na_quarto":      "Quarto",
	"na_monarch":     "Monarch",
	"na_personal":    "Personal",
	"na_5x7":         "5x7",
	"na_number-9":    "Envelope #9",
	"na_number-10":   "Envelope #10",
	"na_number-11":   "Envelope #11",
	"na_number-12":   "Envelope #12",
	"na_number-14":   "Envelope #14",
	"na_index-3x5":   "Index 3x5",
	"na_index-4x6":   "Index 4x6",
	"na_index-5x8":   "Index 5x8",
	"na_arch-a":      "Arch A",
	"na_arch-b":      "Arch B",
	"na_arch-c":      "Arch C",
	"na_arch-d":      "Arch D",
	"na_arch-e":      "Arch E",
	"prc_1":          "PRC #1",
	"prc_2":          "PRC #2",
	"prc_3":          "PRC #3",
	"prc_4":          "PRC #4",
	"prc_5":          "PRC #5",
	"prc_6":          "PRC #6",
	"prc_7":          "PRC #7",
	"prc_8":          "PRC #8",
	"prc_9":          "PRC #9",
	"prc_10":         "PRC #10",
	"prc_16k":        "PRC 16K",
	"prc_32k":        "PRC 32K",
	"roc_16k":        "16K",
	"roc_8k":         "8K",
	"jpn_hagaki":     "Hagaki",
	"jpn_oufuku":     "Oufuku",
	"jpn_you4":       "You 4",
	"jpn_chou3":      "Chou 3",
	"jpn_chou4":      "Chou 4",
}

// PrinterInfo 标识系统打印队列名及是否为默认设备，不表示设备一定在线
type PrinterInfo struct {
	Name    string `json:"name"`
	Default bool   `json:"default"`
}

// PrintPaper 保存设备支持的纸张标识、名称及未旋转方向毫米尺寸
type PrintPaper struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// PrinterProfile 是一次设备设置查询的独立结果，不缓存为永久设备能力
// Width/Height为应用方向后的物理纸面毫米尺寸，PrintableArea为硬件可打印毫米区域
// Fingerprint标识当前设置与设备几何信息，供提交前复查
type PrinterProfile struct {
	Printer       PrinterInfo  `json:"printer"`
	Options       PrintOptions `json:"options"`
	Papers        []PrintPaper `json:"papers"`
	Width         float64      `json:"width"`
	Height        float64      `json:"height"`
	PrintableArea Rect         `json:"printableArea"`
	Color         bool         `json:"color"`
	Duplex        bool         `json:"duplex"`
	MaxCopies     int          `json:"maxCopies"`
	CustomPaper   bool         `json:"customPaper"`
	Properties    bool         `json:"properties"`
	Fingerprint   string       `json:"fingerprint"`
}

// isPWGDimension 判断后缀是否为PWG纸张尺寸段，如210x297mm或8.5x11in
// 入参: segment 下划线后的末段小写文本
// 返回: bool 是否为合法PWG尺寸段
func isPWGDimension(segment string) bool {
	if strings.HasSuffix(segment, "mm") || strings.HasSuffix(segment, "in") {
		segment = segment[:len(segment)-2]
	} else {
		return false
	}
	w, h, ok := strings.Cut(segment, "x")
	if !ok || w == "" || h == "" {
		return false
	}
	for _, part := range []string{w, h} {
		dots := 0
		digits := 0
		for i := 0; i < len(part); i++ {
			c := part[i]
			if c >= '0' && c <= '9' {
				digits++
			} else if c == '.' {
				dots++
			} else {
				return false
			}
		}
		if digits == 0 || dots > 1 {
			return false
		}
	}
	return true
}

// pwgPaperBaseName 剥离PWG纸张名末尾尺寸后缀并转为小写基础名
// 入参: id 原始纸张标识
// 返回: string 小写基础名
func pwgPaperBaseName(id string) string {
	lower := strings.ToLower(strings.TrimSpace(id))
	if idx := strings.LastIndexByte(lower, '_'); idx > 0 && isPWGDimension(lower[idx+1:]) {
		return lower[:idx]
	}
	return lower
}

// pwgPaperDisplayName 将常见IPP/PWG纸张标识转换为人类可读名称，未知标识保留原名
// 入参: id 原始纸张标识
// 返回: string 可读纸张名称
func pwgPaperDisplayName(id string) string {
	if name, ok := pwgPaperNames[pwgPaperBaseName(id)]; ok {
		return name
	}
	return id
}

// findPaperByID 在驱动纸张列表中按标识精确查找纸张
// 入参: papers 驱动纸张列表, id 目标纸张标识
// 返回: PrintPaper 匹配到的纸张, bool 是否命中
func findPaperByID(papers []PrintPaper, id string) (PrintPaper, bool) {
	for _, paper := range papers {
		if paper.ID == id {
			return paper, true
		}
	}
	return PrintPaper{}, false
}

// validatePrinterProfile 统一检查返回区域及作业能力，并计算可复查的设备指纹
// 入参: p 待校验设备信息，成功时写入指纹
// 返回: error 设备能力或区域错误
func validatePrinterProfile(p *PrinterProfile) error {
	if err := validatePrint(p.Options); err != nil {
		return err
	}
	r := p.PrintableArea
	for _, v := range []float64{p.Width, p.Height, r.X, r.Y, r.Width, r.Height} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return errors.New("invalid printer geometry")
		}
	}
	if p.Printer.Name == "" || p.Width <= 0 || p.Height <= 0 || r.Width <= 0 || r.Height <= 0 || r.X+r.Width > p.Width+0.1 || r.Y+r.Height > p.Height+0.1 {
		return errors.New("invalid printer printable area")
	}
	if err := validatePrintMargins(p.Width, p.Height, PrintOrientationPortrait, p.Options.Margins); err != nil {
		return err
	}
	if p.Options.Color == PrintColorModeColor && !p.Color || p.Options.Duplex != "" && p.Options.Duplex != PrintDuplexSimplex && !p.Duplex || p.MaxCopies > 0 && p.Options.Copies > p.MaxCopies {
		return fmt.Errorf("%w: device settings", ErrPrintUnsupported)
	}
	p.Fingerprint = ""
	stable := *p
	stable.Options.Scale = 0
	stable.Options.Margins = nil
	stable.Options.PageRanges = ""
	stable.Options.PagesPerSide = 0
	stable.Options.Backgrounds, stable.Options.HeadersFooters = nil, nil
	data, err := json.Marshal(stable)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	p.Fingerprint = hex.EncodeToString(sum[:])
	return nil
}

// ListPrinters 查询当前系统打印队列，不依赖应用事件循环或WebView窗口，返回空列表时没有可用设备
// 入参: ctx 查询上下文
// 返回: []PrinterInfo 系统打印队列, error 查询或取消错误
func ListPrinters(ctx context.Context) ([]PrinterInfo, error) {
	if ctx == nil {
		return nil, errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return listPrinters(ctx)
}

// QueryPrinter 根据纸张、方向、颜色及双面请求读取设备可打印区域，不依赖应用事件循环或WebView窗口
// 空Printer选择系统默认设备；不支持的请求返回错误，不静默替换纸张或双面方式
// 入参: ctx 查询上下文, options 待核对设备设置
// 返回: PrinterProfile 设备能力及当前纸面, error 配置、查询或取消错误
func QueryPrinter(ctx context.Context, options PrintOptions) (PrinterProfile, error) {
	if ctx == nil {
		return PrinterProfile{}, errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return PrinterProfile{}, err
	}
	if err := validatePrint(options); err != nil {
		return PrinterProfile{}, err
	}
	profile, err := queryPrinter(ctx, clonePrintOptions(options))
	if err != nil {
		return PrinterProfile{}, err
	}
	if err := validatePrinterProfile(&profile); err != nil {
		return PrinterProfile{}, err
	}
	if err := ctx.Err(); err != nil {
		return PrinterProfile{}, err
	}
	return profile, nil
}

// ShowPrinterProperties 打开不依附窗口的系统设备属性，不修改调用方内容或自行提交作业
// 入参: ctx 调用上下文, printer 系统队列名称
// 返回: error 不支持、取消或调用错误
func (a *App) ShowPrinterProperties(ctx context.Context, printer string) error {
	if ctx == nil {
		return errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if a == nil || a.native == nil {
		return ErrClosed
	}
	if printer == "" {
		return fmt.Errorf("%w: missing printer", ErrPrinterNotFound)
	}
	if err := validatePrint(PrintOptions{Printer: printer}); err != nil {
		return err
	}
	return a.native.showPrinterProperties(ctx, nil, printer)
}

// ShowPrinterProperties 打开依附当前窗口的系统设备属性，不修改调用方内容或自行提交作业
// 用户可能在系统窗口修改设备默认值，返回后调用方应重新查询设备并更新预览
// 入参: ctx 调用上下文, printer 系统队列名称
// 返回: error 不支持、取消或窗口调用错误
func (w *Window) ShowPrinterProperties(ctx context.Context, printer string) error {
	if ctx == nil {
		return errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil || w.native == nil {
		return ErrClosed
	}
	if printer == "" {
		return fmt.Errorf("%w: missing printer", ErrPrinterNotFound)
	}
	if err := validatePrint(PrintOptions{Printer: printer}); err != nil {
		return err
	}
	return w.native.showPrinterProperties(ctx, printer)
}
