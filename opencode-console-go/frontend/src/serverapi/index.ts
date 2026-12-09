// API client. The frontend is served over the unix admin socket under a baseurl
// prefix fronted by nginx. The backend injects a <base href> tag into index.html
// at runtime with the real baseurl, so we resolve API paths against
// document.baseURI (which reflects that baseurl) rather than the build-time
// relative BASE_URL — the prefix is NOT known at build time.
function runtimeBase(): string {
  if (typeof document !== 'undefined' && document.baseURI) {
    const p = new URL(document.baseURI).pathname
    return p.endsWith('/') ? p.slice(0, -1) : p
  }
  return import.meta.env.BASE_URL.replace(/\/$/, '') || ''
}

// sseUrl builds an absolute URL for a Server-Sent Events endpoint under the
// runtime base path (used by the overview visitor list and the log view).
export function sseUrl(path: string): string {
  return runtimeBase() + path
}

export type LogSource = 'runtime' | 'ops'

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(runtimeBase() + path, {
    headers: { 'Content-Type': 'application/json' },
    ...init
  })
  const data = await res.json().catch(() => null)
  if (!res.ok) {
    throw apiErrorFrom(data, res.status)
  }
  return data as T
}

export interface RuntimeInfo {
  configFile: string
  adminSock: string
  adminBaseURL: string
  appName: string
  fnosAvailable: boolean
  // 控制台入口下的 opencode 反代路径（/app/Opencode/opencode/）。App 的网关鉴权按入口注入，
  // 跨到另一个 opencode 网关入口会带不过去，所以「飞牛入口」用这一条。
  // 注意：这是控制台 entry 下的子路径，不是独立的 gatewayPrefix。
  consoleOpencodeURL?: string
  // 当前访问环境下的飞牛入口地址（控制台访问源 + opencode 挂载 baseurl），
  // 后端拿不到访问地址时为空，前端退回浏览器自身地址自行换算。
  fnosEntryURL?: string
  proxyPort: number
  // 当前 node 版本自身的堆上限（MB，由 v8.getHeapStatistics().heap_size_limit 折算）。
  // 即「自动设置」时 opencode 实际拿到的上限：开关打开时输入框展示它，而不是持久化的手动值。
  // 后端探测不到时为 0（此时前端显示空）。
  nodeHeapLimitMB?: number
  // 主目录（资源页）：主目录固定为本应用的 shares 目录，不可切换。
  defaultHomeSemantic: string // 主目录的相对/语义路径，如 /var/apps/Opencode/shares/Opencode
  defaultHomeDir: string // 主目录的实际系统路径（opencode 的 HOME）
  // 本机局域网 IPv4。通过域名/反代访问时 location.hostname 不是局域网地址，
  // 「局域网直连」必须用这个字段拼 IP:端口。
  lanIP?: string
}


// ===== 模型供应商（控制台自带功能）=====
//
// 后端把 opencode.json 的两种供应商形态（老 provider / 新 providers）抹平成同一份结构，
// 界面只认这一份。价格分两个口径：
//   pricing   —— 用户输入的基础价（可人民币）+ 倍率；
//   effective —— 折算成 USD / 每百万 token 后的生效价，就是写进 opencode.json 的 cost。
export type ProviderCurrency = 'USD' | 'CNY'

export interface ProviderPricing {
  currency: ProviderCurrency | string
  rate: number
  multiplier: number
  input: number
  cacheRead: number
  cacheWrite: number
  output: number
}

// 推理档位：档位名 + 该档位发给 API 的参数值（写入 variants[].id / settings.reasoningEffort）
export interface ProviderReasoningTier {
  level: string
  value: string
}

export interface ProviderModel {
  id: string
  name: string
  context: number
  maxOutput: number
  // opencode 认识的输入模态：'text' / 'image'
  inputs: string[]
  reasoning: boolean
  tiers: ProviderReasoningTier[]
  pricing: ProviderPricing
  effective: ProviderPricing
  // 运行中的 opencode 有这个模型、但配置文件里没写（`opencode auth login`、环境变量、
  // 内置供应商带来的）。只在界面展示；保存该供应商时按提交内容写进配置（等于吸收）。
  fromRuntime?: boolean
}

export interface ProviderEntry {
  id: string
  name: string
  // openai-chat / openai-responses / anthropic / gemini / custom（手写配置里的其它适配器）
  protocol: string
  package: string
  baseURL: string
  // 读接口给的是掩码；保存时留空或原样回传表示「保持原密钥」
  apiKey: string
  apiKeySet: boolean
  models: ProviderModel[]
  // 来自老版 `provider` 配置块（opencode 2.4 起不再读取，只用于展示/迁移）
  legacy?: boolean
  // 实际来源：config（配置文件 providers 块）/ legacy（老 provider 块）/
  // runtime-only（运行中的 opencode 有它、配置文件里没有：别处添加或内置）。
  // 保存时原样回传，后端据此拒绝把内置供应商影子写进配置。
  source?: 'config' | 'legacy' | 'runtime-only'
  // opencode 内置供应商（有自己的适配器与鉴权，不能在这里改成自定义供应商）
  builtin?: boolean
}

