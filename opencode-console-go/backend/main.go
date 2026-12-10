package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

//go:embed all:embed
var embeddedFS embed.FS

// embeddedFrontend returns the embedded SPA assets.
func embeddedFrontend() embed.FS {
	return embeddedFS
}

// stopCh is closed when the process should shut down gracefully.
var stopCh = make(chan struct{})

// consoleVersion 是控制台自身版本号，由构建脚本注入：
//
//	go build -ldflags "-X main.consoleVersion=<manifest 里的 version>"
//
// 没注入时是 "dev"（本地 `go run` / 单测）。它只用于启动日志与排查，不参与任何逻辑。
var consoleVersion = "dev"

// setupLogFile 根据运行时日志路径（RuntimeEnv.LogFile，含默认值）打开可轮转的
// 日志文件；路径为空则不落盘。日志出口见 logging.go（等级 / 终端着色 /
// 重复抑制 / opencode 输出原样透传）。正常退出只关闭，不再删除日志文件。
func setupLogFile(path string) func() {
	if path == "" {
		return func() {}
	}
	r, err := newRotatingLog(path, "opencode", runtimeLogPolicy)
	if err != nil {
		logError("failed to open log file %s: %v", path, err)
		return func() {}
	}
	logs.mu.Lock()
	logs.file = r
	logs.mu.Unlock()
	runtimeLog = r
	return func() {
		if err := r.Close(); err != nil {
			logError("failed to close log file %s: %v", path, err)
		}
	}
}

// startLogCleanup 每天清理一次运行/操作日志归档；启动时 newRotatingLog 已经
// 清理过一次。用户备份不在这里处理，也不会自动删除。
func startLogCleanup() {
	go func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				if runtimeLog != nil {
					runtimeLog.Cleanup()
				}
				if opsLog != nil {
					opsLog.Cleanup()
				}
			}
		}
	}()
}

// writePidFile writes the current process ID to the specified file.
// Returns an error if the file cannot be written.
func writePidFile(path string, pid int) error {
	if path == "" {
		return nil // no pid file requested
	}
	// Ensure the directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strconv.Itoa(pid)), 0644)
}

// removePidFile removes the pid file if it exists.
func removePidFile(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		logError("failed to remove pid file %s: %v", path, err)
	}
}

// adoptLegacyEnv 把 2.0 之前启动脚本导出的 HARNESS_* 变量搬到新的 OPENCODE_* 名字上。
//
// 为什么需要：升级时若启动脚本还是旧版本（cmd/main 没随包替换，或只换了二进制），
// 新程序读不到 ADMIN_SOCK / ADMIN_BASEURL，就会退回默认值 —— 网关侧表现为
// 「Bad Gateway」（socket 名字对不上），而端口反代（8099）本身完全正常。
// 这里做一次性兼容，新旧两套启动脚本都能跑起来。
func adoptLegacyEnv() {
	for _, name := range []string{
		"DATA_DIR", "ADMIN_SOCK", "ADMIN_BASEURL", "AUTOSTART", "MASTER_KEY",
		"LOG_FILE", "CONFIG_FILE", "PID_FILE", "SERVICE_PID_FILE",
		"QUICK_CMDS_FILE", "SESSION_DIR", "SESSION_KEY_FILE",
	} {
		if os.Getenv("OPENCODE_"+name) != "" {
			continue
		}
		if v := os.Getenv("HARNESS_" + name); v != "" {
			_ = os.Setenv("OPENCODE_"+name, v)
		}
	}
}

