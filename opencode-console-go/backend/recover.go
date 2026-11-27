package main

import (
	"net/http"
	"runtime/debug"
)

// withRecover 把 handler 里的 panic 变成「一条日志 + 一个明确的 500」。
//
// 为什么需要：Go 的 http.Server 在 handler panic 时会直接关掉连接（只在 stderr 打一行，
// 飞牛应用的 stderr 未必进控制台日志）。浏览器侧看到的就是 fetch 的 TypeError
// 「Failed to fetch」—— 日志里既没有请求行也没有状态码，排查时完全看不出发生过什么，
// 很容易被误判成网络不通。包一层之后，panic 会落进控制台日志并带上堆栈。
func withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			logError("[panic] %s %s: %v\n%s", r.Method, r.URL.Path, v, debug.Stack())
			// 响应头可能已经发出去（SSE 之类），此时再 WriteHeader 会告警；panic 的
			// 兜底响应尽力而为，本身出错就忽略。
			defer func() { _ = recover() }()
			http.Error(w, "Internal error", http.StatusInternalServerError)
		}()
		next.ServeHTTP(w, r)
	})
}

// clipUA 截断 UA：移动端 WebView 的 UA 可以很长，整段进日志会把行撑爆。
func clipUA(ua string) string {
	if len(ua) > 90 {
		return ua[:90] + "…"
	}
	return ua
}
