// 品牌与设计令牌：对齐 prime-llm-hz.healthprime.cn（Prime 统一 API 网关聚合平台）设计系统。
// 采样来源（2026-12-17 实测）：assets/index-C9sB8PQk.css 的 --obs/--app 令牌与登录页渲染。
package console

import "encoding/base64"

// 品牌标识（与 Prime 网关统一）。
const (
	BrandName    = "PRIME"
	BrandCompany = "PRIME 璞睿"
)

// BrandIconPNG 品牌图标（Prime 网关同款 SVG 图标，data URI 形式）。
var BrandIconPNG = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(PrimeIconSVG))

// Prime 网关风格设计令牌（浅色为主 + 深色可选；玻璃拟态面板）。
const (
	// 面板与画布
	pimeCanvas      = "linear-gradient(180deg, #f4f7fb, #eef3fb)" // --bg 浅色渐变
	pimeSurface     = "rgba(255, 255, 255, .8)"                   // --surface 玻璃白
	pimeSurfaceSoft = "rgba(255, 255, 255, .72)"                  // 登录卡
	pimeTopbar      = "rgba(255, 255, 255, .78)"                  // 顶栏玻璃
	// 文字
	pimeInk     = "#0f172a" // 主文字 --text
	pimeInkSoft = "#64748b" // 次级 --text-soft
	// 主色（纯蓝，非渐变）
	pimeAccent       = "#2563eb"               // --accent
	pimeAccentStrong = "#1d4ed8"               // --accent-strong
	pimeAccentSoft   = "rgba(37, 99, 235, .1)" // --accent-soft
	pimeAccentRGB    = "37, 99, 235"           // --accent-rgb
	// 语义
	pimeSuccess = "#10b981"
	pimeWarning = "#f59e0b"
	pimeDanger  = "#dc2626"
	// 线与阴影
	pimeLine       = "rgba(148, 163, 184, .22)"
	pimeCardShadow = "0 12px 32px rgba(15, 23, 42, .06), 0 2px 8px rgba(15, 23, 42, .04)"
	// 圆角
	pimeRadiusLg = "20px" // --app-radius-lg（卡片）
	pimeRadiusMd = "16px" // --app-radius-md（图标/输入）
	pimeRadiusSm = "13px" // 按钮/输入框实测值
	// 字体（Prime 主字体栈）
	pimeFont = "\"Outfit\", \"PingFang SC\", \"Hiragino Sans GB\", \"Microsoft YaHei\", \"Segoe UI\", sans-serif"
)

// Prime 网关 favicon（Prime 官方 SVG 图标，品牌统一）。
const PrimeIconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" role="img" aria-label="Prime"><defs><linearGradient id="prApiBg" x1="10" y1="8" x2="56" y2="58" gradientUnits="userSpaceOnUse"><stop offset="0%" stop-color="#0f172a"/><stop offset="52%" stop-color="#1d4ed8"/><stop offset="100%" stop-color="#0ea5a3"/></linearGradient><linearGradient id="prApiFlow" x1="14" y1="18" x2="52" y2="46" gradientUnits="userSpaceOnUse"><stop offset="0%" stop-color="#ecfeff"/><stop offset="100%" stop-color="#dbeafe"/></linearGradient></defs><rect width="64" height="64" rx="16" fill="url(#prApiBg)"/><circle cx="20" cy="22" r="8" fill="#ffffff" opacity=".08"/><circle cx="47" cy="46" r="11" fill="#ffffff" opacity=".06"/><path d="M16 32h14.5c2.3 0 4.4.8 6 2.1l4.1 3.5c1.1.9 2.4 1.4 3.8 1.4H50" fill="none" stroke="url(#prApiFlow)" stroke-width="6" stroke-linecap="round" stroke-linejoin="round"/><path d="M36.2 17.5 42 23.2c1.2 1.2 1.9 2.8 1.9 4.5v9.3" fill="none" stroke="url(#prApiFlow)" stroke-width="6" stroke-linecap="round" stroke-linejoin="round" opacity=".92"/><circle cx="16" cy="32" r="4.2" fill="#f8fafc"/><circle cx="41" cy="25" r="4.2" fill="#f8fafc"/><circle cx="50" cy="42" r="4.2" fill="#f8fafc"/></svg>`
