package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// OpencodeManager owns the opencode process lifecycle. Started opencode keeps the ports that
// were active at launch-time; changing them requires a full stop first.
type OpencodeManager struct {
	mu        sync.Mutex
	cmd       *exec.Cmd
	startedAt time.Time
	// workspaceAtStart 是当前这个 opencode 进程启动时实际使用的 cwd（见 workspaceDir）。
	// 用于判断「配置里改了工作目录但还没重启」，界面据此提示需要重启。
	workspaceAtStart string
	// remoteAtStart 记录当前 opencode 进程启动时是否带了 --service（公网隧道）。
	// 一键配对用它判断「配置已开启远程访问、但进程还是普通模式」——这种状态必须
	// 重启一次才可能拿到 https 地址，否则配对只能给局域网地址。
	remoteAtStart bool
	renv             *RuntimeEnv
	// crypt 是「自定义环境变量」文件的解密器（见 opencode_env.go），由 main 在
	// loadCryptor 之后注入。**可能为 nil**：主密钥不可用时进程照常启动，
	// buildEnv 跳过自定义变量并记一条 WARN，绝不退化成读明文。
	crypt      *cryptor
	logf       logFunc // 带等级的日志出口（测试注入静默实现）
	statsMu    sync.Mutex
	lastCpu    float64 // 最近一次采样的 CPU 使用率（%）
	lastMemory int64   // 最近一次采样的常驻内存（MB）
	// cpuBase* 是 CPU 采样的基线：上一次读到的累计 CPU 时间（纳秒）与采样时刻。
	// 百分比按「两次状态轮询之间的真实间隔」算，既不用在请求路径上 sleep，也不会
	// 因为窗口太短把空闲进程一律算成 0（旧实现是 300ms 窗口 + 10ms 时钟粒度，
	// 低于 3.3% 单核占用的进程每次都是 0 tick，概览因此永远显示 0.0%）。
	cpuBasePid int
	cpuBaseNs  float64
	cpuBaseAt  time.Time
	cpuSamples int
	// procStartMu 保护下面这组「PID → 进程启动时刻」缓存。同一个 PID 的启动时刻不会变，
	// 而 Status() 每秒都被 SSE 推一次（概览页 CPU/内存要实时刷新），没必要每次都去读
	// /proc；PID 变了（启停 / 装插件自重启）自然会重读。与下面 CPU 采样基线那套
	// 秒级缓存同一个思路。
	procStartMu  sync.Mutex
	procStartPid int
	procStartAt  time.Time
	procStartOK  bool
	tokenMu      sync.RWMutex
	token        string // 新版 opencode 启动时在日志输出的一次性访问 token
	// tunnelMu 保护 tunnelURL：公网隧道地址（https://<route>.<host>.opentunnel.xyz），
	// 由 pollTunnel 在后台从 /api/info 里取回，空串表示没开启或还没建立。
	tunnelMu   sync.RWMutex
	tunnelURL  string
	authMu     sync.RWMutex
	authCookie string // 用 token 换取到的 opencode 会话 cookie（形如 "opencode-auth-xxx=yyy"）；跨重启保留（opencode 用持久签名密钥签发），是否仍有效由 ProbeAuth 判定
	// sessionMu 保护下面两个「启动代号」：每代 opencode 启动都会生成新的 token，需要用
	// 它异步换取会话凭据（见 captureOpencodeSession），换取完成之前反代不应放行转发
	// （否则转发到 opencode 必然被拒）。用独立互斥锁：Start 会长时间持有 m.mu，而标记
	// 来自异步的 captureOpencodeSession。
	sessionMu       sync.Mutex
	sessionGen      int // opencode 启动代号：每次 Start 递增
	sessionReadyGen int // 已完成凭据换取（或确认无需凭据）的启动代号
	// sessionAuthFailedGen 记录「本代已确认拿不到 opencode 会话凭据」的启动代号。
	// 反代据此把等待页从「正在启动」切换成「拿不到凭据」的可操作提示（见
	// reverseProxy.state）。与 sessionReadyGen 一样按代号比较：新一代启动后，
	// 上一次的失败自动作废。
	sessionAuthFailedGen int
	// authRepairCancel 取消上一次启动留下的凭据补偿 goroutine（见 StartAuthRepair）。
	// 每次 Start 换一个新 channel，Stop 也会关掉它。
	authRepairCancel chan struct{}
	// authProbeMu 保护授权探测的节流状态：EnsureAuthProbe 由反代热路径调用，
	// 必须去重（否则等待页 1.5 秒一次的轮询会变成每轮一次 HTTP 探测）。
	authProbeMu   sync.Mutex
	authProbeBusy bool
	authProbeAt   time.Time
	// livePidMu 保护对 livePid 的并发读写。
	livePidMu sync.Mutex
	livePid   int // 实际在运行的 opencode 进程 pid。opencode 装插件自重启后 m.cmd 的 pid 会失效，
	// 此时用它记录在 /proc 中重新发现的实时 opencode pid（0 表示未知/未发现）。
	pidCheckedAt time.Time // 上次扫描 /proc 发现 opencode pid 的时间（避免频繁扫描）
	// opencodePidFile 是数据目录下的 opencode.pid（RuntimeEnv.OpencodePidFile，空表示不维护）。
	// 它记录 opencode 进程的实时 PID（含 opencode-market 自重启后的新 PID），opencode
	// 启动/重新发现时写入、opencode 停止或自重启窗口移除；与记录 opencode 控制台自身
	// PID 的 opencode.pid 完全分离，互不影响。
	opencodePidFile    string
	opencodePidFilePid int // 最近一次写入 opencode PID 文件的 PID，用于避免重复写入（0 表示未写过）
	pidMu              sync.Mutex

	// pluginCmdMu 保护 pluginCmdN：正在执行的 `opencode plugin …` 命令计数。
	// 这些命令会在 opencode 进程内持有 profile 写锁（plugin-manager 的
	// package.json.lock），所以「更新 opencode / 切换 opencode 版本 / 恢复 opencode 数据 /
	// 市场变更后重启」之前必须先确认没有正在跑的命令，否则杀掉它们就会留下陈旧锁。
	// 用独立互斥锁：Stop 会长时间持有 m.mu，不能共用。
	// 所有插件命令都必须经 RunPluginCommand 登记（含插件市场的 add/remove/list）。
	pluginCmdMu sync.Mutex
	pluginCmdN  int
}

// beginPluginCmd / endPluginCmd 维护「正在执行插件命令」的计数。
func (m *OpencodeManager) beginPluginCmd() {
	m.pluginCmdMu.Lock()
	m.pluginCmdN++
	m.pluginCmdMu.Unlock()
}

func (m *OpencodeManager) endPluginCmd() {
	m.pluginCmdMu.Lock()
	if m.pluginCmdN > 0 {
		m.pluginCmdN--
	}
	m.pluginCmdMu.Unlock()
}

// PluginCmdRunning 报告是否正在执行 `opencode plugin …`（控制台侧发起的插件操作）。
// 市场面板内的安装走它自己 spawn 的子进程，由 marketBusyFn 覆盖，两者互补。
func (m *OpencodeManager) PluginCmdRunning() bool {
	m.pluginCmdMu.Lock()
	defer m.pluginCmdMu.Unlock()
	return m.pluginCmdN > 0
}

// clkTCK 为 Linux 的时钟频率（每秒时钟滴答数，通常为 100）。
const clkTCK = 100.0

// tokenRe 匹配新版 opencode 启动日志中的一次性访问 token，例如：
//
//	opencode web: http://127.0.0.1:3080/?token=EGnsMjoK9i596LEuPZYn-KguZxCD6B7blhdfp2KHotU
//
// opencode serve 的凭据形态不同：启动日志打印 `server password <pw>`（base64url 样式），
// 同样用这条正则捕获（捕获组兼容两种形态；token 与 password 都只是一次性的启动凭据）。
var tokenRe = regexp.MustCompile(`(?:[?&]token=|server password )([A-Za-z0-9_/.+=-]{8,})`)

// tokenScanner 是一个 io.Writer：它把 opencode 子进程的输出原样转发到下游
// （logOut），同时扫描其中的 token，命中后通过回调上报给 OpencodeManager。
//
// 扫描必须**按行**做，不能保留「最近的 N 字节」再整体匹配：旧实现把缓冲区上限压到
// 8 KiB（超出后只留下尾部 4 KiB），慢设备启动时 opencode 的插件加载日志很容易一次写入
// 超过这个量，token 行在匹配之前就被裁掉 —— 而且完全静默（日志里能看到 token 行，
// 控制台却永远换不到 cookie）。按行扫描后，只有「尚未出现换行的那一行」需要留在
// 缓冲里，配合一个宽松的单行上限即可避免无限增长。
type tokenScanner struct {
	dst  io.Writer
	mu   sync.Mutex
	line bytes.Buffer // 尚未遇到换行的当前行
	cb   func(token string)
}

// maxTokenLineBytes 是单行缓冲上限：正常 token 行只有几十字节，这里留足余量。
// 超过上限仍无换行（进度条、全屏 TUI 输出）时只保留尾部，避免内存无限增长；
// 这类超长行本来也不可能是一行正常的 token 输出。
const maxTokenLineBytes = 64 << 10

func (s *tokenScanner) Write(p []byte) (int, error) {
	s.mu.Lock()
	if s.cb != nil {
		s.line.Write(p)
		for s.cb != nil {
			idx := bytes.IndexByte(s.line.Bytes(), '\n')
			if idx < 0 {
				if s.line.Len() > maxTokenLineBytes {
					keep := maxTokenLineBytes / 2
					rest := append([]byte(nil), s.line.Bytes()[s.line.Len()-keep:]...)
					s.line.Reset()
					s.line.Write(rest)
				}
				break
			}
			// Next 返回的切片在下一次 Write 之后可能失效，这里用完即弃。
			line := s.line.Next(idx + 1)
			if m := tokenRe.FindSubmatch(line[:len(line)-1]); m != nil {
				s.cb(string(m[1]))
				s.cb = nil // 只上报一次
			}
		}
	}
	n, err := s.dst.Write(p)
	s.mu.Unlock()
	return n, err
}

// Token returns the latest one-shot access token captured from the opencode startup
// log, or "" when none has been observed yet (e.g. opencode not started).
func (m *OpencodeManager) Token() string {
	m.tokenMu.RLock()
	defer m.tokenMu.RUnlock()
	return m.token
}

// WaitToken blocks until a token is captured from the opencode startup log or the
// timeout elapses. It returns the token (possibly empty on timeout or if opencode
// has exited).
//
// 等待也会在「本代凭据已被别的路径落定」时提前结束：反代的 EnsureAuthProbe
// 会拿上一代保留的会话 cookie 反复探测，成功即落定 —— 那种情况下不必再等日志里
// 的 token（慢设备上它可能晚 20 秒才打印）。调用方用 SessionSettled 判断是不是
// 这一种，不要把空 token 误报成「没等到 token」。
func (m *OpencodeManager) WaitToken(timeout time.Duration) string {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if tok := m.Token(); tok != "" {
			return tok
		}
		if m.SessionSettled() {
			break
		}
		// 若 opencode 进程已退出，不再等待。
		if !m.Running() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return m.Token()
}

// AuthCookie returns the opencode session cookie (e.g. "opencode-auth-xxx=yyy") that the
// proxy carries when forwarding to opencode. Empty until ExchangeToken succeeds.
func (m *OpencodeManager) AuthCookie() string {
	m.authMu.RLock()
	defer m.authMu.RUnlock()
	return m.authCookie
}

func (m *OpencodeManager) setAuthCookie(ck string) {
	m.authMu.Lock()
	m.authCookie = ck
	m.authMu.Unlock()
}

