package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AdminMux serves the admin SPA, settings API and fnOS proxy on the unix admin
// socket, under the configured baseurl.
type AdminMux struct {
	renv     *RuntimeEnv
	opencode *OpencodeManager
	fnos     *FnosClient
	// convertPathWarnOnce 让 fnOS 路径转换失败只在日志里提示一次（路径转换只是给界面
	// 提供辅助展示，fnOS 200006 之类的错误会每次操练都复现，不该把日志刷满）。
	convertPathWarnOnce sync.Once
	auth                *Auth
	update              *UpdateManager
	spa                 http.Handler
	// boot 是启动阶段状态机：反代用它决定等待页/放行，设置页切换反代端口时
	// 重建监听也要复用它（见 rebindProxyPort）。
	boot *bootState
	// crypt 是自定义环境变量（opencode-env.json）与账号库的落盘加密器
	// （AES-256-GCM，见 secret.go）。
	// **可能为 nil**：主密钥读不到/解不出时进程照常启动（控制台是这个 NAS 的带外访问
	// 入口，不该为一条密钥把整个控制台停掉），但写路径一律拒绝，绝不退化成写明文。
	crypt *cryptor
	// opencodeUI 是挂在控制台自己的 admin socket 下的 opencode 反代（baseurl 之下的一层
	// `/opencode`）。它存在的唯一目的：让 opencode 落在**控制台同一个网关入口**
	// （/app/OpenCode）里，复用平台给控制台入口的鉴权；App 的网关鉴权是按入口注入的，
	// 跨到独立的 opencode 网关入口（另一个 gatewayPrefix + 独立 socket）时带不过去
	// （详见 proxy.go 的 gatewayLine/trusted）。
	// nil 表示未启用（测试或没有 auth/opencode 的实例）。
	opencodeUI *reverseProxy
	// pairMu 串行化「一键配对」的准备流程（见 handlePairQuick）：两次点击并发进入时，
	// 会各自判断 remoteAtStart=false 并各重启一次 opencode，后一次把前一次刚建立
	// 隧道的进程又杀掉，用户看到的地址就会反复变。
	pairMu sync.Mutex
	// cardsMu 串行化卡片表的「读-改-写」（添加 / 移除 / 首次迁移提交）。GetConfig 返回的
	// 是结构体副本，但 Cards 切片与全局共用底层数组，两个请求交错 append / 删除会互相
	// 覆盖。平台调用一律在锁外做，锁里只有内存操作和一次 SaveConfig。
	cardsMu sync.Mutex
	// dirMigrationRetrying 标记已有后台重试在跑（平台授权 → 卡片的首次迁移），避免重复起协程。
	dirMigrationRetrying bool
}

// newAdminMux wires the admin SPA mux onto the unix socket. crypt 可以为 nil，
// 语义见 AdminMux.crypt。
func newAdminMux(renv *RuntimeEnv, opencode *OpencodeManager, auth *Auth, upd *UpdateManager, boot *bootState, crypt *cryptor) *AdminMux {
	if boot == nil {
		boot = newBootState()
	}
	m := &AdminMux{
		renv:     renv,
		opencode: opencode,
		auth:     auth,
		fnos:     NewFnosClient(renv),
		update:   upd,
		boot:     boot,
		crypt:    crypt,
	}
	// 控制台入口下的 opencode 反代：路径 = 控制台 baseurl + "/opencode"（例如
	// /app/OpenCode/opencode）。它由 trim_http_cgi 按控制台 entry 鉴权后转发到 app.sock，
	// 因此 App 里打开它始终落在控制台这个网关入口内，不会跨入口丢 token。
	// 注意：这里的 "/opencode" 是**控制台 entry 下的子路径**，不是另一个网关入口——
	// 网关只看 gatewayPrefix（/app/OpenCode），整条 opencode 流量都由 app.sock 承接。
	if auth != nil && opencode != nil {
		opencodeBase := strings.TrimRight(renv.OpencodeBaseURL, "/")
		if opencodeBase == "" {
			opencodeBase = strings.TrimRight(renv.AdminBaseURL, "/") + "/opencode"
		}
		// withAccount 与 TCP 根挂载线保持一致：反代线自留 /oauth/callback（见
		// account.go 的 accountCallbackMountPaths），不让账号登录回调落到 opencode。
		m.opencodeUI = newReverseProxyMount(auth, opencode, boot, opencodeBase, true).withAccount(m)
		m.opencodeUI.trusted = true
	}
	return m
}

// writeJSON writes an indented JSON response.
func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

// writeErr writes a JSON error body with the given status.
//
// 只用于**没有 code** 的场合（内部错误、诊断文本）。面向用户的文案一律走 writeErrU /
// writeErrFrom：它们会把 code + params 一并回报，前端据此走 i18n（见 uimsg.go）。
func writeErr(w http.ResponseWriter, msg string, status int) {
	writeErrBody(w, status, msg, uiMsg{})
}

// writeErrU 写回一条带 code 的用户错误（toast / 弹窗文案）。
//
// 中文原文（zh）同时是「前端不认这个 code」时的兜底文案；params 以 k/v 成对给出：
//
//	writeErrU(w, http.StatusBadRequest, "err_need_field", "缺少 %s", "field", "version")
func writeErrU(w http.ResponseWriter, status int, code, zh string, kv ...string) {
	writeErrBody(w, status, formatKV(zh, kv), uiMsg{Code: code, Params: kvMap(kv)})
}

// writeErrFrom 把服务层返回的错误写回：带 code 的走 code（前端 i18n），busy 类并发拒绝
// 自动用 409，其余按 fallbackStatus。
func writeErrFrom(w http.ResponseWriter, err error, fallbackStatus int) {
	status := fallbackStatus
	if isBusyErr(err) {
		status = http.StatusConflict
	}
	m, _ := uiMsgOf(err)
	writeErrBody(w, status, err.Error(), m)
}

// writeErrOperation 保留旧名（busy 类 → 409，其余 → 400），内部走 writeErrFrom。
func writeErrOperation(w http.ResponseWriter, err error) {
	writeErrFrom(w, err, http.StatusBadRequest)
}

// writeErrBody 是三个错误出口的公共实现：body 里除 error 原文外还带 code/params（有才带）。
func writeErrBody(w http.ResponseWriter, status int, msg string, ref uiMsg) {
	body := map[string]interface{}{"ok": false, "error": msg}
	if ref.Code != "" {
		body["code"] = ref.Code
		if len(ref.Params) > 0 {
			body["params"] = ref.Params
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

// inSet reports whether s is one of the allowed values.
func inSet(s string, allowed ...string) bool {
	for _, a := range allowed {
		if s == a {
			return true
		}
	}
	return false
}

// spaHandler serves the embedded SPA assets.
func spaHandler(fsys fs.FS, baseurl string) http.Handler {
	sub, err := fs.Sub(fsys, "embed")
	if err == nil {
		fsys = sub
	}
	base := strings.TrimRight(baseurl, "/")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if base != "" && strings.HasPrefix(p, base) {
			p = strings.TrimPrefix(p, base)
			if p == "" {
				p = "/"
			}
		}
		reqPath := strings.TrimPrefix(p, "/")
		if reqPath == "" {
			reqPath = "index.html"
		}
		// 优先直接提供存在的文件（含 .html 静态页，如 callback.html）。
		// 首页（index.html）始终注入 base href，保证资源URL带上正确的 baseurl 前缀。
		if b, err := fs.ReadFile(fsys, reqPath); err == nil {
			if reqPath == "index.html" && base != "" {
				b = rewriteIndexBase(b, base)
			}
			// 构建期已为 hashed assets 生成 .gz 兄弟文件（vite.config.ts 的
			// precompressAssets）；只在客户端明确接受 gzip 时发预压缩字节。
			// index.html 不预压缩：它每次都要注入 <base>，且 entry 很小。
			if strings.HasPrefix(reqPath, "assets/") && acceptsGzip(r) {
				if gz, gzErr := fs.ReadFile(fsys, reqPath+".gz"); gzErr == nil {
					w.Header().Set("Content-Encoding", "gzip")
					serveBytes(w, r, reqPath, gz)
					return
				}
			}
			serveBytes(w, r, reqPath, b)
			return
		}
		// 不存在的路径回退到 index.html 以支持 SPA 前端路由
		if b, err := fs.ReadFile(fsys, "index.html"); err == nil {
			if base != "" {
				b = rewriteIndexBase(b, base)
			}
			serveBytes(w, r, "index.html", b)
			return
		}
		http.NotFound(w, r)
	})
}

func rewriteIndexBase(body []byte, base string) []byte {
	s := string(body)
	s = strings.ReplaceAll(s, `src="./assets/`, `src="`+base+`/assets/`)
	s = strings.ReplaceAll(s, `href="./assets/`, `href="`+base+`/assets/`)
	headTag := `<base href="` + base + `/">`
	if idx := strings.Index(strings.ToLower(s), "<head"); idx != -1 {
		if ci := strings.Index(s[idx:], ">"); ci != -1 {
			pos := idx + ci + 1
			return []byte(s[:pos] + headTag + s[pos:])
		}
	}
	return []byte(headTag + s)
}

// acceptsGzip 判断 Accept-Encoding 是否接受 gzip（含 q=0 的显式拒绝）。
// 只做 gzip：.gz 是构建期产物，运行时不需要 br/zstd 的压缩库。
//
// `*` 通配符按 RFC 9110 处理：**显式的 gzip 条目优先于 `*`**（`gzip;q=0, *` 是拒绝），
// 没有显式条目时才看 `*` 的 q。客户端什么都没写、或只写了别的编码时返回 false。
func acceptsGzip(r *http.Request) bool {
	wildcard := -1.0 // <0 表示客户端没写 `*`
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		fields := strings.Split(strings.TrimSpace(part), ";")
		if len(fields) == 0 {
			continue
		}
		name := strings.TrimSpace(fields[0])
		q := 1.0
		for _, f := range fields[1:] {
			f = strings.TrimSpace(f)
			if len(f) >= 2 && strings.EqualFold(f[:2], "q=") {
				if v, err := strconv.ParseFloat(strings.TrimSpace(f[2:]), 64); err == nil {
					q = v
				}
			}
		}
		if strings.EqualFold(name, "gzip") {
			return q > 0
		}
		if name == "*" {
			wildcard = q
		}
	}
	return wildcard > 0
}

