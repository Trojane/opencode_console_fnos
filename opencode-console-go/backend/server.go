package main

// server.go —— opencode 服务的「多版本下载 / 切换」。
//
// 与旧实现的根本区别：opencode 服务**不再是内置在 fpk 安装包里的预构建产物**，也不再从
// GitHub Release 下载压缩包。控制台改为按需从国内 npm 镜像源安装官方 npm 包：
//
//	${TRIM_PKGVAR}/server/<版本>/node_modules/.bin/opencode
//
// 安装方式就是 opencode 官方的 npm 安装方式（`npm install --prefix <版本目录> @opencode/cli`），
// 于是目录结构与「本机 npm 装的 opencode」完全一致：换版本 = 换一个版本目录，控制台把该
// 目录的 node_modules/.bin 前置到 opencode 的 PATH（见 OpencodeManager.buildEnv）。没有压缩包
// 备份、没有整目录替换、没有回滚 —— 旧版本目录留着就是「回退」。
//
// 几条硬约束（每条都对应一个真实约束/踩过的坑）：
//  1. 【用设置页选中的那一个镜像源】可选阿里云 / 腾讯云 / 华为云 / 官方源（默认阿里云），
//     同一个源**不重试**，失败就报错并提示用户去设置页换源。不再自动换源 —— 用户明确
//     要「选哪个就用哪个」，失败原因也必须能对得上他选的那个源。
//  2. 【5 秒 = npm 单请求超时】整棵依赖树约 500MB / 45 秒（实测），按「整包 5 秒」
//     判定会把每次安装都判死。因此用 `--fetch-timeout=5000 --fetch-retries=0`：
//     任意一次 HTTP 请求 5 秒拿不到响应即该请求失败。
//  3. 【下载后必须打附件 fsync 补丁】opencode 的 attachment-local 落盘附件时会逐级上溯
//     fsync 到文件系统根 "/"，而 fnOS 把 /vol1 与 /vol1/@appshare 设为 mode 000
//     （仅由 trim_acl 授予穿越），非 root 打不开 → EACCES → WEB 端上传文件/图片整体
//     失败。这个补丁过去由 CI 打在预构建包里（见 .github/workflows/server-build.yaml），
//     现在必须由控制台在 npm install 之后补上（patchAttachmentFsync）。
//  4. 【版本列表来源也是镜像源，且过滤掉 0.1.7-alpha.1 之前】0.1.7-alpha.1 起 opencode 前端
//     才全部使用文档相对路径，能在控制台的子路径挂载下正常工作（更早的版本必然 404）。
//  5. 【取消必须清干净】安装目录与 npm 缓存一起删：否则下次「重新下载」会命中半成品。

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// opencodePackageName 是 opencode 在 npm 上的包名。
	opencodePackageName = "@opencode/cli"
	// opencodeMinVersion 是控制台允许下载/切换的最低 opencode 版本：**列表里更早的版本一律隐藏**
	// （见 filterOpencodeVersions）。
	//
	// 2.0.3 这条线来自会话消息的编解码兼容性：opencode 2.0.3 起消息类型联合里新增了
	// `idle`（`packages/schema/src/session-message.ts` 的 `Schema.tag("idle")`），2.4.x 仍然
	// 保留。2.0.0 / 2.0.1 / 2.0.2 **没有**这个类型：读到 2.0.3 及以后写入的会话时，
	// `session.messages` 会在解码阶段抛 `Session.MessageDecodeError`，handler 把它映射成
	// HTTP 500「Unexpected server error」，会话页因此打不开消息列表（实测 limit=4 能出
	// 前四条、limit≥5 一律 500，按类型过滤时 `type=idle` 直接 400）。
	//
	// 旧版还有一条历史约束：0.1.7-alpha.1 之前的 opencode 前端不走文档相对路径，在控制台的
	// 子路径挂载（<AdminBaseURL>/opencode）下必然 404；该线早已被 1.0.0 覆盖，现在由 2.0.3 接手。
	//
	// 低于这条线的已安装版本不会被删除，但会标成 Deprecated：列表里沉到底部，只留「删除」与
	// 「切到更新版本」两条路，安装与切换接口也会直接拒绝（见 Install / Switch）。
	opencodeMinVersion = "2.0.3"
	// opencodeMirrorTimeout 是单次镜像源请求的超时（「5 秒没反应就判这次失败」）。
	opencodeMirrorTimeout = 5 * time.Second
	// opencodeRecentVersions 是版本列表里展示的「最新几个版本」的数量。
	//
	// npm 上 ≥ opencodeMinVersion 的版本已有 50 个，全列出来会拉成几十屏的长列表，而
	// 用户实际只会装最新的一两版。因此列表只保留最新这么多个，再并上「正在使用」与
	// 「本地已安装」的版本（见 limitVersions）——已安装的旧版必须留着，否则用户既看不到
	// 也没法删，磁盘会一直占着。红点与「最新版本」仍按**全量**算（m.newest），不受此限。
	opencodeRecentVersions = 15
	// opencodeInstallCancelGrace 是取消安装时先 SIGTERM、再 SIGKILL 的宽限时间。
	opencodeInstallCancelGrace = 3 * time.Second
	// opencodeVersionVerifyTimeout 是安装完成后执行 `<版本>/node_modules/.bin/opencode -V` 的上限。
	opencodeVersionVerifyTimeout = 60 * time.Second
	// opencodeMaxPackument 是版本元数据响应的读取上限（opencode 的 packument 约 1~3MB）。
	opencodeMaxPackument = 16 << 20
	// opencodeInstallLogTail 是保留的 npm 输出尾行长度上限（只用于展示）。
	opencodeInstallLogTail = 400
)

// npmMirror 是一个 npm 镜像源。
//
// **显示名与日志标识是两回事，别混用**：
//   - Name 中文显示名：仅供后端内部/测试使用（界面文案一律下发 slug，由前端按界面
//     语言翻译，见 useI18n 的 tr()）；
//   - Slug 英文标识：进日志与错误链（日志一律英文，见 AGENTS 第 4 节规则 7），同时是
//     界面进度文案与 OpencodeInstallState.Mirror 的取值。
//
// 为什么错误链也用 Slug 而不是中文名：这些错误会被 `logError(..., err)` 原样打进日志
// （插件市场操作失败那条就是），中文名一旦混进去，日志里就又出现了中文镜像名。
type npmMirror struct {
	Name string // 显示名（仅界面）
	Slug string // 日志/错误链里的英文标识，同时是配置项 npmRegistry 的取值（aliyun / tencent / huawei / npmjs）
	URL  string // registry 地址（不带尾斜杠）
}

// mirrorLogName 返回该镜像源在日志/错误链里的英文标识：优先 Slug，Slug 为空时退回
// URL 主机名（单测里临时构造的镜像源就是这种，不必为每个假源补 Slug）。
func (m npmMirror) mirrorLogName() string {
	if s := strings.TrimSpace(m.Slug); s != "" {
		return s
	}
	if u, err := url.Parse(m.URL); err == nil && u.Host != "" {
		return u.Host
	}
	return m.URL
}

// npmRegistryDefault 是设置页「npm 镜像源」的默认值（阿里云）。
const npmRegistryDefault = "aliyun"

// npmMirrors 是可选的 npm 镜像源，也是设置页下拉框的来源。
//
// **默认只用设置页选中的那一个**（见 selectedNpmMirror），不再按顺序回退：
// 用户要求「选哪个就用哪个、失败就报错并提示换源」。官方源也在候选里，但只有用户
// 主动选中时才会被使用 —— 国内设备直连 registry.npmjs.org 通常不可用。
//
// 顺序只影响界面下拉框的排列（阿里云 → 腾讯云 → 华为云 → 官方源）。
var npmMirrors = []npmMirror{
	{Name: "阿里云", Slug: "aliyun", URL: "https://registry.npmmirror.com"},
	{Name: "腾讯云", Slug: "tencent", URL: "https://mirrors.cloud.tencent.com/npm"},
	{Name: "华为云", Slug: "huawei", URL: "https://repo.huaweicloud.com/repository/npm"},
	{Name: "官方源", Slug: "npmjs", URL: "https://registry.npmjs.org"},
}

// validNpmRegistry 判断一个配置值是否是已知镜像源的 Slug。
func validNpmRegistry(slug string) bool {
	for _, m := range npmMirrors {
		if m.Slug == slug {
			return true
		}
	}
	return false
}

// normalizeNpmRegistry 把空/非法值归一化为默认的阿里云。
func normalizeNpmRegistry(slug string) string {
	if validNpmRegistry(slug) {
		return slug
	}
	return npmRegistryDefault
}

// selectedNpmMirror 返回设置页当前选中的镜像源（opencode 安装/版本列表与两个受管插件都用它）。
//
// 配置里的值找不到对应项时退回列表第一个：单测会整体替换 npmMirrors（假源没有真的
// Slug），线上则被 LoadConfig / 保存校验保证一定是合法值，因此这里只做防御。
func selectedNpmMirror() npmMirror {
	slug := normalizeNpmRegistry(GetConfig().NpmRegistry)
	for _, m := range npmMirrors {
		if m.Slug == slug {
			return m
		}
	}
	if len(npmMirrors) > 0 {
		return npmMirrors[0]
	}
	return npmMirror{Name: "官方源", Slug: "npmjs", URL: "https://registry.npmjs.org"}
}

// mirrorLogNames 返回全部镜像源的日志标识（英文，逗号分隔）。
// 日志、以及**可能被日志打印的错误链**一律用它；中文显示名只进界面文案。
func mirrorLogNames() string {
	names := make([]string, 0, len(npmMirrors))
	for _, m := range npmMirrors {
		names = append(names, m.mirrorLogName())
	}
	return strings.Join(names, ", ")
}

