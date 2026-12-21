package main

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv" // 新增导入
	"strings"
	"sync"
	"time"
)

// DirectoryCard 是目录页上的一张卡片。卡片与平台授权解耦：
//   - 「添加」才 append 一张卡（同一路径允许多张，互不影响）；
//   - 「修改」备份目录只改 backupDir，不产生卡片；
//   - 移除卡片时，只有该路径已无任何卡片、且它既不是备份目录的所选目录也不是
//     工作目录，才撤销平台授权（见 admin.go 的 pruneOrphanGrants）。
type DirectoryCard struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// newDirectoryCard 生成一张带随机 id 的卡片。id 用于前端 v-for 的 key 与按卡移除：
// 同一路径可以有多张卡，路径本身不能当标识。
func newDirectoryCard(path string) DirectoryCard {
	return DirectoryCard{ID: randomCardID(), Path: path}
}

func randomCardID() string {
	var b [8]byte
	if _, err := crand.Read(b[:]); err != nil {
		// crypto/rand 在 Linux 上不会失败；真失败时退回时间戳，至少保证唯一性不重合。
		return fmt.Sprintf("c%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// AppConfig holds the settings editable from the frontend.
type AppConfig struct {
	// ConfigVersion 是配置结构/默认值的迁移版本。0（旧配置没有该字段）表示 2.2.1 之前的
	// 配置，加载时按当前版本做一次性迁移（例如旧默认端口 13080 → 14567）。
	ConfigVersion int `json:"configVersion,omitempty"`
	OpencodePort  int `json:"opencodePort"`
	// ProxyPort 是反向代理（TCP 根挂载）的监听端口，默认 3079，随配置持久化。
	// 它只决定 opencode 自身监听哪个端口对外提供 opencode 界面，不再是
	// 「opencode 端口」的对偶（opencode 只监听本机，由反代转发），因此改端口只影响反代自身：
	// 保存后立即重新绑定（见 rebindProxyPort），不需要重启 opencode 或控制台。
	ProxyPort int `json:"proxyPort"`
	// ProxyListenIPv6 决定反代 TCP 监听是否绑定 IPv6 通配地址 [::]（双栈）。
	// 默认 false：只监听 IPv4 的 0.0.0.0:<ProxyPort>，避免服务在 IPv6 网络上被直接
	// 暴露（应用商店审核要求默认关闭 IPv6 通配监听）。设为 true 时监听 [::]:<ProxyPort>
	// （Linux 下双栈同时接受 IPv4/IPv6），存在把控制台/opencode 直接暴露到 IPv6 网络的
	// 安全风险，只能由用户在设置页主动开启；保存后立即重绑（见 rebindProxyPort）。
	ProxyListenIPv6 bool `json:"proxyListenIPv6,omitempty"`
	// ProxyEnabled 是设置页「代理 opencode 与控制台」开关：
	//   - opencode 进程：注入 http_proxy/https_proxy 等环境变量（见 buildEnv）；
	//   - 控制台自身：版本列表、插件市场、Release 说明、渠道测速、账号平台等出网请求
	//     走 outboundClient（见 httpclient.go）。控制台不再下载更新包，但版本与插件
	//     安装要访问 npm 源，所以同样受这个开关影响。回环地址始终直连。
	ProxyEnabled bool   `json:"proxyEnabled"`
	ProxyAddr    string `json:"proxyAddr"`
	// NpmRegistry 是设置页「npm 镜像源」选中的源，取值是 npmMirrors 里的 Slug
	// （aliyun / tencent / huawei / npmjs），默认 aliyun（阿里云）。
	//
	// 它决定 opencode 服务与两个受管插件（市场 / 增强插件）安装、更新、版本检测时使用
	// 哪个 registry：**只用所选源、失败即报错**，不再自动换源。空串（旧配置 / 旧版
	// 前端没提交该字段）按默认阿里云处理，非法值在保存时拒绝、加载时回退默认。
	NpmRegistry  string `json:"npmRegistry"`
	AuthEnabled  bool   `json:"authEnabled"`
	Password     string `json:"password,omitempty"`
	AuthTTLHours int    `json:"authTTLHours"` // 登录鉴权有效期（小时），默认 4
	// opencode 进程内存限制（MB），通过 NODE_OPTIONS 生效。
	// 未设置（0，首次启动或旧配置缺字段）时由 detectNodeHeapLimitMB 取当前 node
	// 自身的堆上限（`v8.getHeapStatistics().heap_size_limit` 折算为 MB）兜底，
	// 不再写死一个与机器无关的 2048。
	// OpencodeMemAuto 为 true（默认）时由系统 node 自动分配内存，不传 NODE_OPTIONS。
	OpencodeMemLimit int  `json:"opencodeMemLimit"`
	OpencodeMemAuto  bool `json:"opencodeMemAuto"`
	// OpencodeEnvEnabled 是设置页「运行环境」卡片里的「自定义环境变量」开关（默认关闭）。
	// 打开后 OpencodeManager.buildEnv 会把数据目录下 opencode-env.json 里的变量注入 opencode 进程；
	// 变量值加密落盘（见 opencode_env.go）。保存配置后仍需重启 opencode 才生效。
	OpencodeEnvEnabled bool `json:"opencodeEnvEnabled"`
	// OpencodeVersion 是**当前选中的 opencode 服务版本**，即 `${TRIM_PKGVAR}/server/<版本>`
	// 的那个目录名（如 "0.2.0-rc.2"）。空串表示未选中任何版本：控制台版本行显示
	// 「未安装」，opencode 也无法启动（见 server.go）。
	//
	// 这是本应用唯一的 opencode 版本来源 —— 不再有「server 包内置在 fpk 里」这一形态，
	// 也没有压缩包备份/回退：换版本 = 换一个已安装的版本目录（见 SwitchVersion）。
	OpencodeVersion string `json:"opencodeVersion,omitempty"`
	// Workspace 是 opencode 的**工作目录**（进程的 cwd，`opencode serve` 的实例目录），
	// 默认空串表示用应用安装目录（TRIMAppDest）。
	//
	// 它只决定「opencode 把哪个目录当成当前项目」——目录页把某个已授权目录设为工作目录后，
	// opencode 的「新建项目 / 会话」默认就落在这个目录里；它**不是** HOME，也不改
	// XDG/PROFILE 数据目录（那些仍在本应用 shares 下，见 effectiveHome）。
	// 目录必须存在且对本应用可读写，否则 opencode 起不来（保存时已校验，启动时再兜一次）。
	Workspace string `json:"workspace,omitempty"`
	// LanDirect 为 true 时 opencode 以 `--hostname 0.0.0.0` 启动，局域网内其他设备
	// 可以直接连 opencode 端口（配对 / 第三方客户端的必要前提）。
	//
	// 默认 false：opencode 只监听 127.0.0.1，外部一律经控制台反代（8099）访问，
	// 由控制台注入 Basic 凭据并记录访客。打开后 opencode 自己暴露在局域网上，
	// 只受它自己的服务密码保护，不再经过控制台的密码门 —— 这是配对功能所需的取舍。
	// 改动需要重启 opencode 才生效（绑定地址在进程启动时确定）。
	LanDirect bool `json:"lanDirect,omitempty"`
	// RemoteTunnel 打开 opencode 自带的 OpenTunnel 公网隧道（`serve --service` +
	// `$HOME/.config/opencode/service.json` 里的 remote.route）。开启后 /api/info 会多出
	// 一条 `https://<route>.<tunnel-host>.opentunnel.xyz`，配对链接优先使用它，
	// 手机 / 桌面端在任意网络都能接入。
	//
	// 代价：opencode 以 service 模式运行（仍在前台，但会注册后台服务并保持长连接）、
	// 需要能出网到 OpenTunnel、首次建立证书约 1 分钟；服务密码改为控制台预先生成
	// （否则 opencode 不再打印，反代与配对都拿不到它）。
	RemoteTunnel bool `json:"remoteTunnel,omitempty"`
	// RemoteRoute 是隧道子域名（16 位十六进制随机串），首次开启时生成后持久化，
	// 保证重启后地址不变。它是「秘密地址」，不要泄露。
	RemoteRoute string `json:"remoteRoute,omitempty"`
	// BackupDir 是备份目录的实际落点（「备份」页签与每日自动清理使用）。
	//
	// 1.0.29 起这里直接存实际落点，最后一级恒为 `opencode备份`（见 update.go 的
	// normalizeBackupDir）—— 备份包是应用自己的产物，不跟用户目录里的其它文件混在
	// 一起；选择器返回的父目录会先补上这一级再保存。空 = 默认
	// `<DataDir>/opencode备份`。非空时必须是绝对路径：用户常把备份放到大容量卷
	// （如 /vol2），装在系统盘的数据目录迟早会被备份包撑爆。
	BackupDir string `json:"backupDir,omitempty"`
	// BackupGranted 是 1.0.21–1.0.24 的遗留字段：记录「选择器只为改备份目录而顺带
	// 授权」的父目录。1.0.25 起卡片由 Cards 维护，不再写这个字段 —— 改备份目录时
	// 由 pruneOrphanGrants 直接判断「这条授权是否还被某张卡 / 备份落点 / 工作目录需要」，
	// 不再依赖历史推断。这里只为升级迁移保留：把旧版遗留的备份授权排除在卡片迁移之外。
	BackupGranted []string `json:"backupGranted,omitempty"`
	// Cards 是目录页展示的卡片表，与平台授权解耦：
	//   - 只有「添加」才 append 一张卡；「修改备份目录」只改备份落点，不产生卡片；
	//   - 同一路径允许多张卡（卡片只是入口，路径可以既是工作目录又是备份目录）；
	//   - 「移除」只删这张卡；只有当该路径已无任何卡片、且不是备份落点 / 工作目录时
	//     才真正撤销平台授权（见 admin.go 的 handleFnos DELETE）。
	//
	// 授权（平台 user-access）是「本应用能读写这个目录」，不是卡片：选择器授权目录是
	// 拿到读写权限的唯一途径，但它不应自动变成用户界面里的一张卡。
	Cards []DirectoryCard `json:"cards,omitempty"`
	// CardsInitialized 表示 Cards 已完成首次迁移：升级前的平台授权列表会被灌成卡片
	// （备份落点与旧版备份遗留授权除外），此后每台机器只迁移一次。
	CardsInitialized bool `json:"cardsInitialized,omitempty"`
	// 主目录（opencode 的 HOME）**不可配置**：它恒为本应用的 shares 目录
	// （/var/apps/<AppName>/shares/<AppName> 的实际路径），见 OpencodeManager.effectiveHome。
	// 曾经存在的 homeDir 配置项与资源页的「设置为主目录」功能已整体移除 —— 目标目录的
	// 平台权限模型（飞牛共享目录的 ACL / `system.trim_acl` 扩展属性）会让 opencode 的 profile
	// 文件对应用用户不可读，插件安装直接崩，风险不可控。
	//
	// 历史：曾有过 BrowserCompat（「浏览器兼容模式」）开关，为 iPhone 上「模型 / 推理等级
	// 菜单点选项没反应」注入一段 focusout 守卫。opencode 上游已在 ModelSelect 的根节点用
	// `onMouseDown` + `preventDefault()` 保住焦点（WebKit 不再在 click 前搬走焦点，也就
	// 不再产生 relatedTarget 为 null 的 focusout），该注入的目标消失，开关与注入一并移除
	// —— 来龙去脉见 proxy.go 中「转发路径上不再改写 JS 产物」那段说明。
	//
	// 旧 config.json 里遗留的 browserCompat 是未知字段，json.Unmarshal 会直接忽略。
}

// RuntimeEnv 描述进程启动时的环境（环境变量来源，含路径与凭据）。
// 注意：反向代理端口不在其中 —— 它是可变的用户配置（AppConfig.ProxyPort）。
//
// 所有「后端自己产生的文件」都统一落在 DataDir 下（见 dataDirFromEnv）：
// 日志、PID、配置文件、会话密钥、终端会话镜像与 opencode 数据备份。单独设置这些
// 路径的环境变量（OPENCODE_CONFIG_FILE / OPENCODE_LOG_FILE / OPENCODE_PID_FILE /
// OPENCODE_SERVICE_PID_FILE / OPENCODE_QUICK_CMDS_FILE / OPENCODE_SESSION_DIR /
// OPENCODE_SESSION_KEY_FILE）已移除，要换位置就换 DataDir。
// 例外：pnpm 目录由 PNPM_HOME 单独指定，不在数据目录下。
type RuntimeEnv struct {
	// DataDir 是统一的后端数据目录（OPENCODE_DATA_DIR，默认取平台变量 TRIM_PKGVAR）。
	DataDir        string
	ConfigFile     string // DataDir/config.json
	AdminSock      string
	AdminBaseURL   string
	AdminBaseAlias string // 可选的网关前缀别名（如 /app/<appname>/console）
	// OpencodeSock/OpencodeBaseURL 是独立的 opencode 入口（第二个 unix socket）；
	// 为空时退回旧行为：opencode 挂在控制台入口的 <AdminBaseURL>/opencode 下。
	OpencodeSock      string
	OpencodeBaseURL   string
	OpencodeBaseAlias string
	LogFile           string // DataDir/opencode.log（运行日志，轮转）
	OpsLogFile        string // DataDir/operations.log（操作审计，JSONL，轮转）
	// PidFile 是控制台自身的 PID 文件路径（DataDir/opencode-console.pid）；
	// OpencodePidFile 是 opencode 服务进程的 PID 文件路径（DataDir/opencode.pid）。二者用途不同：
	// 前者标识控制台进程，opencode 装插件自重启等场景下保持不变；后者跟随 opencode 实时
	// PID，opencode 停止时移除。
	PidFile         string
	OpencodePidFile string
	TRIMApiToken    string
	TRIMAppDest     string
	TRIMAppName     string
	Path            string
	Home            string
	// DefaultWorkspace 是「配置里没有工作目录」时的默认值：数据共享目录下的
	// fun.baozai.oc/workspace（由 cmd/main 通过 OPENCODE_DEFAULT_WORKSPACE 注入）。
	// 注意仍然**不回退**到应用安装目录（target 是只读代码目录）。
	DefaultWorkspace string
	// OpencodeHome 是 opencode 的**数据根**（`$DSH_HOME`，opencode 自己解析为「显式配置 > $DSH_HOME >
	// ~/.opencode」，见 @opencode/cli-home-paths 的 resolveOpencodeHome）。平台启动脚本会注入它
	// （实测本机为 $HOME/.opencode），控制台里只有凭据文件按它定位（见 accountCredentialsPath）——
	// 凭据必须写在 opencode 真正读的那个文件上，否则登录会「成功但 opencode 说没登录」。
	// 其余 `<home>/.opencode/...`（profiles、备份包）仍按 Home 拼：备份包的条目名就是 `.opencode`，
	// 改它等于改备份格式，目前没有理由动。为空时调用方回退 `<Home>/.opencode`。
	OpencodeHome string
	PnpmHome     string
	Lang         string
	// OpencodeEnvFile 是设置页「自定义环境变量」的持久化文件（DataDir/opencode-env.json：
	// 变量名明文，变量值逐条 AES-256-GCM 密文，见 opencode_env.go）。
	OpencodeEnvFile string
	// MasterKey / MasterKeyFile：账号库与自定义环境变量加密用的主密钥（见 secret.go）。
	// MasterKey 来自 OPENCODE_MASTER_KEY（外部注入，优先），它不是路径而是密钥本身——
	// 「不让密钥与密文同放」靠它；MasterKeyFile 恒为 DataDir/master.key（缺失时自动生成 0600），
	// 与其它后端自产文件一样只跟着 DataDir 走（AGENTS.md 规则 2）。
	MasterKey     string
	MasterKeyFile string
}

var (
	cfgLock sync.RWMutex
	cfg     AppConfig
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// dataDirFromEnv 解析统一的后端数据目录：OPENCODE_DATA_DIR 优先，其次平台变量
// TRIM_PKGVAR；两者都没有（开发/测试环境）时退回当前工作目录 —— 派生出的文件名
// 于是仍是相对路径，与历史行为一致。
//
// 每个调用都会重读环境变量（单测用 t.Setenv 注入临时目录），因此不要在进程中途
// 改这两个变量：路径会跟着漂移。
func dataDirFromEnv() string {
	if v := os.Getenv("OPENCODE_DATA_DIR"); v != "" {
		return v
	}
	if v := os.Getenv("TRIM_PKGVAR"); v != "" {
		return v
	}
	return "."
}

// dataPath 返回数据目录下的文件/子目录路径。给「拿不到 RuntimeEnv」的路径解析用
// （包级默认值、单测构造的空 RuntimeEnv）；正常路径请直接用 RuntimeEnv 里已解析
// 好的字段。
func dataPath(elem ...string) string {
	return filepath.Join(append([]string{dataDirFromEnv()}, elem...)...)
}

// uiInstanceFileName 是「安装实例 ID」文件名（DataDir/ui-instance）。
//
// 它由 cmd/install_callback 在文件不存在时生成，卸载「删除全部」会随数据目录一起删掉。
// 前端拿它给 localStorage 里的界面偏好（侧栏折叠）分代：重装后 ID 变了，旧偏好不会被
// 继承；升级 / 保留数据重装则 ID 不变，偏好保留。
const uiInstanceFileName = "ui-instance"

// uiInheritPrefsFileName 是「允许继承旧版 localStorage 偏好」的标记（DataDir/ui-inherit-prefs）。
// 只有升级 / 保留数据重装、且在生成 ui-instance 前发现旧配置时才写；卸载删光后重装没有它。
const uiInheritPrefsFileName = "ui-inherit-prefs"

// uiInstanceID 读取安装实例 ID；文件不存在（旧版本升级、安装脚本没跑到）时返回空串，
// 前端按「默认展开」处理。
func uiInstanceID(renv *RuntimeEnv) string {
	if renv == nil || strings.TrimSpace(renv.DataDir) == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(renv.DataDir, uiInstanceFileName))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// uiInheritPrefs 报告是否是「保留旧数据」的升级 / 重装：前端据此把旧版无实例的
// localStorage 偏好迁移到当前 ui-instance，避免升级把用户的侧栏折叠状态重置。
func uiInheritPrefs(renv *RuntimeEnv) bool {
	if renv == nil || strings.TrimSpace(renv.DataDir) == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(renv.DataDir, uiInheritPrefsFileName))
	return err == nil
}

func loadRuntimeEnv() RuntimeEnv {
	appDest := os.Getenv("TRIM_APPDEST")
	appName := os.Getenv("TRIM_APPNAME")
	dataDir := dataDirFromEnv()
	home := os.Getenv("HOME")
	// opencode 数据根：$DSH_HOME 优先，否则 <HOME>/.opencode；主目录也拿不到时留空（由调用方处理，
	// 绝不能拼出 ".opencode" 这种**相对**路径 —— 那会落到进程当前工作目录）。
	opencodeHome := os.Getenv("DSH_HOME")
	if opencodeHome == "" && home != "" {
		opencodeHome = filepath.Join(home, ".opencode")
	}
	return RuntimeEnv{
		DataDir:           dataDir,
		ConfigFile:        filepath.Join(dataDir, "config.json"),
		AdminSock:         envOr("OPENCODE_ADMIN_SOCK", filepath.Join(appDest, "app.sock")),
		AdminBaseURL:      envOr("OPENCODE_ADMIN_BASEURL", "/app/OpenCode"),
		AdminBaseAlias:    envOr("OPENCODE_ADMIN_ALIAS", ""),
		OpencodeSock:      envOr("OPENCODE_OPENCODE_SOCK", ""),
		OpencodeBaseURL:   envOr("OPENCODE_OPENCODE_BASEURL", ""),
		OpencodeBaseAlias: envOr("OPENCODE_OPENCODE_ALIAS", ""),
		LogFile:           filepath.Join(dataDir, "opencode.log"),
		OpsLogFile:        filepath.Join(dataDir, "operations.log"),
		PidFile:           filepath.Join(dataDir, "opencode-console.pid"),
		OpencodePidFile:   filepath.Join(dataDir, "opencode.pid"),
		TRIMApiToken:      os.Getenv("TRIM_API_TOKEN"),
		TRIMAppDest:       appDest,
		TRIMAppName:       appName,
		Path:              os.Getenv("PATH"),
		Home:              home,
		DefaultWorkspace:  os.Getenv("OPENCODE_DEFAULT_WORKSPACE"),
		OpencodeHome:      opencodeHome,
		PnpmHome:          os.Getenv("PNPM_HOME"),
		Lang:              os.Getenv("TRIM_SYS_LANGUAGE"),
		OpencodeEnvFile:   filepath.Join(dataDir, opencodeEnvFileName),
		// 主密钥：优先 OPENCODE_MASTER_KEY（外部注入的 32 字节 base64/hex），
		// 否则用数据目录里的 master.key（缺失时自动生成 0600）。
		MasterKey:     os.Getenv("OPENCODE_MASTER_KEY"),
		MasterKeyFile: filepath.Join(dataDir, masterKeyFileName),
	}
}

// currentConfigVersion 是当前配置迁移版本。只在默认值/语义发生不兼容变化时递增，
// 让 loadJSONFile 能把旧配置一次性迁移到新默认值（见 migrateConfig）。
//
// v2（2.2.5）：移除「局域网直连」开关，绑定地址只由「公网访问」决定。
const currentConfigVersion = 2

// legacyDefaultOpencodePort 是 2.1.x 及更早版本的 opencode 默认端口。2.2.1 起默认值
// 改为 14567；旧 config.json 里如果没有显式改过端口，值仍是 13080。加载时按
// ConfigVersion 迁移，避免升级后“默认端口不是 14567”。
const legacyDefaultOpencodePort = 13080

// legacyWizardOpencodePort 是 2.2.0~2.2.2 安装向导写进 config.json 的默认端口。
// 那个向导已删除：用户装完看到的就是 4096，绝大多数人不会去改它，所以和 13080 一样
// 按“历史默认值”迁移到 14567（用户之后仍可在设置页改回 4096）。
const legacyWizardOpencodePort = 4096

func defaultConfig() AppConfig {
	opencodePort := atoi(envOr("opencode_port", envOr("TARGET_PORT", "14567")))
	// 反代端口：优先平台注入的服务端口（FPK manifest service_port → TRIM_SERVICE_PORT），
	// 没有平台注入时用默认 3079；保存后随 config.json 持久化。
	proxyPort := atoi(envOr("TRIM_SERVICE_PORT", strconv.Itoa(defaultProxyPort)))
	authEnabled := envBool(envOr("auth_mode", envOr("PROXY_AUTH", "true")))
	proxyEnabled := os.Getenv("proxy_mode") == "1"
	return AppConfig{
		ConfigVersion:   currentConfigVersion,
		OpencodePort:    opencodePort,
		ProxyPort:       proxyPort,
		ProxyListenIPv6: false,
		ProxyEnabled:    proxyEnabled,
		ProxyAddr:       envOr("proxy_addr", "http://127.0.0.1:7890"),
		// npm 镜像源默认阿里云（见 server.go 的 npmMirror / npmRegistryDefault）。
		NpmRegistry:  npmRegistryDefault,
		AuthEnabled:  authEnabled,
		Password:     os.Getenv("password"),
		AuthTTLHours: envOrInt("auth_ttl_hours", 4),
		// OpencodeMemLimit 不在此写死：留 0 表示「未设置」，由 LoadConfig 按当前 node
		// 的实际堆上限补齐（见 detectNodeHeapLimitMB）。
		OpencodeMemAuto: true,
	}
}

// envOrInt reads an integer env var, falling back to def if empty/invalid.
func envOrInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// defaultProxyPort 是反代 TCP 监听端口的默认值（设置页可改，见 AppConfig.ProxyPort）。
// 它刻意不再读 PROXY_PORT 环境变量：端口属于用户配置，随 config.json 持久化，
// 旧环境变量（以及旧默认 13079）不再生效。
const defaultProxyPort = 3079

// 用户可配置端口（反代端口 / opencode 端口）的取值范围：1025..65535。
// 下限 1025 是刻意的 —— 应用以自身 uid（非 root）运行，绑定 <1025 的特权端口需要
// CAP_NET_BIND_SERVICE，注定失败；上限 65535 是 TCP 端口上限。两个端口必须落在
// 同一范围内并彼此不同（相同会争抢同一个 TCP 端口），校验入口见 handleSaveSettings。
const (
	minListenPort = 1025
	maxListenPort = 65535
)

// validListenPort 校验端口是否落在可绑定的用户端口范围内（1025..65535）。
func validListenPort(p int) bool { return p >= minListenPort && p <= maxListenPort }

// normalizeProxyPort 把非法/空值归一化为默认端口。
func normalizeProxyPort(p int) int {
	if !validListenPort(p) {
		return defaultProxyPort
	}
	return p
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func envBool(s string) bool {
	switch s {
	case "", "false", "0", "no", "off":
		return false
	}
	return true
}

// --- node 堆上限探测（栈内存默认值 / 「自动设置」展示值） ---

// nodeHeapLimitProbe 打印 node 在没有任何 --max-old-space-size 覆盖时的堆上限（字节）。
// 等价于 `node -e "console.log(v8.getHeapStatistics().heap_size_limit)"`；
// 这里写 require('v8') 而不是裸的 v8 全局，兼容更老的 node（裸全局只在 REPL 与较新
// 版本的 -e 里存在）。
const nodeHeapLimitProbe = "console.log(require('v8').getHeapStatistics().heap_size_limit)"

var (
	nodeHeapMu       sync.Mutex
	nodeHeapCachedMB int
	nodeHeapCachedOK bool
)

// detectNodeHeapLimitMB 探测 PATH 中 node 的默认堆上限并折算为 MB（四舍五入）。
// 控制台只使用平台通过环境变量（PATH）提供的 node24，不再有版本切换，因此结果只需
// 缓存一份：同一台机器上 node 的默认上限只取决于该 node 与可用内存，不必每次拉设置
// 都起一个 node 进程。探测失败（node 不存在 / 输出无法解析 / 超时）返回 0，由调用方
// 决定回退；失败结果不缓存，留待下次重试。
func detectNodeHeapLimitMB() int {
	nodeHeapMu.Lock()
	if nodeHeapCachedOK {
		mb := nodeHeapCachedMB
		nodeHeapMu.Unlock()
		return mb
	}
	nodeHeapMu.Unlock()
	mb := probeNodeHeapLimitMB()
	if mb > 0 {
		nodeHeapMu.Lock()
		nodeHeapCachedMB = mb
		nodeHeapCachedOK = true
		nodeHeapMu.Unlock()
	}
	return mb
}

// probeNodeHeapLimitMB 起一个 node 进程做探测，5 秒超时。
func probeNodeHeapLimitMB() int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "-e", nodeHeapLimitProbe)
	out, err := cmd.Output()
	if err != nil {
		logWarn("[node] failed to probe default heap limit: %v", err)
		return 0
	}
	s := strings.TrimSpace(string(out))
	bytes, err := strconv.ParseInt(s, 10, 64)
	if err != nil || bytes <= 0 {
		logWarn("[node] failed to parse default heap limit: %q", s)
		return 0
	}
	return bytesToMB(bytes)
}

// bytesToMB 把字节数折算为 MB（四舍五入）。node 的 heap_size_limit 通常不是整数 MB
// （如 4344760320 B ≈ 4143.5 MB），取最接近的整数便于展示，也让「关闭自动设置」时
// 回填的值尽量贴近 node 默认。
func bytesToMB(b int64) int {
	const mb = 1 << 20
	return int((b + mb/2) / mb)
}

// defaultOpencodeMemLimit 在内存限制未设置（cur <= 0）时返回探测到的 node 堆上限（MB）；
// 已设置则原样返回。探测不到（宿主机没有 node）时同样原样返回 0，语义是「交给 node
// 自己决定」，buildEnv 会因此不下发 NODE_OPTIONS。
func defaultOpencodeMemLimit(cur int) int {
	if cur > 0 {
		return cur
	}
	if mb := detectNodeHeapLimitMB(); mb > 0 {
		return mb
	}
	return cur
}

// minOpencodeMemLimitMB 是「手动设置」时 node 堆内存上限（opencodeMemLimit）的下限（MB）：
// 低于它整次保存被拒绝（handleSaveSettings），前端同阈值给红字提示并阻止提交
// （见 frontend/src/stores/settings.ts 的 MEM_LIMIT_MIN_MB）。这个量级下 opencode 起来
// 就会频繁 GC、随时 OOM。仅在「自动设置」（OpencodeMemAuto）关闭时校验 —— 自动模式不
// 使用这个持久化值，它可能是历史遗留的小数值。
const minOpencodeMemLimitMB = 500

// LoadConfig reads the JSON config file; falls back to defaults if missing.
func LoadConfig(renv *RuntimeEnv) AppConfig {
	def := defaultConfig()
	if c := loadJSONFile(renv.ConfigFile, &def); c != nil {
		return *c
	}
	// 没有配置文件（首次启动）：内存限制同样按当前 node 的堆上限补齐。
	def.OpencodeMemLimit = defaultOpencodeMemLimit(def.OpencodeMemLimit)
	return def
}

func loadJSONFile(path string, def *AppConfig) *AppConfig {
	data, err := os.ReadFile(path)
	if err != nil {
		return def
	}
	// 先用默认值播种，再反序列化覆盖：文件里缺失的字段保留默认值。
	// 例如旧配置没有 opencodeMemAuto 时仍保持默认 true（由系统 node 自动分配内存）。
	v := *def
	if err := json.Unmarshal(data, &v); err != nil {
		// 解析失败不能静默：调用方会退回默认配置（AuthEnabled 默认 true 但密码通常
		// 来自环境变量、可能为空），用户看到的是「设置全没了」。至少让日志里有现场。
		logError("[config] failed to parse %s, falling back to defaults: %v", path, err)
		return def
	}
	// 旧配置文件中可能没有这些字段，回退到默认值
	if v.AuthTTLHours <= 0 {
		v.AuthTTLHours = 4
	}
	// 内存限制缺失/为 0（旧配置没有该字段）时，用 PATH 中 node 自身的堆上限兜底，
	// 不再写死 2048 —— 不同机器上的默认上限并不相同。
	v.OpencodeMemLimit = defaultOpencodeMemLimit(v.OpencodeMemLimit)
	// 旧配置文件（反代端口还来自 PROXY_PORT 环境变量）没有 proxyPort 字段，
	// 回退到默认 3079 并随下次保存落盘。
	v.ProxyPort = normalizeProxyPort(v.ProxyPort)
	// npm 镜像源：字段缺失（旧配置）时保留默认的阿里云；存了未知值则回退默认并留一条
	// WARN（用户多半是手改过 config.json 或从旧版本降级）。
	if v.NpmRegistry == "" {
		v.NpmRegistry = npmRegistryDefault
	} else if !validNpmRegistry(v.NpmRegistry) {
		logWarn("[config] persisted npmRegistry %q is invalid, falling back to %s",
			v.NpmRegistry, npmRegistryDefault)
		v.NpmRegistry = npmRegistryDefault
	}
	// 旧配置没有 configVersion 字段：先归 0，再按当前版本做一次性迁移。不能直接信任
	// 从 def 播种进来的值，否则旧文件会被误认为已经是新配置。
	if !hasJSONField(data, "configVersion") {
		v.ConfigVersion = 0
	}
	if v.ConfigVersion < currentConfigVersion {
		// 2.1.x 的默认端口是 13080，2.2.0~2.2.2 的安装向导默认写 4096；2.2.1 起默认值
		// 改为 14567。这两个历史默认值多半不是用户特意选的端口，升级时跟着新默认走。
		// 用户之后仍可在设置页改回。
		if v.OpencodePort == legacyDefaultOpencodePort || v.OpencodePort == legacyWizardOpencodePort {
			logInfo("[config] migrating legacy default opencodePort %d -> %d", v.OpencodePort, def.OpencodePort)
			v.OpencodePort = def.OpencodePort
		}
		// 2.2.5：移除「局域网直连」开关。旧值不再影响绑定地址（只看 RemoteTunnel），
		// 这里清掉，避免设置页/日志里继续出现误导性的 true。
		v.LanDirect = false
		v.ConfigVersion = currentConfigVersion
	}
	// opencode 端口：只在**配置文件里显式写了非法值**时回退（历史上保存过 0/超范围的值会
	// 让 opencode 起不来、反代常驻等待页）。字段缺失时保留 def 的值 —— 平台可能通过
	// opencode_port/TARGET_PORT 环境变量播种它，不能在这里改写平台的决定。
	if !validListenPort(v.OpencodePort) {
		if hasJSONField(data, "opencodePort") {
			logWarn("[config] persisted opencodePort %d is out of range (%d-%d), falling back to %d",
				v.OpencodePort, minListenPort, maxListenPort, def.OpencodePort)
			v.OpencodePort = def.OpencodePort
		}
	}
	return &v
}

// hasJSONField 判断 JSON 对象里是否存在某个顶层字段（用于区分「显式写了 0」与
// 「字段缺失」—— 前者要归一化，后者要保留平台播种的值）。
func hasJSONField(data []byte, key string) bool {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return false
	}
	_, ok := raw[key]
	return ok
}

// GetConfig returns a copy of the current config.
func GetConfig() AppConfig {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	return cfg
}

// SaveConfig persists the config to disk (atomic write) and updates memory.
// 注意：反代端口（ProxyPort）由本配置保存，但它不是 opencode 自己绑定的端口 ——
// 端口值写完内存后需要调用方重新绑定监听（见 admin.go 的 rebindProxyPort）。
//
// 并发正确性（两个调用点：保存设置 / 切换 opencode 版本，彼此可能重叠）：
//   - 序列化必须在 cfgLock 内、针对**本次的 next** 完成，不能解锁后再读全局 cfg ——
//     否则 A 的请求可能把 B 的配置写盘（自己的改动静默丢失）；
//   - 临时文件必须唯一（os.CreateTemp），不能共用一个 <config>.tmp —— 否则两个保存
//     交错时，后一个 rename 会把前一个写到一半的字节改名成正式配置。
//
// slowConfigSave：保存配置超过这个时长就记一行日志。写配置带 fsync，正常只要
// 几毫秒；存储慢时这里会成为「添加/移除目录要等 10 秒」的根源，要能从日志里看到。
const slowConfigSave = 500 * time.Millisecond

func SaveConfig(renv *RuntimeEnv, next *AppConfig, lockedPorts bool) error {
	started := time.Now()
	defer func() {
		if d := time.Since(started); d >= slowConfigSave {
			logWarn("[config] save took %s", d.Round(time.Millisecond))
		}
	}()
	cfgLock.Lock()
	if lockedPorts {
		// 只锁定 opencode 端口：opencode 运行中不可改（端口由 opencode 进程持有）；
		// 反代端口可随时改，保存后即时重绑。
		next.OpencodePort = cfg.OpencodePort
	}
	// 配置一旦保存就视为已迁移到当前版本，旧默认值迁移不会在下次加载时重复执行。
	next.ConfigVersion = currentConfigVersion
	cfg = *next
	data, err := json.MarshalIndent(*next, "", "  ")
	cfgLock.Unlock()
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}

	dir := filepath.Dir(renv.ConfigFile)
	tmp, err := os.CreateTemp(dir, filepath.Base(renv.ConfigFile)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	// 失败路径上清掉临时文件，避免在配置目录里堆 .tmp（成功时已被 rename 走）。
	defer func() {
		if _, statErr := os.Stat(tmpName); statErr == nil {
			os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	// 先把内容刷到盘再 rename：否则断电/崩溃后可能拿到「文件在但内容为空」的
	// 配置（loadJSONFile 会解析失败并回落默认值，等于设置丢失）。
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, renv.ConfigFile)
}
