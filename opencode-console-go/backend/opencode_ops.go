package main

// opencode_ops.go —— 「停掉 / 重新拉起 opencode 进程」的公共出口，以及 JSONC 解析辅助。
//
// 这些符号原先住在已删除的插件市场实现里（安装/更新流程需要先停 opencode 再拉起，
// 并为此留了测试注入点）。插件市场移除后调用方仍在：
//   - server.go 切 opencode 版本时停 → 拉起；
//   - update.go ensureNodePtyAfterBoot 修完 node-pty 后重启 opencode；
//   - providers.go 解析 opencode.jsonc 时需要 stripJSONC。
// 因此把它们搬到这里按原样保留，仍以包级变量形式存在，方便单测替换。

import (
	"time"
)

var (
	// opencodeStopFn 停掉 opencode（精准 PID + 进程组，见 OpencodeManager.Stop）。
	opencodeStopFn = func(m *UpdateManager) error { return m.opencode.Stop() }
	// startOpencodeCapturedFn 启动 opencode 并异步抓取会话凭据。切版本、修 node-pty
	// 之后都必须走它，否则控制台会停在「等待会话」的空白页。
	startOpencodeCapturedFn = func(m *UpdateManager) error { return m.startOpencodeCaptured() }
	// opencodePortFreeFn 轮询等待 opencode 端口释放，最多 max 时长。
	opencodePortFreeFn = func(m *UpdateManager, max time.Duration) {
		checker := newBackendChecker(GetConfig().OpencodePort)
		deadline := time.Now().Add(max)
		for time.Now().Before(deadline) {
			if !checker.quick(300 * time.Millisecond) {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
)

// stripJSONC 去掉 JSONC 里的 // 与 /* */ 注释，字符串内部的内容不动。
// 这样 encoding/json 才能解析 opencode 的 opencode.jsonc。
func stripJSONC(data []byte) []byte {
	out := make([]byte, 0, len(data))
	inString := false
	escaped := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inString {
			out = append(out, c)
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(data) {
			if data[i+1] == '/' {
				for i < len(data) && data[i] != '\n' {
					i++
				}
				if i < len(data) {
					out = append(out, '\n')
				}
				continue
			}
			if data[i+1] == '*' {
				i += 2
				for i+1 < len(data) && !(data[i] == '*' && data[i+1] == '/') {
					i++
				}
				i++ // 跳过结尾的 '/'
				continue
			}
		}
		out = append(out, c)
	}
	return out
}