func main() {
	// `opencode-console --version`：只打印构建时注入的版本号后退出。
	// 打包脚本用它校验包里的二进制确实来自当前 manifest —— 曾经因为共享目录里
	// 留着旧的 app/bin/opencode-console 且用 --skip-backend 打包，1.3.2 的包里
	// 装的是 1.2.1 的二进制（关于页/日志都显示 1.2.1），这个开关就是为了让这类
	// 版本错配在构建阶段直接报错，而不是等用户装上才发现。
	if len(os.Args) == 2 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		fmt.Println(consoleVersion)
		return
	}
	adoptLegacyEnv()
	renv := loadRuntimeEnv()

	// 日志文件尽早打开：后面每一步（数据迁移、PID、鉴权、版本列表、反代监听）出错
	// 都要留痕。它排在 migrateServerRoot 之前，迁移失败也能落进日志页，而不是只留在
	// 启动脚本重定向的 stdout 里。
	cleanupLog := setupLogFile(renv.LogFile)
	defer cleanupLog()
	cleanupAudit := setupAuditLog(renv.OpsLogFile)
	defer cleanupAudit()
	startLogCleanup()

	// 启动横幅：控制台从这一刻起就在日志里，用户打开日志页第一眼能看到版本、数据
	// 目录与入口，出问题时不用再去猜跑的是哪个包、数据在哪。
	logInfo("opencode 控制台 %s 启动（pid=%d）", consoleVersion, os.Getpid())
	logInfo("数据目录 %s；日志 %s；管理入口 %s", renv.DataDir, renv.LogFile, renv.AdminBaseURL)

	// 2.2.5：opencode 版本目录从 ${DataDir}/server 挪到 ${DataDir}/opencode_client/server。
	// 安装/升级脚本也会搬（cmd/migrate_data），这里再兜一次底 —— 用户手动换二进制
	// 或脚本没跑到时，版本列表也不会凭空消失。
	migrateServerRoot(&renv)

	// 数据目录下的 opencode.pid 记录的是 opencode 控制台自身 PID（用于平台识别
	// 控制台进程），opencode 服务 PID 单独由 opencode.pid 记录（见 OpencodeManager，随 opencode
	// 启动/自重启/停止实时刷新），二者不要混用。
	pidFile := renv.PidFile
	if pidFile != "" {
		if err := writePidFile(pidFile, os.Getpid()); err != nil {
			logError("failed to write pid file %s: %v", pidFile, err)
		}
		defer removePidFile(pidFile)
	}
	// 退出时顺带清理 opencode 服务 PID 文件（正常退出前 opencode.Stop() 已移除，
	// 这里兜底处理异常退出路径）。
	defer removePidFile(renv.OpencodePidFile)

	if _, err := net.Dial("unix", renv.AdminSock); err == nil {
		logError("admin socket %s already in use, another instance is running - exiting", renv.AdminSock)
		os.Exit(1)
	}
	os.Remove(renv.AdminSock)

	// 共享 agent 配置根（$HOME/.agents）：opencode 从这里读技能与全局指令等共享配置，
	// 但启动时不会自己创建它，所以在控制台启动时检测并创建；同一个路径以
	// DSH_AGENTS_HOME 下发给 opencode 进程（见 OpencodeManager.buildEnv）。创建成功不输出日志。
	//
	// 放在「另一个实例已在运行」检查之后：那种情况下本进程马上就要退出，
	// 不该先去动用户主目录里的东西。
	ensureAgentsHome(renv.Home)

	cfg := LoadConfig(&renv)
	initConfig(&cfg)

	// 校准终端里的 opencode 稳定入口（${数据目录}/server/.bin/opencode → 当前选中版本）。
	// 启动时对账一次，覆盖「版本目录被外部删掉 / 配置里选中的版本已不存在」；
	// 之后每次切换版本由 ServerManager.Switch 更新同一个链接。
	if err := syncOpencodeShim(&renv); err != nil {
		logWarn("[opencode] failed to sync terminal opencode shim: %v", err)
	}

	auth := NewAuth()
	if cfg.AuthEnabled {
		if cfg.Password == "" {
			logWarn("[auth] no password configured - login auth disabled, console is open to anyone")
		} else if v := validatePassword(cfg.Password); v != "" {
			// 强度不合规**不**等于关闭鉴权：这条密码照旧参与会话 cookie 的校验与
			// 签发（见 isAuthed），只是提醒用户换一个更安全的。措辞必须与真实
			// 行为一致 —— 旧文案写成 "login auth disabled"，会把「鉴权其实开着」
			// 说成「已关闭」。
			logError("[auth] password strength is weak (%s) - still used for login auth, please change it", v)
		} else {
			logInfo("[auth] login auth enabled")
		}
	} else {
		logWarn("[auth] login auth disabled by config (authEnabled=false)")
	}

	opencode := NewOpencodeManager(&renv)
	upd := newUpdateManager(&renv, opencode)
	upd.startAutoCheck()
	// 巡检并清理陈旧的 opencode 写锁（持有者已死）：这类锁会让插件列表/安装白等 120 秒
	// 再失败，见 cleanStaleProfileLocks。
	opencode.startStaleLockWatch()

	// 快捷指令命令内容与**账号库 token** 的落盘加密（主密钥缺失时自动生成 0600 的
	// master.key，见 secret.go）。失败**不退出**：控制台是这个 NAS 的带外访问入口，为一把
	// 主密钥把整个控制台停掉不划算——照常启动，但快捷指令的保存与账号库的读写（含自愈导入）
	// 都会明确报错，绝不退化成写明文（见 quickcmds.go / accountvault.go）。
	crypt, cryptErr := loadCryptor(masterKeyPath(&renv), renv.MasterKey)
	if cryptErr != nil {
		logError("[secrets] master key unavailable: %v - saving quick commands, custom opencode environment variables, and the account vault will fail", cryptErr)
	}
	// 自定义环境变量（opencode-env.json）与快捷指令/账号库共用同一把主密钥；crypt 可能为 nil，
	// buildEnv 会跳过注入并记 WARN（见 opencode_env.go / opencode.go）。
	opencode.crypt = crypt
	// 清掉上次「写一半」留下的 opencode-env.json.*.tmp（进程被杀/掉电才会有，见 sweepOpencodeEnvTemps）。
	// 放在任何保存之前：运行期不能扫，否则可能删掉并发保存正在写的临时文件。
	sweepOpencodeEnvTemps(opencodeEnvPath(&renv))
	// 一次性迁移：把旧版本留在磁盘上的**明文**命令内容加密（见 migrateQuickCmdsAtStartup）。
	// 放在这里而不是等用户打开弹窗：前端只在弹窗打开时才加载列表，用户几个月不点它，
	// 明文就会一直躺在磁盘上。失败只记日志、不拦住启动。
	if merr := migrateQuickCmdsAtStartup(&renv, crypt); merr != nil {
		logWarn("[quickcmds] migrating plaintext command contents failed (will retry when the dialog is opened or on the next start): %v", merr)
	}

	// 启动阶段状态机在此创建：反代（TCP 根挂载 + admin socket 上的 /opencode 挂载）与设置页的
	// 端口切换都要用它。
	boot := newBootState()
	admin := newAdminMux(&renv, opencode, auth, upd, boot, crypt)
	admin.SetSPA(embeddedFrontend())

	// 准备终端会话临时镜像目录（进程停止时整目录清除）
	createdSessionDir := false
	if renv.SessionDir != "" && renv.SessionDir != "/" && renv.SessionDir != "." {
		if err := os.MkdirAll(renv.SessionDir, 0o700); err != nil {
			logError("failed to create session dir %s: %v", renv.SessionDir, err)
		} else {
			createdSessionDir = true
		}
	}

	// 启动 admin socket（非阻塞）
	go func() {
		if err := serveAdminSocket(admin); err != nil {
			logError("admin console server stopped: %v", err)
		}
	}()
	// 独立 opencode 入口（第二个 unix socket）；未配置时沿用旧的控制台子路径。
	go func() {
		if err := serveOpencodeSocket(admin); err != nil {
			logError("opencode entry server stopped: %v", err)
		}
	}()

	// 反代在 opencode 启动之前就开始监听：控制台启动期间访问反代端口不再是“无响应”，
	// 而是先走登录鉴权、再看带阶段的等待页，opencode 完成启动（含换取凭据、安装依赖）
	// 后等待页自动跳转。放行门禁见 reverseProxy.state()。
	// 监听端口取自持久化配置（AppConfig.ProxyPort，默认 3079），绑定失败不致命：
	// 控制台（admin socket）与 Unix Socket 挂载照常提供，仅这条 TCP 监听缺席。
	if err := startProxy(cfg.ProxyPort, auth, opencode, boot, admin); err != nil {
		logError("reverse proxy listen on :%d failed: %v", cfg.ProxyPort, err)
	}

	// 所有核心服务已启动，现在处理 opencode 和 node-pty 安装
	if os.Getenv("OPENCODE_AUTOSTART") != "0" {
		boot.set(phaseStarting, "")
		// 先判断「有没有装 opencode 版本」：没装时不是故障，而是还没装（控制台概览页要
		// 用户去版本列表里下载 + 切换），因此用专门的 not-installed 阶段 —— 反代
		// 的等待页会显示「尚未安装 opencode 服务」并给出下一步，而不是一条启动失败报错。
		if opencode.selectedOpencodeVersion() == "" {
			// 等待页是双语页（中英并排），因此 detail 也给中英各一行（该页的 CSS 是
			// white-space:pre-line）。这一页是后端渲染的独立页面，用不了前端的 i18n。
			boot.set(phaseNotInstalled,
				fmt.Sprintf("请在控制台「概览」页的 opencode 版本列表里下载一个版本，再点「切换」（安装目录 %s）\n"+
					"Download a version from the console version list and press Switch (install dir %s)",
					serverRootFor(&renv), serverRootFor(&renv)))
			logWarn("opencode is not installed: no version selected under %s", serverRootFor(&renv))
		} else if err := opencode.Start(); err != nil {
			// 控制台升级 / 重启时 opencode 子进程可能还活着（Start 会以 already running
			// 失败）。隧道模式下密码在 service.json 里，能直接接管——否则要等用户手动
			// 重启服务，表现为「升级后页面好几分钟打不开」。
			if opencode.AdoptExisting() {
				boot.set(phaseAuth, "")
				captureOpencodeSession(opencode)
				boot.set(phaseReady, "")
			} else {
				boot.set(phaseFailed, err.Error())
				logError("autostart opencode failed: %v", err)
			}
		} else {
			// opencode 启动成功，等待并捕获其一次性访问 token（新版 opencode 会打印
			// "opencode web: http://127.0.0.1:<port>/?token=XXX"），并从 Set-Cookie
			// 换取 opencode 会话 cookie，供反代转发时携带。
			boot.set(phaseAuth, "")
			captureOpencodeSession(opencode)
			// 执行 node-pty 固定版本与清理：web 目录不存在时直接跳过，只有真的需要重建
			// 依赖时才现场解析 pnpm（2.3.14 起不再轮询等待固定路径的 pnpm）。传入空 home
			// 由函数内部回退到启动时解析出的主目录（主目录不可切换，见
			// OpencodeManager.effectiveHome）。若返回需要重启，则在 pnpm install 完成后
			// 重启 opencode 使 node-pty 1.2.0-beta.15 生效。
			boot.set(phaseDeps, "")
			restartNeeded, err := ensureNodePty(&renv, "")
			if err != nil {
				logWarn("[node-pty] setup failed: %v, opencode may not work", err)
			}
			if restartNeeded {
				logInfo("[node-pty] workspace changed by setup, restarting opencode")
				boot.set(phaseDeps, "依赖已更新，正在重启 opencode")
				if serr := opencode.Stop(); serr != nil {
					logError("[node-pty] restart opencode (stop) failed: %v", serr)
				} else if serr := opencode.Start(); serr != nil {
					logError("[node-pty] restart opencode (start) failed: %v", serr)
				} else {
					// 重启后 opencode 会生成新的访问 token，需重新捕获会话。
					boot.set(phaseAuth, "")
					captureOpencodeSession(opencode)
				}
			}
			// 启动流水线收尾：之后能否放行只取决于 opencode 端口与凭据（opencode 运行期的
			// 重启窗口由 reverseProxy.state() 自行推导成“启动中/已停止”）。
			boot.set(phaseReady, "")
		}
	} else {
		boot.set(phaseDisabled, "")
		logInfo("OPENCODE_AUTOSTART=0, opencode not auto-started, skipping node-pty installation")
	}

	// 等待退出信号
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	select {
	case s := <-sig:
		logInfo("received signal %v, shutting down", s)
	case <-stopCh:
		logInfo("shutdown requested from console, stopping")
	}

	opencode.Stop()
	// 停止控制台：终止全部终端会话（进程 + 历史文件），并删除临时会话目录
	admin.sessions.CloseAll()
	if createdSessionDir {
		os.RemoveAll(renv.SessionDir)
	}
	os.Remove(renv.AdminSock)
	// 退出前补出被抑制重复的汇总行，否则计数丢失。
	flushLog()
	logInfo("backend stopped")
}