export interface ProvidersPayload {
  ok: boolean
  path: string
  format: 'provider' | 'providers'
  // 后端实际采用的包名风格：native（@opencode/ai/providers/*，2.2+）或 aisdk（2.0/2.1）
  style?: 'native' | 'aisdk'
  providers: ProviderEntry[]
  running: boolean
  restartRequired: boolean
}

export interface AppConfig {
  // 配置迁移版本：0/缺省 = 2.2.1 之前的旧配置。前端原样回传，不要自行改写。
  configVersion?: number
  opencodePort: number
  // 反向代理监听端口（外部端口访问），默认 3079，随配置持久化。
  // 与 opencodePort 不同：它由 opencode 自己监听，保存后即时重绑生效，无需重启 opencode。
  proxyPort: number
  // 「代理opencode」：只影响 opencode 进程自身的出网（下发 http_proxy/https_proxy 等），默认关闭。
  // 控制台自身的版本检测、opencode 版本安装与插件安装都不走这个代理。
  proxyEnabled: boolean
  proxyAddr: string
  // 设置页「npm 镜像源」：opencode 服务与两个受管插件安装/更新/版本检测时使用的 registry。
  // 取值 aliyun / tencent / huawei / npmjs，默认 aliyun（阿里云）；只用所选源。
  npmRegistry: string
  authEnabled: boolean
  password?: string
  authTTLHours: number
  // node 堆内存上限（MB）。未设置时由后端按当前 node 版本自身的堆上限补齐
  // （见 runtime.nodeHeapLimitMB），不再写死 2048。
  opencodeMemLimit: number
  opencodeMemAuto: boolean
  // 「自定义环境变量」开关（默认关闭）：打开后把 opencode-env.json 里的变量注入 opencode 进程。
  // 变量值加密落盘（见后端 opencode_env.go）；保存配置后仍需重启 opencode 才生效。
  opencodeEnvEnabled: boolean
  // opencode 的工作目录（进程 cwd，不是 HOME）：安装向导必填，之后在
  // 「设置 → 工作目录」用飞牛目录选择器修改。空 = 未配置，opencode 不会启动。
  // 改动需要重启 opencode 才生效（见 WorkspaceInfo）。
  workspace?: string
  // 允许局域网直连：true 时 opencode 以 --hostname 0.0.0.0 启动，其他设备可直连
  // opencode 端口（配对 / 第三方客户端的前提）。改动需要重启 opencode 才生效。
  lanDirect?: boolean
  // 公网隧道（OpenTunnel）：true 时 opencode 以 serve --service 启动并连 OpenTunnel，
  // 配对地址会变成 https://<route>.xxx.opentunnel.xyz。改动需要重启 opencode 才生效。
  remoteTunnel?: boolean
  // 隧道子域名（16 位十六进制），首次开启时生成并持久化，重启后地址不变。
  remoteRoute?: string
}

// PairResult 是 POST /api/pair 的响应：一次性配对码 + 二维码 + 配对链接。
export interface PairResult {
  code: string
  // 有效期（秒），官方是 300
  expiresIn: number
  // 客户端可用的 opencode 地址（已剔除回环地址）；为空表示当前配置下没法给别的设备用
  urls: string[]
  // 每个地址对应的配对链接（<url>/auth/connect/<code>）
  links: string[]
  // 二维码载荷（{"code": "...", "urls": [...]}，与官方 CLI 一致）
  payload: string
  // 二维码 PNG（data URL）；没有可用地址时为空
  qr: string
  lanDirect: boolean
  warning?: string
  // ---- 一键配对（POST /api/pair/quick）与地址自动升级（GET /api/pair/status）----
  // 公网隧道地址（已就绪时）；未开启远程访问或还在建立时为空。
  tunnelURL?: string
  // 隧道还在建立：前端应每 2 秒调 pairStatus，地址就绪后自动换二维码。
  tunnelPending?: boolean
  // 本次请求是否重启了 opencode（配置刚变更时才重启）。
  restarted?: boolean
  // 本次是否自动开启了公网访问。
  enabledRemote?: boolean
  // 一键配对从收到请求到返回的耗时（毫秒），用于界面提示。
  tookMs?: number
}

// WorkspaceInfo 是 GET/POST/DELETE /api/workspace 的响应快照。
export interface WorkspaceInfo {
  // 配置里设置的工作目录；空表示未设置（用应用安装目录）
  path: string
  // 实际生效的目录（包含配置值失效时的回退）
  effective: string
  // path 当前是否可用（存在、是目录）；false 时 opencode 启动会回退到 effective
  configured: boolean
  error?: string
  running: boolean
  // 配置已改但运行中的 opencode 仍是旧目录，需要重启才生效
  restartRequired: boolean
}