// serveBytes 输出一个内嵌静态文件，并按文件类型带上缓存策略：
//
//   - `assets/**` 是 Vite 构建的**内容哈希产物**（index-DAFlHLaA.css / LogView-xxx.js），
//     内容一变文件名就变，因此可以放心长期强缓存：升级后 index.html 会指向新文件名，
//     浏览器直接拿新的，不会用到旧字节。这一层是控制台首屏的最大收益（几个百 KB 的
//     bundle 不再每次回源）。
//   - 其余文件（index.html / callback.html 等入口文件，文件名不带哈希）必须**每次回源
//     校验**（no-cache + ETag）：缓存住就会在升级后继续指向已被替换掉的旧哈希资源，
//     表现为「重启了控制台还是旧界面」——这正是 opencode 插件 bundle 那边踩过的坑。
//     ETag 由实际输出的字节（含注入的 base href）算出，校验命中回 304，不重传正文。
func serveBytes(w http.ResponseWriter, r *http.Request, name string, data []byte) {
	if ct := mimeTypeByExt(path.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		// 同一 URL 有 identity / gzip 两种表示（见 spaHandler），缓存必须按该头分流。
		w.Header().Set("Vary", "Accept-Encoding")
	} else {
		etag := etagOf(data)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

// etagOf 用内容摘要生成强 ETag（内嵌 FS 没有可用的修改时间，内容摘要才是可靠校验器）。
func etagOf(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// etagMatches 判断请求头里的 If-None-Match 是否命中当前 ETag：支持逗号分隔的多值与
// `*`，并忽略弱校验前缀（W/）—— 浏览器侧我们只发强 ETag，这里宽松匹配即可。
func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	if strings.TrimSpace(header) == "*" {
		return true
	}
	for _, part := range strings.Split(header, ",") {
		p := strings.TrimSpace(part)
		p = strings.TrimPrefix(p, "W/")
		if p == etag {
			return true
		}
	}
	return false
}

func mimeTypeByExt(ext string) string {
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".woff", ".woff2":
		return "font/woff2"
	case ".ico":
		return "image/x-icon"
	}
	return ""
}

func (m *AdminMux) serveSPA(w http.ResponseWriter, r *http.Request, p string) {
	if m.spa == nil {
		http.NotFound(w, r)
		return
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = p
	m.spa.ServeHTTP(w, r2)
}

// SetSPA attaches the embedded frontend assets to the admin mux.
func (m *AdminMux) SetSPA(fsys fs.FS) {
	m.spa = spaHandler(fsys, m.renv.AdminBaseURL)
}

// --- 飞牛入口（当前访问环境下经网关访问 opencode 的地址） ---

// browserOrigin 推断浏览器实际使用的访问源（scheme://host[:port]）。
//
// 控制台经 fnOS 网关（nginx → admin unix socket）提供，请求本身不带浏览器地址，
// 但浏览器发出的同源请求会带上 Origin / Referer —— 其值就是控制台当前访问地址
// （形如 http://192.168.1.111:5666/app/OpenCode/）。两者都拿不到时退回请求的
// Host（网关通常原样透传），scheme 由 X-Forwarded-Proto 或连接本身推断。
func browserOrigin(r *http.Request) string {
	for _, h := range []string{r.Header.Get("Origin"), r.Header.Get("Referer")} {
		if u, err := url.Parse(strings.TrimSpace(h)); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			return u.Scheme + "://" + u.Host
		}
	}
	host := firstHeaderValue(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = firstHeaderValue(r.Host)
	}
	if host == "" {
		return ""
	}
	scheme := firstHeaderValue(r.Header.Get("X-Forwarded-Proto"))
	if scheme != "http" && scheme != "https" {
		if r.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	return scheme + "://" + host
}

// firstHeaderValue 取头部里最靠左（最原始）的那个值并小写化，兼容转发头
// 形如 "http, https" 的逗号串。
func firstHeaderValue(v string) string {
	if i := strings.Index(v, ","); i >= 0 {
		v = v[:i]
	}
	return strings.ToLower(strings.TrimSpace(v))
}

// fnosEntryURL 计算当前访问环境下的「飞牛入口」：控制台的当前访问地址剥离控制台
// baseurl（OPENCODE_ADMIN_BASEURL）后得到飞牛 OS 的访问源，再拼上控制台入口下的
// opencode 反代路径 `/opencode`。
//
// 为什么要落在控制台入口里：飞牛 App 的网关鉴权是**按入口（gatewayPrefix）注入**的，
// 控制台入口的凭据不会自动带到另一个 opencode 网关入口；跨入口的第一请求会收到
// trim_http_cgi 的 `invalid token`（需手动刷新）。把 opencode 挂在控制台入口之下
// （/app/OpenCode/opencode），由控制台自己的 app.sock 反代到 opencode，请求就始终在控制台
// 入口的鉴权范围内。fpk 里 opencode 的桌面/微应用入口也应指向同一入口
// （gatewayPrefix=/app/OpenCode、gatewaySocket=app.sock、url=/app/OpenCode/opencode）。
//
// 例：控制台 http://192.168.1.111:5666/app/OpenCode
// → 飞牛 OS 访问源 http://192.168.1.111:5666
// → http://192.168.1.111:5666/app/OpenCode/opencode
//
// 拿不到访问地址（无 Origin/Referer/Host）时返回空串，由前端退回浏览器自身地址。
func (m *AdminMux) opencodeEntryURL() string {
	if m.opencodeUI != nil {
		return m.opencodeUI.mount.dir()
	}
	return strings.TrimRight(m.renv.AdminBaseURL, "/") + "/opencode/"
}

func (m *AdminMux) fnosEntryURL(r *http.Request) string {
	base := strings.TrimRight(m.renv.AdminBaseURL, "/")
	if base == "" {
		// 没有控制台 baseurl（例如端口直连、非网关部署）：没有可拼的网关入口。
		return ""
	}
	if m.opencodeUI == nil {
		return ""
	}
	origin := browserOrigin(r)
	if origin == "" {
		return ""
	}
	// 控制台在当前访问环境下的完整地址，剥离控制台 baseurl 后剩下的就是飞牛 OS 访问源。
	consoleURL := strings.TrimRight(origin, "/") + base
	fnosOrigin := strings.TrimSuffix(consoleURL, base)
	if fnosOrigin == "" {
		return ""
	}
	return fnosOrigin + m.opencodeUI.mount.dir()
}

// lanIPv4 返回本机用于局域网访问的 IPv4。控制台可能通过域名/反代访问，
// 此时浏览器 location.hostname 是域名，不能拿它拼「局域网直连」；这里用
// 默认路由的出口地址判断，拿不到时再遍历网卡挑私网地址。
func lanIPv4() string {
	if conn, err := net.Dial("udp4", "223.5.5.5:80"); err == nil {
		defer conn.Close()
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
			if ip := addr.IP.To4(); ip != nil && !ip.IsLoopback() {
				return ip.String()
			}
		}
	}
	var ten, one72 string
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		name := strings.ToLower(iface.Name)
		if strings.Contains(name, "docker") || strings.Contains(name, "veth") ||
			strings.Contains(name, "br-") || strings.HasPrefix(name, "virbr") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			s := ip4.String()
			switch {
			case strings.HasPrefix(s, "192.168."):
				return s
			case strings.HasPrefix(s, "10."):
				if ten == "" {
					ten = s
				}
			case strings.HasPrefix(s, "172."):
				if one72 == "" {
					one72 = s
				}
			}
		}
	}
	if ten != "" {
		return ten
	}
	return one72
}

// --- Settings API ---
func (m *AdminMux) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	cfg := GetConfig()
	locked := m.opencode.Running()
	writeJSON(w, map[string]interface{}{
		"config": cfg,
		"locked": locked,
		// 安装实例 ID：前端给 localStorage 偏好分代，卸载「删除全部」后重装即换新 ID。
		"uiInstance": uiInstanceID(m.renv),
		// 升级 / 保留数据重装：允许前端继承旧版无实例的 localStorage 偏好。
		"uiInheritPrefs": uiInheritPrefs(m.renv),
		"runtime": map[string]interface{}{
			"configFile":   m.renv.ConfigFile,
			"adminSock":    m.renv.AdminSock,
			"adminBaseURL": m.renv.AdminBaseURL,
			"appName":      m.renv.TRIMAppName,
			"proxyPort":    cfg.ProxyPort,
			// 控制台入口下的 opencode 反代路径（/app/OpenCode/opencode/）。「飞牛入口」用它。
			// 网关只看到控制台这一个入口前缀（/app/OpenCode），opencode 是它下面的子路径，
			// 不再有独立的 opencode 网关入口（独立 socket 那条线已移除）。
			"consoleOpencodeURL": m.opencodeEntryURL(),
			// 当前访问环境下的「飞牛入口」地址；推不出（拿不到访问地址）时为空。
			"fnosEntryURL": m.fnosEntryURL(r),
			// 当前 node（平台经 PATH 提供的 node24）自身的堆上限（MB，由
			// v8.getHeapStatistics().heap_size_limit 折算）。它就是「自动设置」时
			// opencode 实际拿到的上限，前端在开关打开时用它展示，不再展示持久化的手动值。
			// 探测不到时为 0，前端显示空。
			"nodeHeapLimitMB": detectNodeHeapLimitMB(),
			// 主目录（即 opencode 的 HOME）的语义路径与实际系统路径。主目录固定为本应用的
			// shares 目录，**不可切换**（见 OpencodeManager.effectiveHome 的说明）。
			"defaultHomeSemantic": m.defaultHomeSemantic(),
			"defaultHomeDir":      m.opencode.effectiveHome(),
			// 本机局域网 IPv4：通过域名访问时，前端不能用 location.hostname
			// 拼「局域网直连」，必须用这个地址。
			"lanIP": lanIPv4(),
		},
		"status": m.opencode.Status(),
	})
}

type saveSettingsReq struct {
	Config *AppConfig `json:"config"`
}

func (m *AdminMux) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	auditDescribe(r, "config.save", "")
	var req saveSettingsReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Config == nil {
		writeErrU(w, http.StatusBadRequest, "err_config_format", "配置格式错误")
		return
	}
	// 保存前校验密码强度：仅当开启登录鉴权时校验（≥8位，含字母、数字、标点）；
	// 关闭鉴权时不校验，允许保留任意历史密码，避免切换开关被旧密码拦截。
	if req.Config.AuthEnabled && req.Config.Password != "" {
		if v := validatePassword(req.Config.Password); v != "" {
			writeErrU(w, http.StatusBadRequest, "err_password_weak", "密码不符合要求：%s", "detail", v)
			return
		}
	}
	// 校验登录有效期（小时）：必须为正整数，且不超过 720 小时（30 天）
	if req.Config.AuthTTLHours <= 0 {
		writeErrU(w, http.StatusBadRequest, "err_ttl_min", "登录有效期必须大于 0 小时")
		return
	}
	if req.Config.AuthTTLHours > 720 {
		writeErrU(w, http.StatusBadRequest, "err_ttl_max", "登录有效期不能超过 720 小时（30 天）")
		return
	}
	// 校验 opencode 内存限制（MB）：不超过 65536 MB（64GB）。
	// 未设置（<=0，例如旧前端缓存提交的空值）不拒绝，按当前 node 版本自身的堆上限
	// 补齐（与 LoadConfig 的默认值同源），这样「默认值」始终是这台机器上 node 的
	// 实际上限，而不是某个写死的数字。
	if req.Config.OpencodeMemLimit > 65536 {
		writeErrU(w, http.StatusBadRequest, "err_mem_too_big", "opencode 内存限制不能超过 65536 MB（64GB）")
		return
	}
	// 内存限制的兜底：默认值取决于 PATH 中 node 自身的堆上限。
	if req.Config.OpencodeMemLimit <= 0 {
		req.Config.OpencodeMemLimit = defaultOpencodeMemLimit(0)
	}
	if req.Config.OpencodeMemLimit <= 0 {
		writeErrU(w, http.StatusBadRequest, "err_mem_zero", "opencode 内存限制必须大于 0 MB")
		return
	}
	// npm 镜像源（设置页「npm 镜像源」）：只接受设置页列出的那几个值。
	// 空串表示**旧版前端缓存**没有提交该字段，按「未修改」处理，沿用已保存的选择
	// （不能因为一次旧版前端保存就把用户选好的源重置掉）。
	if req.Config.NpmRegistry == "" {
		req.Config.NpmRegistry = GetConfig().NpmRegistry
	}
	if req.Config.NpmRegistry == "" {
		req.Config.NpmRegistry = npmRegistryDefault
	}
	if !validNpmRegistry(req.Config.NpmRegistry) {
		writeErrU(w, http.StatusBadRequest, "err_npm_registry_invalid",
			"未知的 npm 镜像源: %s", "registry", req.Config.NpmRegistry)
		return
	}
	prevNpmRegistry := normalizeNpmRegistry(GetConfig().NpmRegistry)
	// 工作目录（目录页「设为工作目录」，见 handleSetWorkspace）：设置页提交的配置里
	// 没有这个字段，空串按「未修改」处理、沿用已保存的值 —— 否则每次在设置页点保存
	// 都会把用户设好的工作目录清掉。清空只走 DELETE /api/workspace。
	if req.Config.Workspace == "" {
		req.Config.Workspace = GetConfig().Workspace
	}
	// 首次安装选择工作目录后即锁定：设置页、API 都不能再改。只允许从空配置设为非空。
	if cur := strings.TrimSpace(GetConfig().Workspace); cur != "" && strings.TrimSpace(req.Config.Workspace) != cur {
		writeErrU(w, http.StatusBadRequest, "err_workspace_locked",
			"工作目录已锁定，不能修改")
		return
	}
	if ws := strings.TrimSpace(req.Config.Workspace); ws != "" {
		if err := validateWorkspaceDir(ws); err != nil {
			writeErrU(w, http.StatusBadRequest, "err_workspace_invalid",
				"工作目录不可用：%s", "detail", err.Error())
			return
		}
		req.Config.Workspace = ws
	} else {
		req.Config.Workspace = ""
	}
	// 手动设置的 node 堆内存上限过低时拒绝保存（前端同阈值红字提示并阻止提交）：
	// 这个量级下 opencode 起来就会频繁 GC / OOM，比「保存成功但跑不稳」更糟。
	// 「自动设置」不受此限：自动模式不使用这个持久化值，它可能是历史遗留的小数值。
	if !req.Config.OpencodeMemAuto && req.Config.OpencodeMemLimit < minOpencodeMemLimitMB {
		writeErrU(w, http.StatusBadRequest, "err_mem_too_low", "node 堆内存上限过低，请增大分配（至少 %s MB）", "min", strconv.Itoa(minOpencodeMemLimitMB))
		return
	}
	locked := m.opencode.Running()
	// 校验两个端口：都必须在 1025-65535（应用以自身 uid 运行，绑定 <1025 的特权
	// 端口需要 CAP_NET_BIND_SERVICE，注定失败），且不能相同（两者会争抢同一个 TCP 端口）。
	// 反代端口的字段缺失/为 0（旧版前端缓存提交的配置）按“未修改”处理，沿用已存端口。
	if req.Config.ProxyPort == 0 {
		req.Config.ProxyPort = GetConfig().ProxyPort
	}
	if !validListenPort(req.Config.ProxyPort) {
		writeErrU(w, http.StatusBadRequest, "err_port_proxy_range", "反代端口必须在 %s-%s 之间", "min", strconv.Itoa(minListenPort), "max", strconv.Itoa(maxListenPort))
		return
	}
	// opencode 运行中时端口被锁定（SaveConfig 会保留旧值），比较基准也要用锁定的旧值。
	effOpencodePort := req.Config.OpencodePort
	if locked {
		effOpencodePort = GetConfig().OpencodePort
	}
	// opencode 端口同样必须校验：历史上这里只拿它和反代端口比相等，落盘一个 0/超出范围的
	// 值会让 `opencode web --port 0` 随机端口、反代永远停在等待页（见 loadJSONFile 的兜底）。
	if !validListenPort(effOpencodePort) {
		writeErrU(w, http.StatusBadRequest, "err_port_opencode_range", "opencode 端口必须在 %s-%s 之间", "min", strconv.Itoa(minListenPort), "max", strconv.Itoa(maxListenPort))
		return
	}
	if req.Config.ProxyPort == effOpencodePort {
		writeErrU(w, http.StatusBadRequest, "err_port_same", "反代端口不能与 opencode 端口相同")
		return
	}
	// 自定义环境变量：从「关」切到「开」时先把变量文件读一遍。读不出来就整次拒绝 ——
	// 否则保存会成功、opencode 启动时却静默跳过（用户只看到开关是开的、变量没生效）。
	// 放在 rebindProxyPort 之前：拒绝保存时不能已经把反代端口换掉了。
	if req.Config.OpencodeEnvEnabled && !GetConfig().OpencodeEnvEnabled {
		if _, err := loadOpencodeEnv(opencodeEnvPath(m.renv), m.crypt); err != nil {
			writeErrU(w, http.StatusInternalServerError, "err_opencode_env_load_failed",
				"加载自定义环境变量失败：%s", "detail", err.Error())
			return
		}
	}
	// 反代端口变动需要即时重绑监听（反代是本进程自己的监听，不像 opencode 端口那样必须
	// 停 opencode 才能改）。
	//
	// 顺序很关键：**先落盘，再换监听**。反代端口就是平台注入的 service_port
	// （TRIM_SERVICE_PORT=8099），应用中心会拿它做健康检查 —— 先关旧监听再写配置，
	// 中间那几秒（写配置带 fsync，慢盘上见过 2.4s）里平台若重启应用，启动进程读到的
	// 还是旧端口，用户看到的就是「保存无效、切个页面又恢复」。反过来，先写盘再换监听，
	// 即使中途被打断，重启后读到的也是新端口。
	prevConfig := GetConfig()
	oldProxyPort := prevConfig.ProxyPort
	oldProxyIPv6 := prevConfig.ProxyListenIPv6
	if err := SaveConfig(m.renv, req.Config, locked); err != nil {
		writeErrU(w, http.StatusInternalServerError, "err_save_failed", "保存失败: %s", "detail", err.Error())
		return
	}
	if err := m.rebindProxyPort(oldProxyPort, req.Config.ProxyPort, oldProxyIPv6, req.Config.ProxyListenIPv6); err != nil {
		// 监听换不过去：整份配置回滚到保存前（不只是端口），保持「绑定失败 = 整次拒绝」
		// 的语义，别留下半套已保存的设置或「配置说 A、实际监听 B」的状态。
		if rbErr := SaveConfig(m.renv, &prevConfig, true); rbErr != nil {
			logError("[config] rollback after rebind failure (proxyPort %d) failed: %v", oldProxyPort, rbErr)
		}
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	// 切换镜像源后，手上的版本快照都来自**旧源**：异步跑一次完整检测（checkOnce），
	// 用新源重拉 opencode 版本列表，让概览页尽快反映新源。
	// 拉取失败时 refreshVersions 保留上一份缓存并写错误，不会把「新源不可达」误报成
	// 「没有版本」；换源之后界面继续显示旧源的「最新版」更容易误导人，所以值得这一趟开销。
	if req.Config.NpmRegistry != prevNpmRegistry && m.update != nil && m.update.server != nil {
		go m.update.checkOnce()
	}
	writeJSON(w, map[string]interface{}{"ok": true, "locked": locked, "config": GetConfig()})
}

