package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// ssePrimeBytes 是「顶开中间层缓冲」的目标字节数。
//
// 飞牛 FN Connect 的中继按字节攒够一批才向下转发：SSE 的首帧 / 心跳往往只有
// 几十到几百字节，会一直卡在中间层，客户端 20–30 秒收不到响应头就判定失败并
// 反复重连（日志里同一路径每 3 秒一条 start、旧连接还能挂 2 分钟）。SSE 注释行
// （":" 开头）客户端一律忽略，用它把第一批数据补到 64KB，就能让首帧立刻到达。
//
// 实测 8KB 不够、64KB 有效，说明中继的攒批阈值在这之间。所以不止连接建立时补，
// 每次「静默之后又有新数据」也要补 —— 否则连接虽然能建立，后面每段回复的首帧
// 仍会卡住（用户看到的就是「点了发送要等 20–30 秒才出第一个字」）。
const ssePrimeBytes = 64 << 10

// ssePadEvery 是补字节的最小间隔：两条 pad 之间至少隔这么久，避免持续输出时
// 每个增量都补一次 64KB。按 3 秒算，最坏约 21KB/s（约 1.3MB/min），只在经飞牛
// 网关/中继访问时发生；局域网直连与端口直连完全不受影响。
const ssePadEvery = 3 * time.Second

// ssePrime 在已经写出 written 字节之后，补一条注释行把本次写出凑到
// ssePrimeBytes，并立即 Flush；非网关连接原样返回。返回新的已写字节数。
func ssePrime(w http.ResponseWriter, written int, viaGw bool) int {
	if !viaGw || written >= ssePrimeBytes {
		return written
	}
	fill := ssePrimeBytes - written
	if fill <= 4 {
		return written
	}
	n, _ := fmt.Fprintf(w, ":%s\n\n", strings.Repeat(" ", fill-3))
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return written + n
}

// setSSEHeaders prepares a response as a Server-Sent Events stream.
func setSSEHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
}