// versionArgRe 校验版本号字符集：只允许 semver 字符，绝不允许路径分隔符或 ".."
// （版本号会直接成为目录名，也会作为 npm 参数拼接 —— opencode 版本与插件市场版本共用）。
var versionArgRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]*$`)

// validVersionArg 判断版本号是否可用作目录名与 npm 参数（opencode 版本与市场版本共用）。
func validVersionArg(v string) bool {
	return v != "" && len(v) <= 64 && versionArgRe.MatchString(v) && !strings.Contains(v, "..")
}

// --- server 目录路径 ---
//
// 「opencode 各版本装在哪」只有下面两个函数一个入口：OpencodeManager（PATH 注入、启动）与
// ServerManager（列表/安装/删除/切换）共用，避免两处各拼一次路径而漂移。

// OpencodeClientDirName 是 opencode 本体（桌面图标 opencode_client）的数据目录名。
// 2.2.5 起统一成：
//
//	${DataDir}/opencode_client/server    各版本安装目录
//	${DataDir}/opencode_client/opencode  opencode 的 HOME（.opencode / .local / .config）
//
// 以前版本目录直接放 ${DataDir}/server、HOME 放共享目录，卸载删不干净、两处分散。
const OpencodeClientDirName = "opencode_client"

// serverRootFor 返回 opencode 版本根目录：统一数据目录下的 opencode_client/server/
// （默认即 ${TRIM_PKGVAR}/opencode_client/server）。renv 为空时退回环境变量解析（单测用）。
func serverRootFor(renv *RuntimeEnv) string {
	dir := ""
	if renv != nil && renv.DataDir != "" {
		dir = renv.DataDir
	} else {
		dir = dataDirFromEnv()
	}
	return filepath.Join(dir, OpencodeClientDirName, "server")
}

// migrateServerRoot 把旧版 ${DataDir}/server 整体挪到 ${DataDir}/opencode_client/server。
// 只在旧目录存在、新目录不存在时执行（同盘 rename，瞬时完成）；失败只记 WARN，
// 最多表现为「版本列表为空」，重新下载即可。
func migrateServerRoot(renv *RuntimeEnv) {
	base := ""
	if renv != nil && renv.DataDir != "" {
		base = renv.DataDir
	} else {
		base = dataDirFromEnv()
	}
	oldRoot := filepath.Join(base, "server")
	newRoot := filepath.Join(base, OpencodeClientDirName, "server")
	if _, err := os.Stat(oldRoot); err != nil {
		return
	}
	if _, err := os.Stat(newRoot); err == nil {
		return
	}
	if err := os.MkdirAll(filepath.Join(base, OpencodeClientDirName), 0o755); err != nil {
		logWarn("[migrate] create %s: %v", OpencodeClientDirName, err)
		return
	}
	if err := os.Rename(oldRoot, newRoot); err != nil {
		logWarn("[migrate] move %s -> %s: %v", oldRoot, newRoot, err)
		return
	}
	logInfo("[migrate] opencode 版本目录已迁移: %s -> %s", oldRoot, newRoot)
}

// versionDirFor 返回某个 opencode 版本的安装目录。
func versionDirFor(renv *RuntimeEnv, version string) string {
	return filepath.Join(serverRootFor(renv), version)
}

// versionBinDirFor 返回某个 opencode 版本的 node_modules/.bin 目录（要前置到 PATH 的那个）。
func versionBinDirFor(renv *RuntimeEnv, version string) string {
	return filepath.Join(versionDirFor(renv, version), "node_modules", ".bin")
}

// versionOpencodeBinFor 返回某个 opencode 版本里 opencode 可执行文件的路径。
//
// 必须是**绝对路径**：`exec.Command("opencode")` 的 LookPath 走的是 opencode 自己的 PATH，
// 而不是我们要下发给子进程的 PATH —— 旧代码依赖 fpk 注入的
// `/var/apps/OpenCode/target/server/node_modules/.bin`，那条路径在新形态下已不存在。
func versionOpencodeBinFor(renv *RuntimeEnv, version string) string {
	return filepath.Join(versionBinDirFor(renv, version), "opencode")
}

// opencodeVersionInstalled 判断某个版本目录里是否有一份可用的 opencode 可执行文件。
func opencodeVersionInstalled(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, "node_modules", ".bin", "opencode"))
	return err == nil && fi.Mode().IsRegular()
}

// selectedOpencodeVersionFor 返回「配置里选中、且确实装着」的版本号，否则空串。
// OpencodeManager 与稳定入口 shim 共用这一份判定，避免「哪个版本算选中」出现两套口径。
func selectedOpencodeVersionFor(renv *RuntimeEnv) string {
	v := strings.TrimSpace(GetConfig().OpencodeVersion)
	if v == "" || !validVersionArg(v) {
		return ""
	}
	if !opencodeVersionInstalled(versionDirFor(renv, v)) {
		return ""
	}
	return v
}

// opencodeShimDirName 是版本根目录下放稳定入口的隐藏目录。
//
// 刻意叫 ".bin" 并放在 server/ 里：它和每个版本的 <版本>/node_modules/.bin 一样，
// 是「一条放进 PATH 的 bin 目录」。以 "." 开头的目录不可能被当成版本号
// （validVersionArg 拒绝），因此 installedVersions / snapshot 不会把它列成版本。
const opencodeShimDirName = ".bin"

// serverShimDirFor 返回稳定入口目录：${数据目录}/server/.bin。
// 终端把它前置到 PATH，切换版本时只改里面的 opencode 符号链接，路径本身不变。
func serverShimDirFor(renv *RuntimeEnv) string {
	return filepath.Join(serverRootFor(renv), opencodeShimDirName)
}

// serverShimOpencodeFor 返回稳定入口的 opencode 路径：${数据目录}/server/.bin/opencode。
func serverShimOpencodeFor(renv *RuntimeEnv) string {
	return filepath.Join(serverShimDirFor(renv), "opencode")
}

// syncOpencodeShim 把稳定入口 ${数据目录}/server/.bin/opencode 指向当前选中版本的 opencode。
//
// 为什么需要它：终端的 PATH 来自 opencode **启动时**的 os.Environ（见 terminalEnv），
// 不会随「切换 opencode 版本」重算。旧形态下 PATH 里是平台注入的固定 bin 目录；多版本后
// 每个版本各有自己的 node_modules/.bin，旧目录被删掉终端里就再没有 opencode 命令。稳定
// 入口让终端 PATH 里那条目录恒定存在，切换只改它指向的版本。
//
// 没有选中版本（未安装 / 目录被外部删掉）时删除链接，避免终端调用一个已不存在的
// 可执行文件。新建临时链接再 rename，保证终端读到的永远是完整链接（不会看到空窗）。
func syncOpencodeShim(renv *RuntimeEnv) error {
	shim := serverShimOpencodeFor(renv)
	version := selectedOpencodeVersionFor(renv)
	if version == "" {
		if err := os.Remove(shim); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(serverShimDirFor(renv), 0o755); err != nil {
		return err
	}
	tmp := shim + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(versionOpencodeBinFor(renv, version), tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, shim); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// --- 版本元数据 ---

// OpencodeVersionEntry 是版本列表里的一行（镜像源上的一个版本，或本地已安装但镜像上
// 已下架的版本）。
type OpencodeVersionEntry struct {
	Version string `json:"version"`
	// Tags 是该版本命中的 npm dist-tag（latest / alpha / next …，可能多个）。
	Tags []string `json:"tags,omitempty"`
	// Installed 表示本地已有这份安装（换版本不需要重新下载）。
	Installed bool `json:"installed,omitempty"`
	// Active 表示它正是当前选中的版本。
	Active bool `json:"active,omitempty"`
	// Deprecated 表示这一版低于控制台锚定的最低版本（opencodeMinVersion），已停止维护。
	// 只有「本地已安装」的老版本才会带着它出现在列表里（前端据此把它们排在列表底部，
	// 只给「删除」与「切到更新版本」两个动作），**不允许切回这一版**（见 Switch）。
	Deprecated bool `json:"deprecated,omitempty"`
}

// OpencodeInstallState 描述一次「下载并安装某个 opencode 版本」的进行中状态。
// 同一时刻只允许一个安装（见 applying），因此整份状态是单槽的。
type OpencodeInstallState struct {
	Version string `json:"version"`
	// Mirror 是当前正在使用的镜像源 **slug**（aliyun / tencent / huawei / npmjs）。
	// 这里刻意不下发中文显示名：界面文案要能随语言切换，前端把 slug 翻成对应名称
	// （settings_npm_registry_*），日志侧则一律用 mirrorLogName()。
	Mirror string `json:"mirror,omitempty"`
	// Phase：""（空闲）/ downloading（解析并下载依赖）/ installing（npm 处理依赖树：
	// 解压、执行依赖构建脚本）/ verifying（校验可执行文件并打补丁）/ done / error。
	Phase string `json:"phase,omitempty"`
	// Fetched 是 npm 已完成的包获取次数（--loglevel=http 的计数），单调递增。
	// 依赖总量 npm 不会预先给出，因此前端不显示百分比，只显示这个计数 + 不确定进度条。
	Fetched int `json:"fetched,omitempty"`
	// Message 是 npm 最近一行输出（尾行），让用户看到「正在做什么」。
	Message string `json:"message,omitempty"`
	// Error 非空表示安装失败（错误文本）。用户取消不置错误，只置 Cancelled。
	Error string `json:"error,omitempty"`
	// Cancelled 表示这次安装被用户取消（安装目录与下载缓存都已清除）。
	Cancelled bool `json:"cancelled,omitempty"`
	// Seq 是「第几次安装」的序号（每次 Install +1）：前端拿它做「结果只提示一次」的
	// 去重键。只按 version+phase 去重时，「同一个版本装成功两次」（装成功 → 删掉 →
	// 再装成功）的第二次会被静默吞掉。
	Seq int64 `json:"seq,omitempty"`
	// ErrorRef / MessageRef 是 Error / Message 的界面文案引用（code + 参数，见 uimsg.go）：
	// 前端按 code 走 i18n，取不到才回退原文。npm 原始输出尾行这类诊断文本不设引用。
	ErrorRef   *uiMsg `json:"errorRef,omitempty"`
	MessageRef *uiMsg `json:"messageRef,omitempty"`
}

// ServerVersions 是给前端/接口的 opencode 版本快照（列表 + 选中 + 安装进度）。
type ServerVersions struct {
	// Selected 是当前选中的版本；空串表示「未安装」（没有选中任何可用版本）。
	Selected string `json:"selected"`
	// Installed 是本地已安装的版本（版本号降序）。删掉选中版本之外的任何一个都可以。
	Installed []string `json:"installed"`
	// InstalledSizeBytes 是本地已安装版本目录的总占用（字节）。概览页展示用；
	// 统计失败时保持 0，前端显示「—」。
	InstalledSizeBytes int64 `json:"installedSizeBytes"`
	// NodeVersion 是控制台检测到的 Node 运行时版本（如 v24.3.0）。未安装/探测失败时为空。
	NodeVersion string `json:"nodeVersion,omitempty"`
	// Versions 是可选版本列表（镜像源 + 本地独有版本，版本号降序，已过滤 0.1.7-alpha.1 之前）。
	//
	// **已截断**：只含最新 opencodeRecentVersions 个，再并上「正在使用」与「本地已安装」
	// 的版本（见 limitVersions）。Latest 与红点仍按全量版本算，不受截断影响。
	Versions []OpencodeVersionEntry `json:"versions"`
	// Latest 是列表里**版本号最高**的一版（= 界面上的「最新版本」与红点判定基准；
	// 刻意不看 dist-tags，见 refreshOpencodeStatus）。
	Latest string `json:"latest,omitempty"`
	// Tags 是镜像源的 dist-tags（原样透出，前端可用作诊断）。
	Tags      map[string]string `json:"tags,omitempty"`
	CheckedAt time.Time         `json:"checkedAt"`
	// Error 是最近一次版本列表拉取失败的原因（为空表示正常）。
	Error string `json:"error,omitempty"`
	// Install 非空表示有安装正在进行（或刚结束但状态未被下一次操作覆盖）。
	Install *OpencodeInstallState `json:"install,omitempty"`
}

// ServerManager 管理 opencode 各版本的列表、安装、删除与切换。
type ServerManager struct {
	renv     *RuntimeEnv
	opencode *OpencodeManager
	upd      *UpdateManager

	// mu 保护下面的缓存字段与 install 状态。
	mu       sync.Mutex
	versions []OpencodeVersionEntry
	tags     map[string]string
	// newest 是列表里版本号最高的一版（红点与「最新版本」的唯一基准）。
	newest string
	// latestTag 是镜像源的 dist-tags.latest，**只用于日志诊断**，不参与任何判定：
	// 标签可能滞后或指向另一条线（见 refreshOpencodeStatus 的说明）。
	latestTag string
	checkedAt time.Time
	verErr    string
	install   *OpencodeInstallState

	// applying 串行化「安装 / 删除 / 切换」三类会改盘或停 opencode 的操作。
	applying sync.Mutex

	// cancelInstall 取消正在进行的那次安装（nil 表示没有安装在进行）。
	cancelInstall context.CancelFunc
	// installDone 在安装 goroutine 结束时关闭（安装收尾要清理目录/缓存，
	// 取消后前端刷新要能看到「已取消」而不是又看到半成品）。
	installDone chan struct{}
	// installSeq 是安装序号（每次 Install 自增，写进 OpencodeInstallState.Seq 供前端去重）。
	installSeq int64

	// 节流 SSE 推送：npm 输出很密，逐行推送只会把连接刷满。
	notifyMu   sync.Mutex
	lastNotify time.Time
}

func newServerManager(renv *RuntimeEnv, opencode *OpencodeManager, upd *UpdateManager) *ServerManager {
	return &ServerManager{renv: renv, opencode: opencode, upd: upd}
}

// LookupVersionNotes 取某个 opencode 版本的更新日志（来自上游 anomalyco/opencode
// 的 GitHub Release，tag 形如 `v2.4.2`）。第二个返回值为 false 表示
// **这次没取到**（断网 / 限流）—— 与「取到了但该版本没有日志」（true + 空）区分开，
// 前端据此决定说「暂时取不到，稍后重试」还是「该版本没有更新日志」。
func (m *ServerManager) LookupVersionNotes(version string) (releaseNotes, bool) {
	if m.upd == nil || m.upd.opencodeNotes == nil {
		return releaseNotes{}, false
	}
	return m.upd.opencodeNotes.Lookup(version)
}

// notify 广播一次状态变更（默认节流 300ms；phase 变化等关键节点用 force=true）。
func (m *ServerManager) notify(force bool) {
	m.notifyMu.Lock()
	if !force && time.Since(m.lastNotify) < 300*time.Millisecond {
		m.notifyMu.Unlock()
		return
	}
	m.lastNotify = time.Now()
	m.notifyMu.Unlock()
	if m.upd != nil {
		m.upd.notify()
	}
}

// --- 本地已安装版本 ---

// installedVersions 扫描版本根目录，返回「确实有一份可用 opencode」的版本号（降序）。
func (m *ServerManager) installedVersions() []string {
	entries, err := os.ReadDir(m.serverRoot())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || !validVersionArg(e.Name()) {
			continue
		}
		if opencodeVersionInstalled(filepath.Join(m.serverRoot(), e.Name())) {
			out = append(out, e.Name())
		}
	}
	sort.Slice(out, func(i, j int) bool { return compareVersion(out[i], out[j]) > 0 })
	return out
}

// dirSizeBytes 统计目录下普通文件的总字节数；读不到的条目直接跳过。
// 版本目录由 npm 安装，文件数量不大，概览页每次刷新时按需统计即可。
func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

var (
	nodeVersionOnce  sync.Once
	nodeVersionValue string
)

// nodeRuntimeVersion 探测一次 Node 版本并缓存；控制台运行期间 Node 不会换版本。
func nodeRuntimeVersion() string {
	nodeVersionOnce.Do(func() {
		node := findNodeBinary()
		if node == "" {
			return
		}
		out, err := exec.Command(node, "--version").Output()
		if err != nil {
			return
		}
		nodeVersionValue = strings.TrimSpace(string(out))
	})
	return nodeVersionValue
}

// selectedVersion 返回当前选中的版本：配置里的版本号必须**确实装着**才算数
// （目录被外部删掉时退回空串 = 未安装），避免控制台显示一个跑不起来的版本号。
func (m *ServerManager) selectedVersion() string {
	v := strings.TrimSpace(GetConfig().OpencodeVersion)
	if v == "" || !validVersionArg(v) {
		return ""
	}
	if !opencodeVersionInstalled(filepath.Join(m.serverRoot(), v)) {
		return ""
	}
	return v
}

// limitVersions 把版本列表截到「最新 opencodeRecentVersions 个 + 正在使用 + 本地已安装」。
//
// 为什么要在后端截：npm 上 ≥ opencodeMinVersion 的版本已经有 50 个，全量下发会让版本
// 弹窗变成几十屏的长列表，用户根本翻不到想装的那一版。
//
// 保留集（三者的并集）：
//   - 版本号最高的 opencodeRecentVersions 个（列表已按版本号降序）；
//   - 正在使用的版本（即使它很旧，也必须能看到自己跑的是哪一版）；
//   - 本地已安装的所有版本 —— 漏掉它们的话，用户既看不到、也没法删，磁盘会一直占着。
//
// 输入必须已按「Deprecated 沉底、版本号降序」排过（见 snapshot），这里不再重排：
// 只做保留/丢弃的标记，顺序原样保持，因此已安装的旧版本仍留在列表底部。
func limitVersions(list []OpencodeVersionEntry, keep int) []OpencodeVersionEntry {
	if keep <= 0 || len(list) <= keep {
		return list
	}
	// 先按「非 Deprecated、版本号降序」取前 keep 个。列表已经排好序，直接从头数够
	// keep 个非 Deprecated 的条目即可（Deprecated 的旧版不占这 15 个名额）。
	allowed := make(map[string]bool, keep+len(list))
	n := 0
	for _, e := range list {
		if e.Deprecated {
			continue
		}
		if n >= keep {
			break
		}
		allowed[e.Version] = true
		n++
	}
	out := make([]OpencodeVersionEntry, 0, len(allowed)+4)
	for _, e := range list {
		if allowed[e.Version] || e.Active || e.Installed {
			out = append(out, e)
		}
	}
	return out
}

// snapshot 组装一份版本快照（纯读盘 + 读内存，不联网）。
func (m *ServerManager) snapshot() ServerVersions {
	m.mu.Lock()
	versions := append([]OpencodeVersionEntry(nil), m.versions...)
	tags := make(map[string]string, len(m.tags))
	for k, v := range m.tags {
		tags[k] = v
	}
	newest, checkedAt, verErr := m.newest, m.checkedAt, m.verErr
	install := m.install
	if install != nil {
		cp := *install
		install = &cp
	}
	m.mu.Unlock()

	selected := m.selectedVersion()
	installed := m.installedVersions()
	have := make(map[string]bool, len(installed))
	for _, v := range installed {
		have[v] = true
	}
	seen := make(map[string]bool, len(versions))
	for i := range versions {
		versions[i].Installed = have[versions[i].Version]
		versions[i].Active = selected != "" && versions[i].Version == selected
		seen[versions[i].Version] = true
	}
	// 镜像源已下架、但本地装着的版本也要出现在列表里：否则用户既看不到它、也没法
	// 删掉它（磁盘会一直占着 500MB）。
	//
	// 低于 opencodeMinVersion 的老版本同样只从这里补进来（版本列表本身已把它们滤掉），并标
	// Deprecated —— 它们已停止维护，只留「删除」与「切到更新版本」两条路，不允许切回。
	for _, v := range installed {
		if seen[v] {
			continue
		}
		versions = append(versions, OpencodeVersionEntry{
			Version: v, Installed: true, Active: selected == v,
			Deprecated: compareVersion(v, opencodeMinVersion) < 0,
		})
	}
	// 排序：停止维护的旧版一律沉到列表底部（组内仍按版本号降序），其余按版本号降序。
	sort.SliceStable(versions, func(i, j int) bool {
		if versions[i].Deprecated != versions[j].Deprecated {
			return versions[j].Deprecated
		}
		return compareVersion(versions[i].Version, versions[j].Version) > 0
	})
	// 截断到「最新 15 个 + 正在使用 + 已安装」。排序之后做，这样保留集里那些已安装的
	// 旧版本仍按原顺序留在底部；Latest 用的是全量算出的 m.newest，不受截断影响。
	versions = limitVersions(versions, opencodeRecentVersions)

	// 概览页「本地已装版本」需要展示数量与占用：这里顺手统计所有已装版本目录。
	var installedSizeBytes int64
	for _, v := range installed {
		installedSizeBytes += dirSizeBytes(m.versionDir(v))
	}

	return ServerVersions{
		Selected:           selected,
		Installed:          installed,
		InstalledSizeBytes: installedSizeBytes,
		NodeVersion:        nodeRuntimeVersion(),
		Versions:           versions,
		Latest:             newest,
		Tags:               tags,
		CheckedAt:          checkedAt,
		Error:              verErr,
		Install:            install,
	}
}

// serverRoot 是本管理器使用的版本根目录。
func (m *ServerManager) serverRoot() string { return serverRootFor(m.renv) }

// versionDir 返回某个版本的安装目录。
func (m *ServerManager) versionDir(v string) string { return versionDirFor(m.renv, v) }

// npmCacheDir 返回控制台自己的 npm 缓存目录。
//
// 刻意不用默认的 `$HOME/.npm`：opencode 的 HOME 是本应用的共享目录
// （/vol1/@appshare/OpenCode），飞牛的共享目录权限模型下应用写进去的文件可能连属主
// 都读不到（见 AGENTS 的「主目录不可切换」一节）。放在应用自己的数据目录里既安全，
// 也便于「取消下载」时随安装目录一起清掉。
func (m *ServerManager) npmCacheDir() string {
	dir := ""
	if m.renv != nil && m.renv.DataDir != "" {
		dir = m.renv.DataDir
	} else {
		dir = dataDirFromEnv()
	}
	return filepath.Join(dir, "npm-cache")
}

// --- 镜像源版本列表 ---

// mirrorClient 构造访问 npm 镜像源的 HTTP 客户端：单次请求 5 秒上限。
//
// 走「加速设置」里配置的代理（见 httpclient.go）：把源切到官方源时，NAS 往往只能
// 经代理出网；国内镜像源一般直连即可，代理开着也只是多一跳。回环地址始终直连。
func mirrorClient() *http.Client {
	return outboundClient(opencodeMirrorTimeout)
}

// fetchMirrorPackument 从某个镜像源读取指定包的版本元数据（versions + dist-tags）。
// opencode 版本列表与插件市场的最新版都走它（两个包的取法完全一样）。
func fetchMirrorPackument(client *http.Client, registry, pkg string) (map[string]json.RawMessage, map[string]string, error) {
	url := strings.TrimRight(registry, "/") + "/" + strings.ReplaceAll(pkg, "/", "%2f")
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "opencode-console")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, opencodeMaxPackument))
	if err != nil {
		return nil, nil, err
	}
	var doc struct {
		Name     string                     `json:"name"`
		Versions map[string]json.RawMessage `json:"versions"`
		DistTags map[string]string          `json:"dist-tags"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, nil, fmt.Errorf("failed to parse registry metadata: %w", err)
	}
	if len(doc.Versions) == 0 {
		return nil, nil, fmt.Errorf("registry metadata carries no version list")
	}
	return doc.Versions, doc.DistTags, nil
}