// --- Workspace API ---
//
// 工作目录是 opencode 进程的 cwd（不是 HOME，见 AppConfig.Workspace 的说明）：目录页把
// 某个已授权目录设为工作目录后，opencode 的「新建项目 / 新会话」默认就落在那个目录。
// 改配置不影响正在运行的进程 —— opencode 的 cwd 在 exec 时就固定了，必须重启才生效，
// 所以接口只写配置，由 WorkspaceInfo.RestartRequired 让界面提示重启。

// validateWorkspaceDir 校验工作目录：绝对路径、存在、是目录、对本应用可写。
//
// 可写性用「建一个临时文件再删掉」实测，而不是只看权限位：飞牛共享目录带 ACL 与
// `system.trim_acl` 扩展属性，位掩码经常看起来可写、实际写入被内核拒绝。opencode 会在
// 工作目录里写 .opencode / 临时文件，设置时就拦住比让它启动后报错更好。
func validateWorkspaceDir(p string) error {
	if !filepath.IsAbs(p) {
		return fmt.Errorf("必须是绝对路径")
	}
	st, err := os.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("目录不存在")
		}
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("不是目录")
	}
	f, err := os.CreateTemp(p, ".opencode-console-ws-*")
	if err != nil {
		return fmt.Errorf("应用对该目录没有写权限（%v）", err)
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return nil
}

// handleGetWorkspace 返回工作目录状态（配置值、实际生效值、是否需要重启）。
func (m *AdminMux) handleGetWorkspace(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, m.opencode.WorkspaceInfo())
}

// handleSetWorkspace 设置工作目录（POST /api/workspace {path}）。
func (m *AdminMux) handleSetWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrU(w, http.StatusBadRequest, "err_config_format", "配置格式错误")
		return
	}
	ws := strings.TrimSpace(req.Path)
	auditDescribe(r, "workspace.set", ws)
	if ws == "" {
		writeErrU(w, http.StatusBadRequest, "err_workspace_empty", "工作目录不能为空")
		return
	}
	// 首次安装时允许从空配置设置一次；设置后即锁定，不能再改。
	if cur := strings.TrimSpace(GetConfig().Workspace); cur != "" {
		if samePath(cur, ws) {
			writeJSON(w, m.opencode.WorkspaceInfo())
			return
		}
		writeErrU(w, http.StatusBadRequest, "err_workspace_locked",
			"工作目录已锁定，不能修改")
		return
	}
	if err := validateWorkspaceDir(ws); err != nil {
		writeErrU(w, http.StatusBadRequest, "err_workspace_invalid",
			"工作目录不可用：%s", "detail", err.Error())
		return
	}
	// 与卡片表的读改写互斥：pruneOrphanGrants 撤销授权前在锁内看「是不是工作目录」，
	// 这里改 Workspace 也要在同一把锁下提交，避免判断与撤销之间插进一次改动。
	m.cardsMu.Lock()
	old := m.opencode.workspaceDir()
	next := GetConfig()
	next.Workspace = ws
	if err := SaveConfig(m.renv, &next, true); err != nil {
		m.cardsMu.Unlock()
		writeErrU(w, http.StatusInternalServerError, "err_save_failed", "保存失败: %s", "detail", err.Error())
		return
	}
	m.cardsMu.Unlock()
	// opencode 会把每个 cwd 记住成 project；切走后旧 project 不会自己消失。
	// 归档旧目录、恢复新目录，让它的项目列表和当前工作目录保持一致。
	m.opencode.archiveOpencodeWorkspaceProjects(old, ws)
	logInfo("[workspace] opencode working directory set to %s", ws)
	writeJSON(w, m.opencode.WorkspaceInfo())
}

// handleClearWorkspace 取消工作目录（DELETE /api/workspace）。
// 清空后实际生效的是默认 workspace（@appshare/fun.baozai.oc/workspace）；
// opencode 下次启动会切回该目录，项目列表也恢复默认项目。
func (m *AdminMux) handleClearWorkspace(w http.ResponseWriter, r *http.Request) {
	auditDescribe(r, "workspace.clear", "")
	// 工作目录一旦在首次安装时选定就不可取消/删除。
	if cur := strings.TrimSpace(GetConfig().Workspace); cur != "" {
		writeErrU(w, http.StatusBadRequest, "err_workspace_locked",
			"工作目录已锁定，不能取消")
		return
	}
	m.cardsMu.Lock()
	old := m.opencode.workspaceDir()
	next := GetConfig()
	changed := next.Workspace != ""
	if changed {
		next.Workspace = ""
		if err := SaveConfig(m.renv, &next, true); err != nil {
			m.cardsMu.Unlock()
			writeErrU(w, http.StatusInternalServerError, "err_save_failed", "保存失败: %s", "detail", err.Error())
			return
		}
	}
	m.cardsMu.Unlock()
	if changed {
		// 清空后实际生效的是默认 workspace；旧目录的 project 归档，默认目录恢复可见。
		def := cleanProjectPath(m.renv.DefaultWorkspace)
		if old != "" && !samePath(old, def) {
			m.opencode.archiveOpencodeWorkspaceProjects(old, def)
		} else {
			m.opencode.archiveOpencodeWorkspaceProjects("", def)
		}
		logInfo("[workspace] opencode working directory cleared; fallback to default workspace")
	}
	writeJSON(w, m.opencode.WorkspaceInfo())
}

// rebindProxyPort 把反代的 TCP 监听（根挂载）切换到 port / ipv6。
// old / oldIPv6 是切换前配置里的值：调用方已经先把新值写进配置（见
// handleSaveSettings 的顺序说明），所以不能再从 GetConfig() 取旧值。
//
// 端口与 IPv6 开关都未变时不做任何事。改动时**先绑定新地址**再关闭旧监听：占用/
// 无权限等问题会在 startProxy 里同步暴露，调用方据此拒绝保存，旧监听仍在服务，
// 端口不会出现“配置改了但没人监听”的空窗。成功切换不需要重启控制台，也不需要动
// opencode。
//
// 注意：本函数只切监听，不写配置 —— 配置由 handleSaveSettings 在重绑成功后统一保存，
// 保证失败路径（保存出错）不会留下“监听变了但磁盘没变”的顺序歧义：此时内存与实际
// 监听一致（SaveConfig 先更新内存再落盘），最坏只是下次启动回退到磁盘上的旧端口。
func (m *AdminMux) rebindProxyPort(old, port int, oldIPv6, ipv6 bool) error {
	if port == old && ipv6 == oldIPv6 {
		return nil
	}
	if err := startProxy(port, ipv6, m.auth, m.opencode, m.boot, m); err != nil {
		return fmt.Errorf("反代端口 %d 监听失败: %v", port, err)
	}
	logInfo("[proxy] reverse proxy listener switched %d (ipv6=%v) -> %d (ipv6=%v)", old, oldIPv6, port, ipv6)
	return nil
}

// handleGetLogs 读取日志文件内容并返回给前端。
func (m *AdminMux) handleGetLogs(w http.ResponseWriter, r *http.Request) {
	source := normalizeLogSource(r.URL.Query().Get("source"))
	path := m.logPath(source)
	if path == "" {
		writeErrU(w, http.StatusNotFound, "err_log_not_configured", "日志文件未配置")
		return
	}
	content, exists, err := readLogFile(path)
	if err != nil {
		writeErrU(w, http.StatusInternalServerError, "err_log_read_failed", "读取日志失败: %s", "detail", err.Error())
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "source": source, "path": path, "content": content, "exists": exists})
}

// clientLogEntry 是一条**结构化**的前端日志（2.3.12 起）：
//
//	l = info | warn | error —— 决定日志行的等级与日志页颜色；
//	c = 分类 —— net（网络层失败）/ http（上游 4xx-5xx）/ probe（对照请求）/
//	    env（环境与 UA）/ js（前端异常）/ nav（路由与跨源）/ doc（DOM 资源）；
//	m = 正文。
//
// 之前所有前端上报都写成 INFO，`fetch 失败` 和「页面已加载」一个级别、一种颜色，
// 日志页里根本看不出哪里出了错 —— 分级由前端判定、后端按等级落盘。
type clientLogEntry struct {
	L string `json:"l"`
	C string `json:"c"`
	M string `json:"m"`
}

// clientLogRequest 是 POST /api/logs/client 的请求体。
// Lines 是 2.3.11 及更早版本的纯文本数组（旧前端 / 网络自检页仍在用），保留兼容。
type clientLogRequest struct {
	Lines   []string         `json:"lines"`
	Entries []clientLogEntry `json:"entries"`
}

// clientLogLevel 把前端上报的级别映射成日志等级；无法识别时按 INFO 处理
// （宁可少标红，也不让老前端把普通信息刷成错误）。
func clientLogLevel(s string) logLevel {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "error", "err", "fatal":
		return levelError
	case "warn", "warning":
		return levelWarn
	default:
		return levelInfo
	}
}

// clientLogCategory 清洗分类名：只允许小写字母、数字和连字符，最长 12 字符。
// 分类会直接进入日志行（`[selfcheck] [net] ...`），不校验等于把任意文本
// 塞进日志前缀，日志页的筛选也就失去意义。
func clientLogCategory(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return "web"
	}
	out := make([]rune, 0, 12)
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			out = append(out, c)
			if len(out) == 12 {
				break
			}
			continue
		}
		return "web"
	}
	if len(out) == 0 {
		return "web"
	}
	return string(out)
}

