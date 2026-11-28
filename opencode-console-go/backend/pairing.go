package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

// 配对（Pair a device）：
//
// opencode 桌面端 / 手机 App 通过一次性配对码接入一个正在跑的 opencode 服务。流程与
// 官方 `opencode pair` 完全一致：
//
//	POST /api/pair          → {code, expires_in}（码 5 分钟、一次有效）
//	GET  /auth/connect/<码>  → 浏览器拿会话 cookie 并 302 回首页；JSON 客户端拿 {token}
//	GET  /api/info          → 服务版本与可访问地址（urls）
//
// 二维码载荷是 `{"code": "...", "urls": [...]}`，官方 CLI 与桌面端扫的就是这个格式。
//
// 前提：客户端要能直接连到 opencode 端口。opencode 默认只绑 127.0.0.1，所以配对必须
// 先打开「局域网直连」（见 handleSetLanDirect），否则 urls 里只有回环地址，配对码
// 只能被本机使用。

// ocAPIBase 返回控制台访问 opencode 用的回环地址。
func (m *AdminMux) ocAPIBase() string {
	return fmt.Sprintf("http://127.0.0.1:%d", GetConfig().OpencodePort)
}

// ocAPICall 向本机 opencode 发起一次带凭据的请求。
//
// 凭据是启动日志里捕获的 server password，用 Basic opencode:<password>（与反代注入
// 的完全一致）。opencode 只认 Basic / auth_token / 会话 cookie，不认 Bearer。
func (m *AdminMux) ocAPICall(method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, m.ocAPIBase()+path, body)
	if err != nil {
		return nil, err
	}
	if pw := m.opencode.Token(); pw != "" {
		req.SetBasicAuth("opencode", pw)
	}
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 12 * time.Second}
	return client.Do(req)
}

// ocServerInfo 是 opencode `GET /api/info` 的子集（只取配对用得到的字段）。
type ocServerInfo struct {
	Version  string   `json:"version"`
	Pid      int      `json:"pid"`
	Hostname string   `json:"hostname"`
	URLs     []string `json:"urls"`
}

// fetchOcInfo 读取 opencode 的 server info。路径在不同版本间变过（2.4 是 /api/info，
// 早期版本是 /api/server/info），两个都试 —— 只试一个的话，老版本上这一步会失败，
// 配对码虽然拿到了却没有可用地址，界面就只剩一条「没有地址」的提示。
func (m *AdminMux) fetchOcInfo() (*ocServerInfo, error) {
	var lastErr error
	for _, path := range []string{"/api/info", "/api/server/info"} {
		resp, err := m.ocAPICall(http.MethodGet, path, nil)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			lastErr = fmt.Errorf("GET %s: HTTP %d %s", path, resp.StatusCode, shortenText(string(body), 160))
			continue
		}
		var info ocServerInfo
		if err := json.Unmarshal(body, &info); err != nil {
			lastErr = fmt.Errorf("GET %s: 无法解析响应: %w", path, err)
			continue
		}
		return &info, nil
	}
	return nil, lastErr
}

// issuePairCode 申请一次性配对码。路径在不同 opencode 版本间变过（/api/pair 与
// /api/server/pair），按顺序试，取第一个 2xx 且带 code 的响应。
func (m *AdminMux) issuePairCode() (string, int, error) {
	candidates := []struct{ method, path string }{
		{http.MethodPost, "/api/pair"},
		{http.MethodPost, "/api/server/pair"},
	}
	var lastErr error
	for _, c := range candidates {
		resp, err := m.ocAPICall(c.method, c.path, nil)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			lastErr = fmt.Errorf("%s %s: HTTP %d %s", c.method, c.path, resp.StatusCode, shortenText(string(body), 160))
			continue
		}
		var pr struct {
			Code      string `json:"code"`
			ExpiresIn int    `json:"expires_in"`
		}
		if err := json.Unmarshal(body, &pr); err != nil || pr.Code == "" {
			lastErr = fmt.Errorf("%s %s: 响应格式不符: %s", c.method, c.path, shortenText(string(body), 160))
			continue
		}
		if pr.ExpiresIn <= 0 {
			pr.ExpiresIn = 300
		}
		return pr.Code, pr.ExpiresIn, nil
	}
	return "", 0, lastErr
}