// bumpSessionGen 在每次 opencode 启动时递增启动代号，使此前那代的凭据不再算「已落定」。
func (m *OpencodeManager) bumpSessionGen() {
	m.sessionMu.Lock()
	m.sessionGen++
	m.sessionMu.Unlock()
}

// SessionGen 返回当前的 opencode 启动代号。captureOpencodeSession 必须在**开始等待 token 之前**
// 取一次，结束时用同一个代号做 compare-and-set（见 markSessionSettledGen）：
// 等待期间 opencode 可能又重启了一代（等待最长 20 秒，期间足够发生一次重启），用「当前
// 代号」标记会把**新一代**误标成凭据已落定，反代据此放行，用户被送进 opencode 的未授权页。
func (m *OpencodeManager) SessionGen() int {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	return m.sessionGen
}

// RemoteAtStart 返回当前 opencode 进程启动时是否带了 --service（公网隧道）。
// 配置里开了远程访问、但这个进程不是 service 模式时，隧道永远不会出现，
// 必须重启一次 —— 一键配对据此决定要不要重启（见 handlePairQuick）。
func (m *OpencodeManager) RemoteAtStart() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.remoteAtStart
}

// SessionSettled 报告本代 opencode 的访问凭据是否已经可用。
//
// opencode 每次启动都会打印一次性 token，opencode 用它换取 opencode-auth-* 会话 cookie
// （见 captureOpencodeSession）。凭据可用之前反代转发必然被 opencode 拒绝（401），因此
// 反代据此决定「继续显示等待页」还是「放行」（见 reverseProxy.state）。
//
// 语义已从「等待结束」收紧为「凭据确实可用」：旧实现无论拿没拿到 token 都会落定，
// 慢启动时会把用户放行到一个没有 cookie 的 opencode，只看到 401。
func (m *OpencodeManager) SessionSettled() bool {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	return m.sessionReadyGen >= m.sessionGen
}

// SessionAuthFailed 报告本代是否已确认「拿不到 opencode 会话凭据」：首次等待窗口内
// 没有 token，保留的 cookie 也没能通过探测（被 401 拒绝、从未存过、或探测无结论）。
// 它只影响等待页的文案：反代不会因此放行，后台补偿（StartAuthRepair）仍会继续
// 尝试，直到超时或 opencode 重启。
func (m *OpencodeManager) SessionAuthFailed() bool {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	return m.sessionAuthFailedGen == m.sessionGen && m.sessionReadyGen < m.sessionGen
}

// markAuthFailedGen 标记「这一代拿不到凭据」（compare-and-set，语义同
// markSessionSettledGen）：等待期间 opencode 若已重启，这次失败不属于新一代。
func (m *OpencodeManager) markAuthFailedGen(gen int) {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if gen != m.sessionGen {
		return
	}
	m.sessionAuthFailedGen = gen
}

// cancelAuthRepair 停掉正在跑的凭据补偿 goroutine。重复调用安全。
func (m *OpencodeManager) cancelAuthRepair() {
	m.sessionMu.Lock()
	if m.authRepairCancel != nil {
		close(m.authRepairCancel)
		m.authRepairCancel = nil
	}
	m.sessionMu.Unlock()
}

// StartAuthRepair 在「本代确认拿不到凭据」之后启动后台补偿：按退避继续等 opencode
// 打印 token（慢设备上要等插件加载完才会打印），拿到就兑换并落定；同时探测上一次
// 留下的 cookie 是否变得可用。不设「只试一次」：token 在 opencode 进程生命周期内可以
// 重复兑换，重试只是一次本地 HTTP 请求；而只试一次会让慢设备（token 晚于 40 秒）
// 永久停在等待页，用户重启 opencode 也只会重来一遍同样的窗口。
func (m *OpencodeManager) StartAuthRepair(gen int) {
	m.sessionMu.Lock()
	// 调用方刚标记完失败，但中间可能已经换了一代（Stop/Start）：迟到的补偿只会在
	// 第一轮等完退避后自行退出，不如在这里就拦掉，避免它把取消通道换成一条没人
	// 需要的新通道。
	if gen != m.sessionGen {
		m.sessionMu.Unlock()
		return
	}
	if m.authRepairCancel != nil {
		close(m.authRepairCancel)
	}
	cancel := make(chan struct{})
	m.authRepairCancel = cancel
	m.sessionMu.Unlock()
	go m.repairSession(gen, cancel)
}

// repairSession 是 StartAuthRepair 的实际执行体，按启动代号自我约束：gen 变了
// （opencode 重启）或已落定就退出，绝不把结果写到新一代身上。
func (m *OpencodeManager) repairSession(gen int, cancel <-chan struct{}) {
	backoff := []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second}
	deadline := time.Now().Add(opencodeAuthRepairBudget)
	reported := false
	for i := 0; ; i++ {
		wait := backoff[len(backoff)-1]
		if i < len(backoff) {
			wait = backoff[i]
		}
		select {
		case <-cancel:
			return
		case <-time.After(wait):
		}
		if m.SessionGen() != gen || m.SessionSettled() {
			return
		}
		if !m.Running() {
			// 进程已退出：这不是凭据问题，state() 会按 stopped 呈现。
			return
		}
		if tok := m.Token(); tok != "" {
			if err := m.ExchangeToken(); err != nil {
				m.logWarn("[opencode] session recovery: token exchange failed: %v", err)
			} else {
				m.markSessionSettledGen(gen)
				m.logInfo("[opencode] session recovered from the delayed access token")
				return
			}
		}
		if m.ProbeAuth(opencodeAuthProbeTimeout) == authProbeValid {
			m.markSessionSettledGen(gen)
			m.logInfo("[opencode] session recovered: existing cookie accepted by opencode")
			return
		}
		if time.Now().After(deadline) {
			if !reported {
				m.logError("[opencode] could not obtain opencode session credentials within %s; the waiting page stays until opencode is restarted", opencodeAuthRepairBudget)
				reported = true
			}
			return
		}
	}
}

// authProbeResult 是「现有 cookie 还能不能用」的三态判定。
type authProbeResult int

const (
	// authProbeUnknown：探测没有结论（opencode 还没开始服务、路由还没挂上、超时）。
	// 绝不能把这种情况当成「cookie 无效」：慢设备上 20 秒时 opencode 的插件可能还在加载。
	authProbeUnknown authProbeResult = iota
	authProbeValid
	authProbeInvalid
)

const (
	opencodeAuthProbeTimeout = 1500 * time.Millisecond
	// authProbeInterval 是热路径探测的最小间隔（等待页 1.5 秒轮询一次）。
	authProbeInterval = 2 * time.Second
	// opencodeAuthRepairBudget 是后台补偿的总时长：慢设备插件加载通常 30~60 秒，
	// 留足余量但不无限重试。
	opencodeAuthRepairBudget = 5 * time.Minute
)

// ProbeAuth 用当前保存的 opencode 会话 cookie 请求一次 opencode 根路径，判断凭据是否仍然有效。
//
// 判据只有三种：401 = 明确未授权；303/200 = 授权有效；其它（连接错误、404、5xx）
// = 未知。opencode 的 authorizeIndex 对**有效 cookie + 不带 token 的 GET /** 直接放行
// 首页（200），未授权回 401；303 只在地址带 ?token= 时出现（探测不带 token，正常
// 看不到，这里仍按有效处理以免上游行为变化被误判成失败）。插件尚未加载完时路由
// 可能还没挂上，所以不能把 404 当成失败。
//
// 没有保存过 cookie 时直接返回 authProbeInvalid 且**不发请求**：调用方据此走
// 「等新 token」的路径，不要把它当成「opencode 拒绝了旧凭据」（日志里要区分两者）。
func (m *OpencodeManager) ProbeAuth(timeout time.Duration) authProbeResult {
	m.authMu.RLock()
	ck := m.authCookie
	m.authMu.RUnlock()
	if ck == "" {
		return authProbeInvalid
	}
	port := GetConfig().OpencodePort
	if port <= 0 {
		return authProbeUnknown
	}
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", port), nil)
	if err != nil {
		return authProbeUnknown
	}
	req.Header.Set("Cookie", ck)
	client := &http.Client{
		Timeout: timeout,
		// 探测只看第一跳状态码：opencode 对有效 cookie 回 303 到 "./"，跟随过去会多打一次。
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return authProbeUnknown
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	switch resp.StatusCode {
	case http.StatusOK, http.StatusFound, http.StatusSeeOther:
		return authProbeValid
	case http.StatusUnauthorized:
		return authProbeInvalid
	default:
		return authProbeUnknown
	}
}

// EnsureAuthProbe 由反代热路径调用：端口已通但凭据未落定时，后台探测一次旧 cookie
// 是否可用（成功就落定）。带节流与并发去重，绝不阻塞调用方。
func (m *OpencodeManager) EnsureAuthProbe() {
	if m.AuthCookie() == "" {
		return
	}
	m.authProbeMu.Lock()
	if m.authProbeBusy || time.Since(m.authProbeAt) < authProbeInterval {
		m.authProbeMu.Unlock()
		return
	}
	m.authProbeBusy = true
	m.authProbeMu.Unlock()

	gen := m.SessionGen()
	go func() {
		res := m.ProbeAuth(opencodeAuthProbeTimeout)
		m.authProbeMu.Lock()
		m.authProbeBusy = false
		m.authProbeAt = time.Now()
		m.authProbeMu.Unlock()
		if res == authProbeValid {
			m.markSessionSettledGen(gen)
		}
	}()
}

// resetAuthProbe 让下一次 EnsureAuthProbe 立刻执行（每次 Start 换新代时调用）。
func (m *OpencodeManager) resetAuthProbe() {
	m.authProbeMu.Lock()
	m.authProbeBusy = false
	m.authProbeAt = time.Time{}
	m.authProbeMu.Unlock()
}

// markSessionSettled 标记「此刻这一代」凭据已落定（等价于
// markSessionSettledGen(SessionGen())）。异步等待 token 的路径必须用
// markSessionSettledGen 传**发起等待时**那一代的代号，不能走这个「取当前代号」的
// 便捷入口，否则等待期间的 opencode 重启会被误标（见 SessionGen 的说明）。
func (m *OpencodeManager) markSessionSettled() {
	m.markSessionSettledGen(m.SessionGen())
}

// markSessionSettledGen 只在 gen 仍是当前启动代号时才标记落定（compare-and-set）。
//
// 语义：只有发起这次等待的那一代才算「已落定」。若等待期间 opencode 已重启（gen 前进），
// 这一代的结果不代表新一代的凭据状态 —— 新一代由它自己的 captureOpencodeSession 负责标记。
// 调用方必须**确认凭据真的可用**（token 兑换成功、或旧 cookie 通过探测）才调用本方法；
// 等待超时不再自动落定（旧语义会把用户放行到没有 cookie 的 opencode，只见 401）。
func (m *OpencodeManager) markSessionSettledGen(gen int) {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if gen != m.sessionGen {
		return
	}
	m.sessionReadyGen = gen
}

// ExchangeToken 用启动日志中捕获的一次性 token 访问一次带 token 的 opencode 地址
// （http://127.0.0.1:<opencodePort>/?token=XXX），从响应头的 Set-Cookie 中提取
// opencode 会话 cookie（opencode-auth-*）并保存。此后反代访问 opencode 时携带该 cookie、
// 访问不带 token 的地址即可。
//
// 失败语义（重要）：没有换到 opencode-auth-* cookie 时**返回错误**，不能像旧实现那样
// 静默返回 nil —— 那样「token 无效 / opencode 版本不匹配 / 响应异常」与「成功换取」
// 完全无法区分，日志里没有线索，用户只能靠自己撞上 opencode 的未授权响应发现。
// 调用方是 captureOpencodeSession，它已有 logWarn 兜底（见 main.go）。
func (m *OpencodeManager) ExchangeToken() error {
	tok := m.Token()
	if tok == "" {
		// 没有可用的 token（旧版 opencode 不打印 token，或本次启动的 token 已被消费）：
		// 这不是错误，调用方本就不该在这一代换凭据。captureOpencodeSession 只在拿到
		// 非空 token 时才调用本函数，因此这里不会掩盖真实故障。
		return nil
	}
	port := GetConfig().OpencodePort
	target := fmt.Sprintf("http://127.0.0.1:%d/?token=%s", port, url.QueryEscape(tok))
	// 用 CookieJar 自动收集访问链路中所有 Set-Cookie（含重定向响应），
	// 确保能取到 opencode 下发的认证 cookie（opencode-auth-*）。
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		Jar:     jar,
	}
	resp, err := client.Get(target)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	cookies := jar.Cookies(&url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)})
	for _, c := range cookies {
		if strings.HasPrefix(c.Name, "opencode-auth-") && c.Value != "" {
			m.setAuthCookie(c.Name + "=" + c.Value)
			return nil
		}
	}
	// 带上状态码与收到的 cookie 数量：状态码能区分「token 被拒（4xx）」与
	// 「opencode 还没起来/端口不对（连接错误、5xx）」，数量能区分「一个 cookie 都没回」
	// 与「回了 cookie 但没有 opencode-auth-*（opencode 版本行为变了）」。
	return fmt.Errorf("token exchange got no opencode-auth-* cookie (http status %d, %d cookie(s) received)",
		resp.StatusCode, len(cookies))
}