// 目录页的一张卡片。id 与路径无关：同一路径可以有多张卡（例如既是工作目录
// 又被备份目录用到），前端 v-for 的 key 与「移除这一张」都依赖它。
export interface DirectoryCard {
  // 卡片标识：同一路径可以有多张卡，前端 v-for 的 key 与「移除这一张」都靠它。
  id: string
  path: string
  // 仅前端使用：乐观插入、还在等 POST 落盘的卡片。服务端不会返回这个字段。
  pending?: boolean
}

export interface OpencodeStatus {
  running: boolean
  pid: number
  startedAt: string
  // 该 PID 进程已运行的秒数：后端按 /proc/<pid>/stat 的启动时刻算（装插件自重启换 PID
  // 后会归零），进程未运行或读不到时为 0。由 /api/opencode/stream 每秒推送。
  uptimeSeconds?: number
  opencodePort: number
  proxyPort: number
  // opencode 的绑定方式：false=仅 127.0.0.1（经控制台反代访问），true=0.0.0.0（局域网直连）。
  lanDirect?: boolean
  // 公网隧道开关与本次启动已建立的实际地址（首次开启要签发证书，可能几十秒后才出现）。
  remoteTunnel?: boolean
  tunnelURL?: string
  // 当前进程启动时是否带了 --service（远程访问在启动前就已打开）。
  // 配对页用它决定「重新生成」要不要重启 opencode：true 表示隧道已在进程里跑着，只需重新发码。
  remoteAtStart?: boolean
  // opencode 启动日志里的 server password（反代用它注入 Basic）；未捕获时为空。
  password?: string
  // 当前选中的 opencode 版本（配置值）；未安装时为空。
  version?: string
  locked: boolean
  cpuPercent?: number
  memoryMB?: number
}

export interface Visitor {
  id: string
  ip: string
  // 访问来源：port = 端口访问（带 opencode 会话 cookie，可在列表里注销）；
  // gateway = 飞牛网关访问（飞牛 OS 已完成登录认证，没有 cookie、不支持注销）。
  // 后端总是下发该字段；旧版后端不带时按 port 处理。
  source?: 'port' | 'gateway'
  // 端口直连（控制台自动注入 Basic 凭据，没有 opencode 会话，按 IP 记一条）
  direct?: boolean
  // 仅网关访问：飞牛 OS 用户名 / 是否管理员（X-Trim-Username、X-Trim-Isadmin）
  username?: string
  admin?: boolean
  lastAccess: string
  // 登录有效期至；网关访问没有登录有效期，后端下发零值时间。
  expiresAt: string
}


// 设置页 → 运行环境 → 自定义环境变量（值由后端加密落盘，接口收发明文）
export interface OpencodeEnvVar {
  name: string
  value: string
}

export interface OpencodeEnvPayload {
  ok: boolean
  path: string
  variables: OpencodeEnvVar[]
  // 控制台保留的变量名/前缀（后端是唯一权威，前端只用它们做即时校验）
  reserved: string[]
  reservedPrefixes: string[]
  max: number
}

// 终端页：用户自定义快捷指令（持久化到后端文件）
export interface QuickCmd {
  id: string
  name: string
  content: string
  auto: boolean
}

// 终端活动会话摘要（后端 /api/sessions 返回，前端启动时据此恢复会话）
export interface SessionInfo {
  id: string
  created: string
  size: number
  exited: boolean
}

export interface SettingsPayload {
  config: AppConfig
  locked: boolean
  runtime: RuntimeInfo
  status: OpencodeStatus
}

// 更新检测结果（目前只有 opencode 服务一份）
export interface UpdateStatus {
  kind: UpdateKind
  localVersion: string
  latestVersion: string
  hasUpdate: boolean
  checkedAt: string
  error?: string
  // 最新 release 的更新内容（正文，不含标题；可能为空串）
  releaseNotes?: string
  // 流程阶段：''(空闲) / installing(安装中) / removing(卸载中)
  phase?: string
  // 最近一次操作是否被用户主动取消
  cancelled?: boolean
  // 当前阶段的说明/实时尾行（如安装、恢复过程中命令输出的最后一行）。
  message?: string
  // error/message 的界面文案引用（code + 参数）：前端优先按它走 i18n，见 uiText()。
  errorRef?: UIRef
  messageRef?: UIRef
}

export type UpdateKind = 'opencode'


// --- opencode 服务多版本（见后端 server.go） ---