// pairWaitMax 是「等隧道地址」的上限。公网地址就绪前前端先用局域网地址出码，
// 再靠 /api/pair/status 轮询自动升级，所以单次请求没必要等满 5 分钟。
const pairWaitMax = 30 * time.Second

// waitOpencodeListen 等 opencode 的 HTTP 端口开始接受连接。
//
// 为什么需要：Start() 只负责 fork 子进程，返回时进程号已经有了，但「进程启动」到
// 「HTTP 监听就绪」之间还有一个窗口。service 模式下密码在启动前就写进 token，
// 所以拿到码之前只等 token 是不够的 —— 第一次点「生成配对码」会在这个窗口里
// POST /api/server/pair，得到 `dial tcp 127.0.0.1:14567: connect: connection refused`。
// 这里用 TCP 连接做探活：能连上就说明监听已就绪，再申请配对码。
func (m *AdminMux) waitOpencodeListen(timeout time.Duration) error {
	addr := fmt.Sprintf("127.0.0.1:%d", GetConfig().OpencodePort)
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		conn, err := net.DialTimeout("tcp", addr, 400*time.Millisecond)
		if err == nil {
			conn.Close()
			return nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return fmt.Errorf("等待 opencode 监听 %s 超时: %w", addr, lastErr)
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// pairOptions 是 POST /api/pair 与 /api/pair/quick 的请求体。两个接口都允许空体：
// 旧前端调用 api.pair() 时什么都不发，不能因此报 400。
type pairOptions struct {
	// WaitSeconds 是前台等隧道地址的秒数；0 表示用接口默认值。
	WaitSeconds int `json:"waitSeconds"`
	// Restart 预留：false 表示「不要重启 opencode，只生成当前状态下的码」。
	// 现在前端不传，接口按「配置改了才重启」自己判断。
	Restart *bool `json:"restart"`
}

// decodePairOptions 宽容地读取请求体：空体 / 非 JSON 一律当作默认值。
func decodePairOptions(r *http.Request) pairOptions {
	opts := pairOptions{}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&opts)
	}
	if opts.WaitSeconds < 0 {
		opts.WaitSeconds = 0
	}
	if max := int(pairWaitMax / time.Second); opts.WaitSeconds > max {
		opts.WaitSeconds = max
	}
	return opts
}

// pairResult 是配对接口的响应体（前端渲染二维码 / 链接 / 倒计时）。
// 字段名与前端 PairResult 一一对应；两个地址数组必须**永远非 nil**——Go 的 nil slice
// 会序列化成 null，前端 `pair.links.length` 直接抛错，整页变白。
type pairResult struct {
	Code      string   `json:"code"`
	ExpiresIn int      `json:"expiresIn"`
	URLs      []string `json:"urls"`
	Links     []string `json:"links"`
	Payload   string   `json:"payload"`
	QR        string   `json:"qr"`
	LanDirect bool     `json:"lanDirect"`
	Warning   string   `json:"warning,omitempty"`
	// 以下字段供「一键配对」与地址自动升级（/api/pair/status）使用。
	TunnelURL     string `json:"tunnelURL,omitempty"`
	TunnelPending bool   `json:"tunnelPending,omitempty"`
	Restarted     bool   `json:"restarted,omitempty"`
	EnabledRemote bool   `json:"enabledRemote,omitempty"`
	TookMs        int    `json:"tookMs,omitempty"`
}

// handlePair 生成一次性配对码，并把「客户端可用的地址 + 配对链接 + 二维码」一起返回。
//
// 只发码、不改变任何配置：远程访问没开时返回局域网地址 + warning（旧行为，保持兼容）。
// 设置页主按钮走的是 handlePairQuick —— 那里会自动开远程访问并在需要时重启。
func (m *AdminMux) handlePair(w http.ResponseWriter, r *http.Request) {
	if !m.opencode.Running() {
		writeErrU(w, http.StatusConflict, "err_pair_not_running",
			"opencode 未运行，无法生成配对码：请先在概览页启动服务")
		return
	}
	if m.opencode.Token() == "" {
		writeErrU(w, http.StatusServiceUnavailable, "err_pair_no_password",
			"尚未捕获到 opencode 的服务密码：请等待服务就绪，或在概览页重启一次")
		return
	}
	opts := decodePairOptions(r)
	// 服务可能刚启动/刚重启：端口还没监听时申请配对码会直接 connection refused。
	if err := m.waitOpencodeListen(5 * time.Second); err != nil {
		writeErrU(w, http.StatusBadGateway, "err_pair_issue_failed", "opencode 尚未就绪：%s", "detail", err.Error())
		return
	}
	code, expiresIn, err := m.issuePairCode()
	if err != nil {
		writeErrU(w, http.StatusBadGateway, "err_pair_issue_failed",
			"无法从 opencode 获取配对码：%s", "detail", err.Error())
		return
	}
	writeJSON(w, m.pairSnapshot(code, expiresIn, r, time.Duration(opts.WaitSeconds)*time.Second))
}