// filterOpencodeVersions 把镜像源上的版本号过滤成可用列表（隐藏 opencodeMinVersion 之前的，降序）。
// 列表里的**最高版本**就是「最新版本」与红点的判定基准（见 refreshOpencodeStatus）。
func filterOpencodeVersions(versions map[string]json.RawMessage, tags map[string]string) []OpencodeVersionEntry {
	byVersion := make(map[string][]string)
	for tag, ver := range tags {
		byVersion[ver] = append(byVersion[ver], tag)
	}
	out := make([]OpencodeVersionEntry, 0, len(versions))
	for v := range versions {
		if !validVersionArg(v) {
			continue
		}
		if compareVersion(v, opencodeMinVersion) < 0 {
			continue
		}
		entry := OpencodeVersionEntry{Version: v}
		if ts := byVersion[v]; len(ts) > 0 {
			sort.Strings(ts)
			entry.Tags = ts
		}
		out = append(out, entry)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return compareVersion(out[i].Version, out[j].Version) > 0
	})
	return out
}

// newestOf 取已过滤版本列表里**版本号最高**的一版（空列表返回空串）。
// 逐项比较，不依赖调用方是否排过序。
func newestOf(list []OpencodeVersionEntry) string {
	best := ""
	for _, e := range list {
		if best == "" || compareVersion(e.Version, best) > 0 {
			best = e.Version
		}
	}
	return best
}