// 版本列表里的一行：镜像源上的一个版本（也可能是本地已装、镜像上已下架的那份）。
export interface OpencodeVersionEntry {
  version: string
  // 命中的 npm dist-tag（latest / alpha / next …）
  tags?: string[]
  installed?: boolean
  active?: boolean
  // 低于控制台锚定最低版本的已装旧版（停止维护）：列表里排在最后，只给
  // 「删除」与「切到更新版本」，不允许切回这一版。
  deprecated?: boolean
}

// 一次 opencode 版本下载/安装的进行中状态（同一时刻只有一个）。
export interface OpencodeInstallState {
  version: string
  // 当前镜像源的 **slug**（aliyun / tencent / huawei / npmjs）：界面文案由 tr() 按语言翻译。
  mirror?: string
  // ''(空闲) / downloading(下载中) / installing(处理依赖包) / verifying(校验) / done / error
  phase?: string
  // 已完成的包获取次数（依赖总量 npm 不预先给出，因此不显示百分比）
  fetched?: number
  message?: string
  error?: string
  cancelled?: boolean
  // 第几次安装（后端每次 Install 自增）：前端「结果只提示一次」的去重键，
  // 只按 version+phase 去重会把「同一版本装成功两次」的第二次吞掉。
  seq?: number
  // error/message 的界面文案引用（code + 参数），见 uiText()。
  errorRef?: UIRef
  messageRef?: UIRef
}

// opencode 版本快照（列表 + 选中 + 安装进度）
export interface ServerVersions {
  // 空串 = 未安装（控制台版本行显示「未安装」）
  selected: string
  installed: string[]
  // 已安装版本目录总占用（字节）；后端统计失败时为 0。
  installedSizeBytes?: number
  // 控制台检测到的 Node 运行时版本（如 v24.3.0）。
  nodeVersion?: string
  versions: OpencodeVersionEntry[]
  latest?: string
  tags?: Record<string, string>
  checkedAt: string
  error?: string
  install?: OpencodeInstallState
}

// 某个版本的更新日志（上游 anomalyco/opencode 的 GitHub Release 正文）。
//
// note 是**原始 Markdown**（上游正文就是 Markdown：`### Highlights`、`- **粗体**: 说明`），
// 由 MarkdownText.vue 渲染。上游已不再有中英双语分栏，所以只有一个字段。
export interface ReleaseNotesPayload {
  ok: boolean
  version: string
  // false 表示**这次没取到**（断网 / 限流），此时 note 必为空 —— 界面说「暂时取不到，可重试」，
  // 而不是「该版本没有更新日志」（那是 available=true + 空正文）。
  available: boolean
  // 该版本 release 正文的原始 Markdown（空串 = 该版本没有更新日志）。
  note: string
}

// 更新检测 SSE 推送与 REST 接口的载荷（server 是 opencode 版本快照，见 server.go）
export interface UpdatePayload {
  opencode: UpdateStatus
  server?: ServerVersions
}

// /api/update/status 与 /api/update/check 的响应：多个 ok 字段 + 三份状态。
export interface UpdateStatusPayload {
  ok: boolean
  opencode: UpdateStatus
  server: ServerVersions
}

// opencode 数据备份条目（~/.opencode 备份）
export interface OpencodeDataBackup {
  name: string
  size: number
  modified: string
  path: string
}

// opencode 数据恢复状态
export interface OpencodeRestoreStatus {
  running: boolean
  done: boolean
  ok: boolean
  error?: string
  // error 的界面文案引用（code + 参数），见 uiText()。
  errorRef?: UIRef
}

// opencode 数据备份状态（后端异步打包，弹窗只是观察者）。
// 进度按**原始字节**统计：bytes/totalBytes 是待打包的 .opencode 原始大小，
// totalBytes=0 表示总量未知（此时不显示百分比，用不确定进度条）。
// size 只在结束时有效（压缩后的包大小）；seq 是本次备份的序号，用于对同一份终态快照去重。
export interface OpencodeBackupStatus {
  seq: number
  running: boolean
  cancelling: boolean
  done: boolean
  ok: boolean
  cancelled: boolean
  error?: string
  name?: string
  path?: string
  size: number
  bytes: number
  totalBytes: number
  files: number
  totalFiles: number
  // 历史备份统计（目录页卡片展示）。
  snapshotCount?: number
  snapshotBytes?: number
  // error 的界面文案引用（code + 参数），见 uiText()。
  errorRef?: UIRef
}

// 新增一个带自定义 headers 的 request 函数
// UIRef 是后端返回的「界面文案引用」（code + 参数，见 backend/uimsg.go）：
// 前端按 code 查 i18n，取不到才回退到后端给的中文原文。
export interface UIRef {
  code?: string
  params?: Record<string, string>
}

// ApiError 是后端返回的错误，带上它的 code/params，供 uiErrText(e) 走 i18n。
export class ApiError extends Error {
  code?: string
  params?: Record<string, string>
  constructor(message: string, code?: string, params?: Record<string, string>) {
    super(message)
    this.name = 'ApiError'
    this.code = code
    this.params = params
  }
}

