package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// OpenTunnel 公网隧道（opencode 自带的远程访问能力）。
//
// 机制（对照 opencode 2.4 的 CLI 源码）：
//   - 服务配置在 `$XDG_CONFIG_HOME/opencode/service.json`（没设 XDG 时是 `$HOME/.config/...`），
//     字段 `remote.route` 是隧道子域名、`remoteAccepted` 表示用户已同意暴露到公网；
//   - 以 `serve --service` 启动时，opencode 会带着这份配置连 OpenTunnel，
//     之后 `GET /api/info` 的 `urls` 里会多出 `https://<route>.<host>.opentunnel.xyz`。
//
// 两个必须由控制台兜住的点：
//  1. service 模式下 opencode 不再打印 `server password`（配置里已有密码），
//     所以我们**自己生成密码**、同时写进 service.json 和环境变量，并把它直接当作 token；
//  2. 首次建立隧道要签发证书（约 1 分钟，官方上限 5 分钟），期间服务已经可访问，
//     只是 /api/info 还没有 https 地址 —— 由 pollTunnel 在后台轮询补上。

// remotePassword 生成服务密码：24 字节随机数的 base64url（32 字符，无特殊字符，
// 可直接进 Basic 头与 JSON）。
func remotePassword() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// newRemoteRoute 生成隧道子域名（16 位十六进制，与官方 `remote.route` 同形态）。
func newRemoteRoute() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// remoteConfigPath 返回 service.json 的路径。
//
// 与 opencode 的解析顺序保持一致：XDG_CONFIG_HOME 优先，否则 $HOME/.config。
// 注意控制台启动 opencode 时会把 XDG_CONFIG_HOME 显式指到 `<home>/.config`，
// 所以这两个分支落到同一个目录，路径不会漂。
func (m *OpencodeManager) remoteConfigPath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home := m.effectiveHome()
		if home == "" {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "opencode", "service.json")
}

// prepareServiceConfig 在启动 opencode 之前准备好 service.json，并返回本次使用的
// 服务密码。
//
// 对齐桌面端后，控制台始终以 `serve --service` 启动 opencode，所以这个文件每次启动
// 都会写一遍（等价于桌面端的 `opencode service set ...`）：
//   - hostname / port / password 总是写；密码沿用已有的，没配过才生成；
//   - 打开「远程访问」时写 remote.route 与 remoteAccepted（等价于
//     `opencode service set remote true`），关闭时删掉这两个字段（断开隧道）。
//
// 保留文件里已有的其它字段（disabled / cors / env 等用户可能手工配置过的东西）。
func (m *OpencodeManager) prepareServiceConfig(cfg AppConfig) (string, error) {
	path := m.remoteConfigPath()
	if path == "" {
		return "", fmt.Errorf("HOME is not available")
	}
	doc := map[string]interface{}{}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &doc)
	}
	// 密码沿用已有的：每次启动都换密码会让「控制台重启但 opencode 还活着」的窗口里
	// 新进程拿不到旧密码（要等用户手动重启服务才能恢复），也会让已配对的设备失效。
	// 只有文件里没有密码时才生成一个。
	pw, _ := doc["password"].(string)
	if pw == "" {
		var err error
		if pw, err = remotePassword(); err != nil {
			return "", err
		}
	}
	doc["port"] = cfg.OpencodePort
	doc["password"] = pw
	if cfg.RemoteTunnel {
		route := cfg.RemoteRoute
		if route == "" {
			var err error
			if route, err = newRemoteRoute(); err != nil {
				return "", err
			}
			// 立即持久化：隧道地址要跨重启稳定，否则每次重启都换域名，配对码就白发了。
			next := cfg
			next.RemoteRoute = route
			if err := SaveConfig(m.renv, &next, true); err != nil {
				return "", err
			}
		}
		doc["hostname"] = "0.0.0.0"
		doc["remote"] = map[string]interface{}{"route": route}
		// 记录「用户已经同意把服务暴露到公网」，避免 opencode 在无 TTY 的启动里等待确认。
		doc["remoteAccepted"] = true
	} else {
		// 关掉远程访问 = 从 service.json 里删掉 remote 设置，隧道下次启动不再建立。
		doc["hostname"] = "127.0.0.1"
		delete(doc, "remote")
		delete(doc, "remoteAccepted")
	}

	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	logInfo("[opencode] service config prepared: service=%s remote=%v", path, cfg.RemoteTunnel)
	return pw, nil
}