// sseSend writes a named SSE event and flushes it.
func sseSend(w http.ResponseWriter, event, data string) {
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// sseByteCounter 包一层 ResponseWriter，只统计写出的字节数（诊断日志用）。
// 必须转发 Flush，否则 sseSend 的类型断言拿不到 http.Flusher，事件会滞留在
// 4KB 的 bufio 里 —— 那正好是要排查的症状，不能让它出现在包装层里。
type sseByteCounter struct {
	http.ResponseWriter
	n int64
}

func (c *sseByteCounter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	return n, err
}

func (c *sseByteCounter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// ssePing 发送一行 SSE 注释（以 `:` 开头）并立即刷出，用作心跳。
//
// 注释行会被 EventSource 忽略（不触发任何事件、不影响业务逻辑），但它产生真实
// 字节流量，这才是关键：反向代理按「上游是否有字节」判定长连接是否存活（fnOS
// 网关 nginx 的 `location /app/` 下 proxy_read_timeout 300s）。若 SSE 在无数据
// 可推时一个字节都不发，空闲满 5 分钟就会被掐断；前端断流后，更新包下载期间
// 的真实进度再也送不到页面，表现为「实际在下载却一直显示 0%」。
// 因此凡可能长时间静默的 SSE，都必须周期性调用 ssePing。
func ssePing(w http.ResponseWriter) {
	fmt.Fprint(w, ": ping\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// sseJSON encodes v as a compact JSON string for an SSE data line.
func sseJSON(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// handleVisitorsStream streams the visitor list to the overview page via SSE.
// The backend pushes an update whenever the visitor set changes (login/logout);
// the client never polls.
func (m *AdminMux) handleVisitorsStream(w http.ResponseWriter, r *http.Request) {
	setSSEHeaders(w)
	ctx := r.Context()

	// 初始快照
	sseSend(w, "visitors", sseJSON(m.auth.Visitors()))

	ch, unsub := m.auth.visitors.subscribe()
	defer unsub()

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ch:
			sseSend(w, "visitors", sseJSON(m.auth.Visitors()))
		case <-keepalive.C:
			// 心跳：顺带清理已过期的访客并重新推送，保证过期记录自动消失
			m.auth.visitors.PurgeExpired(time.Now())
			sseSend(w, "visitors", sseJSON(m.auth.Visitors()))
		}
	}
}

// handleOpencodeStream 每秒推送一次 opencode 状态（运行状态、CPU 使用率、内存占用等），
// 供概览页实时刷新 CPU / 内存占用，取代客户端轮询。
func (m *AdminMux) handleOpencodeStream(w http.ResponseWriter, r *http.Request) {
	setSSEHeaders(w)
	ctx := r.Context()

	// 诊断（2.3.23）：控制台自己的状态流与 opencode 的 SSE 走同一张远程网。
	// 记录连接时长、事件数、写出字节数与是否经飞牛网关，用来和 [sse] start/end
	// （opencode 侧）对照：如果我们这边每秒都在写、而用户那边仍晚 20–30 秒，
	// 缓冲就在通道/中继侧，不在两个 handler 里。
	gw, viaGw := parseGatewayVisitor(r)
	ua := r.UserAgent()
	if len(ua) > 72 {
		ua = ua[:72] + "…"
	}
	started := time.Now()
	events := 0
	cw := &sseByteCounter{ResponseWriter: w}
	logInfo("[sse] console start viaGw=%v gwUser=%d ua=%q", viaGw, gw.UserID, ua)
	defer func() {
		logInfo("[sse] console end viaGw=%v gwUser=%d ua=%q dur=%s events=%d bytes=%d",
			viaGw, gw.UserID, ua, time.Since(started).Round(time.Millisecond), events, cw.n)
	}()

	// 初始快照
	sseSend(cw, "status", sseJSON(m.opencode.Status()))
	events++
	// 经飞牛网关/中继时，把首帧和补足字节一起冲出去（中继按字节攒够才转发，
	// 只发几百字节会让概览空白几十秒）。非网关连接这里不做任何事。
	sincePad := int(cw.n)
	sincePad = ssePrime(cw, sincePad, viaGw)
	// 之后每 2 秒一条状态只有两三百字节，中继同样会攒 20–30 秒才转发 —— 概览页打开
	// 后头十几秒的 CPU/内存数字因此明显滞后。只在开头这段时间继续补：状态流是常驻
	// 连接，长期按 64KB/3s 补会白白吃掉手机流量（约 21KB/s），而它的内容只是数字，
	// 晚一点无所谓；真正需要低延迟的是对话流（见 proxy.go 的 SSE 分支）。
	const padWindow = 15 * time.Second
	lastPad := time.Now()

	// 资源状态不需要 1Hz：2 秒一次既能保持“实时”观感，又把手机流量/唤醒减半。
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			before := cw.n
			sseSend(cw, "status", sseJSON(m.opencode.Status()))
			events++
			sincePad += int(cw.n - before)
			if viaGw && time.Since(started) < padWindow && time.Since(lastPad) >= ssePadEvery {
				sincePad = ssePrime(cw, sincePad, viaGw)
				lastPad = time.Now()
			}
		}
	}
}

// maxLogBytes 是日志页 / GET /api/logs 单次返回的上限：超过只保留末尾。
const maxLogBytes = 500 * 1024

// readLogFile 读取日志文件内容，超过 maxLogBytes 只保留末尾（前面加一行提示）。
// 大文件只读末尾那一段，不把整个文件读进内存再截断：日志流每秒读一次，日志文件
// 长到几百 MB 时整体读会把磁盘和 CPU 拖慢（目录页的保存也会跟着卡）。
// exists 表示文件是否存在；其他读取错误原样返回（文件存在但读不了时 exists=true）。
// 日志页的 SSE 快照与 GET /api/logs 共用，两条路径的上限一致。
func readLogFile(path string) (content string, exists bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", true, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", true, err
	}
	if st.Size() > int64(maxLogBytes) {
		// 从上限位置往后找一个换行，保证从完整的一行开始（也顺带避开切在多字节
		// 字符中间）。
		const probe = 4096
		off := st.Size() - int64(maxLogBytes)
		head := make([]byte, probe)
		n, _ := f.ReadAt(head, off)
		if i := bytes.IndexByte(head[:n], '\n'); i >= 0 && i < n-1 {
			off += int64(i + 1)
		}
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return "", true, err
		}
		b, err := io.ReadAll(f)
		if err != nil {
			return "", true, err
		}
		return "…（日志过长，仅显示末尾）\n" + string(b), true, nil
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return "", true, err
	}
	return string(b), true, nil
}