// apiErrorFrom 把响应体转成 ApiError（body 可能是 null / 非 JSON）。
function apiErrorFrom(data: unknown, status: number): ApiError {
  const b = (data ?? {}) as { error?: unknown; msg?: string; code?: string; params?: Record<string, string> }
  const raw = b.error ?? b.msg
  let msg = `HTTP ${status}`
  if (typeof raw === 'string') {
    msg = raw
  } else if (raw && typeof raw === 'object') {
    // 有的渠道/网关把 error 返回成对象（如 {code,message,requestId}）。直接把它
    // 塞进 Error.message 会显示 [object Object]，这里保留状态码和可读 message。
    const nested = (raw as { message?: unknown }).message
    msg = nested ? `HTTP ${status}: ${String(nested)}` : `HTTP ${status}: ${JSON.stringify(raw)}`
  }
  return new ApiError(msg, b.code, b.params)
}

async function requestWithHeaders<T>(path: string, init?: RequestInit, headers?: Record<string, string>): Promise<T> {
  const res = await fetch(runtimeBase() + path, {
    headers: { 'Content-Type': 'application/json', ...headers },
    ...init
  })
  const data = await res.json().catch(() => null)
  if (!res.ok) {
    throw apiErrorFrom(data, res.status)
  }
  return data as T
}

// 前端拿不到真实 uid（恒为 0），fnOS 网关会在请求进入时覆盖 / 注入 X-Trim-Userid。
// 不要主动发一个 0 过去：后端 getUIDFromRequest 只认 >0，直连时会被判成无效 uid。
function fnosUIDHeaders(uid: number): Record<string, string> {
  return uid > 0 ? { 'X-Trim-Userid': String(uid) } : {}
}

// --- DeepSeek 官方账号（控制台侧完成授权，见 backend/account.go） ---

export interface AccountWallet {
  currency: string
  balance: string
}

// 账号库里的一个账号（多账号：切换 = 把它那份 token 重新写进 opencode 的凭据记录）
export interface AccountEntryView {
  id: string
  contact?: string
  name?: string
  avatarUrl?: string
  active: boolean
  lastUsedAt?: string
}

export interface AccountStatusPayload {
  // available=false 表示问不到 opencode（未就绪/已停止），与「未登录」不是一回事
  available: boolean
  signedIn: boolean
  opencodeStatus?: string
  contact?: string
  name?: string
  avatarUrl?: string
  balance?: AccountWallet[]
  bonus?: AccountWallet[]
  accounts?: AccountEntryView[]
  message?: string
  messageRef?: UIRef
}

// 登录过程：waiting 时 authorizeUrl 有值（前端用它开标签页），其余阶段看 message/messageRef
export type AccountLoginPhase = 'idle' | 'waiting' | 'succeeded' | 'failed' | 'cancelled' | 'expired'

export interface AccountLoginState {
  phase: AccountLoginPhase
  authorizeUrl?: string
  redirectUri?: string
  expiresAt?: number
  contact?: string
  message?: string
  messageRef?: UIRef
}

export interface AccountClientMeta {
  version: string
  locale: string
  timezoneOffsetSeconds: number
}