// newestVersion 从 packument 的版本集合里挑出**版本号最高**的那一版（semver 语义，
// 由 compareVersion 决定），**不看 dist-tags**。
//
// 为什么不用 `latest` 标签：标签是发布者手动移动的元数据 —— 可能滞后（发了新版忘了挪标签）、
// 可能指向另一条线（稳定线 vs 预览线），镜像源同步时也可能只更新了版本集合而没更新标签。
// 「实际最新的一版」只看版本号本身。opencode 版本列表与插件市场安装都用它来定位「最新版本号」。
func newestVersion(versions map[string]json.RawMessage) string {
	best := ""
	for v := range versions {
		if !validVersionArg(v) {
			continue
		}
		if best == "" || compareVersion(v, best) > 0 {
			best = v
		}
	}
	return best
}

// refreshVersions 取一次版本列表：**缓存优先**。
//
// force=false（打开弹窗、常规状态刷新）在已有缓存时直接返回、**完全不联网**；只有缓存
// 还空着（控制台刚启动、第一次检测还没跑完）才去拉。这是刻意的：版本列表是「镜像源上
// 有什么」的快照，不该每打开一次弹窗就打一次镜像源。
//
// 列表来自**设置页当前选中的那一个源**（selectedNpmMirror）；它失败时不做自动换源，
// 只把错误写给界面 —— 用户可以在设置页换源后点重新获取。
//
// 刷新缓存的入口只有三个（都走 force=true）：
//   - 用户在版本弹窗里点「刷新」（`GET /api/opencode/versions?refresh=1`）；
//   - 后台自动检测（每小时）与手动「检查更新」（`/api/update/check`）——
//     它们本来就要联网判断有没有新版本，顺带把这份列表刷新掉；
//   - 设置页保存了一个**新的 npm 镜像源**（见 handleSaveSettings，异步重拉）。
//
// 拉取失败时**保留上一份缓存**（旧列表仍然可用），只把 verErr 写给界面。
func (m *ServerManager) refreshVersions(force bool) error {
	m.mu.Lock()
	cached := len(m.versions) > 0
	m.mu.Unlock()
	if !force && cached {
		return nil
	}

	mirror := selectedNpmMirror()
	versions, tags, err := fetchMirrorPackument(mirrorClient(), mirror.URL, opencodePackageName)
	if err != nil {
		logWarn("[opencode] version list from %s failed: %v", mirror.mirrorLogName(), err)
		m.mu.Lock()
		m.verErr = fmt.Sprintf("获取 opencode 版本列表失败（镜像源：%s）: %v", mirror.mirrorLogName(), err)
		m.checkedAt = time.Now()
		m.mu.Unlock()
		m.refreshOpencodeStatus()
		m.notify(true)
		return fmt.Errorf("%s: %w", mirror.mirrorLogName(), err)
	}
	list := filterOpencodeVersions(versions, tags)
	newest := newestOf(list)
	latestTag := tags["latest"]
	m.mu.Lock()
	m.versions, m.tags, m.newest, m.latestTag, m.checkedAt, m.verErr = list, tags, newest, latestTag, time.Now(), ""
	m.mu.Unlock()
	logInfo("[opencode] version list updated from %s: %d available versions, newest=%s (dist-tags.latest=%s)",
		mirror.mirrorLogName(), len(list), newest, latestTag)
	m.refreshOpencodeStatus()
	m.notify(true)
	return nil
}