// handlePairQuick 是设置页「生成配对码」的一键流程：
//
//	开启远程访问（幂等）→ 需要时重启 opencode（带 --service）→ 等 token → 申请配对码
//	→ 最多等几秒隧道地址 → 返回二维码
//
// 与旧流程的区别：用户不再需要先手动打开「公网访问」、再点「应用重启」、再回来点
// 「生成配对码」等一分钟。配置本来就开着的常见情况下不重启，直接出码。
func (m *AdminMux) handlePairQuick(w http.ResponseWriter, r *http.Request) {
	opts := decodePairOptions(r)

	// 串行化：两次点击若并发进入，会各自判断 remoteAtStart=false 然后各重启一次，
	// 第二次把第一次刚建好的隧道进程又杀掉，二维码地址反复变。
	if !m.pairMu.TryLock() {
		writeErrU(w, http.StatusConflict, "err_pair_busy", "正在准备配对，请稍候再试")
		return
	}
	defer m.pairMu.Unlock()

	started := time.Now()
	cfg := GetConfig()
	enabledNow := false
	if !cfg.RemoteTunnel {
		cfg.RemoteTunnel = true
		if cfg.RemoteRoute == "" {
			route, err := newRemoteRoute()
			if err != nil {
				writeErrU(w, http.StatusInternalServerError, "err_save_failed",
					"生成隧道地址失败: %s", "detail", err.Error())
				return
			}
			cfg.RemoteRoute = route
		}
		if err := SaveConfig(m.renv, &cfg, true); err != nil {
			writeErrU(w, http.StatusInternalServerError, "err_save_failed",
				"保存配置失败: %s", "detail", err.Error())
			return
		}
		enabledNow = true
		logInfo("[opencode] remote access enabled automatically for pairing")
	}

	restarted := false
	if m.opencode.Running() {
		if enabledNow || !m.opencode.RemoteAtStart() {
			if err := m.restartOpencode(); err != nil {
				if errors.Is(err, errNoOpencodeVersion) {
					writeErrU(w, http.StatusConflict, "err_no_opencode_version",
						"未安装 opencode 服务：请先在控制台「概览」页的版本列表里下载一个版本，再点「切换」，然后回到这里生成配对码")
					return
				}
				writeErrU(w, http.StatusInternalServerError, "err_pair_restart_failed",
					"重启 opencode 失败：%s", "detail", err.Error())
				return
			}
			restarted = true
		}
	} else {
		if err := m.opencode.Start(); err != nil {
			// 同上：不把英文的 errNoOpencodeVersion 原样丢给用户（提示还会很长、撑破 toast）。
			if errors.Is(err, errNoOpencodeVersion) {
				writeErrU(w, http.StatusConflict, "err_no_opencode_version",
					"未安装 opencode 服务：请先在控制台「概览」页的版本列表里下载一个版本，再点「切换」，然后回到这里生成配对码")
				return
			}
			writeErrU(w, http.StatusInternalServerError, "err_pair_start_failed",
				"启动 opencode 失败：%s", "detail", err.Error())
			return
		}
		go captureOpencodeSession(m.opencode)
		m.update.RefreshMarketAfterOpencodeStart()
		restarted = true
	}

	// service 模式下密码在启动前就写进配置与 token，这里是秒级就绪；普通模式要等
	// 启动日志里的 token，给 10 秒余量。
	if m.opencode.Token() == "" {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) && m.opencode.Token() == "" {
			time.Sleep(300 * time.Millisecond)
		}
	}
	if m.opencode.Token() == "" {
		writeErrU(w, http.StatusServiceUnavailable, "err_pair_no_password",
			"尚未拿到 opencode 的服务密码：请稍后再试一次")
		return
	}

	// 重启/启动返回时子进程已经 fork，但监听可能还没就绪；先探活再申请配对码，
	// 否则首次点击会拿到 connection refused（见 waitOpencodeListen）。
	if err := m.waitOpencodeListen(20 * time.Second); err != nil {
		writeErrU(w, http.StatusBadGateway, "err_pair_issue_failed",
			"opencode 尚未就绪：%s", "detail", err.Error())
		return
	}

	code, expiresIn, err := m.issuePairCode()
	if err != nil {
		writeErrU(w, http.StatusBadGateway, "err_pair_issue_failed",
			"无法从 opencode 获取配对码：%s", "detail", err.Error())
		return
	}

	// 默认只等 8 秒：首次开隧道要签发证书（约 1 分钟），不能把请求挂住；
	// 前端拿到 tunnelPending 后每 2 秒轮询 /api/pair/status，地址就绪自动换码。
	wait := time.Duration(opts.WaitSeconds) * time.Second
	if wait == 0 {
		wait = 8 * time.Second
	}
	res := m.pairSnapshot(code, expiresIn, r, wait)
	res.Restarted = restarted
	res.EnabledRemote = cfg.RemoteTunnel
	res.TookMs = int(time.Since(started) / time.Millisecond)
	writeJSON(w, res)
}