// sanitizeClientLogLine 清洗一条前端日志正文：去首尾空白、限长、去掉换行与
// 控制字符（避免把 ANSI 转义或伪造的日志行注入日志文件）。
// 按 rune 截断 —— 按字节切会把一个汉字劈成两半，日志文件里就出现非法 UTF-8。
func sanitizeClientLogLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r := []rune(strings.Map(func(c rune) rune {
		if c == '\n' || c == '\r' {
			return ' '
		}
		if c < 0x20 && c != '\t' {
			return -1
		}
		return c
	}, s))
	if len(r) > clientLogMaxRunes {
		return string(r[:clientLogMaxRunes]) + "…"
	}
	return string(r)
}

// clientLogMaxRunes 是单条前端日志的最大长度（rune 计）。
const clientLogMaxRunes = 600

// handleClientLog 把前端「网络自检」的结果逐行写进控制台日志。
//
// 为什么走日志而不是弹窗：出问题的场景是远程访问（域名 / FN Connect），在**出问题的
// 那个浏览器**里跑完检查后，结果要能被当场看到、截图、留档；日志页原本就有滚动与导出，
// 比新做一个结果面板省事，也不会因为页面刷新而丢掉。
//
// 入参不可信：限行数、限长度、过滤控制字符（避免把 ANSI 转义或换行注入日志行）。
func (m *AdminMux) handleClientLog(w http.ResponseWriter, r *http.Request) {
	var req clientLogRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "无法解析请求体: %s", "detail", err.Error())
		return
	}
	if len(req.Entries) > 40 {
		req.Entries = req.Entries[:40]
	}
	if len(req.Lines) > 40 {
		req.Lines = req.Lines[:40]
	}
	wrote := 0
	// 结构化条目：等级由前端判定（网络层失败 = ERROR，上游 4xx/5xx = WARN，
	// 环境/对照 = INFO），分类进前缀 `[selfcheck] [net] ...`，日志页可按等级着色、
	// 按 `[selfcheck]` 筛选。
	for _, e := range req.Entries {
		msg := sanitizeClientLogLine(e.M)
		if msg == "" {
			continue
		}
		logAt(clientLogLevel(e.L), "[selfcheck] [%s] %s", clientLogCategory(e.C), msg)
		wrote++
	}
	// 旧格式（纯字符串）继续支持：2.3.11 及更早的页面还在发 lines。
	for _, ln := range req.Lines {
		msg := sanitizeClientLogLine(ln)
		if msg == "" {
			continue
		}
		logInfo("[selfcheck] %s", msg)
		wrote++
	}
	writeJSON(w, map[string]interface{}{"ok": true, "lines": wrote})
}

// handleDownloadLog 以附件形式下发日志原文件，供前端“导出”按钮下载。
func (m *AdminMux) handleDownloadLog(w http.ResponseWriter, r *http.Request) {
	source := normalizeLogSource(r.URL.Query().Get("source"))
	path := m.logPath(source)
	if path == "" {
		writeErrU(w, http.StatusNotFound, "err_log_not_configured", "日志文件未配置")
		return
	}
	if name := r.URL.Query().Get("name"); name != "" {
		m.handleLogArchive(w, r)
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			writeErrU(w, http.StatusNotFound, "err_log_missing", "日志文件不存在")
			return
		}
		writeErrU(w, http.StatusInternalServerError, "err_log_read_failed", "读取日志失败: %s", "detail", err.Error())
		return
	}
	fname := filepath.Base(path)
	w.Header().Set("Content-Disposition", `attachment; filename="`+fname+`"`)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

// checkAgentsBusy 及 /api/opencode/agents-busy 接口已废弃并移除：
// 概览页停止/重启现在总是二次确认，不再探测 agent 任务是否繁忙。

func (m *AdminMux) handleOpencodeStart(w http.ResponseWriter, r *http.Request) {
	auditDescribe(r, "opencode.start", m.opencode.selectedOpencodeVersion())
	if m.opencode.Running() {
		writeErrU(w, http.StatusConflict, "err_opencode_running", "opencode 已在运行")
		return
	}
	// 「没有选中的版本」在这里就拦住并给中文指引：OpencodeManager.Start 那条错误是英文的
	// （它会被日志打印，见 AGENTS 规则 7），直接透出会让用户看到一句英文。
	if m.opencode.selectedOpencodeVersion() == "" {
		writeErrU(w, http.StatusConflict, "err_no_opencode_version", "未安装 opencode 服务：请先在控制台「概览」页的版本列表里下载一个版本，再点「切换」")
		return
	}
	if err := m.opencode.Start(); err != nil {
		writeErrU(w, http.StatusInternalServerError, "err_opencode_start_failed", "启动失败: %s", "detail", err.Error())
		return
	}
	// 启动后等待并捕获一次性访问 token（新版 opencode 打印在启动日志里），用 token
	// 换取 opencode 会话 cookie（反代转发时携带该 cookie），并标记本代凭据已落定，
	// 否则反代会一直停在等待页（见 OpencodeManager.SessionSettled）。
	go captureOpencodeSession(m.opencode)
	writeJSON(w, m.opencode.Status())
}

func (m *AdminMux) handleOpencodeStop(w http.ResponseWriter, r *http.Request) {
	auditDescribe(r, "opencode.stop", "")
	if err := m.opencode.Stop(); err != nil {
		writeErrU(w, http.StatusInternalServerError, "err_opencode_stop_failed", "停止失败: %s", "detail", err.Error())
		return
	}
	writeJSON(w, m.opencode.Status())
}

// restartOpencode 停止并重新启动 opencode 服务，重启后异步捕获新的访问 token 并换取
// opencode 会话 cookie（供反代转发时携带）。
func (m *AdminMux) restartOpencode() error {
	if err := m.opencode.Stop(); err != nil {
		return fmt.Errorf("停止失败: %w", err)
	}
	if err := m.opencode.Start(); err != nil {
		return fmt.Errorf("启动失败: %w", err)
	}
	// 重启后等待并捕获新的访问 token（每次启动 opencode 都会生成新的 token），用 token
	// 换取 opencode 会话 cookie，并标记本代凭据已落定（反代据此放行等待页）。
	go captureOpencodeSession(m.opencode)
	return nil
}

// waitRuntimeCatalog 等 opencode 的供应商/模型目录真正可读（最多 timeout）。
//
// 为什么要等：opencode 的 `Start` 只保证进程拉起，插件/供应商目录还要再加载一两秒。
// 「供应商」弹窗重启后立刻重新拉 /api/providers，如果这时目录还没就绪，运行期模型会
// 显示 0，用户以为重启把模型弄丢了。这里在重启接口返回前把目录等出来。
//
// 判定：/api/provider 与 /api/model 都返回 2xx（老版本没有 /api/model，404 也算就绪）。
// 401 通常是启动日志里的 token 还没捕获到，继续等；连接失败/5xx 也继续等。
func (m *AdminMux) waitRuntimeCatalog(timeout time.Duration) {
	if m.opencode == nil {
		return
	}
	deadline := time.Now().Add(timeout)
	ready := func(path string) bool {
		resp, err := m.ocAPICall(http.MethodGet, path, nil)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode/100 == 2 || resp.StatusCode == http.StatusNotFound
	}
	for time.Now().Before(deadline) {
		if ready("/api/provider") && ready("/api/model") {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	logWarn("[opencode] runtime catalog not ready after %s; provider list may be incomplete", timeout)
}

// handleOpencodeRestart 重启 opencode 服务（先停止再启动）。
func (m *AdminMux) handleOpencodeRestart(w http.ResponseWriter, r *http.Request) {
	auditDescribe(r, "opencode.restart", "")
	if err := m.restartOpencode(); err != nil {
		// 没装任何版本时 restartOpencode 会带着英文 errNoOpencodeVersion 返回；
		// 那是给日志看的（AGENTS 规则 7），给用户的必须是可直接照做的中文指引。
		if errors.Is(err, errNoOpencodeVersion) {
			writeErrU(w, http.StatusConflict, "err_no_opencode_version",
				"未安装 opencode 服务：请先在控制台「概览」页的版本列表里下载一个版本，再点「切换」")
			return
		}
		writeErrU(w, http.StatusInternalServerError, "err_opencode_restart_failed",
			"重启失败: %s", "detail", err.Error())
		return
	}
	// 等供应商/模型目录就绪再返回：前端重启后会立刻重拉 /api/providers。
	m.waitRuntimeCatalog(10 * time.Second)
	writeJSON(w, m.opencode.Status())
}

// defaultHomeSemantic 返回主目录的“相对/语义”路径。它是本应用的 shares 目录，
// 即 /var/apps/<AppName>/shares/<AppName>，其实际系统路径为启动时的 HOME
// （如 /vol1/@appshare/OpenCode）。资源页用它作为固定不可移除的第一张卡片。
func (m *AdminMux) defaultHomeSemantic() string {
	name := m.renv.TRIMAppName
	if name == "" {
		name = "OpenCode"
	}
	return "/var/apps/" + name + "/shares/" + name
}

// handleOpencodeBackup 启动一次 opencode 数据备份（异步）：把当前 HOME 的 ~/.opencode 整体压缩打包为
// opencode-data-<版本>-<YYYYMMDDHHMMSS>.tar.gz 放进统一备份目录。
//
// 打包在服务端的 goroutine 里进行，本接口立刻返回 —— 弹窗关闭、页面刷新都不会终止它；
// 进度由前端轮询 /api/opencode/backup/status 得到，取消走 /api/opencode/backup/cancel。
func (m *AdminMux) handleOpencodeBackup(w http.ResponseWriter, r *http.Request) {
	auditDescribe(r, "backup.create", "")
	if err := m.update.BackupOpencodeData(); err != nil {
		// 拒绝原因已由 BackupOpencodeData 写进日志（含实际查找过的目录与当前选中版本）；
		// 这里只负责把 code 送回前端换成对应语言的提示。
		writeErrOperation(w, err)
		return
	}
	writeJSON(w, map[string]interface{}{
		"ok":      true,
		"started": true,
		"status":  m.update.GetOpencodeBackupStatus(),
	})
}

// handleOpencodeBackupStatus 返回当前 opencode 数据备份的进度快照（供弹窗渲染进度条；
// 重新打开弹窗时也用它把进度追平）。
func (m *AdminMux) handleOpencodeBackupStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"ok": true, "status": m.update.GetOpencodeBackupStatus()})
}

// handleOpencodeBackupCancel 取消正在进行的 opencode 数据备份：打包循环在下一块边界中止，
// 不完整的备份文件被删除。没有备份在跑时是空操作（幂等）。
func (m *AdminMux) handleOpencodeBackupCancel(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"ok": true, "status": m.update.CancelOpencodeBackup()})
}

// zipDir 将 srcDir 目录树递归压缩写入 destZip（zip 文件），保留相对路径。
func zipDir(srcDir, destZip string) error {
	out, err := os.Create(destZip)
	if err != nil {
		return err
	}
	defer out.Close()
	zw := zip.NewWriter(out)

	base := filepath.Clean(srcDir)
	err = filepath.Walk(base, func(p string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if p == base {
			return nil // 跳过根目录条目本身
		}
		// 不包含备份产物自身，避免递归膨胀。
		if strings.HasSuffix(p, ".zip") {
			return nil
		}
		rel, err := filepath.Rel(base, p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if _, err := zw.Create(rel + "/"); err != nil {
				return err
			}
			return nil
		}
		// 符号链接：以链接形式记录（内容存目标路径文本）。
		if info.Mode()&os.ModeSymlink != 0 {
			hdr, err := zip.FileInfoHeader(info)
			if err != nil {
				return err
			}
			hdr.Name = rel
			hdr.Method = zip.Store
			w, err := zw.CreateHeader(hdr)
			if err != nil {
				return err
			}
			link, lerr := os.Readlink(p)
			if lerr != nil {
				return lerr
			}
			_, werr := io.WriteString(w, link)
			return werr
		}
		fh, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		fh.Name = rel
		fh.Method = zip.Deflate
		w, err := zw.CreateHeader(fh)
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		_, cErr := io.Copy(w, f)
		f.Close()
		return cErr
	})
	if err != nil {
		zw.Close()
		os.Remove(destZip)
		return err
	}
	return zw.Close()
}

// --- Visitor API (overview page) ---
func (m *AdminMux) handleGetVisitors(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{
		"ok":       true,
		"visitors": m.auth.Visitors(),
	})
}

type deleteVisitorReq struct {
	ID string `json:"id"`
}