// remoteServicePassword 读回 service.json 里已有的服务密码（读不到就返回空串）。
// 用途见 OpencodeManager.AdoptExisting：控制台重启后靠它认领还在运行的 opencode。
func (m *OpencodeManager) remoteServicePassword() string {
	path := m.remoteConfigPath()
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var doc struct {
		Password string `json:"password"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return ""
	}
	return doc.Password
}

// clearRemoteService 在关闭隧道时移除 service.json 里的 remote 配置。
// 保留密码/端口等字段：下一次普通启动用不到它们，但删掉反而会让 opencode 重新生成。
func (m *OpencodeManager) clearRemoteService() {
	path := m.remoteConfigPath()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	doc := map[string]interface{}{}
	if json.Unmarshal(data, &doc) != nil {
		return
	}
	if _, ok := doc["remote"]; !ok {
		return
	}
	delete(doc, "remote")
	if out, err := json.MarshalIndent(doc, "", "  "); err == nil {
		_ = os.WriteFile(path, out, 0o600)
	}
}

// setTunnelURL / TunnelURL 保存本次启动发现的公网地址（空串表示还没建立）。
func (m *OpencodeManager) setTunnelURL(u string) {
	m.tunnelMu.Lock()
	m.tunnelURL = u
	m.tunnelMu.Unlock()
}

// TunnelURL 返回当前可用的公网隧道地址（没有则空串）。
func (m *OpencodeManager) TunnelURL() string {
	m.tunnelMu.RLock()
	defer m.tunnelMu.RUnlock()
	return m.tunnelURL
}

// pollTunnel 在后台等隧道就绪：首次开启要签发证书，/api/info 里的 https 地址会晚于
// 端口就绪出现。
//
// 前 1 分钟每秒查一次：官方 CLI 也是 1 秒级轮询，首次签发通常就在这一分钟内完成，
// 1 秒级能让设置页/配对卡在地址出现的同一刻更新，用户不必「等一分钟再点一次」。
// 之后降到 5 秒（长时间没建起来多半是外网不通，没必要继续高频打 /api/info），
// 最多 5 分钟；opencode 重启（代号变化）或退出即停止。
func (m *OpencodeManager) pollTunnel(gen, port int) {
	start := time.Now()
	deadline := start.Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		if m.SessionGen() != gen || !m.Running() {
			return
		}
		if u := m.fetchTunnelURL(port); u != "" {
			m.setTunnelURL(u)
			logInfo("[opencode] remote tunnel ready in %s: %s", time.Since(start).Round(time.Millisecond), u)
			return
		}
		if time.Since(start) < time.Minute {
			time.Sleep(time.Second)
		} else {
			time.Sleep(5 * time.Second)
		}
	}
	if m.SessionGen() == gen && m.Running() {
		logWarn("[opencode] remote tunnel is still not ready after 5m; check outbound network access to OpenTunnel")
	}
}

// WaitTunnelURL 在前台等隧道地址出现，最多 timeout。配对接口用它把「先出局域网地址、
// 几秒后再换成 https」的等待压到用户可接受的范围（前端拿到 tunnelPending 后继续轮询
// /api/pair/status，所以这里不需要等到证书签发完成）。
func (m *OpencodeManager) WaitTunnelURL(port int, timeout time.Duration) string {
	if u := m.TunnelURL(); u != "" {
		return u
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if u := m.fetchTunnelURL(port); u != "" {
			m.setTunnelURL(u)
			return u
		}
		time.Sleep(700 * time.Millisecond)
	}
	return ""
}

// fetchTunnelURL 从 opencode 的 /api/info 里挑出 OpenTunnel 地址。
func (m *OpencodeManager) fetchTunnelURL(port int) string {
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/info", port), nil)
	if err != nil {
		return ""
	}
	if pw := m.Token(); pw != "" {
		req.SetBasicAuth("opencode", pw)
	}
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return ""
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var info struct {
		URLs []string `json:"urls"`
	}
	if json.Unmarshal(body, &info) != nil {
		return ""
	}
	for _, u := range info.URLs {
		if strings.Contains(u, ".opentunnel.") {
			return strings.TrimRight(u, "/")
		}
	}
	return ""
}

// handleSetRemoteTunnel 开关「公网访问（OpenTunnel）」。
//
// 只写配置（含首次生成 route）：隧道参数在 opencode 启动时读取，运行中的进程不受影响，
// 必须重启才生效 —— 响应里的 restartRequired 供界面提示。
func (m *AdminMux) handleSetRemoteTunnel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On bool `json:"on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrU(w, http.StatusBadRequest, "err_config_format", "请求格式错误")
		return
	}
	next := GetConfig()
	if next.RemoteTunnel != req.On || (req.On && next.RemoteRoute == "") {
		next.RemoteTunnel = req.On
		if req.On && next.RemoteRoute == "" {
			route, err := newRemoteRoute()
			if err != nil {
				writeErrU(w, http.StatusInternalServerError, "err_save_failed", "生成隧道地址失败: %s", "detail", err.Error())
				return
			}
			next.RemoteRoute = route
		}
		if err := SaveConfig(m.renv, &next, true); err != nil {
			writeErrU(w, http.StatusInternalServerError, "err_save_failed", "保存失败: %s", "detail", err.Error())
			return
		}
		if !req.On {
			m.opencode.clearRemoteService()
		}
		logInfo("[opencode] remote tunnel %v (opencode restart required to apply)", req.On)
	}
	running := m.opencode.Running()
	writeJSON(w, map[string]interface{}{
		"ok":              true,
		"remoteTunnel":    req.On,
		"remoteRoute":     next.RemoteRoute,
		"running":         running,
		"restartRequired": running,
	})
}