func NewOpencodeManager(renv *RuntimeEnv) *OpencodeManager {
	return &OpencodeManager{
		renv:            renv,
		opencodePidFile: renv.OpencodePidFile,
		logf:            logAt,
	}
}

// logInfo / logWarn / logError 是 OpencodeManager 的日志出口包装（等级见 logging.go）。
func (m *OpencodeManager) logInfo(format string, a ...interface{}) {
	m.logf(levelInfo, format, a...)
}
func (m *OpencodeManager) logWarn(format string, a ...interface{}) {
	m.logf(levelWarn, format, a...)
}
func (m *OpencodeManager) logError(format string, a ...interface{}) {
	m.logf(levelError, format, a...)
}

// effectiveHome returns the HOME directory that opencode runs with: always the
// launch-time default (the real path behind /var/apps/OpenCode/shares/OpenCode).
//
// 主目录**不可切换**。历史上资源页可以把某个「已授权目录」设为 opencode 的 HOME，但那类
// 目录的权限由平台共享模型（飞牛用户共享的 mode 000 + ACL + `system.trim_acl`）决定：
// opencode 写出的每个文件能否被读，取决于飞牛层当时写下的那条逐文件记录，记录一旦写坏，
// 连文件属主（opencode 自己）都会 EACCES —— 表现为 `opencode plugin …` 一启动就崩、插件装不上，
// 而任何「清理陈旧锁」之类的自愈都无从下手。因此该功能连同 HomeDir 配置项整体移除。
func (m *OpencodeManager) effectiveHome() string {
	if m.renv == nil {
		return ""
	}
	return m.renv.Home
}

// workspaceDir 返回 opencode 进程的工作目录（cwd）：配置里有可用目录就用它，否则退回
// 应用安装目录。
//
// 配置值是用户从「目录」页选的已授权目录，可能因为取消授权 / 删目录 / 手改 config.json
// 而失效。启动前必须再校验一次：一个不存在的 cwd 会让 exec.Start 直接失败，表现为
// 「opencode 起不来」，比退回安装目录糟得多。校验失败只记 WARN（并在状态里体现），
// 不阻断启动。
// validWorkspace 校验一个目录能否作为 opencode 的 cwd：绝对路径、存在、是目录。
func validWorkspace(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || !filepath.IsAbs(p) {
		return ""
	}
	st, err := os.Stat(p)
	if err != nil || !st.IsDir() {
		return ""
	}
	return p
}

// workspaceDir 返回 opencode 进程的工作目录（cwd）。
//
// 顺序：配置里的 workspace → 默认值（@appshare/opencode-console/workspace，
// 由 cmd/main 通过 OPENCODE_DEFAULT_WORKSPACE 注入）→ 空。
// 2.2.7 起**绝不回退到应用安装目录**（TRIM_APPDEST，/volx/@appcenter/<app>）：
// target 是只读的应用代码目录，回退会表现为「新建项目落在 @appcenter」。
// 返回空由 Start 明确报错，而不是静默用错目录。
func (m *OpencodeManager) workspaceDir() string {
	if ws := validWorkspace(GetConfig().Workspace); ws != "" {
		return ws
	}
	if m.renv != nil {
		if ws := validWorkspace(m.renv.DefaultWorkspace); ws != "" {
			return ws
		}
	}
	return ""
}

// bindAddr 返回 opencode 的绑定地址（仅用于日志与界面展示，真正生效的是启动参数）。
func (m *OpencodeManager) bindAddr(cfg AppConfig) string {
	// 公网隧道要求 0.0.0.0（实测：绑 127.0.0.1 时 opencode 不会建立隧道），
	// 开启后局域网也同时可直接连接 —— 「局域网直连」开关已移除。
	if cfg.RemoteTunnel {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

// WorkspaceInfo 是工作目录的对外快照（GET /api/workspace）。
type WorkspaceInfo struct {
	Path      string `json:"path"`      // 配置里设置的工作目录，空表示未配置（opencode 不会启动）
	Effective string `json:"effective"` // 实际生效的目录；未配置/不可用时为空
	// Configured 表示配置值当前是否真的可用（存在、是目录）。false 时 opencode 拒绝启动。
	Configured bool   `json:"configured"`
	Error      string `json:"error,omitempty"`
	Running    bool   `json:"running"`
	// RestartRequired 表示配置已改但正在运行的 opencode 仍用旧目录，需要重启才生效。
	RestartRequired bool `json:"restartRequired"`
}

// WorkspaceInfo 汇总工作目录状态。调用方不需要持锁。
func (m *OpencodeManager) WorkspaceInfo() WorkspaceInfo {
	cfg := GetConfig()
	info := WorkspaceInfo{Path: cfg.Workspace, Effective: m.workspaceDir()}
	// 默认路径（@appshare/opencode-console/workspace）也算已配置
	info.Configured = info.Effective != ""
	if !info.Configured {
		info.Error = "workspace not configured"
	}
	m.mu.Lock()
	started := m.workspaceAtStart
	m.mu.Unlock()
	info.Running = m.Running()
	info.RestartRequired = info.Running && started != "" && started != info.Effective
	return info
}

// agentsHomeDir 返回 opencode 的「共享 agent 配置根」目录（$HOME/.agents）。
//
// opencode 用它解析技能 / 全局指令等**跨 agent 工具共享**的配置，而这条共享根刻意与
// opencode 自己的数据目录（~/.opencode）分开（见 @opencode/cli-home-paths 的
// resolveAgentsHome：显式配置 > $DSH_AGENTS_HOME > ~/.agents）。主目录不可切换
// （见 effectiveHome），所以它恒为当前主目录下的 .agents。home 为空（开发环境没给
// HOME）时返回空串，调用方据此不下发 / 不创建。
func agentsHomeDir(home string) string {
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".agents")
}

// ensureAgentsHome 检测并创建共享 agent 配置根（$HOME/.agents）。
//
// opencode 启动时不会自己创建这个目录（缺失时技能与全局指令静默为空），所以由控制台
// 启动时建好 —— 控制台是 opencode 的守护者，opencode 每次启动都晚于它。
// 创建成功不输出日志（基础成功操作不记日志，见 AGENTS 规则 7）；失败只记 ERROR 并
// 继续启动 —— 控制台是这个设备的带外入口，不该为一个目录起不来。
func ensureAgentsHome(home string) {
	dir := agentsHomeDir(home)
	if dir == "" {
		return
	}
	// MkdirAll 自带「检测 + 创建」：目录已存在时是空操作，不是错误。
	if err := os.MkdirAll(dir, 0o755); err != nil {
		logError("[agents] failed to create agents home %s: %v", dir, err)
	}
}

// Running reports whether opencode is currently active.
func (m *OpencodeManager) Running() bool {
	m.mu.Lock()
	trackedAlive := m.cmd != nil && m.cmd.Process != nil && !m.stopped()
	m.mu.Unlock()
	if trackedAlive {
		return true
	}
	// opencode 装插件自重启：m.cmd 里的旧进程已退出，但在 /proc 中可能还有新的 opencode
	// 进程在运行，此时仍视为 running（避免概览页误判为已停止、CPU/内存读不到）。
	return m.effectivePID() > 0
}

func (m *OpencodeManager) stopped() bool {
	if m.cmd == nil || m.cmd.Process == nil {
		return true
	}
	if m.cmd.ProcessState != nil {
		return true
	}
	// ProcessState 只有 Wait() 会写，而 opencode 自行退出（崩溃、被用户在终端里 kill、
	// 自重启后新进程没能拉起）时控制台并不一定 Wait 过它 —— 只看 ProcessState 会把
	// 一个已死的受管子进程一直当成「仍在运行」：Status/Running 报 running、Start 以
	// 「already running」拒绝、Stop 因 /proc 里找不到实时 opencode 而提前返回，用户除了
	// 重启控制台没有任何出路。这里补一次 PID 存活性判定（僵尸态由 processAlive 判死，
	// 正好覆盖「已退出但未回收」）。
	if !processAlive(m.cmd.Process.Pid) {
		return true
	}
	return false
}

// PID returns the current opencode pid or 0.
func (m *OpencodeManager) PID() int {
	return m.effectivePID()
}

// alreadyRunningLocked 报告「是否已有受管的、仍存活的 opencode 进程」——Start 的前置检查。
// 调用方必须持有 m.mu。单独抽出来是为了让「受管进程已死」这条路径可测（不必真的
// 去拉起一个 opencode 进程）。
func (m *OpencodeManager) alreadyRunningLocked() bool {
	return m.cmd != nil && m.cmd.Process != nil && !m.stopped()
}

// isOpencodeEntry 判断某参数的文件名（basename）是否为 opencode CLI 入口。匹配范围与
// opencode-market 的 opencodeArgv() 保持一致（bin.js / bin.ts / opencode），并兼容历史形态
// opencode.js / opencode.ts：opencode 被 detached helper 重新拉起后的 argv 形如
// `node <...>/bin.js web --no-open --port <port>`，入口文件名不在匹配集合内
// 就无法重新发现新 PID，导致概览 CPU/内存监控失效。
func isOpencodeEntry(base string) bool {
	switch base {
	case "opencode", "opencode.js", "opencode.ts", "bin.js", "bin.ts":
		return true
	}
	return false
}

// findOpencodePid 在 /proc 中扫描当前在运行的 opencode 进程 pid。opencode 装插件自重启后，
// 新进程由 opencode 自己拉起，PID 会变化，此时 m.cmd 记录的旧 PID 已失效，需要
// 通过匹配命令行（`opencode web --no-open --port <port>`）重新发现。返回 0 表示未找到。
// 注意：僵尸进程（/proc/<pid>/cmdline 为空）不会命中。
func (m *OpencodeManager) findOpencodePid() int {
	port := strconv.Itoa(GetConfig().OpencodePort)
	best := 0
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pidStr := e.Name()
		if pidStr[0] < '0' || pidStr[0] > '9' {
			continue
		}
		pid, err := strconv.Atoi(pidStr)
		if err != nil || pid <= 0 {
			continue
		}
		// 跳过自身（opencode 是 Go 二进制，不会是 opencode，但排除自身更稳妥）。
		data, err := os.ReadFile("/proc/" + pidStr + "/cmdline")
		if err != nil {
			continue
		}
		args := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
		if len(args) < 2 {
			continue
		}
		hasOpencode := false
		hasWeb := false
		hasPort := false
		for _, a := range args {
			base := a
			if i := strings.LastIndexByte(base, '/'); i >= 0 {
				base = base[i+1:]
			}
			if isOpencodeEntry(base) {
				hasOpencode = true
			}
			// 子命令随版本不同：新版是 `opencode serve`，老版本（Opencode 那套）是
			// `opencode web --no-open`。两种都认，否则自重启后永远发现不了新进程。
			if a == "web" || a == "serve" {
				hasWeb = true
			}
			// 兼容 `--port <port>` 与 `--port=<port>` 两种写法。
			if a == port || (strings.HasPrefix(a, "--port=") && strings.TrimPrefix(a, "--port=") == port) {
				hasPort = true
			}
		}
		if hasOpencode && hasWeb && (hasPort) {
			// 取最大 pid，通常是最新启动的 opencode 实例。
			if pid > best {
				best = pid
			}
		}
	}
	return best
}