func (m *AdminMux) handleDeleteVisitor(w http.ResponseWriter, r *http.Request) {
	var body deleteVisitorReq
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		writeErrU(w, http.StatusBadRequest, "err_need_id", "缺少 id")
		return
	}
	// 网关访问没有 opencode 会话可吊销（每次请求都由网关注入身份头，删记录也拦不住
	// 下一次访问），但允许手动把这条展示记录删掉，不用等闲置超时自然过期。
	// 语义必须说清楚：只清列表，不踢人；该用户再次访问会重新出现。
	if isGatewayVisitorID(body.ID) || isDirectVisitorID(body.ID) {
		if !m.auth.RemoveGatewayVisitor(body.ID) {
			writeJSON(w, map[string]interface{}{"ok": true, "deleted": false, "msg": "该访客不存在", "msgCode": "msg_visitor_not_found"})
			return
		}
		writeJSON(w, map[string]interface{}{"ok": true, "deleted": true, "msg": "已删除该访问记录（该用户再次访问时会重新出现）", "msgCode": "msg_visitor_gateway_removed"})
		return
	}
	if !m.auth.RevokeVisitor(body.ID) {
		writeJSON(w, map[string]interface{}{"ok": true, "deleted": false, "msg": "该访客不存在", "msgCode": "msg_visitor_not_found"})
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "deleted": true, "msg": "已注销该访客", "msgCode": "msg_visitor_kicked"})
}