// refreshOpencodeStatus 把「选中的版本 + 列表里最高的一版」写进 opencode 更新状态，
// 供概览页版本行显示与红点判定。
//
// 红点**只按版本号大小**判：列表里最高的一版比当前选中的高就亮，不区分 dist-tags
// （用户要求）。理由是标签只是发布者手动移动的元数据 —— 用它当基准会出现
// 「明明有更高版本却不提示」（标签滞后）或「换了条线就不提示」（标签指向另一条线）；
// 而标签仍然照常展示在版本列表里（latest / alpha / next…），只是不参与判定。
func (m *ServerManager) refreshOpencodeStatus() {
	if m.upd == nil {
		return
	}
	m.mu.Lock()
	newest, verErr := m.newest, m.verErr
	m.mu.Unlock()
	selected := m.selectedVersion()
	m.upd.updateStatus(updateKindOpencode, func(st *UpdateStatus) {
		st.Kind = updateKindOpencode
		st.LocalVersion = selected
		st.CheckedAt = time.Now()
		st.LatestVersion = newest
		st.HasUpdate = selected != "" && newest != "" && compareVersion(newest, selected) > 0
		st.Error = verErr
		st.ErrorRef = nil
		st.ReleaseNotes = ""
	})
}

// --- 安装 ---

// installInProgress 报告某个安装状态是否**真的在进行中**。
//
// 必须只看这三个「进行中」阶段，不能用 `Phase != ""`：done / error / cancelled 都是
// 已经结束的终态，它们留在状态里只是为了给前端显示结果（成功提示、"已取消"），不该
// 再把后续安装挡在门外 —— 早期版本正是这么写的，表现为「装好一个版本之后再也装不了
// 别的版本，一直提示『已有 opencode 版本正在安装』」。
func installInProgress(st *OpencodeInstallState) bool {
	if st == nil {
		return false
	}
	switch st.Phase {
	case "downloading", "installing", "verifying":
		return true
	}
	return false
}

// Install 启动一次异步安装（下载并安装某个 opencode 版本）。
//
// 立即返回；进度经 ServerVersions.Install 推送（SSE）。同一时刻只允许一个安装/删除/
// 切换操作，重复触发返回错误由前端提示。上一轮的终态（done/error/cancelled）会被本次
// 新状态直接覆盖，不需要调用方先清理。
func (m *ServerManager) Install(version string) error {
	if !validVersionArg(version) {
		return uiErr("err_version_invalid", "非法的版本号: %s", "version", version)
	}
	// 低于 opencodeMinVersion 的版本在列表里根本不展示；直接调 API 也必须拒绝 ——
	// 更早的 opencode 前端不做文档相对路径，在控制台的子路径挂载下必然 404（见 opencodeMinVersion），
	// 装出来只会是一个「装上了但打不开」的版本。
	if compareVersion(version, opencodeMinVersion) < 0 {
		return uiErr("err_version_below_min", "opencode %s 低于控制台支持的最低版本 %s", "version", version, "min", opencodeMinVersion)
	}
	m.mu.Lock()
	if installInProgress(m.install) {
		busy := m.install.Version
		m.mu.Unlock()
		return busyf("err_version_install_running", "已有 opencode 版本正在安装（%s），请等它结束或先取消", "version", busy)
	}
	m.mu.Unlock()

	if opencodeVersionInstalled(m.versionDir(version)) {
		return uiErr("err_version_installed", "opencode %s 已安装，无需重复下载", "version", version)
	}
	if !m.applying.TryLock() {
		return busyf("err_version_op_busy", "正在执行其它 opencode 版本操作，请稍后再试")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.mu.Lock()
	m.cancelInstall = cancel
	m.installDone = done
	m.installSeq++
	m.install = &OpencodeInstallState{
		Version: version,
		Phase:   "downloading",
		Mirror:  selectedNpmMirror().Slug,
		Seq:     m.installSeq,
	}
	m.mu.Unlock()
	m.refreshOpencodeStatus()
	m.notify(true)

	go func() {
		defer close(done)
		defer m.applying.Unlock()
		err := m.doInstall(ctx, version)
		m.mu.Lock()
		st := m.install
		m.cancelInstall = nil
		m.mu.Unlock()
		// 终态的**唯一写入者**就是这里（CancelInstall 只发取消信号、不写状态）：
		// 否则「取消」紧跟在一次安装收尾之后时，会把随后新起的那次安装的界面状态
		// 改写成「已取消」。done 由 doInstall 自己置位（带「已安装」的收尾）。
		//
		// 用户取消**不置 error** —— 那是中性结果，只置 Cancelled，置上 error 只会让
		// 前端闪一下红色报错。
		switch {
		case st == nil:
		case st.Phase == "done":
		case err == nil:
		case errors.Is(err, errUpdateCancelled) || ctx.Err() != nil:
			m.updateInstall(func(s *OpencodeInstallState) {
				s.Phase = ""
				setErrFields(&s.Error, &s.ErrorRef, nil)
				s.Cancelled = true
				setMsgFields(&s.Message, &s.MessageRef, "", "")
			})
		default:
			m.updateInstall(func(s *OpencodeInstallState) {
				s.Phase = "error"
				setErrFields(&s.Error, &s.ErrorRef, err)
			})
		}
		// 本地已安装版本集合变了（新装成功 / 失败清理），状态跟着刷。
		m.refreshOpencodeStatus()
		m.notify(true)
	}()
	return nil
}

// updateInstall 就地修改安装状态并推送。
func (m *ServerManager) updateInstall(f func(*OpencodeInstallState)) {
	m.mu.Lock()
	if m.install != nil {
		f(m.install)
	}
	m.mu.Unlock()
	m.notify(false)
}

// CancelInstall 取消正在进行的那次安装：终止 npm（整个进程组）、删除安装目录与
// npm 下载缓存，然后把状态复位。
//
// 「取消必须清除下载缓存」是刻意的：半成品目录留着会让下次「重新下载」命中残缺的
// node_modules，而 npm 缓存里那部分字节也不再可信。
//
// 这里**只发取消信号并等它收尾，自己不写状态** —— 终态由安装 goroutine 统一落定
// （见 Install）。早期实现在这里无条件写 Cancelled=true，如果这次取消正好紧跟在一轮
// 安装收尾之后（cancelInstall 还没被置空、而新一次安装已经拿到 applying），就会把
// 新一轮安装的界面状态改写成「已取消」。
func (m *ServerManager) CancelInstall() bool {
	m.mu.Lock()
	cancel := m.cancelInstall
	done := m.installDone
	ver := ""
	if m.install != nil {
		ver = m.install.Version
	}
	m.mu.Unlock()
	if cancel == nil {
		return false
	}
	logInfo("[opencode] install cancelled by user (version %s)", ver)
	cancel()
	if done != nil {
		// 等到安装 goroutine 真正收尾（它关 done 之前已经写好了终态并解锁 applying）。
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			// 收尾超时：不阻塞请求线程，清理交给安装 goroutine（它一定会执行 defer）。
			// 此时状态仍是「进行中」—— 前端会继续轮询，直到那次安装自己落定。
			logWarn("[opencode] install cancel cleanup is still running")
		}
	}
	return true
}

// clearInstallState 清掉一次已完成安装的状态（前端刷新后不再显示上一轮的进度）。
func (m *ServerManager) clearInstallState() {
	m.mu.Lock()
	m.install = nil
	m.mu.Unlock()
	m.notify(true)
}

// doInstall 是一次安装的实际执行体：用设置页选中的镜像源安装，成功后打补丁并校验。
func (m *ServerManager) doInstall(ctx context.Context, version string) error {
	dir := m.versionDir(version)
	// 磁盘预检：opencode 单版本约 270MB，npm 缓存还要一份，加上解压峰值，
	// 少于 2GB 就直接报「空间不足」—— 这比让 npm 在 80% 处 ENOSPC 更容易理解。
	// 预检失败（例如路径还不存在）不拦安装：让后面的真实错误说话。
	if parent := filepath.Dir(dir); parent != "" {
		if free, ferr := freeDiskBytes(parent); ferr == nil && free < 2<<30 {
			return uiErr("err_install_no_space",
				"磁盘空间不足：安装 opencode 至少需要 2 GB，当前可用 %.1f GB（数据目录：%s）",
				"free", fmt.Sprintf("%.1f", float64(free)/(1<<30)), "path", parent)
		}
	}
	// 半成品残留（上次失败/异常退出留下）先清掉：npm 遇到残缺 node_modules 可能直接
	// 复用坏树，装出来的东西不可信。同时重建 npm install 需要的骨架。
	pkgJSON := fmt.Sprintf("{\n  \"name\": \"opencode-server\",\n  \"version\": \"1.0.0\",\n  \"private\": true\n}\n")
	if err := m.resetVersionDir(dir, pkgJSON); err != nil {
		return err
	}

	mirror := selectedNpmMirror()
	m.updateInstall(func(s *OpencodeInstallState) {
		// 界面文案只给 slug（前端翻成当前语言的名称）；日志一律用下面的
		// mirrorLogName()（英文标识）。
		s.Mirror = mirror.Slug
		s.Phase = "downloading"
		setMsgFields(&s.Message, &s.MessageRef, "msg_install_from_mirror",
			"正在从 %s 下载 %s@%s", "mirror", mirror.Slug, "pkg", opencodePackageName, "version", version)
	})
	logInfo("[opencode] installing %s from %s", version, mirror.mirrorLogName())

	err := npmInstallFn(m, ctx, dir, version, mirror)
	if ctx.Err() != nil {
		// 用户取消：清干净（目录 + 下载缓存）后退出，错误文本由前端按「已取消」呈现。
		m.cleanCancelledInstall(dir, version)
		return errUpdateCancelled
	}
	if err == nil {
		// 把平台二进制落到 launcher 的 bin 目录（等价于上游 postinstall，见 linkPlatformBinary）。
		if lerr := m.linkPlatformBinary(dir); lerr != nil {
			os.RemoveAll(dir)
			logWarn("[opencode] %s install from %s: link platform binary failed: %v", version, mirror.mirrorLogName(), lerr)
			return uiErr("err_install_no_binary",
				"opencode %s 安装包已下载但无法落地二进制（%s）。安装日志：%s",
				"version", version, "detail", lerr.Error(), "log", m.installLogPath(version))
		}
		if verr := m.verifyInstall(ctx, version); verr != nil {
			// 校验失败说明这份安装产物不可用，不能留下半个版本目录 —— 删干净后把真实
			// 原因报出去（不再换源：用户选中的就是这一个源）。
			os.RemoveAll(dir)
			logWarn("[opencode] %s install from %s verified failed: %v", version, mirror.mirrorLogName(), verr)
			return uiErr("err_install_mirror_failed",
				"从 %s 安装 opencode %s 失败（请检查网络，或在设置页切换 npm 镜像源后重试）: %s。安装日志：%s",
				"mirror", mirror.Slug, "version", version, "detail", verr.Error(), "log", m.installLogPath(version))
		}
		m.updateInstall(func(s *OpencodeInstallState) {
			s.Phase = "done"
			setErrFields(&s.Error, &s.ErrorRef, nil)
			s.Cancelled = false
			setMsgFields(&s.Message, &s.MessageRef, "msg_install_done", "opencode %s 安装完成", "version", version)
		})
		logInfo("[opencode] %s installed to %s (%s)", version, dir, mirror.mirrorLogName())
		m.refreshOpencodeStatus()
		return nil
	}
	logWarn("[opencode] install %s from %s failed: %v", version, mirror.mirrorLogName(), err)
	// 失败后清理半成品：npm 会在残缺树上续装，下次重装会装出不可信的树。
	os.RemoveAll(dir)
	return uiErr("err_install_mirror_failed",
		"从 %s 安装 opencode %s 失败（请检查网络，或在设置页切换 npm 镜像源/配置代理后重试）: %s。安装日志：%s",
		"mirror", mirror.Slug, "version", version, "detail", err.Error(), "log", m.installLogPath(version))
}