// processAlive reports whether /proc/<pid> still exists and the process is not
// a zombie. 判断“进程是否存活”不能只看 /proc/<pid> 目录是否存在：opencode 是 opencode
// 的直接子进程，退出后若从未 Wait() 回收会长期保持僵尸态（/proc 目录仍在），
// 而僵尸进程的 cmdline 为空、CPU 时间与 RSS 均为 0。若把僵尸当作存活，
// effectivePID 会一直返回旧 PID，导致 opencode-market 自重启后概览 CPU/内存监控
// 读到 0。这里通过 /proc/<pid>/stat 的状态字段（'Z' 僵尸 / 'X' 死）识别并判死。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(data)
	// 定位 comm 结束的 ')'（comm 可能含空格/括号），其后紧跟状态字段。
	idx := strings.LastIndexByte(s, ')')
	if idx == -1 || idx+2 >= len(s) {
		return true // 解析不出状态时按存活处理（保守）
	}
	state := s[idx+2]
	return state != 'Z' && state != 'X'
}

// effectivePID returns the opencode pid that should be used for stats/lifecycle.
// 它优先取 m.cmd 记录的 PID；若该 PID 已失效（如 opencode 装插件自重启），则尝试在
// /proc 中重新发现实时 opencode 进程（结果缓存在 livePid，避免频繁扫描 /proc）。
// 注意：这里只做只读发现，不修改 m.cmd——Stop/Start 仍以 m.cmd 为准。
func (m *OpencodeManager) effectivePID() int {
	m.mu.Lock()
	tracked := 0
	var trackedCmd *exec.Cmd
	if m.cmd != nil && m.cmd.Process != nil {
		tracked = m.cmd.Process.Pid
		trackedCmd = m.cmd
	}
	m.mu.Unlock()

	m.livePidMu.Lock()
	defer m.livePidMu.Unlock()
	// 每 2 秒最多重新扫描一次 /proc，避免高频调用拖慢接口。
	if m.livePid > 0 && time.Since(m.pidCheckedAt) < 2*time.Second && processAlive(m.livePid) {
		return m.livePid
	}
	if tracked > 0 && processAlive(tracked) {
		m.livePid = tracked
		m.pidCheckedAt = time.Now()
		return tracked
	}
	// 被跟踪的 PID 已失效，重新发现实时 opencode 进程。
	prevLive := m.livePid
	found := m.findOpencodePid()
	m.livePid = found
	m.pidCheckedAt = time.Now()
	// 只在实时 PID 真正变化时记一行：本函数由状态轮询高频调用，而 opencode 自重启后
	// m.cmd 里的旧 PID 永远是「已死」，按 found != tracked 判定会每次调用都刷一行
	// （历史上曾把同一行刷出 3500+ 条）。
	if found > 0 && found != prevLive {
		m.logInfo("opencode pid changed: tracked=%d -> live=%d", tracked, found)
		// 旧受管进程（opencode-market 自重启前的）已退出：异步回收，避免残留僵尸。
		// 即使反代 hook 未触发（如自发重启），这里也能兜底回收。ProcessState
		// 守卫保证每个 cmd 只发起一次 Wait。
		if trackedCmd != nil && trackedCmd.ProcessState == nil {
			cp := trackedCmd
			go m.reapCmd(cp)
		}
	}
	if found > 0 {
		// 刷新 opencode 服务 PID 文件：opencode 自重启（opencode-market）后新 PID 不在 m.cmd 中，
		// 只有这里重新发现时才有机会把 opencode PID 文件更新为实时 PID。
		m.writeOpencodePidFile(found)
	}
	return found
}

// writeOpencodePidFile 把 opencode 实时 PID 写入数据目录下的 opencode.pid（仅在路径配置且
// PID 与上次写入不同时执行，避免高频调用反复写文件）。opencode 启动、自重启后重新
// 发现新 PID 时调用；文件只记录 opencode 服务进程的 PID，与 opencode 控制台的
// opencode.pid 相互独立。
func (m *OpencodeManager) writeOpencodePidFile(pid int) {
	m.pidMu.Lock()
	defer m.pidMu.Unlock()
	if m.opencodePidFile == "" || pid <= 0 || pid == m.opencodePidFilePid {
		return
	}
	if err := writePidFile(m.opencodePidFile, pid); err != nil {
		m.logError("failed to write opencode pid file %s: %v", m.opencodePidFile, err)
		return
	}
	// 写入成功是常规操作，不记日志。
	m.opencodePidFilePid = pid
}

// removeOpencodePidFile 移除 opencode 服务 PID 文件（opencode 停止或自重启窗口内）：
// opencode 进程不存在时文件不应残留旧 PID，空路径为无操作。
func (m *OpencodeManager) removeOpencodePidFile() {
	m.pidMu.Lock()
	defer m.pidMu.Unlock()
	if m.opencodePidFile == "" {
		return
	}
	m.opencodePidFilePid = 0
	if err := os.Remove(m.opencodePidFile); err != nil && !os.IsNotExist(err) {
		m.logError("failed to remove opencode pid file %s: %v", m.opencodePidFile, err)
	}
}

// readOpencodePidFile 读取 opencode 服务 PID 文件（数据目录下的 opencode.pid）
// 中记录的 opencode 进程 PID。文件内容为纯数字（可能带首尾空白），返回记录的正整数；
// 文件不存在、内容非法或未配置路径时返回 0。
func (m *OpencodeManager) readOpencodePidFile() int {
	if m.opencodePidFile == "" {
		return 0
	}
	data, err := os.ReadFile(m.opencodePidFile)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// killPidGracefully 对单个 PID 做优雅终止：先发 SIGTERM 等待退出，短暂超时后
// 若仍未退出则补发 SIGKILL。它只针对该 PID 本身（不杀进程组），用于「opencode.pid」
// 精确保底——避免进程组 kill 误伤同进程组内其它无关进程。
func (m *OpencodeManager) killPidGracefully(pid int) {
	if pid <= 0 || !processAlive(pid) {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	time.Sleep(2 * time.Second)
	if processAlive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// reapCmd 回收已退出的受管 opencode 子进程（调用 Wait），避免其残留为僵尸进程。
// 僵尸/已退出进程的 Wait 会立即返回；进程仍存活（如 Stop 后尚在优雅退出）时
// 不阻塞调用方——由后台 goroutine 内的 Wait 在进程退出后完成回收。ProcessState
// 守卫保证同一个 cmd 最多发起一次 Wait，重复调用为无操作。
func (m *OpencodeManager) reapCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.ProcessState != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
		// 回收成功是常规收尾，不记日志。
	case <-time.After(3 * time.Second):
		m.logWarn("reap of opencode child pid %d deferred (process still shutting down)", cmd.Process.Pid)
	}
}

// notifySelfRestart 由反向代理在检测到 opencode 市场（opencode-market）的一键自重启请求
// （POST /opencode-market/restart 返回 200）时调用。此时 opencode 会自行拉起重启（detached
// helper），新进程不再是本控制台的直接子进程：立即作废缓存的 PID 与 CPU/内存
// 采样，把 PID 文件回退到控制台自身（保证文件中 PID 存活），并启动后台 watcher
// 重新发现新 opencode PID、刷新 PID 文件与概览监控。
func (m *OpencodeManager) notifySelfRestart() {
	m.mu.Lock()
	tracked := 0
	if m.cmd != nil && m.cmd.Process != nil {
		tracked = m.cmd.Process.Pid
	}
	m.mu.Unlock()

	// 作废 livePid 缓存与 CPU/内存采样缓存，迫使下一次 Status/Stats 重新发现，
	// 避免概览页在重启窗口内继续展示旧 PID 的 0 CPU / 0 内存。
	m.livePidMu.Lock()
	m.livePid = 0
	m.pidCheckedAt = time.Now()
	m.livePidMu.Unlock()
	m.statsMu.Lock()
	m.cpuBasePid, m.cpuBaseNs, m.cpuBaseAt, m.cpuSamples = 0, 0, time.Time{}, 0
	m.lastCpu, m.lastMemory = 0, 0
	m.statsMu.Unlock()

	// 自重启窗口内先移除 opencode PID 文件（旧进程即将退出，文件中不应残留旧 PID），
	// 新 opencode PID 由 watchSelfRestart / effectivePID 发现后再写回。
	m.removeOpencodePidFile()
	m.logInfo("opencode self-restart requested (old pid=%d), watching for the replacement", tracked)
	go m.watchSelfRestart(tracked)
}

// watchSelfRestart 等待 opencode 市场自重启完成并恢复监控：先等旧进程退出（含僵尸态
// ——见 processAlive），再轮询 /proc 发现新 opencode PID，成功后刷新 livePid、opencode PID
// 文件与 startedAt。任一阶段超时即放弃（如重启被 opencode-market 拒绝、新进程未能拉起）。
func (m *OpencodeManager) watchSelfRestart(oldPID int) {
	// 阶段一：等待旧进程退出。opencode-market 在返回 HTTP 响应后约 0.5s 才对自己
	// SIGTERM，期间旧进程仍存活；若一直存活（重启被拒绝），无需继续等待。
	waitDead := time.Now().Add(30 * time.Second)
	for {
		if !processAlive(oldPID) {
			break
		}
		if time.Now().After(waitDead) {
			m.logWarn("opencode self-restart: tracked pid %d still alive after 30s, restart likely rejected", oldPID)
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	// 旧进程已退出（僵尸态）：回收 m.cmd 中对应的受管子进程（Wait 立即返回），
	// 清除僵尸。仅当 m.cmd 仍指向旧 PID 时回收，避免误回收期间被替换的新 cmd。
	if oldPID > 0 {
		m.mu.Lock()
		mc := m.cmd
		m.mu.Unlock()
		if mc != nil && mc.Process != nil && mc.Process.Pid == oldPID {
			m.reapCmd(mc)
		}
	}
	// 阶段二：轮询 /proc 等待新 opencode 进程出现（端口释放 + 拉起通常 1~3 秒）。
	deadline := time.Now().Add(90 * time.Second)
	for {
		if found := m.findOpencodePid(); found > 0 {
			m.livePidMu.Lock()
			m.livePid = found
			m.pidCheckedAt = time.Now()
			m.livePidMu.Unlock()
			m.writeOpencodePidFile(found)
			// startedAt 是 opencode 启动 opencode 的时间，自重启后已失真；从
			// /proc 读新进程的真实启动时间，让状态接口返回准确的启动时刻。
			if start, ok := procStartTime(found); ok {
				m.mu.Lock()
				m.startedAt = start
				m.mu.Unlock()
			}
			m.logInfo("opencode self-restart detected: tracked=%d -> live=%d", oldPID, found)
			return
		}
		if time.Now().After(deadline) {
			m.logError("opencode self-restart: no replacement found within 90s (old pid=%d)", oldPID)
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// procStartTime 从 /proc/<pid>/stat 的 starttime（字段 22，单位为时钟滴答）结合
// /proc/stat 的 btime（系统启动时刻）换算进程的真实启动时间。
func procStartTime(pid int) (time.Time, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return time.Time{}, false
	}
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx == -1 || idx+2 > len(s) {
		return time.Time{}, false
	}
	fields := strings.Fields(s[idx+2:])
	// 状态字段之后按 /proc/[pid]/stat 的字段号偏移：fields[0]=state(3)、
	// fields[1]=ppid(4)…… fields[19]=starttime(22)。
	if len(fields) < 20 {
		return time.Time{}, false
	}
	startTicks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	boot, err := bootTime()
	if err != nil {
		return time.Time{}, false
	}
	secs := float64(startTicks) / clkTCK
	return boot.Add(time.Duration(secs * float64(time.Second))), true
}

// bootTime 从 /proc/stat 读取系统启动时刻（btime, Unix 秒），用于换算进程启动时间。
func bootTime() (time.Time, error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "btime ") {
			sec, err := strconv.ParseInt(strings.TrimSpace(line[len("btime "):]), 10, 64)
			if err != nil {
				return time.Time{}, err
			}
			return time.Unix(sec, 0), nil
		}
	}
	return time.Time{}, fmt.Errorf("btime not found in /proc/stat")
}

// procCPUTicks reads a process's utime and stime (clock ticks) from /proc/<pid>/stat.
// It locates the comm field by scanning past the last ')' so a name containing
// spaces or parens does not confuse the parse.
func procCPUTicks(pid int) (uint64, uint64, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, false
	}
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx == -1 || idx+2 > len(s) {
		return 0, 0, false
	}
	fields := strings.Fields(s[idx+2:])
	// After state: fields[0]=state, [11]=utime, [12]=stime
	if len(fields) < 13 {
		return 0, 0, false
	}
	utime, err1 := strconv.ParseUint(fields[11], 10, 64)
	stime, err2 := strconv.ParseUint(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return utime, stime, true
}

// procRSSMB reads a process's resident set size (MB) from /proc/<pid>/status.
func procRSSMB(pid int) int64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, err := strconv.ParseInt(fields[1], 10, 64)
				if err == nil {
					return kb / 1024
				}
			}
			return 0
		}
	}
	return 0
}