// --- fnOS proxy ---
func (m *AdminMux) handleFnos(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/api/fnos/")
	switch {
	case p == "user-access" && r.Method == http.MethodGet:
		uid := getUIDFromRequest(r)
		if uid <= 0 {
			writeJSON(w, map[string]interface{}{"ok": false, "error": "无法获取当前用户 UID", "code": "err_uid_missing"})
			return
		}
		cards, pending, err := m.ensureDirectoryCards(uid)
		if err != nil {
			writeJSON(w, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		if pending {
			// 平台暂时调不通：本地卡片照常可用，迁移放后台重试，不让整页等满超时。
			go m.retryDirectoryMigration(uid)
		}
		writeJSON(w, map[string]interface{}{
			"ok": true, "cards": cards, "paths": cardPaths(cards), "migrationPending": pending,
		})

	case p == "user-access" && r.Method == http.MethodPost:
		// 「添加目录」：只往卡片表里 append 一张卡，不动其他卡。选择器已经把该目录
		// 授权给本应用，这里不再校验平台列表（授权可能有延迟，校验反而会误报失败）。
		uid := getUIDFromRequest(r)
		if uid <= 0 {
			writeErrU(w, http.StatusBadRequest, "err_uid_missing", "无法获取当前用户 UID")
			return
		}
		var body struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Path) == "" {
			writeErrU(w, http.StatusBadRequest, "err_need_path", "缺少 path")
			return
		}
		path := strings.TrimSpace(body.Path)
		if !filepath.IsAbs(path) {
			writeErrU(w, http.StatusBadRequest, "err_dir_need_abs", "目录要填绝对路径")
			return
		}
		// 不等 ensureDirectoryCards：它只在没迁移过时调平台（平台卡住时要等满 10 秒
		// 超时），而「添加」只是把这张卡写进本地表。迁移改成合并提交（见
		// ensureDirectoryCards），之后补做迁移也不会把这张卡覆盖掉；没迁移过时
		// prune 本来就不动平台授权，这里也不必先迁。
		m.cardsMu.Lock()
		defer m.cardsMu.Unlock()
		cfg := GetConfig()
		clean := filepath.Clean(path)
		auditDescribe(r, "directory.add", clean)
		// 「添加」产生的是工作目录卡：不允许和已有工作目录卡互为父子。主目录/备份目录
		// 不在 Cards 里，因此不受限制；备份目录和工作目录同路径也仍然允许。
		if other, ok := findOverlappingCard(cfg.Cards, clean); ok {
			writeErrU(w, http.StatusBadRequest, "err_dir_overlap",
				"目录 %s 与已有目录 %s 是父子关系，不能再添加",
				"path", clean, "existing", other.Path)
			return
		}
		card := newDirectoryCard(clean)
		cfg.Cards = append(cfg.Cards, card)
		if err := SaveConfig(m.renv, &cfg, true); err != nil {
			writeErrU(w, http.StatusInternalServerError, "err_save_failed", "保存失败: %s", "detail", err.Error())
			return
		}
		logInfo("[dirs] added card %s (%s)", card.ID, card.Path)
		writeJSON(w, map[string]interface{}{"ok": true, "card": card, "cards": cfg.Cards})

	case p == "user-access" && r.Method == http.MethodDelete:
		// 「移除卡片」：只删这一张。同一路径可能还有别的卡，所以按 id 定位；
		// 仅当该路径已无任何卡片、且不是备份落点 / 工作目录时，才撤销平台授权。
		uid := getUIDFromRequest(r)
		if uid <= 0 {
			writeErrU(w, http.StatusBadRequest, "err_uid_missing", "无法获取当前用户 UID")
			return
		}
		var body struct {
			ID   string `json:"id"`
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || (body.ID == "" && body.Path == "") {
			writeErrU(w, http.StatusBadRequest, "err_need_path", "缺少 path")
			return
		}
		m.cardsMu.Lock()
		cfg := GetConfig()
		idx := findCardIndex(cfg.Cards, body.ID, body.Path)
		if idx < 0 {
			m.cardsMu.Unlock()
			writeJSON(w, map[string]interface{}{"ok": false, "error": "卡片不存在，可能已被移除", "code": "err_dir_card_not_found"})
			return
		}
		card := cfg.Cards[idx]
		// 首次安装选择的工作目录不可删除：即使平台允许撤销授权，也在这里挡住。
		if strings.TrimSpace(cfg.Workspace) != "" && samePath(card.Path, cfg.Workspace) {
			m.cardsMu.Unlock()
			writeErrU(w, http.StatusBadRequest, "err_workspace_locked",
				"当前工作目录的卡片不可移除")
			return
		}
		auditDescribe(r, "directory.remove", card.Path)
		// 复制到新切片，不原地搬移：cfg.Cards 与全局配置共用底层数组，原地 append
		// 会在 SaveConfig 之前就改掉别的请求手里那份列表。
		next := make([]DirectoryCard, 0, len(cfg.Cards)-1)
		next = append(next, cfg.Cards[:idx]...)
		next = append(next, cfg.Cards[idx+1:]...)
		cfg.Cards = next
		// 最后一次移除工作目录的卡：工作目录已经没有入口了，一并清空配置。
		// 清空后 pruneOrphanGrants 才能把这条授权也撤掉（否则会永远保留）。
		workspaceCleared := false
		if !cardsHavePath(cfg.Cards, card.Path) && samePath(card.Path, cfg.Workspace) {
			cfg.Workspace = ""
			workspaceCleared = true
		}
		if err := SaveConfig(m.renv, &cfg, true); err != nil {
			m.cardsMu.Unlock()
			writeErrU(w, http.StatusInternalServerError, "err_save_failed", "保存失败: %s", "detail", err.Error())
			return
		}
		// 只有该路径已无卡片、且不是当前实际生效的工作目录时，才归档它的
		// opencode 项目；删除工作目录最后一张卡时，恢复默认目录的项目。
		archivePath := ""
		if workspaceCleared {
			def := cleanProjectPath(m.renv.DefaultWorkspace)
			if !samePath(card.Path, def) {
				archivePath = card.Path
			}
		} else if !cardsHavePath(cfg.Cards, card.Path) &&
			!samePath(card.Path, m.opencode.workspaceDir()) {
			archivePath = card.Path
		}
		m.cardsMu.Unlock()
		// 撤销孤儿授权要调平台（trim.file.*，平台慢/卡住时最长等 10 秒），不能挡住
		// 「移除」的响应：卡片已删、配置已落盘，授权清理和项目归档放后台做。
		go func() {
			if workspaceCleared {
				m.opencode.archiveOpencodeWorkspaceProjects(archivePath, m.renv.DefaultWorkspace)
			} else if archivePath != "" {
				m.opencode.archiveOpencodeWorkspaceProjects(archivePath, "")
			}
			revoked := m.pruneOrphanGrants(uid)
			logInfo("[dirs] removed card %s (%s), revoked %v", card.ID, card.Path, revoked)
		}()
		writeJSON(w, map[string]interface{}{
			"ok":               true,
			"cards":            cfg.Cards,
			"workspaceCleared": workspaceCleared,
		})

	case p == "platform-config" && r.Method == http.MethodGet:
		data, err := m.fnos.GetPlatformConfig()
		if err != nil {
			writeJSON(w, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]interface{}{"ok": true, "data": data})

	default:
		http.NotFound(w, r)
	}
}

// --- 目录卡片（1.0.25 起）---
//
// 「目录」页展示的是控制台自己的卡片表，不再直接等于平台的授权列表：平台授权只表示
// 「这个目录本应用能读写」，而选择器每选一次目录就必然产生一条授权。若把授权直接当
// 卡片，改一次备份目录就会凭空多出一张用户从没添加过的卡。卡片表让三个动作各自只做
// 一件事：「添加」append 一张卡，「修改备份目录」只改备份落点，「移除」只删那一张。

// backupDirsForGrantFilter 返回不应迁成卡片、也不应被 prune 撤销的平台授权路径：
// 配置里的备份落点（1.0.29 起是 actual）以及当前实际落点（未配置时是默认目录）。
// 两者都加是为了兼容升级前存 base 的旧配置和 actual 与新配置并存的情况。
func (m *AdminMux) backupDirsForGrantFilter() []string {
	if m.update == nil {
		return nil
	}
	dirs := make([]string, 0, 3)
	if base := m.update.BackupBaseDir(); base != "" {
		dirs = append(dirs, base)
	}
	if actual := m.update.BackupDir(); actual != "" {
		if !containsDir(dirs, actual) {
			dirs = append(dirs, actual)
		}
		// 选择器通常授权的是用户选中的父目录，实际落点是它下面的 opencode备份。
		// 把父目录也保护起来，避免升级/首次迁移时把这条授权变成一张多余卡片，或在
		// prune 时撤销掉（父目录授权可能是子目录访问的来源）。
		if filepath.Base(actual) == defaultBackupDirName {
			if parent := filepath.Dir(actual); parent != actual && !containsDir(dirs, parent) {
				dirs = append(dirs, parent)
			}
		}
	}
	return dirs
}

// dirMigrationTimeout 是首次迁移里一次平台调用的上限。平台的
// trim.file.getUserAccessibleFolders 正常只要几十毫秒；平台卡住时不值得让目录页
// 等满 FnosClient 的 10 秒超时 —— 本地卡片照常可用，迁移放后台重试。
const dirMigrationTimeout = 3 * time.Second

const (
	dirMigrationRetryDelay = 5 * time.Second
	dirMigrationRetryMax   = 3
)

// ensureDirectoryCards 保证卡片表已初始化。首次调用时把平台上已有的授权迁移成卡片，
// 避免升级后用户的目录卡凭空消失。
//
// 返回 pending=true 表示迁移还没完成（平台调用超时/失败），此时返回的是本地已有的卡、
// err 为 nil：目录页不应因为平台暂时调不通就整页失败。之后每次 GET 都会再试一次，
// 后台也会重试（retryDirectoryMigration）。
//
// 提交时是「合并」而不是「覆盖」：平台调用期间「添加」可能已经不等迁移直接落了卡
// （见 handleFnos 的 POST），这里只补平台上还没有的授权，不丢本地已有的卡。
func (m *AdminMux) ensureDirectoryCards(uid int) ([]DirectoryCard, bool, error) {
	cfg := GetConfig()
	if cfg.CardsInitialized {
		return cfg.Cards, false, nil
	}
	if uid <= 0 || m.fnos == nil {
		// 拿不到用户时不能迁移：此时若置 CardsInitialized，迁移机会就永久丢了。
		return cfg.Cards, false, fmt.Errorf("无法获取当前用户 UID")
	}
	ctx, cancel := context.WithTimeout(context.Background(), dirMigrationTimeout)
	defer cancel()
	paths, _, perr := m.fnos.GetUserAccessibleFoldersCtx(ctx, uid)
	if perr != nil {
		logWarn("[dirs] migrate platform grants failed, will retry: %v", perr)
		// 平台调用这几秒里「添加」可能已经落了卡：按最新配置返回，别把刚加的卡吞掉。
		return GetConfig().Cards, true, nil
	}

	m.cardsMu.Lock()
	defer m.cardsMu.Unlock()
	cur := GetConfig()
	if cur.CardsInitialized {
		// 平台调用期间别的请求已经迁完了。
		return cur.Cards, false, nil
	}
	backupDirs := m.backupDirsForGrantFilter()
	// 新切片，不往 cur.Cards（与全局共用底层数组）上原地 append。
	cards := make([]DirectoryCard, 0, len(cur.Cards)+len(paths))
	cards = append(cards, cur.Cards...)
	for _, p := range paths {
		if p == "" || containsDir(backupDirs, p) {
			continue
		}
		// 1.0.21–1.0.24 记下的「仅为备份而授权」的旧目录不迁成卡片（除非它同时是
		// 工作目录，那说明用户确实把它当目录在用）。
		if containsDir(cur.BackupGranted, p) && !samePath(p, cur.Workspace) {
			continue
		}
		if cardsHavePath(cards, p) {
			continue
		}
		cards = append(cards, newDirectoryCard(p))
	}
	cur.Cards = cards
	cur.CardsInitialized = true
	if err := SaveConfig(m.renv, &cur, true); err != nil {
		return cur.Cards, false, err
	}
	logInfo("[dirs] migrated %d platform grant(s) to cards", len(cards))
	return cur.Cards, false, nil
}

// retryDirectoryMigration 在后台重试首次迁移（平台调用失败时）。最多重试
// dirMigrationRetryMax 次，每次间隔 dirMigrationRetryDelay；已有重试在跑时直接
// 退出。调用方用 go 调用。
func (m *AdminMux) retryDirectoryMigration(uid int) {
	m.cardsMu.Lock()
	if m.dirMigrationRetrying {
		m.cardsMu.Unlock()
		return
	}
	m.dirMigrationRetrying = true
	m.cardsMu.Unlock()
	defer func() {
		m.cardsMu.Lock()
		m.dirMigrationRetrying = false
		m.cardsMu.Unlock()
	}()
	for i := 0; i < dirMigrationRetryMax; i++ {
		time.Sleep(dirMigrationRetryDelay)
		if _, pending, _ := m.ensureDirectoryCards(uid); !pending {
			return
		}
	}
}

// pathNeededByProtected 判断 path 是否仍被某个保护路径使用：保护路径可以等于 path，
// 也可以位于 path 之下（例如只剩 /a/b 卡片时，/a 的授权仍要保留给子目录用）。
// 反过来，保护路径是 path 的父目录时不算 —— 父卡片已经覆盖了子目录。
func pathNeededByProtected(path string, protected []string) bool {
	if path == "" {
		return false
	}
	for _, p := range protected {
		if p == "" {
			continue
		}
		if samePath(p, path) || dirContainsPath(path, p) {
			return true
		}
	}
	return false
}

// grantPathInUse 汇总主目录、备份目录、工作目录和剩余卡片，判断平台授权 path
// 是否还能被其中任意一个使用。主目录/备份目录/工作目录不在 Cards 里，必须单独保护。
func (m *AdminMux) grantPathInUse(path string, cfg AppConfig) bool {
	protected := make([]string, 0, len(cfg.Cards)+5)
	if m.opencode != nil {
		if home := m.opencode.effectiveHome(); home != "" {
			protected = append(protected, home)
		}
	}
	protected = append(protected, m.backupDirsForGrantFilter()...)
	if m.renv != nil && m.renv.DefaultWorkspace != "" {
		protected = append(protected, m.renv.DefaultWorkspace)
	}
	if cfg.Workspace != "" {
		protected = append(protected, cfg.Workspace)
	}
	for _, c := range cfg.Cards {
		protected = append(protected, c.Path)
	}
	return pathNeededByProtected(path, protected)
}

// pruneOrphanGrants 撤销平台授权里「既没有对应卡片、也不是备份落点 / 工作目录」的目录。
//
// 调用点：移除卡片后、修改备份目录后。撤销失败只记日志，授权会留在平台上，下次操作
// 再试 —— 静默丢掉比多一条授权更糟。
func (m *AdminMux) pruneOrphanGrants(uid int) []string {
	if uid <= 0 || m.fnos == nil {
		return nil
	}
	cfg := GetConfig()
	if !cfg.CardsInitialized {
		// 还没迁移过：Cards 为空不代表用户没有目录，此时撤销会清空老用户的授权。
		return nil
	}
	paths, _, err := m.fnos.GetUserAccessibleFolders(uid)
	if err != nil {
		logWarn("[dirs] list user access failed, skip prune: %v", err)
		return nil
	}
	revoked := []string{}
	for _, p := range paths {
		if p == "" {
			continue
		}
		// 平台列表是在锁外拿的，而且 prune 可能在「移除」之后于后台跑：「添加」
		// 随时可能把一条路径写进卡片（选择器先授权、再 POST 落卡）。所以撤销前
		// 在锁内对着最新配置再判一次，并且撤销期间一直持锁 —— 否则「判断」和
		// 「撤销」之间还能插进一次「添加」，把刚授权的目录撤掉。
		// 单次撤销限时 dirMigrationTimeout：平台卡住时锁最多被占这么久。
		m.cardsMu.Lock()
		cur := GetConfig()
		if m.grantPathInUse(p, cur) {
			m.cardsMu.Unlock()
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), dirMigrationTimeout)
		ok, msg, err := m.fnos.DelUserAccessibleFolderCtx(ctx, uid, p)
		cancel()
		m.cardsMu.Unlock()
		if err != nil || !ok {
			logWarn("[dirs] revoke access for %s failed: err=%v msg=%s", p, err, msg)
			continue
		}
		revoked = append(revoked, p)
	}
	return revoked
}

// cardPaths 返回卡片对应的路径列表（保留重复：同一路径允许有多张卡）。
func cardPaths(cards []DirectoryCard) []string {
	paths := make([]string, 0, len(cards))
	for _, c := range cards {
		paths = append(paths, c.Path)
	}
	return paths
}

// cardsHavePath 判断卡片表里是否还有该路径的卡（按 samePath 归一化比较）。
func cardsHavePath(cards []DirectoryCard, path string) bool {
	for _, c := range cards {
		if samePath(c.Path, path) {
			return true
		}
	}
	return false
}

// findCardIndex 定位要移除的卡片：id 优先；老前端没传 id 时退回按 path 找第一张。
func findCardIndex(cards []DirectoryCard, id, path string) int {
	if id != "" {
		for i, c := range cards {
			if c.ID == id {
				return i
			}
		}
		return -1
	}
	for i, c := range cards {
		if samePath(c.Path, path) {
			return i
		}
	}
	return -1
}

func getUIDFromRequest(r *http.Request) int {
	if uidStr := r.Header.Get("X-Trim-Userid"); uidStr != "" {
		if uid, err := strconv.Atoi(uidStr); err == nil && uid > 0 {
			return uid
		}
	}
	logWarn("[admin] getUIDFromRequest: no valid uid in request")
	return 0
}

// --- AdminMux builder and socket serving (from adminmux.go) ---
func (m *AdminMux) buildHandler() http.Handler {
	base := strings.TrimRight(m.renv.AdminBaseURL, "/")

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// 控制台入口下的 opencode 反代先于 baseurl 剥离：它的 mount 是完整浏览器路径
		// （/app/OpenCode/opencode），由反代自己剥离；交给它之前不能先把 base 去掉。
		if m.opencodeUI != nil {
			opencode := strings.TrimRight(m.opencodeUI.mount.prefix, "/")
			if opencode != "" && (r.URL.Path == opencode || strings.HasPrefix(r.URL.Path, opencode+"/")) {
				m.opencodeUI.ServeHTTP(w, r)
				return
			}
			// 旧路径：控制台 base 下的 /opencode，或网关剥掉 base 后只剩 /opencode。
			// 独立 opencode 入口启用后，统一重定向到该入口（保留方法与转义路径）。
			for _, legacy := range []string{strings.TrimRight(base, "/") + "/opencode", "/opencode"} {
				if legacy == "" || legacy == opencode || (r.URL.Path != legacy && !strings.HasPrefix(r.URL.Path, legacy+"/")) {
					continue
				}
				if opencode == "" {
					break
				}
				suffix := strings.TrimPrefix(r.URL.EscapedPath(), legacy)
				target := opencode + suffix
				if r.URL.RawQuery != "" {
					target += "?" + r.URL.RawQuery
				}
				code := http.StatusMovedPermanently
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					code = http.StatusPermanentRedirect
				}
				http.Redirect(w, r, target, code)
				return
			}
			// 旧路径 /gui 已被 /opencode 取代：永久重定向，避免旧书签/旧缓存页 404。
			for _, legacy := range []string{base + "/gui", "/gui"} {
				if r.URL.Path != legacy && !strings.HasPrefix(r.URL.Path, legacy+"/") {
					continue
				}
				suffix := strings.TrimPrefix(r.URL.EscapedPath(), legacy)
				target := opencode + suffix
				if opencode == "" {
					target = base + "/opencode" + suffix
				}
				if r.URL.RawQuery != "" {
					target += "?" + r.URL.RawQuery
				}
				code := http.StatusMovedPermanently
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					code = http.StatusPermanentRedirect
				}
				http.Redirect(w, r, target, code)
				return
			}
		}
		p := r.URL.Path
		if base != "" && strings.HasPrefix(p, base) {
			p = strings.TrimPrefix(p, base)
			if p == "" {
				p = "/"
			}
		}
		r.URL.Path = p

		switch {
		case p == "/api/settings" && r.Method == http.MethodGet:
			m.handleGetSettings(w, r)
		case p == "/api/settings" && r.Method == http.MethodPost:
			m.handleSaveSettings(w, r)
		case p == "/api/workspace" && r.Method == http.MethodGet:
			m.handleGetWorkspace(w, r)
		case p == "/api/workspace" && r.Method == http.MethodPost:
			m.handleSetWorkspace(w, r)
		case p == "/api/workspace" && r.Method == http.MethodDelete:
			m.handleClearWorkspace(w, r)
		case p == "/api/pair" && r.Method == http.MethodPost:
			m.handlePair(w, r)
		case p == "/api/pair/quick" && r.Method == http.MethodPost:
			m.handlePairQuick(w, r)
		case p == "/api/pair/status" && r.Method == http.MethodGet:
			m.handlePairStatus(w, r)
		case p == "/api/opencode/lan-direct" && r.Method == http.MethodPost:
			m.handleSetLanDirect(w, r)
		case p == "/api/opencode/remote" && r.Method == http.MethodPost:
			m.handleSetRemoteTunnel(w, r)
		case p == "/api/opencode-env" && r.Method == http.MethodGet:
			m.handleGetOpencodeEnv(w, r)
		case p == "/api/opencode-env" && r.Method == http.MethodPost:
			m.handleSaveOpencodeEnv(w, r)
		case p == "/api/opencode/start" && r.Method == http.MethodPost:
			m.handleOpencodeStart(w, r)
		case p == "/api/opencode/stop" && r.Method == http.MethodPost:
			m.handleOpencodeStop(w, r)
		case p == "/api/opencode/status" && r.Method == http.MethodGet:
			writeJSON(w, m.opencode.Status())
			// 在 buildHandler 的 switch 中添加
		case p == "/api/opencode/restart" && r.Method == http.MethodPost:
			m.handleOpencodeRestart(w, r)
		case p == "/api/opencode/backup" && r.Method == http.MethodPost:
			m.handleOpencodeBackup(w, r)
		case p == "/api/opencode/backup/status" && r.Method == http.MethodGet:
			m.handleOpencodeBackupStatus(w, r)
		case p == "/api/opencode/backup/cancel" && r.Method == http.MethodPost:
			m.handleOpencodeBackupCancel(w, r)
		case p == "/api/opencode/data-backups" && r.Method == http.MethodGet:
			m.handleListOpencodeDataBackups(w, r)
		case p == "/api/opencode/data-backups" && r.Method == http.MethodDelete:
			m.handleDeleteOpencodeDataBackup(w, r)
		case p == "/api/opencode/data-restore" && r.Method == http.MethodPost:
			m.handleOpencodeDataRestore(w, r)
		case p == "/api/opencode/data-restore/status" && r.Method == http.MethodGet:
			m.handleOpencodeDataRestoreStatus(w, r)
		case p == "/api/opencode/backup-dir" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
			m.handleBackupDir(w, r)
		case p == "/api/fnos/convert-path" && r.Method == http.MethodPost:
			m.handleConvertPath(w, r)
		case p == "/api/logs" && r.Method == http.MethodGet:
			m.handleGetLogs(w, r)
		case p == "/api/visitors" && r.Method == http.MethodGet:
			m.handleGetVisitors(w, r)
		case p == "/api/visitors" && r.Method == http.MethodDelete:
			m.handleDeleteVisitor(w, r)
		case p == "/api/visitors/stream" && r.Method == http.MethodGet:
			m.handleVisitorsStream(w, r)
		case p == "/api/opencode/stream" && r.Method == http.MethodGet:
			m.handleOpencodeStream(w, r)
		case p == "/api/logs/stream" && r.Method == http.MethodGet:
			m.handleLogsStream(w, r)
		case p == "/api/logs/download" && r.Method == http.MethodGet:
			m.handleDownloadLog(w, r)
		case p == "/api/logs/archives" && r.Method == http.MethodGet:
			m.handleLogArchives(w, r)
		case p == "/api/logs/archive" && r.Method == http.MethodGet:
			m.handleLogArchive(w, r)
		case p == "/api/logs/client" && r.Method == http.MethodPost:
			m.handleClientLog(w, r)
		// 模型供应商（控制台插件 opencode-fnos-provider 的后端，见 providers.go）：
		// 直接读写 opencode 的 opencode.json，改完需要重启 opencode 才生效。
		case p == "/api/providers" && r.Method == http.MethodGet:
			m.handleProviders(w, r)
		case p == "/api/providers/save" && r.Method == http.MethodPost:
			m.handleProviderSave(w, r)
		case p == "/api/providers/delete" && r.Method == http.MethodPost:
			m.handleProviderDelete(w, r)
		case p == "/api/providers/models" && r.Method == http.MethodPost:
			m.handleProviderModels(w, r)
		case p == "/api/update/status" && r.Method == http.MethodGet:
			m.handleUpdateStatus(w, r)
		case p == "/api/update/check" && r.Method == http.MethodPost:
			m.handleUpdateCheck(w, r)
		case p == "/api/update/stream" && r.Method == http.MethodGet:
			m.handleUpdateStream(w, r)
		// opencode 服务多版本：列表 / 下载安装 / 取消 / 删除 / 切换（见 server.go）
		case p == "/api/opencode/versions" && r.Method == http.MethodGet:
			m.handleOpencodeVersions(w, r)
		case p == "/api/opencode/versions/notes" && r.Method == http.MethodGet:
			m.handleOpencodeVersionNotes(w, r)
		case p == "/api/opencode/versions/install" && r.Method == http.MethodPost:
			m.handleOpencodeVersionInstall(w, r)
		case p == "/api/opencode/versions/cancel" && r.Method == http.MethodPost:
			m.handleOpencodeVersionCancel(w, r)
		case p == "/api/opencode/versions/ack" && r.Method == http.MethodPost:
			m.handleOpencodeVersionAck(w, r)
		case p == "/api/opencode/versions/delete" && r.Method == http.MethodPost:
			m.handleOpencodeVersionDelete(w, r)
		case p == "/api/opencode/versions/switch" && r.Method == http.MethodPost:
			m.handleOpencodeVersionSwitch(w, r)
		// DeepSeek 官方账号（控制台侧完成授权，见 account.go）
		case p == "/api/account" && r.Method == http.MethodGet:
			m.handleAccountStatus(w, r)
		case p == "/api/account/login/start" && r.Method == http.MethodPost:
			m.handleAccountLoginStart(w, r)
		case p == "/api/account/login/status" && r.Method == http.MethodGet:
			m.handleAccountLoginStatus(w, r)
		case p == "/api/account/login/complete" && r.Method == http.MethodPost:
			m.handleAccountLoginComplete(w, r)
		case p == "/api/account/login/cancel" && r.Method == http.MethodPost:
			m.handleAccountLoginCancel(w, r)
		case p == "/api/account/logout" && r.Method == http.MethodPost:
			m.handleAccountLogout(w, r)
		case p == "/api/account/switch" && r.Method == http.MethodPost:
			m.handleAccountSwitch(w, r)
		case p == "/api/account/remove" && r.Method == http.MethodPost:
			m.handleAccountRemove(w, r)
		// OAuth 回调：浏览器/本地转发把 ?code=&state= 送到这里（自留路径，不转发给 opencode）
		case p == accountCallbackPath && r.Method == http.MethodGet:
			m.handleAccountCallback(w, r)
		case strings.HasPrefix(p, "/api/fnos/"):
			m.handleFnos(w, r)
		default:
			m.serveSPA(w, r, spaPath(p))
		}
	})
	return auditMiddleware(logAPIFailures(base, aliasHandler(m.renv.AdminBaseAlias, base, mux)))
}