// opencodeTokenWait 是等待 opencode 启动日志里那一行带 token 的访问地址的上限。opencode 要等
// 插件加载完成（loader.await 之后）才打印它，慢设备上会比端口监听晚很多，所以这个
// 值不能太短；超过它也不算彻底放弃 —— 后台补偿会继续等（见 StartAuthRepair）。
const opencodeTokenWait = 20 * time.Second

// captureOpencodeSession 等待并捕获 opencode 的一次性访问 token，并用 token 换取 opencode
// 会话 cookie，供反向代理转发时携带。每次 opencode 启动都会生成新的 token，因此
// opencode 重启后需重新调用本函数。
//
// 落定（SessionSettled）的语义是「凭据确实可用」，不是「等待结束」：
//  1. 等待期间反代已用保留的 cookie 探测成功（EnsureAuthProbe / WaitToken 提前
//     结束）→ 直接返回；
//  2. 拿到 token 且换取成功 → 落定；
//  3. 没拿到 token（或换取失败）→ 先用上一次留下的 cookie 探测一次：opencode 的
//     opencode-auth-* 由持久签名密钥签发，跨重启仍然有效（Stop 也不清，见
//     forgetOpencodeProcessLocked），插件市场自重启、node-pty 重启都属于这一类；
//  4. 没有可用凭据（明确 401、从未存过 cookie、或探测无结论）→ 标记本代
//     「拿不到凭据」（等待页显示可操作提示）并启动后台补偿（继续等 token，最长
//     5 分钟）；
//  5. 进程已退出 → 什么都不标，state() 会按 stopped 呈现。
//
// 旧实现无论拿没拿到 token 都在 defer 里落定，慢启动时会把用户放行到一个没有
// cookie 的 opencode，只见 401，而且不会自愈。
func captureOpencodeSession(opencode *OpencodeManager) {
	captureOpencodeSessionWithin(opencode, opencodeTokenWait)
}