// UptimeSeconds 返回 opencode 当前 PID **该进程**已运行的秒数（进程不在 / 读不到时返回 false）。
//
// 按 PID 缓存进程启动时刻：同一个 PID 的启动时刻是常量，而 Status() 每秒都会被 SSE 推
// 一次，没必要每秒读两遍 /proc（概览页的 CPU/内存也有同样的秒级缓存，见 Stats）。
// PID 变化（用户启停、装插件自重启）会让缓存失效并重新读取 —— 因此自重启后运行时间
// 会从新进程的启动时刻重新算起，这正是概览页要展示的语义。
//
// 注意：PID 复用（同一 PID 被另一个进程占用）理论上会让缓存偏旧，但这里只在
// 「PID 没变」时才复用缓存，而 opencode 的 PID 来自 effectivePID()/PID 文件（进程一换就是
// 新 PID）；Linux 的 PID 回绕需要几万个进程才能撞上，实际不会影响。
func (m *OpencodeManager) UptimeSeconds(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	m.procStartMu.Lock()
	if m.procStartPid != pid || !m.procStartOK {
		start, ok := procStartTime(pid)
		m.procStartPid, m.procStartAt, m.procStartOK = pid, start, ok
	}
	start, ok := m.procStartAt, m.procStartOK
	m.procStartMu.Unlock()
	if !ok {
		return 0, false
	}
	d := time.Since(start)
	if d < 0 {
		return 0, true
	}
	return int64(d / time.Second), true
}

// procCPUTimeNs 读取进程累计的 CPU 时间（纳秒）。
//
// 优先用 /proc/<pid>/schedstat 的首字段（调度器统计的 on-CPU 纳秒数）：它的精度足够
// 反映空闲进程零点几个百分点的占用。schedstat 不可用（内核没开 CONFIG_SCHEDSTATS）
// 或读数恒为 0 时退回 /proc/<pid>/stat 的 utime+stime（单位是 10ms 的时钟滴答）。
func procCPUTimeNs(pid int) (float64, bool) {
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/schedstat", pid)); err == nil {
		if f := strings.Fields(string(data)); len(f) >= 1 {
			if ns, err := strconv.ParseUint(f[0], 10, 64); err == nil && ns > 0 {
				return float64(ns), true
			}
		}
	}
	u, s, ok := procCPUTicks(pid)
	if !ok {
		return 0, false
	}
	return float64(u+s) * (float64(time.Second) / clkTCK), true
}

// Stats returns the opencode process CPU usage (%) and resident memory (MB).
//
// CPU% 是「占整机」的口径（按核心数归一，clamp 到 0-100）：与概览卡片的「CPU 使用率」
// 文案一致。采样点之间不足 200ms 时直接返回上次结果，避免多个状态订阅者（SSE + 页面
// 轮询）同时打进来把间隔切成一个个过短的窗口 —— 过短窗口正是旧实现恒为 0 的根因之一。
func (m *OpencodeManager) Stats() (float64, int64) {
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	// 优先用 m.cmd 记录的 PID；若已失效（opencode 装插件自重启），自动在 /proc 中
	// 重新发现实时 opencode 进程，避免因 PID 变化导致概览页 CPU/内存读不到。
	pid := m.effectivePID()
	if pid <= 0 {
		m.cpuBasePid, m.cpuBaseNs, m.cpuBaseAt, m.cpuSamples = 0, 0, time.Time{}, 0
		m.lastCpu, m.lastMemory = 0, 0
		return 0, 0
	}
	now := time.Now()
	ns, ok := procCPUTimeNs(pid)
	if !ok {
		// 读不到 CPU 时间（进程刚消失等）：内存照读，CPU 保留上次结果。
		m.lastMemory = procRSSMB(pid)
		return m.lastCpu, m.lastMemory
	}
	// PID 变了（自重启）或首次采样：只建立基线，这一轮没有可用的区间。
	if m.cpuBasePid != pid || m.cpuBaseAt.IsZero() {
		m.cpuBasePid, m.cpuBaseNs, m.cpuBaseAt, m.cpuSamples = pid, ns, now, 0
		m.lastMemory = procRSSMB(pid)
		return m.lastCpu, m.lastMemory
	}
	elapsed := now.Sub(m.cpuBaseAt).Seconds()
	if elapsed < 0.2 {
		return m.lastCpu, m.lastMemory
	}
	deltaNs := ns - m.cpuBaseNs
	// 负值只可能来自 PID 复用 / 计数器回退，按 0 处理。
	if deltaNs < 0 {
		deltaNs = 0
	}
	numCPU := float64(runtime.NumCPU())
	if numCPU <= 0 {
		numCPU = 1
	}
	cpu := deltaNs / float64(time.Second) / elapsed * 100 / numCPU
	// 轻度平滑：1 秒窗口的瞬时值抖动大，0.5/0.5 的滑动平均读起来稳定得多；首样本直接用实测值。
	if m.cpuSamples > 0 {
		cpu = cpu*0.5 + m.lastCpu*0.5
	}
	if cpu < 0 {
		cpu = 0
	} else if cpu > 100 {
		cpu = 100
	}
	m.lastCpu = cpu
	m.lastMemory = procRSSMB(pid)
	m.cpuBaseNs, m.cpuBaseAt = ns, now
	m.cpuSamples++
	return m.lastCpu, m.lastMemory
}