// aliasHandler 把网关前缀（gatewayPrefix）别名改写成应用实际使用的 base URL。
// 飞牛网关可能按浏览器 URL 转发，也可能按 gatewayPrefix 转发；两种路径都接受。
func aliasHandler(alias, base string, h http.Handler) http.Handler {
	alias = strings.TrimRight(strings.TrimSpace(alias), "/")
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if alias == "" || base == "" || alias == base {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		suffix, ok := stripPathPrefix(r.URL.Path, alias)
		if !ok {
			h.ServeHTTP(w, r)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = base + suffix
		if raw := r.URL.RawPath; raw != "" {
			if rawSuffix, ok := stripPathPrefix(raw, alias); ok {
				r2.URL.RawPath = base + rawSuffix
			} else {
				r2.URL.RawPath = ""
			}
		}
		h.ServeHTTP(w, r2)
	})
}

func stripPathPrefix(p, prefix string) (string, bool) {
	if p == prefix {
		return "", true
	}
	if strings.HasPrefix(p, prefix+"/") {
		return p[len(prefix):], true
	}
	return "", false
}

// statusBodyCap 是失败审计截留响应体的上限：错误 body 很短（code + 一句话），
// 512 字节足够，也避免把流式响应整个吃进内存。
const statusBodyCap = 512

// statusRecorder 记录状态码，并在失败时截留一小段响应体。
//
// 必须转发 Flush / Hijack：SSE（sse.go 的 sseByteCounter 是同一套路）靠类型断言拿
// 这两个接口，包一层不转发就会把它们弄坏。
type statusRecorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	if room := statusBodyCap - s.body.Len(); room > 0 {
		if len(p) > room {
			s.body.Write(p[:room])
		} else {
			s.body.Write(p)
		}
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijack not supported")
	}
	return hj.Hijack()
}

// logAPIFailures 给 `/api/*` 加一层失败审计：失败请求统一写一条日志
// （4xx → WARN，5xx → ERROR），带上方法、路径、状态码与响应体里的错误文案。
//
// 为什么用中间件而不是在 writeErr* 里记：控制台有 130+ 处错误出口，逐个补既容易
// 漏、也会把业务代码淹掉；这里只认最终结果，以后新增的接口自动覆盖。
//
// 不记录 opencode 反代（`/opencode/*`）与静态资源：前者是 opencode 自己的 4xx/5xx，
// 后者是浏览器要资源的 404，都不属于「控制台操作失败」。
func logAPIFailures(base string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if base != "" && strings.HasPrefix(p, base) {
			p = strings.TrimPrefix(p, base)
			if p == "" {
				p = "/"
			}
		}
		if !strings.HasPrefix(p, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w}
		started := time.Now()
		next.ServeHTTP(rec, r)
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		// 慢请求也要留痕：接口卡了 10 秒但最后是 200，只记失败的话日志里什么都看不到，
		// 「添加/移除目录要等 10 秒」这类问题就没法定位。SSE 长连接不算（断开时必然超时）。
		if d := time.Since(started); d >= time.Second && !strings.HasSuffix(p, "/stream") {
			logWarn("[api] slow %s %s -> %d in %s", r.Method, p, status, d.Round(time.Millisecond))
		}
		body := strings.TrimSpace(rec.body.String())
		// 200 + {"ok":false} 也是一次失败：飞牛的 /api/fnos/* 就是这么回报的。
		if status < 400 && !strings.HasPrefix(body, "{") {
			return
		}
		if status < 400 && !strings.Contains(body, "\"ok\":false") {
			return
		}
		detail := apiFailureDetail(body, status)
		if status >= 500 {
			logError("[api] %s %s -> %d %s", r.Method, p, status, detail)
			return
		}
		logWarn("[api] %s %s -> %d %s", r.Method, p, status, detail)
	})
}

// apiFailureDetail 把错误 body 压成一行：优先取 code + error，取不到就用原文。
func apiFailureDetail(body string, status int) string {
	var payload struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err == nil && payload.Error != "" {
		if payload.Code != "" {
			return payload.Code + ": " + payload.Error
		}
		return payload.Error
	}
	if body != "" {
		return body
	}
	return http.StatusText(status)
}

func spaPath(p string) string {
	if p == "/" || p == "" {
		return "/index.html"
	}
	if path.Ext(p) == "" {
		return "/index.html"
	}
	return p
}

// serveOpencodeSocket 启动独立的 opencode 入口 socket。为空时表示沿用旧部署：
// opencode 仍挂在控制台入口的 <AdminBaseURL>/opencode 下，不额外监听。
func serveOpencodeSocket(m *AdminMux) error {
	if m.opencodeUI == nil || strings.TrimSpace(m.renv.OpencodeSock) == "" {
		return nil
	}
	renv := m.renv
	os.Remove(renv.OpencodeSock)
	if dir := filepath.Dir(renv.OpencodeSock); dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	ln, err := netListen("unix", renv.OpencodeSock)
	if err != nil {
		return err
	}
	if e := os.Chmod(renv.OpencodeSock, 0660); e != nil {
		logError("[admin] chmod socket %s: %v", renv.OpencodeSock, e)
	}
	h := aliasHandler(renv.OpencodeBaseAlias, strings.TrimRight(renv.OpencodeBaseURL, "/"), m.opencodeUI)
	srv := &http.Server{Handler: withRecover(h)}
	go func() {
		<-stopCh
		srv.Close()
	}()
	return srv.Serve(ln)
}

func serveAdminSocket(m *AdminMux) error {
	renv := m.renv
	os.Remove(renv.AdminSock)
	if dir := filepath.Dir(renv.AdminSock); dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	ln, err := netListen("unix", renv.AdminSock)
	if err != nil {
		return err
	}
	if e := os.Chmod(renv.AdminSock, 0660); e != nil {
		logError("[admin] chmod socket %s: %v", renv.AdminSock, e)
	}
	h := m.buildHandler()
	srv := &http.Server{Handler: withRecover(h)}
	go func() {
		<-stopCh
		srv.Close()
	}()
	return srv.Serve(ln)
}

type convertPathReq struct {
	Paths    []string `json:"paths"`
	Language string   `json:"language"`
}

func (m *AdminMux) handleConvertPath(w http.ResponseWriter, r *http.Request) {
	var req convertPathReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "请求格式错误: %s", "detail", err.Error())
		return
	}
	if len(req.Paths) == 0 {
		writeJSON(w, map[string]interface{}{"ok": true, "result": []map[string]string{}})
		return
	}

	// 路径转换只用来把 fnOS 路径与 OpenCode 工作区互相映射做界面辅助展示。
	// fnOS 的 trim.file.convertPath 对不存在的路径、无 token 的服务进程等会返回
	// code=200006（Internal Error）；这不是用户操作失败，降级返回空结果即可，
	// 不要报 500 污染日志，也不要让前端弹错误提示。
	var result []map[string]string
	var err error
	if m.fnos == nil {
		err = errors.New("fnOS 客户端未初始化")
	} else {
		result, err = m.fnos.ConvertPath(req.Paths, req.Language)
	}
	if err != nil {
		m.convertPathWarnOnce.Do(func() {
			logWarn("[convert-path] 路径转换不可用，已降级为空结果（仅提示一次）: %v", err)
		})
		writeJSON(w, map[string]interface{}{"ok": true, "result": []map[string]string{}, "degraded": true})
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "result": result})
}

// --- 版本检测 API ---

// handleUpdateStatus 返回当前 opencode、插件市场与增强插件的版本检测结果。
func (m *AdminMux) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	snap := m.update.snapshot()
	writeJSON(w, map[string]interface{}{
		"ok":       true,
		"opencode": snap[updateKindOpencode],
		// server 是 opencode 服务多版本的快照（列表 + 选中 + 安装进度），见 server.go。
		"server": m.update.server.snapshot(),
	})
}

// handleUpdateCheck 执行一次手动检查更新（“检查更新”按钮）并返回最新结果。
// 同步执行：前端在拿到响应后即可依据结果提示“暂无更新”或显示红点。
// 检测对象只有 opencode：它走 npm 镜像源的版本列表（见 server.go 的 refreshVersions）。
//
// 手动检查一律强制刷新 opencode 版本列表：用户点「检查更新」时看到的是缓存里那份
// 可能已过期的列表（TTL 5 分钟），而 opencode 的发布节奏很快。
func (m *AdminMux) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if err := m.update.server.refreshVersions(true); err != nil {
		logWarn("[opencode] version list refresh failed during manual check: %v", err)
	}
	m.update.checkOnce()
	snap := m.update.snapshot()
	writeJSON(w, map[string]interface{}{
		"ok":       true,
		"opencode": snap[updateKindOpencode],
		"server":   m.update.server.snapshot(),
	})
}

// handleUpdateStream 通过 SSE 推送更新检测结果变更（opencode / 市场 / 增强插件三份）。
func (m *AdminMux) handleUpdateStream(w http.ResponseWriter, r *http.Request) {
	setSSEHeaders(w)
	ctx := r.Context()
	send := func() {
		sseSend(w, "update", sseJSON(map[string]interface{}{
			"opencode": m.update.getStatus(updateKindOpencode),
			// opencode 版本列表与安装进度（server.go）：下载/安装 opencode 版本时前端靠这一帧
			// 实时刷新对应行的进度，不额外开一条 SSE 通道。
			"server": m.update.server.snapshot(),
		}))
	}
	send() // 初始快照
	ch, unsub := m.update.subscribe()
	defer unsub()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ch:
			send()
		case <-keepalive.C:
			// 心跳：写一行 SSE 注释，保证「始终有字节下行」。此前这里是个空分支，
			// 空闲时零字节：fnOS 网关 nginx（location /app/ 下 proxy_read_timeout
			// 300s）会在 5 分钟后判定上游超时并掐断长连接，前端在重连前收不到任何
			// 更新进度——下载明明在进行，页面却一直停在 0%（注释行不触发前端事件，
			// 仅用于保活）。
			ssePing(w)
		}
	}
}

// --- opencode 服务版本管理 API（见 server.go） ---

