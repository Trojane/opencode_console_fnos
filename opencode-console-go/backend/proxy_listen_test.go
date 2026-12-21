package main

import (
	"testing"
)

// TestProxyListenAddr 锁定应用商店审核要求：
//   - 默认只绑定 IPv4 通配地址 0.0.0.0（network=tcp4），不监听 IPv6；
//   - 只有显式开启 ProxyListenIPv6 才绑定 [::]（network=tcp，Linux 下双栈）。
func TestProxyListenAddr(t *testing.T) {
	network, addr := proxyListenAddr(8099, false)
	if network != "tcp4" || addr != "0.0.0.0:8099" {
		t.Fatalf("default listen = %s %s, want tcp4 0.0.0.0:8099", network, addr)
	}
	network, addr = proxyListenAddr(8099, true)
	if network != "tcp" || addr != "[::]:8099" {
		t.Fatalf("ipv6 listen = %s %s, want tcp [::]:8099", network, addr)
	}
}

// TestDefaultConfigProxyListenIPv4 锁定新配置默认关闭 IPv6 通配监听。
func TestDefaultConfigProxyListenIPv4(t *testing.T) {
	cfg := defaultConfig()
	if cfg.ProxyListenIPv6 {
		t.Fatal("defaultConfig().ProxyListenIPv6 should be false")
	}
}