// readLogSnapshot reads the current log file content (capped) plus its path and
// existence flag. It returns an empty payload when the file is unreadable.
func readLogSnapshot(path string) map[string]interface{} {
	payload := map[string]interface{}{
		"path":    path,
		"exists":  false,
		"content": "",
	}
	if path == "" {
		return payload
	}
	content, exists, err := readLogFile(path)
	payload["exists"] = exists
	if err != nil {
		return payload
	}
	payload["content"] = content
	return payload
}

// handleLogsStream streams log content to the log page via SSE. The backend
// checks for file changes and only pushes when content actually changes, so
// the client receives push updates instead of polling. The detection interval
// is adaptive: it starts at 1s, switches to 15s after 15 consecutive no-change
// checks, and reverts to 1s as soon as a change is detected.
//
// 经飞牛网关/中继访问时，几百字节的帧会被中间层攒着不转发（见 ssePrime 的说明）：
// 首帧一直到不了浏览器，日志页就只剩「日志文件不可用」。状态流早就靠补足 64KB
// 解决（handleOpencodeStream），日志流一直漏了这一步。这里首帧必补，之后的变更
// 帧按 ssePadEvery 的间隔补；端口直连不做任何事。
func (m *AdminMux) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	setSSEHeaders(w)
	ctx := r.Context()
	source := normalizeLogSource(r.URL.Query().Get("source"))
	logPath := m.logPath(source)

	_, viaGw := parseGatewayVisitor(r)
	cw := &sseByteCounter{ResponseWriter: w}
	sincePad := 0
	lastPad := time.Time{} // 零值：首帧一定补
	maybePrime := func() {
		if viaGw && time.Since(lastPad) >= ssePadEvery {
			sincePad = ssePrime(cw, sincePad, viaGw)
			lastPad = time.Now()
		}
	}

	const fastInterval = time.Second
	const slowInterval = 15 * time.Second
	const idleThreshold = 15

	last := ""
	noChangeCount := 0
	interval := fastInterval

	// force：首帧必发。日志文件不存在或为空时 content 是空串、与初始 last 相等，
	// 按「变了才发」的规则首帧永远不会发 —— 前端连路径都拿不到，只能显示
	// 「日志文件不可用」。首帧是快照不是增量，无论内容如何都要发一次。
	sendIfChanged := func(force bool) bool {
		snap := readLogSnapshot(logPath)
		snap["source"] = source
		content, _ := snap["content"].(string)
		if !force && content == last {
			return false
		}
		last = content
		sseSend(cw, "log", sseJSON(snap))
		return true
	}

	before := cw.n
	sendIfChanged(true) // 初始推送
	sincePad += int(cw.n - before)
	maybePrime()

	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			before = cw.n
			changed := sendIfChanged(false)
			if changed {
				// 检测到变化：恢复快频率
				noChangeCount = 0
				interval = fastInterval
			} else {
				// 连续多次无变化：降低检测频率，减轻后端压力
				noChangeCount++
				if noChangeCount >= idleThreshold {
					interval = slowInterval
				}
				// 无变化时也必须发心跳：日志长时间不更新（内容不变则不推事件）
				// 会让连接零字节静默，超过反向代理的 proxy_read_timeout 就被
				// 掐断，日志页将不再自动刷新。
				ssePing(cw)
			}
			sincePad += int(cw.n - before)
			maybePrime()
			timer.Reset(interval)
		}
	}
}
