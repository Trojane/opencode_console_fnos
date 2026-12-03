package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

// --- 操作审计 ---
//
// 每个会改变状态的控制台请求写一行 JSON 到 operations.log。中间件负责兜底：
// 即使某个 handler 忘了写语义字段，也至少留下 method/path/actor/status。
// 关键 handler 用 auditDescribe / auditDetail 补 action、target 与结果说明。
//
// 不记录请求体、query、Cookie、Authorization、密码、token、环境变量值。

type auditMeta struct {
	Action string
	Target string
	Detail string
}

type auditMetaKey struct{}

type auditEntry struct {
	Time       string `json:"ts"`
	Actor      string `json:"actor,omitempty"`
	IP         string `json:"ip,omitempty"`
	Via        string `json:"via,omitempty"`
	Action     string `json:"action"`
	Target     string `json:"target,omitempty"`
	Method     string `json:"method"`
	Path       string `json:"path"`
	Status     int    `json:"status"`
	Result     string `json:"result"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

var (
	opsLog   *rotatingLog
	opsLogMu sync.RWMutex
)

func setupAuditLog(path string) func() {
	if strings.TrimSpace(path) == "" {
		return func() {}
	}
	r, err := newRotatingLog(path, "operations", auditLogPolicy)
	if err != nil {
		logError("failed to open audit log %s: %v", path, err)
		return func() {}
	}
	opsLogMu.Lock()
	opsLog = r
	opsLogMu.Unlock()
	return func() {
		r.Close()
	}
}

func auditDescribe(r *http.Request, action, target string) {
	if m, ok := r.Context().Value(auditMetaKey{}).(*auditMeta); ok {
		if action != "" {
			m.Action = action
		}
		m.Target = target
	}
}

func auditDetail(r *http.Request, detail string) {
	if m, ok := r.Context().Value(auditMetaKey{}).(*auditMeta); ok {
		m.Detail = detail
	}
}

func auditWrite(e auditEntry) {
	opsLogMu.RLock()
	r := opsLog
	opsLogMu.RUnlock()
	if r == nil {
		return
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	b = append(b, '\n')
	_, _ = r.Write(b)
}

func auditMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !auditMethod(r.Method) || !isAPIPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		p := apiPath(r.URL.Path)
		// 前端自检上报是诊断噪音，不算用户操作。
		if p == "/api/logs/client" {
			next.ServeHTTP(w, r)
			return
		}

		meta := &auditMeta{}
		r2 := r.WithContext(context.WithValue(r.Context(), auditMetaKey{}, meta))
		rec := &statusRecorder{ResponseWriter: w}
		started := time.Now()
		next.ServeHTTP(rec, r2)
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}

		gv, viaGw := parseGatewayVisitor(r)
		actor := strings.TrimSpace(gv.Username)
		if actor == "" {
			actor = strings.TrimSpace(r.Header.Get(headerTrimUserID))
		}
		if actor == "" {
			actor = "local"
		}
		ip := gv.IP
		if ip == "" {
			ip = gatewayClientIP(r)
		}
		via := "direct"
		if viaGw {
			via = "gateway"
		}

		result := "ok"
		if status >= 400 {
			result = "fail"
		}
		detail := strings.TrimSpace(meta.Detail)
		if result == "fail" && detail == "" {
			detail = apiFailureDetail(strings.TrimSpace(rec.body.String()), status)
		}
		if len([]rune(detail)) > 300 {
			detail = string([]rune(detail)[:300]) + "…"
		}

		action := meta.Action
		if action == "" {
			action = deriveAuditAction(r.Method, p)
		}
		auditWrite(auditEntry{
			Time:       time.Now().Format(time.RFC3339),
			Actor:      actor,
			IP:         ip,
			Via:        via,
			Action:     action,
			Target:     strings.TrimSpace(meta.Target),
			Method:     r.Method,
			Path:       p,
			Status:     status,
			Result:     result,
			DurationMS: time.Since(started).Milliseconds(),
			Detail:     detail,
		})
	})
}

func auditMethod(m string) bool {
	switch m {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

func isAPIPath(p string) bool {
	return strings.Contains(p, "/api/")
}

// apiPath 去掉网关 base 前缀，返回从 /api/ 开始的路径；不是 API 时原样返回。
func apiPath(p string) string {
	if i := strings.Index(p, "/api/"); i >= 0 {
		return p[i:]
	}
	return p
}

func deriveAuditAction(method, p string) string {
	switch {
	case method == http.MethodPost && p == "/api/opencode/start":
		return "opencode.start"
	case method == http.MethodPost && p == "/api/opencode/stop":
		return "opencode.stop"
	case method == http.MethodPost && p == "/api/opencode/restart":
		return "opencode.restart"
	case method == http.MethodPost && p == "/api/opencode/versions/install":
		return "opencode.version.install"
	case method == http.MethodPost && p == "/api/opencode/versions/cancel":
		return "opencode.version.cancel"
	case method == http.MethodPost && p == "/api/opencode/versions/switch":
		return "opencode.version.switch"
	case method == http.MethodDelete && p == "/api/opencode/versions":
		return "opencode.version.delete"
	case method == http.MethodPost && p == "/api/settings":
		return "config.save"
	case method == http.MethodPost && p == "/api/workspace":
		return "workspace.set"
	case method == http.MethodDelete && p == "/api/workspace":
		return "workspace.clear"
	case method == http.MethodPost && p == "/api/fnos/user-access":
		return "directory.add"
	case method == http.MethodDelete && p == "/api/fnos/user-access":
		return "directory.remove"
	case method == http.MethodPost && p == "/api/opencode/data-backup":
		return "backup.create"
	case method == http.MethodPost && p == "/api/opencode/data-restore":
		return "backup.restore"
	case method == http.MethodDelete && p == "/api/opencode/data-backups":
		return "backup.delete"
	case method == http.MethodPost && p == "/api/opencode/backup-dir":
		return "backup.dir"
	case method == http.MethodPost && p == "/api/pair/quick":
		return "pair.quick"
	case method == http.MethodPost && p == "/api/account/login/start":
		return "account.login.start"
	case method == http.MethodPost && p == "/api/account/login/complete":
		return "account.login.complete"
	case method == http.MethodPost && p == "/api/account/login/cancel":
		return "account.login.cancel"
	case method == http.MethodPost && p == "/api/account/logout":
		return "account.logout"
	case strings.HasPrefix(p, "/api/terminal/"):
		return "terminal." + strings.Trim(strings.TrimPrefix(p, "/api/terminal/"), "/")
	}
	return strings.ToLower(method) + " " + strings.TrimPrefix(p, "/api/")
}