// handlePairStatus 用同一个配对码重算地址与二维码（不换码）。前端在 tunnelPending
// 期间轮询它，https 地址一出现就把二维码/链接换掉，用户不需要点「重新生成」。
func (m *AdminMux) handlePairStatus(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		writeErrU(w, http.StatusBadRequest, "err_need_code", "缺少配对码")
		return
	}
	writeJSON(w, m.pairSnapshot(code, 0, r, 0))
}

// pairSnapshot 按当前状态组装一份配对响应。wait>0 时前台等隧道地址最多 wait。
// 同一个 code 可以重复调用：只重算地址/链接/二维码，不重新申请码。
func (m *AdminMux) pairSnapshot(code string, expiresIn int, r *http.Request, wait time.Duration) pairResult {
	cfg := GetConfig()
	res := pairResult{
		Code: code, ExpiresIn: expiresIn, LanDirect: cfg.LanDirect,
		// 非 nil：见 pairResult 的说明（nil slice → null → 前端整页崩）
		URLs: []string{}, Links: []string{},
	}
	info, _ := m.fetchOcInfo()

	// 公网隧道优先：开了隧道就用 https 地址（任意网络可达），不再列局域网地址。
	tunnel := ""
	if cfg.RemoteTunnel {
		tunnel = m.opencode.TunnelURL()
		if tunnel == "" && info != nil {
			if u := tunnelFromURLs(info.URLs); u != "" {
				tunnel = u
				m.opencode.setTunnelURL(u)
			}
		}
		if tunnel == "" && wait > 0 {
			tunnel = m.opencode.WaitTunnelURL(cfg.OpencodePort, wait)
		}
	}
	res.TunnelURL = tunnel
	res.TunnelPending = cfg.RemoteTunnel && tunnel == ""

	var urls []string
	if tunnel != "" {
		urls = []string{tunnel}
	} else if cfg.RemoteTunnel {
		// 远程访问开着、隧道还没就绪：**不**回退到局域网地址。桌面端点「Pair a
		// device」后只显示 “Setting up remote access…”，拿到公网地址才出二维码；
		// 先给一个局域网码，用户会以为「要再点一次重新生成才出公网」，换到移动网络
		// 后那个码还会直接失效。前端在 tunnelPending 期间也只显示等待面板。
	} else {
		// 只保留客户端真正连得到的地址：回环地址对别的设备没有意义。
		seen := map[string]bool{}
		if info != nil {
			for _, u := range info.URLs {
				u = strings.TrimRight(strings.TrimSpace(u), "/")
				if u == "" || seen[u] {
					continue
				}
				if isLoopbackURL(u) {
					continue
				}
				seen[u] = true
				urls = append(urls, u)
			}
		}
		// 多网卡的机器（飞牛常见：两条 LAN、或 LAN + 无线）会让 opencode 的 /api/info 返回
		// 好几个地址，界面上就是几行几乎一样的链接。优先只保留「当前访问控制台用的那个
		// IP」——用户从 192.168.6.200 打开控制台，配对就给他 192.168.6.200 这一条；
		// 匹配不上（例如经网关域名访问）时才把所有地址都列出来。
		if host := requestHostIP(r); host != "" {
			var matched []string
			for _, u := range urls {
				if urlHost(u) == host {
					matched = append(matched, u)
				}
			}
			if len(matched) > 0 {
				urls = matched
			}
		}
	}
	// 注意：urls 为 nil 时不能直接赋给 res.URLs（会序列化成 null）。上面初始化用了
	// 空切片，这里只在有值时覆盖。
	if urls != nil {
		res.URLs = urls
	}
	if len(urls) > 0 {
		for _, u := range urls {
			res.Links = append(res.Links, u+"/auth/connect/"+code)
		}
		payload, _ := json.Marshal(map[string]interface{}{"code": code, "urls": urls})
		res.Payload = string(payload)
		// 二维码与官方 CLI 同载荷（{code, urls}），桌面端 / 手机 App 直接扫。
		if png, err := qrcode.Encode(res.Payload, qrcode.Medium, 512); err == nil {
			res.QR = "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
		}
	} else if cfg.RemoteTunnel {
		res.Warning = "远程访问正在建立：首次签发证书约需一分钟，地址就绪后这里会自动显示二维码；如果一直不出现，请检查 NAS 能否访问外网。"
	} else {
		res.Warning = "opencode 目前只监听 127.0.0.1，配对码只能被本机使用。要配对其他设备，请先打开「公网访问」并重启 opencode（开启后局域网也会同时放开）。"
	}
	return res
}