// resetVersionDir 把版本目录恢复成「npm install 可以往里装」的干净骨架：
// 删掉旧目录（上次失败/异常退出的残骸），重建目录与 npm install --prefix 需要的
// package.json（与 opencode 官方安装形态一致，也让「这个目录是哪一版」在磁盘上直接可读）。
//
// 安装开始前必须调用：`npm install --prefix <dir>` 的 dir 不存在时 exec 直接以
// chdir 失败，而且错误会被算到镜像源头上（掩盖真正的原因）。
func (m *ServerManager) resetVersionDir(dir, pkgJSON string) error {
	if err := os.RemoveAll(dir); err != nil {
		return uiErr("err_install_prepare_failed", "准备安装目录失败: %s", "detail", err.Error())
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return uiErr("err_install_prepare_failed", "准备安装目录失败: %s", "detail", err.Error())
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0644); err != nil {
		return uiErr("err_install_prepare_failed", "准备安装目录失败: %s", "detail", err.Error())
	}
	return nil
}

// cleanCancelledInstall 删除取消留下的安装目录与 npm 下载缓存。
func (m *ServerManager) cleanCancelledInstall(dir, version string) {
	if err := os.RemoveAll(dir); err != nil {
		logWarn("[opencode] failed to remove cancelled install dir %s: %v", dir, err)
	}
	if err := os.RemoveAll(m.npmCacheDir()); err != nil {
		logWarn("[opencode] failed to clear npm cache %s: %v", m.npmCacheDir(), err)
	}
	logInfo("[opencode] install of %s cancelled, install dir and npm cache removed", version)
}

// npmInstallFn 执行一次 `npm install --prefix <目录> @opencode/cli@<版本>`。
// 变量形式便于单测注入：真实安装要拉约 500MB 依赖，测试里绝不执行。
var npmInstallFn = func(m *ServerManager, ctx context.Context, dir, version string, mirror npmMirror) error {
	return m.runNpmInstall(ctx, dir, version, mirror)
}

// runNpmInstall 执行一次 `npm install --prefix <目录> @opencode/cli@<版本>`，
// 并把它输出的进度接到安装状态上。
func (m *ServerManager) runNpmInstall(ctx context.Context, dir, version string, mirror npmMirror) error {
	platformPkg, err := opencodePlatformPkg()
	if err != nil {
		return uiErr("err_install_platform_unsupported", "当前设备不支持 opencode: %s", "detail", err.Error())
	}
	// 安装日志落盘：npm 的失败原因常常只在它自己的输出里（ECONNRESET / ETIMEDOUT /
	// ENOSPC…），界面一次只显示尾行；留一份完整日志，用户在真机上可以直接回传。
	logPath := m.installLogPath(version)
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	logFile, logErr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if logErr != nil {
		logWarn("[opencode] open install log %s failed: %v", logPath, logErr)
		logFile = nil
	}
	if logFile != nil {
		defer logFile.Close()
	}
	args := []string{
		"install",
		"--prefix", dir,
		opencodePackageName + "@" + version,
		platformPkg + "@" + version,
		"--registry=" + mirror.URL,
		// 只装当前平台的二进制包：launcher 的 optionalDependencies 把全部平台变体
		// （x64/arm64 × musl/baseline）都列了出来，默认安装会把四份 263MB 的二进制
		// 全下下来（实测 ~1.1GB）。飞牛设备上既慢又容易撞磁盘上限，这里显式指定
		// 当前平台包并关掉 optional，只留一份。
		"--omit=optional",
		// 不跑 launcher 的 postinstall：它内部会再 spawn 一次 npm 去装全部平台包、
		// 再拷贝二进制；多一层子进程就多一层失败面（代理/超时/权限都不再受控）。
		// 控制台自己把二进制落到 launcher 的 bin 目录（见 linkPlatformBinary）。
		"--ignore-scripts",
		"--no-save",
		// 「单次请求 60 秒没响应就判这次安装失败」：opencode 的二进制包有 263MB，
		// 经代理/镜像下载时 socket 空闲超过 5 秒很常见 —— 5 秒阈值是给 opencode
		// 那种纯 JS 依赖树调的，用在这里会把正常的慢速下载判死。
		"--fetch-timeout=60000",
		"--fetch-retries=2",
		"--no-audit",
		"--no-fund",
		"--no-update-notifier",
		// http 级日志：每取一个包一行，用来数「已获取 N 个包」并显示尾行。
		"--loglevel=http",
	}
	cmd := exec.CommandContext(ctx, m.npmBin(), args...)
	cmd.Dir = dir
	cmd.Env = m.installEnv()
	// 独立进程组：取消时要连同 npm 派生出的构建脚本子进程一起终止。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// npm 的进度在 stderr，普通输出在 stdout，两路都接。
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); m.consumeNpmOutput(stderr, logFile) }()
	go func() { defer wg.Done(); m.consumeNpmOutput(stdout, logFile) }()

	// 取消时先把整个进程组 SIGTERM，宽限期内没退出再 SIGKILL —— CommandContext
	// 只杀直接子进程，构建脚本子进程会继续跑并占着版本目录。
	killed := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			m.killProcessGroup(cmd, opencodeInstallCancelGrace)
		case <-killed:
		}
	}()
	err = cmd.Wait()
	close(killed)
	wg.Wait()
	return err
}

// installLogPath 返回一次安装的 npm 日志路径（数据目录/logs/npm-install-<版本>.log）。
func (m *ServerManager) installLogPath(version string) string {
	dir := ""
	if m.renv != nil && m.renv.DataDir != "" {
		dir = m.renv.DataDir
	} else {
		dir = dataDirFromEnv()
	}
	return filepath.Join(dir, "logs", "npm-install-"+version+".log")
}

// opencodePlatformPkg 返回当前设备对应的 opencode 二进制包名。
//
// opencode 的 launcher（@opencode/cli）把各平台二进制拆成独立包，并在
// optionalDependencies 里全部列出。控制台只装「这一台设备真正要跑的那一份」：
//
//	linux-x64 / linux-x64-baseline          （CPU 不支持 avx2 时用 baseline）
//	linux-x64-musl / linux-x64-baseline-musl（musl 发行版）
//	linux-arm64 / linux-arm64-musl
//
// 选错的表现是装完 `--version` 直接非法指令或起不来，因此探测规则与上游
// postinstall.mjs 保持一致（avx2 看 /proc/cpuinfo，musl 看 alpine-release / ldd）。
func opencodePlatformPkg() (string, error) {
	if runtime.GOOS != "linux" {
		return "", fmt.Errorf("unsupported platform %s/%s (this console targets fnOS/linux)", runtime.GOOS, runtime.GOARCH)
	}
	arch := ""
	switch runtime.GOARCH {
	case "amd64":
		arch = "x64"
	case "arm64":
		arch = "arm64"
	default:
		return "", fmt.Errorf("unsupported architecture %s", runtime.GOARCH)
	}
	name := "@opencode/cli-linux-" + arch
	if arch == "x64" && !hasAVX2() {
		name += "-baseline"
	}
	if isMuslLibc() {
		name += "-musl"
	}
	return name, nil
}

// hasAVX2 报告当前 CPU 是否支持 avx2（x64 上决定 baseline 与否）。
func hasAVX2() bool {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return false
	}
	return regexp.MustCompile(`(?m)\bavx2\b`).Match(b)
}

// isMuslLibc 报告当前系统是否使用 musl（alpine 等），决定是否选 -musl 包。
func isMuslLibc() bool {
	if _, err := os.Stat("/etc/alpine-release"); err == nil {
		return true
	}
	out, err := exec.Command("ldd", "--version").CombinedOutput()
	if err != nil && len(out) == 0 {
		return false
	}
	return strings.Contains(strings.ToLower(string(out)), "musl")
}