// dropEnvVar 从环境变量列表里剔除指定名字（原地过滤，复用底层数组）。
func dropEnvVar(env []string, name string) []string {
	prefix := name + "="
	out := env[:0]
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// buildEnv constructs the child environment, capturing PATH/HOME/SHELL/PNPM_HOME
// plus proxy and opencode-specific variables.
func (m *OpencodeManager) buildEnv() []string {
	cfg := GetConfig()
	env := os.Environ()
	// 不要把应用安装目录（/volx/@appcenter/<app>）传给 opencode：opencode 会把它当成
	// 可选的项目目录，出现在「打开目录」列表里，用户会误以为那是工作区。
	// 只剔除 TRIM_APPDEST —— TRIM_APPNAME 等仍要保留（增强插件宿主侧用它认应用名）。
	env = dropEnvVar(env, "TRIM_APPDEST")

	set := func(k, v string) {
		found := false
		for i, e := range env {
			if len(e) > len(k) && e[:len(k)] == k {
				env[i] = k + v
				found = true
				break
			}
			if e == k {
				env[i] = k + v
				found = true
				break
			}
		}
		if !found {
			env = append(env, k+v)
		}
	}

	// 设置页「自定义环境变量」：开关打开时读变量文件（值已加密）并注入。保留名在保存接口已被
	// 拒绝，这里再挡一道 —— 手工改过的文件也不该覆盖控制台管理的变量。
	// 放在 PATH/HOME/SHELL 等托管变量之前：后面的 set() 会原位覆盖，托管值永远最后生效。
	if cfg.OpencodeEnvEnabled {
		if vars, err := loadOpencodeEnv(opencodeEnvPath(m.renv), m.crypt); err != nil {
			logWarn("[opencode-env] failed to load custom environment variables: %v", err)
		} else {
			for _, v := range vars {
				if !opencodeEnvNameRe.MatchString(v.Name) || isOpencodeEnvReserved(v.Name) || strings.IndexByte(v.Value, 0) >= 0 {
					logWarn("[opencode-env] ignoring invalid or reserved variable name %q", v.Name)
					continue
				}
				set(v.Name+"=", v.Value)
			}
		}
	}

	if m.renv.Path != "" {
		pathVal := m.renv.Path
		// 控制台只使用平台通过环境变量（PATH）提供的 node24，不再前置其它 node 版本。
		// 当前选中的 opencode 版本自带的 node_modules/.bin 前置到 PATH：opencode 本体与它派生
		// 的 CLI 子进程（`opencode plugin …`）都按 PATH 解析可执行文件，插件安装时 pnpm
		// 也要靠这条路径找到 opencode 的 CLI。没有选中版本（未安装）时不前置，PATH 保持
		// 平台原样（这种状态下 Start() 会直接拒绝启动，见 Start）。
		if v := m.selectedOpencodeVersion(); v != "" {
			pathVal = versionBinDirFor(m.renv, v) + ":" + pathVal
		}
		set("PATH=", pathVal)
	}
	// HOME 使用本应用的主目录（主目录不可切换，见 effectiveHome），默认为进程启动时的
	// HOME（/var/apps/OpenCode/shares/OpenCode 的实际路径）。
	// 同时显式下发 DSH_AGENTS_HOME = $HOME/.agents —— opencode 的「共享 agent 配置根」
	// （技能 / 全局指令等，见 agentsHomeDir）。不显式下发时 opencode 靠 os.homedir()
	// 兜底：HOME 缺失会回落到 /etc/passwd 里的主目录，跑到平台共享目录之外。
	// 该目录由控制台启动时创建（见 ensureAgentsHome），opencode 启动时不会自建。
	if h := m.effectiveHome(); h != "" {
		set("HOME=", h)
		set("DSH_AGENTS_HOME=", agentsHomeDir(h))
	}
	// SHELL 固定为 /bin/bash，不继承平台给服务账号设的 /usr/sbin/nologin。
	// opencode 的内置终端按 process.env.SHELL 解析默认 shell（见
	// @opencode/cli-subprocess-local 的 terminalEnvironment，再由
	// opencode-api-terminal-controller 的 resolveShell 取用）；平台以服务账号启动
	// 控制台时 SHELL 是 nologin，opencode 的终端页会直接跑成 "This account is
	// currently not available."。控制台自己的终端早已固定 /bin/bash（见
	// terminal.go 的 terminalEnv），这里让 opencode 与它保持一致。
	// SHELL 不在 opencode 的凭据清洗名单里，所以工具子进程也会正常继承它。
	set("SHELL=", "/bin/bash")
	if m.renv.PnpmHome != "" {
		set("PNPM_HOME=", m.renv.PnpmHome)
	}

	// 代理只作为环境变量交给 opencode。opencode ≥0.1.5 的 @opencode/cli-http-proxy 会在加载任何
	// 插件前从启动环境解析代理策略（小写优先、大写兜底，ALL_PROXY 兜底两种 scheme）并安装
	// 为全局 dispatcher；该包还会把解析结果同时写回小写+大写发给自己的子进程，并由
	// opencode-subprocess 给自建环境的子进程补上 NODE_USE_ENV_PROXY。
	//
	// 因此这里不再设置 NODE_USE_ENV_PROXY：对 opencode 自身的 fetch 它已无作用（dispatcher 已
	// 覆盖），却会让 node 在启动时解析 HTTP_PROXY/HTTPS_PROXY —— 遇到无法解析的值（漏写
	// scheme 的 127.0.0.1:7890、空白等）node 直接以 ERR_INVALID_URL 退出，opencode 随之完全起
	// 不来；而 opencode 自身对这类值只是报告并跳过，继续直连。
	// 注意：这里只负责把代理注入 opencode 子进程的环境变量；控制台自身的出网请求
	// （版本列表、插件市场、渠道测速等）由 httpclient.go 读取同一个 ProxyEnabled/ProxyAddr，
	// 两者共用设置页的同一个开关，但互不依赖。
	if cfg.ProxyEnabled && cfg.ProxyAddr != "" {
		set("http_proxy=", cfg.ProxyAddr)
		set("https_proxy=", cfg.ProxyAddr)
		set("HTTP_PROXY=", cfg.ProxyAddr)
		set("HTTPS_PROXY=", cfg.ProxyAddr)
		set("all_proxy=", cfg.ProxyAddr)
		set("ALL_PROXY=", cfg.ProxyAddr)
	} else {
		// 关闭代理时清掉启动环境里的代理变量，否则 opencode 仍会从环境解析出策略。
		// NODE_USE_ENV_PROXY 不在此列：它不由 opencode 定义，交给 opencode 按自己的策略决定。
		out := env[:0]
		for _, e := range env {
			key := e
			idx := len(e)
			for i := 0; i < len(e); i++ {
				if e[i] == '=' {
					idx = i
					break
				}
			}
			if idx > len(e) {
				idx = len(e)
			}
			key = e[:idx]
			switch key {
			case "http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY",
				"all_proxy", "ALL_PROXY", "NO_PROXY", "no_proxy":
				continue
			}
			out = append(out, e)
		}
		env = out
	}

	set("DSH_WEB_URL=", fmt.Sprintf("http://127.0.0.1:%d", cfg.OpencodePort))
	// 通过 NODE_OPTIONS 设置 opencode 进程的内存上限（--max-old-space-size）。
	// 仅当“自动设置”关闭时才传递内存限制；打开时由系统 node 自动分配，不传该变量。
	if !cfg.OpencodeMemAuto && cfg.OpencodeMemLimit > 0 {
		set("NODE_OPTIONS=", "--max-old-space-size="+strconv.Itoa(cfg.OpencodeMemLimit))
	}
	return env
}

// Start launches `opencode web --no-open --port <port>` in the app server dir.
// AdoptExisting 尝试「认领」已经在运行的 opencode：控制台升级或重启后，opencode 子进程
// 往往还活着，但新进程内存里没有 token，只剩一份可能已过期的 cookie —— 代理会一直停在
// 等待页 / 反复探测，用户体感就是「升级完要等好几分钟，手动重启服务反而十几秒就好」。
//
// 隧道模式下密码持久化在 service.json 里，读到就能立刻换出会话 cookie，不必等重启。
// 返回 true 表示已成功接管（调用方据此跳过重新启动）。
func (m *OpencodeManager) AdoptExisting() bool {
	cfg := GetConfig()
	if !m.Running() {
		return false
	}
	// 对齐桌面端后 opencode 始终以 --service 启动，service.json 里一定有密码，
	// 所以不再要求「远程访问开着」才认领：控制台重启或升级时能直接接管还活着的进程。
	pw := m.remoteServicePassword()
	if pw == "" {
		return false
	}
	m.tokenMu.Lock()
	if m.token == "" {
		m.token = pw
	}
	m.tokenMu.Unlock()
	if err := m.ExchangeToken(); err != nil {
		logWarn("[opencode] adopt running instance failed (exchange token): %v", err)
		return false
	}
	// 认领的进程是否已经在跑隧道，取决于它启动时的配置（service.json 里的 remote）。
	// 记成 remoteAtStart=cfg.RemoteTunnel，一键配对据此判断要不要为了「刚开启远程访问」重启。
	m.mu.Lock()
	m.remoteAtStart = cfg.RemoteTunnel
	m.mu.Unlock()
	m.markSessionSettled()
	if cfg.RemoteTunnel {
		go m.pollTunnel(m.SessionGen(), cfg.OpencodePort)
	}
	logInfo("[opencode] adopted already-running instance pid=%d port=%d", m.effectivePID(), cfg.OpencodePort)
	return true
}

func (m *OpencodeManager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.alreadyRunningLocked() {
		return fmt.Errorf("opencode is already running (pid %d)", m.cmd.Process.Pid)
	}

	cfg := GetConfig()
	// 受管子进程已死（自行退出/崩溃/自重启后没拉起）时先回收，避免僵尸残留，也让
	// 后面的状态判定干净：stopped() 现在能识别这种「PID 已不存在」的受管 cmd。
	if m.cmd != nil && m.cmd.Process != nil && m.stopped() {
		m.reapCmd(m.cmd)
	}
	// opencode 可执行文件必须用**选中版本的绝对路径**（见 opencodeBinPath）。
	// 不能用 exec.Command("opencode")：它按 opencode 自己的 PATH 做 LookPath，而不是我们要
	// 下发给子进程的 PATH —— 旧形态靠 fpk 注入的 target/server/node_modules/.bin 才能
	// 解析到，那条路径在新形态（版本装在数据目录下）里并不存在。
	bin, err := m.opencodeBinPath()
	if err != nil {
		return err
	}
	// 启动前自愈：清掉持有者已不存在的 profile 写锁。上一次 opencode 被停掉/被杀死时，
	// plugin-manager 可能来不及删除它的 `package.json.lock`，那份陈旧锁会让之后
	// 所有插件操作白等 120 秒再失败（见 cleanStaleProfileLocks）。
	m.cleanStaleProfileLocks()
	// 每次启动都重置 token（上一代的一次性 token 已随进程消失），但**保留会话
	// cookie**：opencode 的 opencode-auth-* 是用持久签名密钥签发的，跨重启仍然有效（见
	// ProbeAuth）—— 插件市场自重启、node-pty 重启这类场景本来就不需要新 token，
	// 清掉它等于把唯一一条「不用等日志」的路堵死。Stop 也刻意不清它（见
	// forgetOpencodeProcessLocked），否则重启路径又会把这条路断掉。是否真的可用由探测
	// 决定：端口变了或 cookie 过期都会得到 401，探测不会误放行。
	// 同时递增启动代号（反代据此判定「本代凭据尚未落定」），并取消上一代可能还在
	// 跑的凭据补偿、清掉探测节流让新代能立刻探。
	m.tokenMu.Lock()
	m.token = ""
	m.tokenMu.Unlock()
	m.bumpSessionGen()
	m.resetAuthProbe()
	m.cancelAuthRepair()

	// 绑定地址：默认只监听 127.0.0.1（外部统一走控制台反代）。打开「公网访问」
	// 后绑 0.0.0.0 —— OpenTunnel 的 target 是本机监听端口，同时局域网设备也就
	// 能直连了，所以不再单独提供「局域网直连」开关（2.2.5 起）。
	args := []string{"serve", "--port", strconv.Itoa(cfg.OpencodePort)}
	if cfg.RemoteTunnel {
		args = append(args, "--hostname", "0.0.0.0")
	}
	// 对齐桌面端：OpenCode Desktop 的常驻服务固定用 `serve --service` 起。控制台
	// 不再按公网开关切换启动模式，任何情况下都带 --service。
	//   - 于是「公网访问」只是 service.json 里的一个设置（remote.route），和桌面端
	//     `opencode service set remote true` 等价；opencode 重启后凭持久化的隧道身份
	//     重连，配对不必每次从零建隧道。
	//   - 代价：service 模式不再打印 `server password`，密码必须由控制台预先生成、
	//     写进 service.json 并通过 OPENCODE_SERVER_PASSWORD 下发（反代与配对都用它）。
	// 准备失败时不硬闯：远程访问开着就直接报错（没有密码隧道也起不来），否则退回
	// 普通模式，保证 opencode 还能启动（此时 token 仍由启动日志里的链接捕获）。
	servicePassword := ""
	if pw, err := m.prepareServiceConfig(cfg); err != nil {
		if cfg.RemoteTunnel {
			return fmt.Errorf("failed to prepare remote access: %w", err)
		}
		logWarn("[opencode] service mode unavailable, starting without --service: %v", err)
	} else {
		servicePassword = pw
		args = append(args, "--service")
	}
	cmd := exec.Command(bin, args...)
	// 工作目录必须显式配置（安装向导必填，之后可在控制台「设置 → 工作目录」修改）。
	// 未配置/失效时拒绝启动：绝不能退到应用安装目录，否则新建项目会落到
	// /volx/@appcenter/<app>（只读的应用代码目录，不符合飞牛规范）。
	workspace := m.workspaceDir()
	if workspace == "" {
		return fmt.Errorf("未配置工作目录：请在控制台「设置 → 工作目录」选择一个目录后重试")
	}
	cmd.Dir = workspace
	cmd.Env = m.buildEnv()
	if servicePassword != "" {
		// XDG_CONFIG_HOME 与 service.json 的写入位置保持一致（见 remoteConfigPath），
		// 避免 opencode 去别处找配置。
		cmd.Env = append(cmd.Env,
			"OPENCODE_SERVER_PASSWORD="+servicePassword,
			"XDG_CONFIG_HOME="+filepath.Join(m.effectiveHome(), ".config"),
		)
	}
	// 拦截 opencode 子进程的 stdout/stderr：既原样写到全局日志（opencodeLogWriter，
	// 不改格式、固定黄色），又扫描其中的一次性访问 token（新版 opencode 启动时会打印
	// "opencode web: http://...?token=XXX"）。
	scanner := &tokenScanner{
		dst: opencodeLogWriter{},
		cb: func(tok string) {
			m.tokenMu.Lock()
			m.token = tok
			m.tokenMu.Unlock()
		},
	}
	cmd.Stdout = scanner
	cmd.Stderr = scanner
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start opencode: %w", err)
	}
	m.cmd = cmd
	m.startedAt = time.Now()
	m.workspaceAtStart = cmd.Dir
	m.remoteAtStart = cfg.RemoteTunnel
	// service 模式不打印密码，直接把预生成的密码当作 token（反代注入 Basic 与配对
	// 接口都用它）；远程访问开着时再在后台等 /api/info 给出 https 隧道地址。
	m.setTunnelURL("")
	if servicePassword != "" {
		m.tokenMu.Lock()
		m.token = servicePassword
		m.tokenMu.Unlock()
	}
	if cfg.RemoteTunnel {
		go m.pollTunnel(m.SessionGen(), cfg.OpencodePort)
	}
	// opencode 启动成功：把 opencode 服务 PID 文件指向新进程（opencode 控制台自身的
	// opencode.pid 不受影响，仍记录控制台 PID）。
	m.writeOpencodePidFile(cmd.Process.Pid)
	m.logInfo("opencode started pid=%d port=%d dir=%s bind=%s remote=%v", cmd.Process.Pid, cfg.OpencodePort, cmd.Dir, m.bindAddr(cfg), cfg.RemoteTunnel)
	return nil
}