// tunnelFromURLs 从 /api/info 的地址里挑出 OpenTunnel 地址。
func tunnelFromURLs(urls []string) string {
	for _, u := range urls {
		if strings.Contains(u, ".opentunnel.") {
			return strings.TrimRight(strings.TrimSpace(u), "/")
		}
	}
	return ""
}

// handleSetLanDirect 开关「允许局域网直连」（opencode --hostname 0.0.0.0）。
//
// 只写配置：绑定地址在进程 exec 时就固定了，运行中的 opencode 不受影响，需要重启
// 才生效（响应里的 restartRequired 让界面提示）。
func (m *AdminMux) handleSetLanDirect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On bool `json:"on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrU(w, http.StatusBadRequest, "err_config_format", "请求格式错误")
		return
	}
	next := GetConfig()
	if next.LanDirect != req.On {
		next.LanDirect = req.On
		if err := SaveConfig(m.renv, &next, true); err != nil {
			writeErrU(w, http.StatusInternalServerError, "err_save_failed", "保存失败: %s", "detail", err.Error())
			return
		}
		logInfo("[opencode] lan direct %v (opencode restart required to apply)", req.On)
	}
	running := m.opencode.Running()
	writeJSON(w, map[string]interface{}{
		"ok":              true,
		"lanDirect":       req.On,
		"running":         running,
		"restartRequired": running,
	})
}

// isLoopbackURL 判断一个 http(s) 地址是不是回环地址（127.x / ::1 / localhost）。
func isLoopbackURL(raw string) bool {
	s := strings.ToLower(raw)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	host := s
	if strings.HasPrefix(s, "[") { // [::1]:13080
		if i := strings.IndexByte(s, ']'); i >= 0 {
			host = s[1:i]
		}
	} else if i := strings.LastIndexByte(s, ':'); i >= 0 {
		host = s[:i]
	}
	host = strings.Trim(host, "[]")
	return host == "localhost" || host == "::1" || strings.HasPrefix(host, "127.")
}

// requestHostIP 取当前请求 Host 里的主机部分（去掉端口与 IPv6 方括号）。
func requestHostIP(r *http.Request) string {
	host := r.Host
	if host == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.Trim(host, "[]")
}

// urlHost 返回 http(s) 地址里的主机部分（不含端口）。
func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// shortenText 截断过长的响应体，避免把整页 HTML 塞进接口错误里。
func shortenText(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
