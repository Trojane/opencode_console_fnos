package main

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// httpclient.go —— 控制台自身出网请求（版本列表、插件市场、Release 说明、渠道测速、
// 账号平台）的统一 HTTP 客户端。
//
// 设置页「加速设置」里的代理原来只注入给 opencode 子进程（见 opencode_manager.go 的
// buildEnv），控制台自己的请求用的是裸 &http.Client{}，也就是 http.DefaultTransport：
// 它只在进程环境变量里本来就有 HTTP_PROXY/HTTPS_PROXY 时才会走代理。于是把 npm 源切到
// 官方源、而 NAS 只能经代理出网时，控制台连版本列表都拉不到，用户只能看到超时。
//
// 这里按当前配置构造 Transport，并缓存它：配置里的开关或地址一变，旧 Transport 的
// 空闲连接会被关闭，后续请求立刻改用新代理 —— 不需要重启控制台。
//
// 回环地址（localhost / 127.0.0.0/8 / ::1）永远直连：控制台与同机 opencode、fnOS
// 服务之间的调用不能绕到代理上，否则代理没开时这些基础功能会一起坏掉。
// 没配置代理时仍回退 http.ProxyFromEnvironment，保留通过环境变量配代理的旧用法。

var outboundHTTPCache struct {
	sync.Mutex
	key string
	tr  *http.Transport
}

// outboundProxyAddr 返回当前生效的代理地址（未启用/为空/格式不合法时返回空串）。
func outboundProxyAddr() string {
	cfg := GetConfig()
	if !cfg.ProxyEnabled {
		return ""
	}
	addr := strings.TrimSpace(cfg.ProxyAddr)
	if addr == "" {
		return ""
	}
	u, err := url.Parse(addr)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return addr
}

// isLoopbackHost 判断主机名是否指向本机（含 IPv6 回环）。
// 传入的是 URL.Hostname()，已经去掉端口与方括号。
func isLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// outboundTransport 返回按当前配置构造的 Transport（带缓存）。
func outboundTransport() *http.Transport {
	key := outboundProxyAddr()

	outboundHTTPCache.Lock()
	defer outboundHTTPCache.Unlock()
	if outboundHTTPCache.tr != nil && outboundHTTPCache.key == key {
		return outboundHTTPCache.tr
	}

	// 配置变了：先断开旧连接，避免继续复用走旧代理（或直连）的 keep-alive 连接。
	if old := outboundHTTPCache.tr; old != nil {
		old.CloseIdleConnections()
	}

	tr := &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		MaxIdleConns:      8,
		IdleConnTimeout:   30 * time.Second,
		ForceAttemptHTTP2: true,
	}
	if key != "" {
		if u, err := url.Parse(key); err == nil {
			tr.Proxy = func(req *http.Request) (*url.URL, error) {
				if req != nil && req.URL != nil && isLoopbackHost(req.URL.Hostname()) {
					return nil, nil
				}
				return u, nil
			}
		}
	}

	outboundHTTPCache.key = key
	outboundHTTPCache.tr = tr
	return tr
}

// outboundClient 构造一个使用当前代理配置的客户端。
func outboundClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: outboundTransport()}
}