// handleOpencodeVersions 返回 opencode 版本快照：可选版本列表（镜像源，已过滤 0.1.7-alpha.1
// 之前的）、本地已安装版本、当前选中版本、以及正在进行的安装进度。
//
// refresh=1 时强制联网刷新版本列表（弹窗里的「刷新」按钮）；默认只在缓存过期时拉。
func (m *AdminMux) handleOpencodeVersions(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("refresh") == "1"
	if force {
		if err := m.update.server.refreshVersions(true); err != nil {
			// 列表拉取失败不算致命：下面照常返回本地已安装版本 + Error 字段。
			logWarn("[opencode] refresh versions failed: %v", err)
		}
	}
	writeJSON(w, map[string]interface{}{
		"ok":        true,
		"server":    m.update.server.snapshot(),
		"refreshed": force,
	})
}

// handleOpencodeVersionInstall 启动下载并安装某个 opencode 版本（异步，进度经 SSE 推送）。
func (m *AdminMux) handleOpencodeVersionInstall(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Version == "" {
		writeErrU(w, http.StatusBadRequest, "err_need_version", "缺少 version")
		return
	}
	if err := m.update.server.Install(body.Version); err != nil {
		writeErrOperation(w, err)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "started": true, "version": body.Version})
}

// handleOpencodeVersionCancel 取消正在进行的 opencode 版本下载/安装，并清除安装目录与下载缓存。
func (m *AdminMux) handleOpencodeVersionCancel(w http.ResponseWriter, r *http.Request) {
	cancelled := m.update.server.CancelInstall()
	writeJSON(w, map[string]interface{}{"ok": true, "cancelled": cancelled})
}

// handleOpencodeVersionAck 收起「上一次安装的结果」（前端已把成功提示成 toast，或已关闭弹窗）。
//
// 为什么需要它：安装结果（done / error / cancelled）会作为终态留在内存里给前端显示，
// 而概览页切走会卸载、切回会重新挂载 —— 状态还在，前端就会把同一条成功提示再弹一次。
// 前端确认收到后调一次这个接口，终态即被清掉。
func (m *AdminMux) handleOpencodeVersionAck(w http.ResponseWriter, r *http.Request) {
	m.update.server.clearInstallState()
	writeJSON(w, map[string]interface{}{"ok": true})
}

// handleOpencodeVersionDelete 删除一个已安装的 opencode 版本目录（当前选中的版本不允许删除）。
func (m *AdminMux) handleOpencodeVersionDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Version == "" {
		writeErrU(w, http.StatusBadRequest, "err_need_version", "缺少 version")
		return
	}
	if err := m.update.server.Delete(body.Version); err != nil {
		writeErrOperation(w, err)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "deleted": body.Version})
}

// handleOpencodeVersionSwitch 切换到某个已安装的 opencode 版本：写配置 → 停 opencode → 用新版本启动。
// 后端不等 opencode 就绪（会话凭据由异步 captureOpencodeSession 换取），前端刷新后即可看到选中标记。
func (m *AdminMux) handleOpencodeVersionSwitch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Version == "" {
		writeErrU(w, http.StatusBadRequest, "err_need_version", "缺少 version")
		return
	}
	if err := m.update.server.Switch(body.Version); err != nil {
		writeErrOperation(w, err)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "switched": body.Version})
}

// handleOpencodeVersionNotes 返回某个 opencode 版本的更新日志（上游 anomalyco/opencode
// 的 GitHub Release 正文，见 server.go 的 LookupVersionNotes）。
//
// 为什么是「点开才查」的独立接口、而不是塞进版本列表快照：日志只在用户点版本号时才要看，
// 塞进列表会让每次刷新版本列表都多打一次 GitHub API（未认证限流 60 次/小时），而版本列表
// 是高频刷新的。整仓 release 拉一次后会按版本号缓存在 notesIndex 里，后续点击直接命中。
//
// available=false 表示「这次没取到」（断网 / 限流），与「取到了但该版本没有日志」
// （available=true + note 为空串）区分开，前端据此说不同的话。
//
// 只返回**这一个版本**的正文（原始 Markdown），不做跨版本汇总：用户点的是某一版，
// 想看的就是那一版改了什么。
func (m *AdminMux) handleOpencodeVersionNotes(w http.ResponseWriter, r *http.Request) {
	version := r.URL.Query().Get("version")
	// 版本号会被拼进 GitHub URL 的 tag，一律先过 validVersionArg（与安装/切换共用）。
	if !validVersionArg(version) {
		writeErrU(w, http.StatusBadRequest, "err_need_version", "缺少 version")
		return
	}
	notes, available := m.update.server.LookupVersionNotes(version)
	writeJSON(w, map[string]interface{}{
		"ok":        true,
		"version":   version,
		"available": available,
		"note":      notes.Note,
	})
}

// --- opencode 数据备份与恢复 API ---

// handleListOpencodeDataBackups 返回 opencode 数据备份列表（opencode-data-<版本>-<时间戳>.tar.gz）。
func (m *AdminMux) handleListOpencodeDataBackups(w http.ResponseWriter, r *http.Request) {
	backups, err := m.update.ListOpencodeDataBackups()
	if err != nil {
		writeErrU(w, http.StatusInternalServerError, "err_backup_list_failed", "读取备份列表失败: %s", "detail", err.Error())
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "backups": backups})
}

type delOpencodeDataReq struct {
	Name string `json:"name"`
}

// handleDeleteOpencodeDataBackup 删除一个 opencode 数据备份文件。
func (m *AdminMux) handleDeleteOpencodeDataBackup(w http.ResponseWriter, r *http.Request) {
	var body delOpencodeDataReq
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		writeErrU(w, http.StatusBadRequest, "err_need_name", "缺少 name")
		return
	}
	auditDescribe(r, "backup.delete", body.Name)
	if err := m.update.DeleteOpencodeDataBackup(body.Name); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "deleted": body.Name})
}

type opencodeDataRestoreReq struct {
	Name string `json:"name"`
}

// handleOpencodeDataRestore 触发 opencode 数据恢复（异步执行，前端通过 /api/opencode/data-restore/status 轮询）。
func (m *AdminMux) handleOpencodeDataRestore(w http.ResponseWriter, r *http.Request) {
	var body opencodeDataRestoreReq
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		writeErrU(w, http.StatusBadRequest, "err_need_name", "缺少 name")
		return
	}
	auditDescribe(r, "backup.restore", body.Name)
	dir := m.update.backupDir()
	fullPath := filepath.Join(dir, body.Name)
	if err := m.update.RestoreOpencodeData(fullPath); err != nil {
		writeErrOperation(w, err)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "started": true})
}

// handleOpencodeDataRestoreStatus 返回当前 opencode 数据恢复状态。
func (m *AdminMux) handleOpencodeDataRestoreStatus(w http.ResponseWriter, r *http.Request) {
	status := m.update.GetOpencodeRestoreStatus()
	writeJSON(w, map[string]interface{}{"ok": true, "status": status})
}

// handleBackupDir 返回统一备份目录的实际路径（供前端转换语义路径）。
//
// 语义（1.0.29 起）：AppConfig.BackupDir 直接存实际落点，最后一级恒为 opencode备份
// （normalizeBackupDir 对已是该名字的路径幂等）。选择器选 /a/b/c 时，前端先换算成
// /a/b/c/opencode备份 再提交，后端也再做一次归一化；GET 返回实际落点，前端直接展示。
// base 为兼容旧响应保留，现在与 path 相同。
func (m *AdminMux) handleBackupDir(w http.ResponseWriter, r *http.Request) {
	// POST 修改备份目录（空串 = 恢复默认）。修改时当场 mkdir + 写探测：备份包动辄
	// 数百 MB，等用户点了「备份」才发现目录不可写是最差体验。改完把旧目录里的备份
	// 产物搬到新目录（MigrateBackups：只认 opencode-data-*.tar.gz 与 .part，
	// 同盘 rename、跨盘复制后删源），搬不动的保留在原处并在响应里报告。
	if r.Method == http.MethodPost {
		var req struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErrU(w, http.StatusBadRequest, "err_config_format", "请求格式错误")
			return
		}
		auditDescribe(r, "backup.dir", strings.TrimSpace(req.Path))
		// 备份正在写 .part、或恢复/更新正在跑时不能搬目录；锁一直持到迁移与授权清理
		// 结束，避免迁移过程中有新的备份写进旧目录。
		unlock, err := m.update.beginBackupDirChange()
		if err != nil {
			writeErrFrom(w, err, http.StatusConflict)
			return
		}
		defer unlock()

		// 迁移源：保存前解析出的“当前实际落点”（未配置时就是默认目录）。
		oldDir := m.update.BackupDir()
		// 授权清理要用到调用方 uid（审计/撤销授权都按用户维度）。
		uid := getUIDFromRequest(r)
		next := GetConfig()
		path := strings.TrimSpace(req.Path)
		if path == "" {
			next.BackupDir = ""
		} else {
			if !filepath.IsAbs(path) {
				writeErrU(w, http.StatusBadRequest, "err_backup_dir_absolute", "备份目录要填绝对路径（例如 /vol2/backup）")
				return
			}
			// 选择器可能返回 /a/b/c，也可能直接返回 /a/b/c/opencode备份；normalize
			// 对两种情况结果一致。配置、探测、授权保护都针对这个实际落点。
			clean := filepath.Clean(path)
			target := normalizeBackupDir(clean)
			if err := os.MkdirAll(target, 0755); err != nil {
				writeErrU(w, http.StatusBadRequest, "err_backup_dir_create", "无法创建备份目录：%s", "detail", err.Error())
				return
			}
			probe := filepath.Join(target, ".opencodeconsole-write-test")
			if err := os.WriteFile(probe, []byte("ok"), 0644); err != nil {
				writeErrU(w, http.StatusBadRequest, "err_backup_dir_write", "备份目录不可写：%s", "detail", err.Error())
				return
			}
			os.Remove(probe)
			next.BackupDir = target
		}
		if err := SaveConfig(m.renv, &next, true); err != nil {
			writeErrU(w, http.StatusInternalServerError, "err_save_failed", "保存失败: %s", "detail", err.Error())
			return
		}
		newDir := m.update.BackupDir()
		moved, failed := 0, []string{}
		if oldDir != newDir {
			moved, failed = m.update.MigrateBackups(oldDir, newDir)
		}
		// 把「既没有卡片、也不是备份落点 / 工作目录」的授权撤掉：改备份目录后旧目录就
		// 成了孤儿。这个平台调用可能等满 FnosClient 的 10 秒超时，不能放在保存响应前，
		// 也不能因此继续占着备份/恢复锁；迁移已经完成，撤销授权放后台重试即可。
		go func() {
			revoked := m.pruneOrphanGrants(uid)
			if len(revoked) > 0 {
				logInfo("[backup] revoked access for stale dir(s): %v", revoked)
			}
		}()
		logInfo("[backup] backup directory set to %q (empty = default), migrated %d file(s); orphan grant cleanup is async", next.BackupDir, moved)
		writeJSON(w, map[string]interface{}{
			"ok":       true,
			"path":     newDir,
			"base":     m.update.BackupBaseDir(),
			"default":  m.update.defaultBackupDir(),
			"migrated": moved,
			"failed":   failed,
		})
		return
	}
	writeJSON(w, map[string]interface{}{
		"ok":      true,
		"path":    m.update.BackupDir(),
		"base":    m.update.BackupBaseDir(),
		"default": m.update.defaultBackupDir(),
	})
}

// samePath 比较两个目录是否同一路径（清理尾斜杠与 . / .. 之后逐字比较）。
func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// containsDir 判断列表里是否已有该目录（按 samePath 归一化比较）。
func containsDir(list []string, dir string) bool {
	for _, p := range list {
		if samePath(p, dir) {
			return true
		}
	}
	return false
}

// dirContainsPath 判断 child 是否在 parent 之下（不含相等）。用于「添加目录」时阻止
// 同一批工作目录卡出现父子嵌套：/a 和 /a/b 同时存在会让 opencode 的目录入口互相包含，
// 用户也分不清该选哪个。主目录/备份目录不是 Cards，不受这个限制。
func dirContainsPath(parent, child string) bool {
	parent, child = filepath.Clean(parent), filepath.Clean(child)
	if parent == "" || child == "" || parent == child {
		return false
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil || rel == "." || rel == ".." {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// pathsOverlap 判断两个目录是否存在父子关系（相等不算）。相等路径仍允许重复添加，
// 保持旧版「同一路径可以有多张卡」的行为。
func pathsOverlap(a, b string) bool {
	return dirContainsPath(a, b) || dirContainsPath(b, a)
}

// findOverlappingCard 返回与新路径存在父子关系的第一张卡。只检查 Cards，不检查主目录
// 或备份目录：后两者是固定角色，用户明确允许它们与工作目录相同/嵌套。
func findOverlappingCard(cards []DirectoryCard, path string) (DirectoryCard, bool) {
	for _, c := range cards {
		if c.Path != "" && pathsOverlap(c.Path, path) {
			return c, true
		}
	}
	return DirectoryCard{}, false
}