// Stop terminates the opencode process. 只按 PID / 进程组精准终止（不再按进程名 pkill，
// 原因见下方注释）：先按「opencode.pid」文件记录的 PID 杀，再用 /proc 发现的实时 opencode PID
// 兜底，最后补一刀受管 PID。
// 兼容 opencode-market 自重启：m.cmd 可能已指向退出的旧进程（僵尸或已回收），因此
// 终结目标按“受管 PID 若失效则用 /proc 中的实时 opencode PID”计算，并在结束后回收受管
// 子进程，避免残留僵尸。
func (m *OpencodeManager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// 进程没了，「启动时是否 service 模式」也随之失效；重启用 Start 重新记录。
	// 放在 Unlock 之前执行（defer 后进先出），保证与其它读取处在同一把锁下。
	defer func() { m.remoteAtStart = false }()

	// 停掉后台的凭据补偿：进程都没了，它只会在下一轮 Running() 处自行退出，
	// 但显式取消更快，也避免它在 Stop 期间反复探测。
	m.cancelAuthRepair()
	// 停止也是一代的结束：递增启动代号，让仍在飞行中的 captureOpencodeSession /
	// repairSession（例如正卡在一次 1.5 秒探测里）无法在 Stop 之后把上一代标成
	// 「凭据已落定」。下一次 Start 会再递增一次（见 Start）；多这一次不影响语义。
	m.bumpSessionGen()

	var trackedCmd *exec.Cmd
	tracked := 0
	if m.cmd != nil && m.cmd.Process != nil {
		trackedCmd = m.cmd
		tracked = m.cmd.Process.Pid
	}
	// 实时 opencode PID：受管 PID 失效（如自重启）时重新在 /proc 中发现，避免 Stop
	// 只“终结”掉旧僵尸、放过自重启后的新进程。注意不调用 effectivePID——
	// Stop 已持有 m.mu，effectivePID 会重入 m.mu。
	target := tracked
	if tracked == 0 || !processAlive(tracked) {
		target = m.findOpencodePid()
	}
	if target <= 0 {
		// 既没有受管 opencode 也没有实时 opencode：无需停止（保持原行为，避免误杀其他进程），
		// 但必须把受管状态收尾：opencode 自行退出（崩溃/被 kill/自重启没拉起）时它可能
		// 仍是未回收的僵尸，而 m.cmd 与 token 都还挂着 —— 不清理的话 Start() 会一直以
		// 「already running」拒绝启动，用户只能重启控制台。
		if trackedCmd != nil {
			m.reapCmd(trackedCmd)
		}
		m.forgetOpencodeProcessLocked()
		m.removeOpencodePidFile()
		return nil
	}

	// 停止方式：**只按 PID / 进程组精准终止**，不再用
	// `pkill -TERM -u <user> -x "MainThread|node-MainThread"`。
	//
	// 为什么去掉按进程名杀：node 进程的 comm 就是 "MainThread"/"node-MainThread"，
	// 该 pkill 会杀掉该用户下**所有** Node 进程 —— 包括插件市场正在跑的
	// `opencode plugin --profile web add`（opencode-plugin-manager 正持有 profile 写锁
	// `profiles/web/package.json.lock`）以及它的 pnpm 子进程。杀掉锁持有者会留下
	// 陈旧锁文件，而该锁的等待上限是 120 秒且实现上不清理陈旧锁，于是之后每一次
	// 「插件列表 / 安装 / 更新」都会白等 120 秒再失败（线上现象：市场内无法更新、
	// 控制台插件列表空白，且浏览器轮询不断堆积挂起的 opencode 进程）。
	// 精准路径本来就已经写好（pid 文件 → 进程组兜底），这里改为始终走它。
	if pidFilePid := m.readOpencodePidFile(); pidFilePid > 0 && processAlive(pidFilePid) {
		m.logInfo("opencode stop: killing by pid-file pid %d", pidFilePid)
		m.killPidGracefully(pidFilePid)
	}
	if live := m.findOpencodePid(); live > 0 {
		m.logInfo("opencode stop: killing process group of opencode pid %d", live)
		m.fallbackKill(live)
	}
	// 受管子进程仍在（pid 文件不可写/内容不对，或 findOpencodePid 没命中它 —— 例如
	// 启动参数与 cfg.OpencodePort 不一致）时补一刀。
	// 注意：条件不能回到 `tracked != target` —— target 只在受管 PID 已死时才会重新
	// 发现，因此那个组合恒为假，历史实现里的这一分支从未执行过。
	if tracked > 0 && processAlive(tracked) {
		m.logInfo("opencode stop: killing tracked pid %d", tracked)
		m.killPidGracefully(tracked)
	}

	// 停止后回收受管子进程（若已退出立即完成），避免残留僵尸。
	if trackedCmd != nil {
		m.reapCmd(trackedCmd)
	}

	m.forgetOpencodeProcessLocked()
	// opencode 已停止：移除 opencode 服务 PID 文件（进程已不存在，文件不应残留旧 PID）；
	// opencode 控制台自身的 opencode.pid 保持不变。
	m.removeOpencodePidFile()
	return nil
}

// forgetOpencodeProcessLocked 忘掉受管的 opencode 进程：清空一次性访问 token 与 m.cmd
// （调用方必须持有 m.mu）。Stop 的两条返回路径共用它，避免「终端里 opencode 自己退出后
// Stop 只清了 PID 文件、m.cmd 仍挂着」的半清理状态。
//
// **会话 cookie 刻意不清**：opencode 的 opencode-auth-* 用持久签名密钥签发（密钥存在 opencode
// 的 credentials 里），只要 DSH_HOME 与端口不变，Stop/Start、换版本、node-pty 重启
// 之后它依然有效。保留它，下一次启动就能先用 ProbeAuth 验证并立刻放行，不必干等
// 新 token（慢设备上 token 可能晚于 opencodeTokenWait 才打印）。有效性由探测决定：
// 端口变了 / 密钥换了 / 过期都会得到 401，绝不会拿一条没验过的 cookie 放行。
func (m *OpencodeManager) forgetOpencodeProcessLocked() {
	m.tokenMu.Lock()
	m.token = ""
	m.tokenMu.Unlock()
	// 隧道随进程消失：停掉之后不能继续把旧地址当成可用地址展示/写进配对码。
	m.setTunnelURL("")
	m.cmd = nil
}

// fallbackKill 是回退的进程组终止逻辑；pid 为实时 opencode PID（自重启后的新进程
// 不在 m.cmd 中，传 m.cmd 的旧僵尸 PID 会让回退终止失效）。
func (m *OpencodeManager) fallbackKill(pid int) {
	pgid, err := syscall.Getpgid(pid)
	if err == nil {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
	} else {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	time.Sleep(2 * time.Second)
	if pgid, err := syscall.Getpgid(pid); err == nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	} else {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	time.Sleep(500 * time.Millisecond)
}

// Status summarizes lifecycle state for the API.
func (m *OpencodeManager) Status() map[string]interface{} {
	m.mu.Lock()
	trackedRunning := m.cmd != nil && m.cmd.Process != nil && !m.stopped()
	startedAt := m.startedAt
	m.mu.Unlock()
	pid := m.effectivePID()
	running := trackedRunning || pid > 0
	if !trackedRunning && pid > 0 {
		// m.cmd 旧进程已退出但 /proc 中发现新 opencode 进程（自重启），按运行中处理。
		running = true
	}
	cfg := GetConfig()
	cpu, mem := m.Stats()
	st := map[string]interface{}{
		"running":      running,
		"pid":          pid,
		"startedAt":    startedAt.Format(time.RFC3339),
		"opencodePort": cfg.OpencodePort,
		"proxyPort":    cfg.ProxyPort,
		// lanDirect 决定 opencode 的绑定地址：false=127.0.0.1（只经控制台反代），
		// true=0.0.0.0（局域网可直连）。概览的服务卡直接展示它，避免用户为了看
		// 「监听地址」再开一个页面。
		"lanDirect": cfg.LanDirect,
		// 公网隧道状态：remoteTunnel 是开关值，tunnelURL 是本次启动已建立的地址
		// （首次开启要签发证书，可能几十秒后才出现）。
		"remoteTunnel": cfg.RemoteTunnel,
		"tunnelURL":    m.TunnelURL(),
		// remoteAtStart 表示这个进程启动时带没带 --service：配置开着但它是 false，
		// 说明需要重启才能出隧道（设置页据此提示，一键配对会自己重启）。
		"remoteAtStart": m.RemoteAtStart(),
		// password 是 opencode 启动日志里的 server password（反代也用它注入 Basic 凭据）。
		// 只经控制台已鉴权的接口下发，供概览页「连接信息」展示/复制。
		"password":   m.Token(),
		"locked":     running,
		"cpuPercent": cpu,
		"memoryMB":   mem,
	}
	// 进程运行时间（秒）：按 /proc/<pid>/stat 里**该 PID** 的真实启动时刻算（按 PID 缓存，
	// 不每秒读 /proc），而不是 m.startedAt —— 装插件会触发 opencode 自重启换 PID，m.startedAt
	// 可能还停在前一代的时刻，照它算会把新一代的运行时间多加一截。读不到（进程刚消失等）
	// 就**不带这个字段**，前端显示「—」；进程刚起来不足 1 秒时是真实的 0，前端显示「0 秒」。
	if up, ok := m.UptimeSeconds(pid); ok {
		st["uptimeSeconds"] = up
	}
	return st
}

func (m *OpencodeManager) setStarted(t time.Time) { m.startedAt = t }

// PluginInfo 描述一个 opencode 插件依赖条目。
type PluginInfo struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Resolved string `json:"resolved"`
	// Bundle 表示该插件声明了 `opencode.bundle.patch`，也就是官方插件页里的「可启停项」。
	// 没有声明的普通依赖既不在 `opencode.profile.bundles` 里，也不该给启停开关（后端会拒绝）。
	Bundle bool `json:"bundle"`
	// Disabled 表示该插件是否未在官方 `opencode.profile.bundles` 中启用（前端据此显示启停状态）。
	Disabled bool `json:"disabled"`
	// NeedsRestart 表示该插件被启用后是否需要重启 opencode 服务才能生效（客户端插件/带原生依赖）。
	NeedsRestart bool `json:"needsRestart"`
}

// runPluginCmd 以 opencode 的运行环境执行 `opencode plugin <args...>`，
// 返回合并后的 stdout/stderr 输出。走 RunPluginCommand（清陈旧锁 + 登记忙守卫）。
//
// opencode 的 plugin 子命令没有 `--profile` 参数（那是 opencode/cordis 的 profile 概念）；
// 传了会被当成未知参数并退回打印帮助，看起来像「命令成功但什么也没做」。
func (m *OpencodeManager) runPluginCmd(args ...string) (string, error) {
	// 注意：Go 不允许向变参函数混合传字面量与 slice...，需先拼成一个切片再一次性展开。
	all := append([]string{"plugin"}, args...)
	// 带超时：即使遇到无法自愈的挂起（例如持有者还活着但在等网络），也不能让
	// 控制台的 HTTP 请求无限挂住、并不断堆积 opencode 子进程。
	return m.RunPluginCommand(pluginCmdTimeout, all)
}