// captureOpencodeSessionWithin 是 captureOpencodeSession 的实现体，等待时长可注入（测试用
// 短窗口；生产固定 opencodeTokenWait）。
func captureOpencodeSessionWithin(opencode *OpencodeManager, wait time.Duration) {
	gen := opencode.SessionGen()
	tok := opencode.WaitToken(wait)
	// 反代的 EnsureAuthProbe 可能在等待期间用保留的旧 cookie 探测成功并落了定
	// （见 WaitToken）：本代凭据已可用，不必再兑换 token / 打「没等到 token」的警告。
	if opencode.SessionSettled() {
		return
	}
	if tok != "" {
		// opencode serve 不使用「一次性 token 换 cookie」的鉴权链路：页面与 API
		// 在 serve 模式下直接放行（实测 GET / 与 /session 等均 200），启动日志的
		// `server password <pw>` 只作为「服务已就绪」的标志。捕获到即落定，不再
		// 走 ExchangeToken（opencode 不会回 opencode-auth-* cookie，走了必然失败）。
		logInfo("[opencode] serve credential captured; session settled")
		opencode.markSessionSettledGen(gen)
		return
	}

	// 没有可用 token：先看上一代留下的 cookie 是否仍然有效（opencode 每次启动会重新
	// 打印 token，但签名密钥是持久的，cookie 不随重启失效）。
	// 从来没有存过 cookie 时不能走「探测」—— ProbeAuth 会直接判无效而不发请求，
	// 日志里若写成「opencode 拒绝了旧凭据」会误导排查（第一次启动本来就没有）。
	// 探测结果是三态：只有明确的 401 才算「凭据不可用」；404/5xx/连接错误说明 opencode
	// 还没服务到这条路由（插件还在加载），不能据此判定失败。
	if opencode.AuthCookie() == "" {
		logWarn("[opencode] no stored opencode session cookie; waiting for the access token")
	} else {
		switch opencode.ProbeAuth(opencodeAuthProbeTimeout) {
		case authProbeValid:
			logInfo("[opencode] existing opencode session cookie is still valid")
			opencode.markSessionSettledGen(gen)
			return
		case authProbeInvalid:
			logWarn("[opencode] opencode rejected the stored session cookie (http 401)")
		default:
			logWarn("[opencode] opencode session probe was inconclusive, will retry in the background")
		}
	}

	if !opencode.Running() {
		// 进程已经退出：这不是凭据问题，交给 state() 按 stopped 呈现。
		return
	}
	// 端口通了但凭据拿不到：停在等待页（phaseAuthFailed），后台继续等 token。
	// 慢设备上 token 可能晚于 opencodeTokenWait 才打印，补偿不是可选项。
	opencode.markAuthFailedGen(gen)
	opencode.StartAuthRepair(gen)
}