// linkPlatformBinary 把平台包里的真实二进制落到 launcher 的 bin 目录。
//
// 上游的 postinstall.mjs 就是做这件事（外加自己再 spawn 一次 npm 装全部平台包）。
// 控制台用 --ignore-scripts 跳过它，在这里用已装好的那一份直接拷贝，避免第二次
// 联网与第二次 npm 解析 —— 少一层子进程，失败点也就少一层。
func (m *ServerManager) linkPlatformBinary(dir string) error {
	pkg, err := opencodePlatformPkg()
	if err != nil {
		return err
	}
	src := filepath.Join(dir, "node_modules", filepath.FromSlash(pkg), "bin", "opencode")
	dst := filepath.Join(dir, "node_modules", "@opencode", "cli", "bin", "opencode.exe")
	in, err := os.Open(src)
	if err != nil {
		return uiErr("err_install_no_binary", "平台二进制缺失（%s）: %s", "path", src, "detail", err.Error())
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	// 优先硬链接：launcher 的 bin 目录与平台包在同一个 node_modules 下，必然是同一
	// 文件系统，硬链接不额外占用空间（否则 263MB 的二进制会被拷成两份）。
	// 上游 postinstall 也是先 link 再 copy；这里保持同样的降级顺序。
	_ = os.Remove(dst)
	if err := os.Link(src, dst); err == nil {
		return os.Chmod(dst, 0o755)
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, 0o755)
}

// freeDiskBytes 返回 path 所在文件系统的可用字节数。
func freeDiskBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// killProcessGroup 终止 npm 及其派生子进程（先 TERM 后 KILL）。
func (m *ServerManager) killProcessGroup(cmd *exec.Cmd, grace time.Duration) {
	if cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// npmFetchRe 匹配 npm --loglevel=http 的包获取行，例如：
//
//	npm http fetch GET 200 https://registry.npmmirror.com/js-yaml 39ms (cache miss)
var npmFetchRe = regexp.MustCompile(`\bhttp fetch\b`)

// npmBuildRe 匹配「依赖树处理」阶段的行（解压、执行依赖构建脚本）。
var npmBuildRe = regexp.MustCompile(`\b(reify|postinstall|preinstall|install script|node-gyp|prebuild|added \d+ package)\b`)

// consumeNpmOutput 逐行消费 npm 输出，把进度写进安装状态。
//
// 进度语义（刻意不编造百分比）：npm 不会预先给出依赖总量，因此这里只累计
// 「已获取的包数」（单调递增），并在出现构建/收尾行时把阶段切到 installing。
func (m *ServerManager) consumeNpmOutput(r io.Reader, logFile *os.File) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if logFile != nil {
			_, _ = logFile.WriteString(line + "\n")
		}
		if len(line) > opencodeInstallLogTail {
			line = line[:opencodeInstallLogTail] + "…"
		}
		switch {
		case npmFetchRe.MatchString(line):
			m.updateInstall(func(s *OpencodeInstallState) {
				s.Phase = "downloading"
				s.Fetched++
				setMsgFields(&s.Message, &s.MessageRef, "", line)
			})
		case npmBuildRe.MatchString(line):
			m.updateInstall(func(s *OpencodeInstallState) {
				s.Phase = "installing"
				setMsgFields(&s.Message, &s.MessageRef, "", line)
			})
		default:
			// 其它行（npm notice / warn / error）只更新尾行，不改阶段：npm 的
			// 告警没有可靠的阶段含义，用它们推断阶段只会误导。
			m.updateInstall(func(s *OpencodeInstallState) { setMsgFields(&s.Message, &s.MessageRef, "", line) })
		}
	}
}

// npmBin 返回要使用的 npm 可执行文件。
//
// 直接使用 PATH 中的 npm：控制台只使用平台通过环境变量（PATH）提供的 node24，
// 而 npm 装原生依赖（node-pty / sharp / sherpa-onnx 的 prebuilds）时要按该 node 的
// ABI 解析，两者必须来自同一套安装。
func (m *ServerManager) npmBin() string {
	return "npm"
}

// installEnv 构造 npm install 的环境变量。
func (m *ServerManager) installEnv() []string {
	env := os.Environ()
	path := os.Getenv("PATH")
	if m.renv != nil && m.renv.Path != "" {
		path = m.renv.Path
	}
	env = setEnv(env, "PATH", path)
	env = setEnv(env, "npm_config_cache", m.npmCacheDir())
	env = setEnv(env, "npm_config_audit", "false")
	env = setEnv(env, "npm_config_fund", "false")
	env = setEnv(env, "npm_config_update_notifier", "false")
	// 设置页「代理opencode」开关同样作用于 npm 下载。
	//
	// 用户在飞牛上配这个代理，通常就是因为直连镜像源出不去；只把代理交给 opencode
	// 进程、下载链路却直连，会表现为「服务能起来、版本永远下不下来」。npm 认
	// npm_config_proxy / npm_config_https_proxy，同时也读 http(s)_proxy，这里一并给。
	if cfg := GetConfig(); cfg.ProxyEnabled {
		if addr := strings.TrimSpace(cfg.ProxyAddr); addr != "" {
			// 容忍「127.0.0.1:7890」这种省略 scheme 的写法：npm 只认带 scheme 的 URL，
			// 少了 http:// 会被当成无效代理而静默直连。
			if !strings.Contains(addr, "://") {
				addr = "http://" + addr
			}
			for _, k := range []string{"http_proxy", "https_proxy", "all_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
				env = setEnv(env, k, addr)
			}
			env = setEnv(env, "npm_config_proxy", addr)
			env = setEnv(env, "npm_config_https_proxy", addr)
			// 本机回环（控制台 ↔ opencode）绝不能绕代理。
			env = setEnv(env, "no_proxy", "localhost,127.0.0.1,::1")
			env = setEnv(env, "NO_PROXY", "localhost,127.0.0.1,::1")
		}
	}
	// HOME 保持平台给的（opencode 的主目录）：npm 只把它当缓存以外的用户级配置查找路径，
	// 真正的缓存已被上面改到应用数据目录。
	return env
}

// verifyInstall 校验刚装好的版本确实能跑，并补上 fnOS 需要的补丁。
func (m *ServerManager) verifyInstall(ctx context.Context, version string) error {
	bin := versionOpencodeBinFor(m.renv, version)
	if fi, err := os.Stat(bin); err != nil || !fi.Mode().IsRegular() {
		return uiErr("err_verify_no_binary", "no runnable opencode binary in the version dir (%s)", "path", bin)
	}
	m.updateInstall(func(s *OpencodeInstallState) {
		s.Phase = "verifying"
		setMsgFields(&s.Message, &s.MessageRef, "msg_verifying", "正在校验安装并应用兼容补丁")
	})
	// 1. 附件 fsync 补丁（不打的话 fnOS 上上传文件/图片会整体失败，见文件头第 3 条）。
	//
	// 这个补丁是针对 **JS 产物**（attachment-local 的 lib/index.js）的。opencode 2.x
	// 发的是编译后的单二进制，包内没有 lib 目录 —— 此时补丁无从下手，也无需下手
	// （那段 fsync 上溯逻辑不在 JS 里），静默跳过，别每次安装都留一条无意义的 WARN。
	if _, statErr := os.Stat(filepath.Join(m.versionDir(version), "node_modules", "@opencode", "cli", "lib")); statErr == nil {
		if err := m.patchAttachmentFsync(m.versionDir(version)); err != nil {
			// 补丁失败不判定安装失败：几百 MB 已经下好了，因为一个可选补丁把它删掉更糟；
			// 但必须留下明确的 WARN，否则「上传文件失败」会变成一个没有线索的怪现象。
			logWarn("[opencode] attachment fsync patch not applied for %s: %v", version, err)
		}
	}
	// 2. 确认可执行文件真的能跑（node 缺失、prebuilds 架构不符等问题都在这一步暴露）。
	vctx, cancel := context.WithTimeout(ctx, opencodeVersionVerifyTimeout)
	defer cancel()
	out, err := exec.CommandContext(vctx, bin, "--version").Output()
	if err != nil {
		return uiErr("err_verify_exec_failed", "opencode --version failed: %s", "detail", err.Error())
	}
	// opencode --version 输出形如 "opencode v2.3.2"（带前缀），从输出里提取
	// 语义化版本号再比对，不做严格全等。
	got := versionInOutput(strings.TrimSpace(string(out)))
	if got != version {
		return uiErr("err_verify_version_mismatch", "installed version is %q, want %s", "got", got, "want", version)
	}
	return nil
}

// versionInOutput 从命令输出中提取语义化版本号（opencode v2.3.2 → 2.3.2）；
// 提取不到时原样返回（保持 OpenCode 原有的严格比对行为）。
func versionInOutput(s string) string {
	for i := 0; i+1 < len(s); i++ {
		if (s[i] == 'v' || s[i] == 'V') && s[i+1] >= '0' && s[i+1] <= '9' {
			j := i + 1
			for j < len(s) && (s[j] == '.' || (s[j] >= '0' && s[j] <= '9') || (s[j] >= 'a' && s[j] <= 'z') || s[j] == '-') {
				j++
			}
			cand := s[i+1 : j]
			if strings.Contains(cand, ".") {
				return cand
			}
		}
	}
	return s
}

// --- 附件 fsync 补丁（从 CI 的 server-build.yaml 移植） ---

// fsyncPatchMarker 是补丁标记：已打过就跳过，便于幂等。
const fsyncPatchMarker = "opencode:fnos-ancestor-fsync"

// fsyncAnchorRe 与 CI 补丁用的锚点一致：attachment-local 在「逐级上溯目录 fsync」时
// 的那段 `let level = target; while (level !== stop) { const parent = dirname(level);
// await syncDirectory(parent); }`。
var fsyncAnchorRe = regexp.MustCompile(
	`([ \t]+let level = target;\r?\n[ \t]+while \(level !== stop\) \{\r?\n[ \t]+const parent = dirname\(level\);\r?\n)([ \t]+)(await syncDirectory\(parent\);)(\r?\n)`)