// serverapi/index.ts
export const api = {
  settings: () => request<SettingsPayload>('/api/settings'),
  saveSettings: (config: AppConfig) =>
    request<{ ok: boolean; locked: boolean; config: AppConfig }>('/api/settings', {
      method: 'POST',
      body: JSON.stringify({ config })
    }),
  // 设置页 → 运行环境 → 自定义环境变量：列表（明文，仅管理界面可见）与整表保存
  opencodeEnv: () => request<OpencodeEnvPayload>('/api/opencode-env'),
  saveOpencodeEnv: (variables: OpencodeEnvVar[]) =>
    request<{ ok: boolean; path: string; variables: OpencodeEnvVar[] }>('/api/opencode-env', {
      method: 'POST',
      body: JSON.stringify({ variables })
    }),
  opencodeStart: () => request<OpencodeStatus>('/api/opencode/start', { method: 'POST' }),
  opencodeStop: () => request<OpencodeStatus>('/api/opencode/stop', { method: 'POST' }),
  opencodeRestart: () => request<OpencodeStatus>('/api/opencode/restart', { method: 'POST' }),
  // 工作目录（目录页）：读取状态 / 设为工作目录 / 取消（回到应用安装目录）。
  // 只写配置，重启 opencode 后才生效（响应里的 restartRequired 用于提示）。
  workspace: () => request<WorkspaceInfo>('/api/workspace'),
  setWorkspace: (path: string) =>
    request<WorkspaceInfo>('/api/workspace', {
      method: 'POST',
      body: JSON.stringify({ path })
    }),
  clearWorkspace: () => request<WorkspaceInfo>('/api/workspace', { method: 'DELETE' }),
  // 配对设备（Pair a device）：向 opencode 申请一次性配对码，返回二维码 / 链接 / 地址。
  // 需要 opencode 在运行、且已捕获到服务密码；跨设备使用还要求打开「局域网直连」。
  pair: () => request<PairResult>('/api/pair', { method: 'POST' }),
  // 一键配对：自动开启公网访问（幂等）、按需重启 opencode、再生成配对码。
  // 首次开启隧道要签发证书（约 1 分钟），这里只等几秒；响应里 tunnelPending=true
  // 时前端用 pairStatus 轮询，地址出现后自动换二维码。
  pairQuick: (waitSeconds = 8) =>
    request<PairResult>('/api/pair/quick', {
      method: 'POST',
      body: JSON.stringify({ waitSeconds })
    }),
  // 用同一个配对码重算地址与二维码（不换码，不消耗配对码）。
  pairStatus: (code: string) =>
    request<PairResult>('/api/pair/status?code=' + encodeURIComponent(code)),
  // 允许局域网直连（opencode --hostname 0.0.0.0）：只写配置，重启 opencode 后生效。
  setLanDirect: (on: boolean) =>
    request<{ ok: boolean; lanDirect: boolean; running: boolean; restartRequired: boolean }>(
      '/api/opencode/lan-direct',
      { method: 'POST', body: JSON.stringify({ on }) }
    ),
  // 公网隧道（OpenTunnel）：只写配置（首次会生成 route），重启 opencode 后生效。
  setRemoteTunnel: (on: boolean) =>
    request<{
      ok: boolean
      remoteTunnel: boolean
      remoteRoute: string
      running: boolean
      restartRequired: boolean
    }>('/api/opencode/remote', { method: 'POST', body: JSON.stringify({ on }) }),
  // 目录页：备份当前 HOME 的 ~/.opencode 到统一备份目录 opencode-data-<版本>-<时间戳>.tar.gz。
  // 后端异步执行（立刻返回 started），进度轮询 opencodeBackupStatus、取消走 opencodeBackupCancel；
  // 弹窗关闭/页面刷新都不会终止这次备份。
  opencodeBackup: () =>
    request<{ ok: boolean; started?: boolean; status?: OpencodeBackupStatus; error?: string }>(
      '/api/opencode/backup',
      { method: 'POST' }
    ),
  // opencode 数据备份进度快照（弹窗渲染进度条、重新打开弹窗时追平进度都用它）
  opencodeBackupStatus: () => request<{ ok: boolean; status: OpencodeBackupStatus }>('/api/opencode/backup/status'),
  // 取消 opencode 数据备份（不完整的备份文件会被删除）；没有备份在跑时是空操作
  opencodeBackupCancel: () =>
    request<{ ok: boolean; status: OpencodeBackupStatus }>('/api/opencode/backup/cancel', { method: 'POST' }),
  // opencode 数据备份：列表 / 删除 / 恢复 / 恢复状态（对应目录页“恢复备份”）
  listOpencodeDataBackups: () =>
    request<{ ok: boolean; backups: OpencodeDataBackup[] }>('/api/opencode/data-backups'),
  deleteOpencodeDataBackup: (name: string) =>
    request<{ ok: boolean; deleted: string }>('/api/opencode/data-backups', {
      method: 'DELETE',
      body: JSON.stringify({ name })
    }),
  opencodeDataRestore: (name: string) =>
    request<{ ok: boolean; started: boolean }>('/api/opencode/data-restore', {
      method: 'POST',
      body: JSON.stringify({ name })
    }),
  opencodeDataRestoreStatus: () =>
    request<{ ok: boolean; status: OpencodeRestoreStatus }>('/api/opencode/data-restore/status'),
  // 统一备份目录实际路径（供转换语义路径）。1.0.29 起配置值就是实际落点，
  // base 仅为兼容旧响应保留，通常与 path 相同。
  backupDir: () =>
    request<{ ok: boolean; path: string; base?: string; default?: string }>('/api/opencode/backup-dir'),
  // 修改统一备份目录（空字符串 = 恢复默认 <数据目录>/opencode备份）。
  // 后端会把旧目录里的备份产物搬到新目录，migrated 是成功搬动的数量，
  // failed 是目标已存在同名文件等原因没能搬动的文件名（保留在原目录）。
  // 备份/恢复/更新进行中时后端返回 409（err_backup_dir_running / err_backup_dir_busy）。
  setBackupDir: (path: string) =>
    request<{ ok: boolean; path: string; base?: string; default?: string; migrated?: number; failed?: string[] }>(
      '/api/opencode/backup-dir',
      {
        method: 'POST',
        body: JSON.stringify({ path }),
      }
    ),
  opencodeStatus: () => request<OpencodeStatus>('/api/opencode/status'),
  // 读取日志文件内容（超过 500KB 只返回末尾）。source=runtime 运行日志，
  // source=ops 操作审计（operations.log，JSONL）。
  logs: (source: LogSource = 'runtime') =>
    request<{ ok: boolean; source: LogSource; path: string; content: string; exists: boolean }>(
      `/api/logs?source=${source}`
    ),
  logArchives: (source: LogSource = 'runtime') =>
    request<{
      ok: boolean
      source: LogSource
      archives: { name: string; size: number; modTime: string }[]
    }>(`/api/logs/archives?source=${source}`),
  // 目录页的卡片表：GET 返回卡片（path 只是兼容字段，仍保留）。平台授权不再
  // 直接当卡片 —— 「添加」POST 一张卡，「移除」DELETE 按 id 删，同一路径允许多张。
  // migrationPending：升级后首次把平台授权迁成卡片的那一步还没完成（平台暂时
  // 调不通），此时返回的是本地已有的卡；后端会在后台重试。
  fnosUserAccess: (uid: number) =>
    requestWithHeaders<{ ok: boolean; cards: DirectoryCard[]; paths: string[]; migrationPending?: boolean; msg: string; error?: string; code?: string; params?: Record<string, string> }>(
      '/api/fnos/user-access',
      undefined,
      fnosUIDHeaders(uid)
    ),

  // 「添加目录」：选择器已经完成平台授权，这里只登记一张卡片。
  fnosAddUserAccess: (uid: number, path: string) =>
    requestWithHeaders<{ ok: boolean; card?: DirectoryCard; cards?: DirectoryCard[]; error?: string; code?: string; params?: Record<string, string> }>(
      '/api/fnos/user-access',
      {
        method: 'POST',
        body: JSON.stringify({ path })
      },
      fnosUIDHeaders(uid)
    ),

  // 「移除卡片」：传 id 精确删这一张；path 仅用于兼容没有 id 的旧调用。
  // 1.0.31 起撤销平台上多余的授权在后台进行，响应不再等它，也不返回 revoked。
  fnosDeleteUserAccess: (uid: number, card: { id: string; path: string }) =>
    requestWithHeaders<{ ok: boolean; cards?: DirectoryCard[]; workspaceCleared?: boolean; msg?: string; error?: string; code?: string; params?: Record<string, string> }>(
      '/api/fnos/user-access',
      {
        method: 'DELETE',
        body: JSON.stringify({ id: card.id, path: card.path })
      },
      fnosUIDHeaders(uid)
    ),
  // 路径转换：通过后端代理调用 fnOS 的 trim.file.convertPath
  convertPath: (paths: string[], language?: string) =>
    request<{ ok: boolean; result: Array<{ path: string; semanticPath: string }> }>(
      '/api/fnos/convert-path',
      {
        method: 'POST',
        body: JSON.stringify({ paths, language: language || navigator.language || 'zh-CN' })
      }
    ),
  fnosPlatformConfig: () =>
    request<{ ok: boolean; data: Record<string, unknown> }>('/api/fnos/platform-config'),
  // 概览页：访客列表
  visitors: () => request<{ ok: boolean; visitors: Visitor[] }>('/api/visitors'),
  // 概览页：注销访客（该访客需重新登录）
  deleteVisitor: (id: string) =>
    request<{ ok: boolean; deleted: boolean; msg: string; msgCode?: string }>('/api/visitors', {
      method: 'DELETE',
      body: JSON.stringify({ id })
    }),
  // 更新检测状态 / 手动检查 / SSE 推送（opencode 服务）
  updateStatus: () =>
    request<UpdateStatusPayload>('/api/update/status'),
  updateCheck: () =>
    request<UpdateStatusPayload>('/api/update/check', {
      method: 'POST'
    }),
  // opencode 服务多版本：列表（refresh=1 强制联网刷新） / 下载安装 / 取消 / 删除 / 切换
  opencodeVersions: (refresh = false) =>
    request<{ ok: boolean; server: ServerVersions; refreshed: boolean }>(
      '/api/opencode/versions' + (refresh ? '?refresh=1' : '')
    ),
  opencodeVersionInstall: (version: string) =>
    request<{ ok: boolean; started: boolean; version: string }>('/api/opencode/versions/install', {
      method: 'POST',
      body: JSON.stringify({ version })
    }),
  opencodeVersionCancel: () =>
    request<{ ok: boolean; cancelled: boolean }>('/api/opencode/versions/cancel', { method: 'POST' }),
  // 收起上一次安装的结果（成功提示已 toast / 弹窗已关闭）：避免切回概览页时重复提示。
  opencodeVersionAck: () => request<{ ok: boolean }>('/api/opencode/versions/ack', { method: 'POST' }),
  opencodeVersionDelete: (version: string) =>
    request<{ ok: boolean; deleted: string }>('/api/opencode/versions/delete', {
      method: 'POST',
      body: JSON.stringify({ version })
    }),
  opencodeVersionSwitch: (version: string) =>
    request<{ ok: boolean; switched: string }>('/api/opencode/versions/switch', {
      method: 'POST',
      body: JSON.stringify({ version })
    }),
  // 某个 opencode 版本的更新日志（上游 GitHub Release 正文，中英双语）。点开才查，
  // 后端按版本缓存整仓 release（见 backend/update.go 的 notesIndex）。
  // available=false 表示**这次没取到**（断网 / 限流），与「取到了但该版本没有日志」
  // （available=true + 两个正文都是空串）是两回事，界面要说不同的话。
  opencodeVersionNotes: (version: string) =>
    request<ReleaseNotesPayload>(`/api/opencode/versions/notes?version=${encodeURIComponent(version)}`),
  // 终端页：快捷指令列表 / 整体保存
  listQuickCmds: () => request<{ ok: boolean; path: string; commands: QuickCmd[] }>('/api/quickcmds'),
  saveQuickCmds: (commands: QuickCmd[]) =>
    request<{ ok: boolean; path: string; commands: QuickCmd[] }>('/api/quickcmds', {
      method: 'POST',
      body: JSON.stringify({ commands })
    }),
  // 终端会话：列表 / 历史 / 关闭 / 清屏（临时镜像保存与恢复）
  sessions: () => request<{ ok: boolean; sessions: SessionInfo[] }>('/api/sessions'),
  sessionHistory: (id: string) =>
    request<{ ok: boolean; id: string; size: number; content: string }>(
      '/api/session/history?id=' + encodeURIComponent(id)
    ),
  closeSession: (id: string) =>
    request<{ ok: boolean; id: string }>('/api/session?id=' + encodeURIComponent(id), { method: 'DELETE' }),
  clearSessionHistory: (id: string) =>
    request<{ ok: boolean; id: string }>('/api/session/clear?id=' + encodeURIComponent(id), { method: 'POST' }),
  // DeepSeek 官方账号：状态 / 发起登录 / 轮询 / 用回调地址完成 / 取消 / 退出登录
  account: () => request<AccountStatusPayload>('/api/account'),
  accountLoginStart: (payload: { callbackOrigin: string } & AccountClientMeta) =>
    request<AccountLoginState>('/api/account/login/start', {
      method: 'POST',
      body: JSON.stringify(payload)
    }),
  accountLoginStatus: () => request<AccountLoginState>('/api/account/login/status'),
  accountLoginComplete: (payload: { url?: string } & AccountClientMeta) =>
    request<AccountLoginState>('/api/account/login/complete', {
      method: 'POST',
      body: JSON.stringify(payload)
    }),
  accountLoginCancel: () => request<AccountLoginState>('/api/account/login/cancel', { method: 'POST' }),
  // 退出登录 / 切换 / 移除都直接回**最新的状态快照**（列表、当前账号、余额一次到位），
  // 后端内部已等到 opencode 认账再返回（见 backend/account.go）。
  accountLogout: () => request<AccountStatusPayload>('/api/account/logout', { method: 'POST' }),
  accountSwitch: (id: string) =>
    request<AccountStatusPayload>('/api/account/switch', {
      method: 'POST',
      body: JSON.stringify({ id })
    }),
  accountRemove: (id: string) =>
    request<AccountStatusPayload>('/api/account/remove', {
      method: 'POST',
      body: JSON.stringify({ id })
    }),
  // 把「网络自检」的结果按行写进控制台日志（日志页可见、可导出）。
  // 出问题的浏览器里跑一次检查，结果就落在同一个日志文件里，便于远程排查。
  clientLog: (lines: string[]) =>
    request<{ ok: boolean; lines: number }>('/api/logs/client', {
      method: 'POST',
      body: JSON.stringify({ lines })
    }),
  // 模型供应商（控制台插件 opencode-fnos-provider，见后端 providers.go）：
  // 直接读写 opencode 的 opencode.json，保存后需要重启 opencode 才生效。
  providers: () => request<ProvidersPayload>('/api/providers'),
  saveProvider: (provider: ProviderEntry, previousId: string) =>
    request<ProvidersPayload>('/api/providers/save', {
      method: 'POST',
      body: JSON.stringify({ provider, previousId })
    }),
  deleteProvider: (id: string) =>
    request<ProvidersPayload>('/api/providers/delete', {
      method: 'POST',
      body: JSON.stringify({ id })
    }),
  // 拉取渠道的可用模型（不落盘）：密钥没填时可只给 providerId，后端用已保存的那份。
  fetchProviderModels: (payload: {
    providerId?: string
    baseURL: string
    protocol: string
    apiKey: string
  }) =>
    request<{ ok: boolean; models: Array<{ id: string; name: string }> }>('/api/providers/models', {
      method: 'POST',
      body: JSON.stringify(payload)
    })
}