// initConfig applies a config as the process-wide singleton.
func initConfig(c *AppConfig) {
	cfgLock.Lock()
	cfg = *c
	cfgLock.Unlock()
}

// netListen is a thin wrapper so adminmux.go can reference it.
func netListen(network, addr string) (net.Listener, error) {
	return net.Listen(network, addr)
}

var (
	proxyServer *http.Server
	proxyLn     net.Listener
	proxyMu     sync.Mutex
)

// startProxy 绑定并启动反代的 TCP 监听（根挂载，端口见 AppConfig.ProxyPort）。
//
// 与旧实现的区别：监听在这里**同步绑定**，绑定失败（端口被占用、无权限）直接返回
// 错误而不是只在 goroutine 里记日志 —— 设置页切换端口时需要先确认新端口可用，
// 失败就必须保持旧监听不动（见 admin.go 的 applyProxyPortChange）。
// 切换成功后旧监听随即关闭，端口改动无需重启控制台（进程退出时由操作系统回收）。
func startProxy(port int, auth *Auth, opencode *OpencodeManager, boot *bootState, account *AdminMux) error {
	addr := ":" + strconv.Itoa(port)
	ln, err := netListen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: addr, Handler: withRecover(newReverseProxy(auth, opencode, boot).withAccount(account))}

	proxyMu.Lock()
	oldSrv, oldLn := proxyServer, proxyLn
	proxyServer, proxyLn = srv, ln
	proxyMu.Unlock()

	go func() {
		// 端口切换（或进程退出）时监听会被主动关闭，Serve 返回的 ErrServerClosed /
		// net.ErrClosed 属正常收尾，不记为错误。
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			logError("proxy server error: %v", err)
		}
	}()
	closeProxyListener(oldSrv, oldLn)
	return nil
}

// closeProxyListener 关闭一条已被替换下来的反代监听（端口切换时由 startProxy
// 传入旧值）。
func closeProxyListener(srv *http.Server, ln net.Listener) {
	if srv == nil && ln == nil {
		return
	}
	// 先关监听让 Serve 立刻返回，再优雅关闭在途请求（等待页是短连接，不会久留）。
	if ln != nil {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			logError("close old proxy listener: %v", err)
		}
	}
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, context.DeadlineExceeded) {
			logError("shutdown old proxy server: %v", err)
		}
	}
}