// RunPluginCommand 执行**一整条** `opencode plugin …` 命令行（含开头的 "plugin" 与
// "--profile web"），是控制台侧所有插件命令的唯一入口 —— 插件页的 list/remove 与
// 插件市场的 add/remove 都必须走它。绕开它的代价（市场曾直接调 runOpencodeCmdTimeout）：
//
//   - 执行前不清「持有者已死」的 profile 写锁（见 cleanStaleProfileLocks），那条命令
//     会白等 120 秒再失败（现象：插件列表空白、市场里装不上）；
//   - `PluginCmdRunning()` 看不到这次操作，`replaceBusyGuard`（切换 opencode 版本 / 更新
//     opencode / 恢复数据前的统一前置检查）与概览页「停止/重启」的风险提示都会误判成
//     「没有插件操作在跑」，而这次 pnpm 正在重写 profiles/web —— 正是忙守卫要防的场景。
//
// timeout 由调用方决定，别在这里写死：插件页的只读命令用 pluginCmdTimeout，市场的
// add 允许 10 分钟（marketCmdTimeout）。
func (m *OpencodeManager) RunPluginCommand(timeout time.Duration, args []string) (string, error) {
	m.cleanStaleProfileLocks()
	// 登记「插件命令进行中」：更新 opencode 服务 / 更新市场 / 恢复数据都要先看这个计数，
	// 否则会把这批命令连同它持有的 profile 写锁一起带走（见 PluginCmdRunning）。
	m.beginPluginCmd()
	defer m.endPluginCmd()
	return m.runOpencodeCmdTimeout(timeout, args...)
}

// --- 陈旧的 opencode 写锁清理 ---

// pluginCmdTimeout 是控制台侧插件命令（list / remove）的上限。opencode 的 profile 写锁
// 等待上限是 120 秒，这里留出余量让「确实在等锁」的命令自己报错，只拦真正的挂死。
const pluginCmdTimeout = 180 * time.Second

// profileLockCandidates 返回会顺带清理的 opencode 写锁路径。
// 刻意不递归 .opencode：sessions/**/session.lock 是长生命周期会话锁，语义不同。
func (m *OpencodeManager) profileLockCandidates() []string {
	home := m.effectiveHome()
	if home == "" {
		return nil
	}
	opencodeHome := filepath.Join(home, ".opencode")
	return []string{
		// opencode-plugin-manager：插件列表 / 安装 / 卸载都会先拿它（等待上限 120 秒）
		filepath.Join(opencodeHome, "profiles", "web", "package.json.lock"),
		// opencode-app-boot：模块 fallback 目录的写锁
		filepath.Join(opencodeHome, "profiles", "node_modules.lock"),
		// 设置与凭据文件的写锁（opencode-settings-file / opencode-credentials-local）
		filepath.Join(opencodeHome, "settings.yaml.lock"),
		filepath.Join(opencodeHome, ".credentials.yaml.lock"),
	}
}

// staleLockWatchInterval 是陈旧写锁巡检周期。
const staleLockWatchInterval = 30 * time.Second

// startStaleLockWatch 常驻巡检并清理陈旧的 opencode 写锁。
//
// 为什么需要常驻：锁是在 opencode 进程内创建的，而 opencode 只在「启动 opencode」与「执行
// opencode plugin …」时顺带清理。如果锁是在控制台空闲时被留下的，用户下一次在**市场面板里**
// 操作仍会白等 120 秒再失败。30 秒一次的巡检把这个窗口压到可忽略，代价只是每周期
// 四次 stat/read。
func (m *OpencodeManager) startStaleLockWatch() {
	go func() {
		for {
			time.Sleep(staleLockWatchInterval)
			m.cleanStaleProfileLocks()
		}
	}()
}

// cleanStaleProfileLocks 删除「持有者进程已不存在」的 opencode 写锁文件，返回清理条数。
//
// 为什么 opencode 要管这件事：opencode 的跨进程写锁（@opencode/cli-atomic-write 的
// withFileLock）是 `<文件>.lock` + `wx` 独占创建，只在 finally 里删除。持有者被杀死
// （用户取消安装、进程被重启带走等）就会永久残留；而实现的争用判定只看 EEXIST、
// 不清理陈旧锁，等待上限又可以是 120 秒（plugin-manager 的 lockWaitMs 默认值），
// 于是之后每一次插件操作都会白等 120 秒再失败 —— 线上表现为「市场内无法更新、
// 控制台插件列表空白」，且浏览器轮询会不断堆积挂起的 opencode 进程。
//
// 判活依据就是锁文件里写的持有者 PID（writeFile(lockPath, `${process.pid}\n`)），
// 因此只有该 PID 确实不存在时才删；读不出 PID（写了一半就死 / 格式变化）时不动它。
func (m *OpencodeManager) cleanStaleProfileLocks() int {
	cleaned := 0
	for _, path := range m.profileLockCandidates() {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue // 文件不存在 = 本来就没有锁，正常
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || pid <= 0 {
			m.logWarn("stale lock: unparsable owner pid, skipping %s", path)
			continue
		}
		if processAlive(pid) {
			continue // 真有人在用，绝不删
		}
		if err := os.Remove(path); err != nil {
			m.logError("stale lock: failed to remove %s: %v", path, err)
			continue
		}
		cleaned++
		m.logWarn("stale lock: removed %s (owner pid %d is gone)", path, pid)
	}
	return cleaned
}

// profileLockHeld 报告是否有**活着的进程**正持有 opencode 的 profile 写锁
// （`package.json.lock` 等，见 profileLockCandidates）。
//
// 用途：控制台的插件启停直接读-改-写 profile 清单，而 `opencode plugin add/remove` 与插件
// 市场的安装也在写同一个文件。写之前先问一句，能把「两个写入者各写一次原子 rename、
// 必丢一端」的窗口挡掉。锁文件里的 PID 已经不存在时视为**没有**持有（陈旧锁由
// cleanStaleProfileLocks 清理，不能因此把用户永久挡在门外）。
func (m *OpencodeManager) profileLockHeld() bool {
	for _, path := range m.profileLockCandidates() {
		// 只看 profile 清单那两把锁：settings.yaml.lock / .credentials.yaml.lock 是
		// opencode 在改设置或凭据时持有的，与「谁在写 package.json」无关，算进来只会误拦启停。
		switch filepath.Base(path) {
		case "package.json.lock", "node_modules.lock":
		default:
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || pid <= 0 {
			continue
		}
		if processAlive(pid) {
			return true
		}
	}
	return false
}

// selectedOpencodeVersion 返回当前选中的 opencode 版本（配置里的版本号，且该版本确实装着）；
// 未安装/未选中任何版本时返回空串。
func (m *OpencodeManager) selectedOpencodeVersion() string {
	return selectedOpencodeVersionFor(m.renv)
}

// errNoOpencodeVersion 表示「本机没有选中且装着的 opencode 版本」。错误文本保持英文（它会被日志
// 打印，见 AGENTS 规则 7），界面要中文文案时用 errors.Is 判它，再换成自己的话术
// （等待页由 main.go 的 not-installed 阶段给，市场检测由 market.go 给）。
var errNoOpencodeVersion = errors.New("no opencode version selected: download and switch to one from the console version list")

// opencodeBinPath 返回当前选中版本里 opencode 可执行文件的绝对路径；未安装任何版本时报错。
//
// 这是 opencode 侧唯一的可执行文件解析入口：启动 opencode、执行 `opencode plugin …`、`opencode -V` 都走它，
// 保证「控制台操作的是哪个版本」与「启动的是哪个版本」永远是同一个（见 server.go）。
func (m *OpencodeManager) opencodeBinPath() (string, error) {
	v := m.selectedOpencodeVersion()
	if v == "" {
		return "", fmt.Errorf("%w (%s)", errNoOpencodeVersion, serverRootFor(m.renv))
	}
	bin := versionOpencodeBinFor(m.renv, v)
	if fi, err := os.Stat(bin); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("opencode %s has no executable at %s, re-download that version", v, bin)
	}
	return bin, nil
}

// runOpencodeCmd 以 opencode 的运行环境执行 `opencode <args...>`（如 `opencode -V` 获取版本号），
// 返回合并后的 stdout/stderr 输出。opencode 可执行文件取当前选中版本的绝对路径。
func (m *OpencodeManager) runOpencodeCmd(args ...string) (string, error) {
	return m.runOpencodeCmdTimeout(0, args...)
}

// runOpencodeCmdTimeout 与 runOpencodeCmd 相同，但 timeout > 0 时到点终止子进程并返回错误，
// 避免命令挂死时把调用方（控制台 HTTP 请求）一起拖住、并不断堆积 opencode 子进程。
func (m *OpencodeManager) runOpencodeCmdTimeout(timeout time.Duration, args ...string) (string, error) {
	bin, err := m.opencodeBinPath()
	if err != nil {
		return "", err
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = m.buildEnv()
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if timeout <= 0 {
		if err := cmd.Run(); err != nil {
			return strings.TrimSpace(out.String()), err
		}
		return strings.TrimSpace(out.String()), nil
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return strings.TrimSpace(out.String()), err
		}
		return strings.TrimSpace(out.String()), nil
	case <-time.After(timeout):
		// 先 TERM 让它有机会走收尾（例如释放 profile 写锁），给 3 秒再强杀。
		// 注意只杀这个子进程本身，不做进程组 kill：这些 CLI 子进程没有独立进程组，
		// `kill(-pid)` 会命中 opencode 自己所在的进程组。
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		} else {
			<-done
		}
		return strings.TrimSpace(out.String()),
			fmt.Errorf("opencode %s timed out (%s)", strings.Join(args, " "), timeout)
	}
}

// parsePluginList 解析 `opencode plugin --profile web list` 的输出，返回
// "dependencies:" 区块下的插件列表（插件名、版本），跳过 node-pty。
// 实际输出形如：
//
//	Legend: production dependency, optional only, dev only
//	opencode-profile-web /vol1/@appshare/... (PRIVATE)
//	│
//	│ dependencies:
//	├── opencode-mobile-hanui@0.2.5
//	├── opencode-vision-router@2.0.1
//	└── node-pty@1.1.0
//	3 packages
func parsePluginList(output string) []PluginInfo {
	var plugins []PluginInfo
	lines := strings.Split(output, "\n")
	inDeps := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "dependencies:") {
			inDeps = true
			continue
		}
		if !inDeps {
			continue
		}
		if trimmed == "" {
			continue
		}
		// 汇总行，如 "(3 packages)" 或 "3 packages"
		if strings.HasSuffix(trimmed, "packages)") || strings.HasSuffix(trimmed, " packages") {
			break
		}
		// 去除树形前缀（├── └── │ 等），取实际条目内容
		entry := stripTreePrefix(trimmed)
		if entry == "" {
			continue
		}
		// 用最后一个 @ 分割 name 和 version（scoped 包名可能含 @）
		at := strings.LastIndex(entry, "@")
		if at <= 0 {
			continue
		}
		name := entry[:at]
		ver := entry[at+1:]
		if name == "node-pty" {
			continue
		}
		plugins = append(plugins, PluginInfo{Name: name, Version: ver})
	}
	return plugins
}

// stripTreePrefix 移除行首的树形符号（空格、├、└、│、─ 等），返回实际内容。
func stripTreePrefix(s string) string {
	for {
		t := strings.TrimLeft(s, " ├└│─")
		if t == s {
			break
		}
		s = t
	}
	return strings.TrimSpace(s)
}