// patchAttachmentFsync 给刚装好的 opencode 打「祖先目录 fsync」补丁。
//
// 背景：@opencode/cli-attachment-local 落盘附件时做崩溃可耐久发布，会对每一级祖先
// 目录 open(O_RDONLY) + fsync，并一路上溯到文件系统根 "/"。fnOS 把 /vol1 与
// /vol1/@appshare 设为 mode 000（仅由 trim_acl 授予穿越 x，不给读 r），应用以自身 uid
// 无法读取这些祖先目录，首次上传即抛 EACCES，WEB 端上传文件与图片整体失败。
// 修法：上溯时遇到打不开的祖先即停止（不可读的祖先本就无法 fsync），授权目录内已创建
// 的条目仍保持原有同步语义。
//
// 这个补丁过去由 CI 打在预构建包里，现在 opencode 由控制台自己 npm install，所以必须在这里补。
// 锚点缺失时只返回错误（调用方记 WARN 不阻塞安装）：上游改写了这段逻辑而我们没跟上，
// 那种情况需要人工核对，但也不该因此判定整个安装失败。
func (m *ServerManager) patchAttachmentFsync(versionDir string) error {
	path, err := findAttachmentLocalIndex(versionDir)
	if err != nil {
		return err
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text := string(src)
	if strings.Contains(text, fsyncPatchMarker) {
		return nil // 幂等：已打过
	}
	loc := fsyncAnchorRe.FindStringSubmatchIndex(text)
	if loc == nil {
		if strings.Contains(text, "parse(home).root") {
			return fmt.Errorf("the durability anchor is missing while the walk-up-to-root logic still exists: %s (check the upstream change by hand)", path)
		}
		return fmt.Errorf("upstream seems to have dropped the walk-up-to-root logic, patch skipped: %s", path)
	}
	// loc 的分组：1 = 循环头（含缩进），2 = 循环体缩进，3 = await syncDirectory(parent);，
	// 4 = 换行。替换体是「循环头 + try/catch 包住的 fsync」，与 CI 的补丁逐字一致。
	indent := text[loc[4]:loc[5]]
	nl := text[loc[8]:loc[9]]
	out := text[:loc[0]] +
		text[loc[2]:loc[3]] +
		indent + "try {" + nl +
		indent + "\t" + "await syncDirectory(parent);" + nl +
		indent + "} catch (error) {" + nl +
		indent + "\t/* " + fsyncPatchMarker + " —— fnOS 把 /vol1 与 /vol1/@appshare 设为 mode 000，" + nl +
		indent + "\t   仅由 trim_acl 授予穿越；非 root 无法 open(O_RDONLY) 祖先目录，" + nl +
		indent + "\t   耐久性 fsync 因此抛 EACCES，使 WEB 端上传文件/图片整体失败。" + nl +
		indent + "\t   不可读的祖先本就无法同步，故停止上溯；授权目录内已创建的" + nl +
		indent + "\t   条目仍已同步。 */" + nl +
		indent + "\tif (error && (error.code === \"EACCES\" || error.code === \"EPERM\")) return;" + nl +
		indent + "\tthrow error;" + nl +
		indent + "}" + nl +
		text[loc[1]:]
	if !strings.Contains(out, fsyncPatchMarker) {
		return fmt.Errorf("patched file failed its marker check: %s", path)
	}
	if err := os.WriteFile(path, []byte(out), 0644); err != nil {
		return err
	}
	logInfo("[opencode] attachment fsync patch applied to %s", path)
	return nil
}

// findAttachmentLocalIndex 定位 opencode 安装目录里 attachment-local 的编译产物。
// npm 的提升规则不保证它在顶层，因此先看顶层，再递归兜底。
func findAttachmentLocalIndex(versionDir string) (string, error) {
	top := filepath.Join(versionDir, "node_modules", "@deepseek-ai",
		"opencode-attachment-local", "lib", "index.js")
	if fi, err := os.Stat(top); err == nil && fi.Mode().IsRegular() {
		return top, nil
	}
	var found string
	_ = filepath.Walk(filepath.Join(versionDir, "node_modules"), func(p string, info os.FileInfo, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if info.IsDir() {
			if info.Name() == ".bin" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Base(p) == "index.js" &&
			strings.HasSuffix(filepath.ToSlash(filepath.Dir(p)), "opencode-attachment-local/lib") {
			found = p
			return filepath.SkipAll
		}
		return nil
	})
	if found != "" {
		return found, nil
	}
	return "", fmt.Errorf("lib/index.js of @opencode/cli-attachment-local not found (did the opencode package layout change?)")
}

// --- 删除与切换 ---

// Delete 删除一个已安装的版本目录（同步执行，返回时目录已移除）。
func (m *ServerManager) Delete(version string) error {
	if !validVersionArg(version) {
		return uiErr("err_version_invalid", "非法的版本号: %s", "version", version)
	}
	if !m.applying.TryLock() {
		return busyf("err_version_op_busy", "正在执行其它 opencode 版本操作，请稍后再试")
	}
	defer m.applying.Unlock()

	if selected := m.selectedVersion(); selected != "" && selected == version {
		return uiErr("err_version_in_use", "opencode %s 是当前正在使用的版本，请先切换到其它版本再删除", "version", version)
	}
	dir := m.versionDir(version)
	if _, err := os.Stat(dir); err != nil {
		return uiErr("err_version_missing", "opencode %s 未安装", "version", version)
	}
	if err := os.RemoveAll(dir); err != nil {
		return uiErr("err_version_delete_failed", "删除 opencode %s 失败: %s", "version", version, "detail", err.Error())
	}
	// 删完把这一轮的安装状态清掉：否则前端会看到「上一轮 done」和「这个版本没了」并存。
	m.clearInstallState()
	logInfo("[opencode] version %s removed from %s", version, dir)
	m.refreshOpencodeStatus()
	m.notify(true)
	return nil
}

// Switch 切换到某个已安装的版本：写配置 → 停 opencode → 用新版本启动 opencode（异步换凭据）。
func (m *ServerManager) Switch(version string) error {
	if !validVersionArg(version) {
		return uiErr("err_version_invalid", "非法的版本号: %s", "version", version)
	}
	// 停止维护的老版本一律拒绝切换（包括从别的新版本「切回去」）：控制台只对
	// opencodeMinVersion 及更新的版本负责，切过去只会得到一个没人维护、也没法回退的状态。
	// 已装在盘上的老版本仍会出现在列表底部，但那里只给「删除」与「切到更新版本」。
	if compareVersion(version, opencodeMinVersion) < 0 {
		return uiErr("err_version_deprecated", "opencode %s 已停止维护（低于控制台支持的最低版本 %s），不能切换", "version", version, "min", opencodeMinVersion)
	}
	if !opencodeVersionInstalled(m.versionDir(version)) {
		return uiErr("err_version_not_installed", "opencode %s 尚未安装，请先下载", "version", version)
	}
	if m.selectedVersion() == version {
		return uiErr("err_version_current", "opencode %s 已经是当前版本", "version", version)
	}
	if !m.applying.TryLock() {
		return busyf("err_version_op_busy", "正在执行其它 opencode 版本操作，请稍后再试")
	}
	defer m.applying.Unlock()

	cfg := GetConfig()
	prev := strings.TrimSpace(cfg.OpencodeVersion)
	cfg.OpencodeVersion = version
	if err := SaveConfig(m.renv, &cfg, false); err != nil {
		return fmt.Errorf("保存 opencode 版本配置失败: %w", err)
	}
	// 终端里的 opencode 走稳定入口（${数据目录}/server/.bin/opencode）：切换后立刻改指向。
	// 已经开着的终端会话不会重算 PATH，只有链接变了它们才会用上新版本。
	if err := syncOpencodeShim(m.renv); err != nil {
		logWarn("[opencode] failed to update terminal opencode shim: %v", err)
	}
	logInfo("[opencode] switching version %s -> %s", prev, version)

	// 停旧、起新：停机与启动都走统一钩子（opencodeStopFn / startOpencodeCapturedFn），与
	// 「市场变更后重启 opencode」一致 —— 启动后必须经 captureOpencodeSession 换取本代会话凭据，
	// 否则反代永远停在等待页（见 AGENTS 的启动门禁一节）。
	if m.upd != nil {
		if err := opencodeStopFn(m.upd); err != nil {
			logWarn("[opencode] stop failed during version switch: %v", err)
		}
		opencodePortFreeFn(m.upd, 30*time.Second)
	}
	m.refreshOpencodeStatus()
	m.notify(true)
	if m.upd != nil {
		// 同步启动：接口返回时必须代表「新版本已经在跑」。
		//
		// 此前这里放在 goroutine 里，接口先回 200、状态里 running=false，首页就停在
		// 「启动」按钮上（要等下一次推送/刷新才恢复），启动失败也只剩一行日志。
		// Start 只做 exec.Start 与写 pid 文件后立即返回，不会长时间阻塞；真正耗时的
		// 换凭据 / 隧道探测本来就在它内部异步进行。
		if err := startOpencodeCapturedFn(m.upd); err != nil {
			logWarn("[opencode] start failed after version switch: %v", err)
			return uiErr("err_version_switch_start_failed",
				"已切换到 %s，但启动失败：%s", "version", version, "detail", err.Error())
		}
		m.refreshOpencodeStatus()
		m.notify(true)
		go func() {
			// 补一次 node-pty 校正：控制台启动时若处于「未安装」，主流程那次校正被跳过了
			// （opencode 压根没起来），这里一起补上；需要重建依赖时会再重启一次 opencode。
			m.upd.ensureNodePtyAfterBoot()
		}()
	}
	return nil
}
