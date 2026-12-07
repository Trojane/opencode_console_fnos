<script setup lang="ts">
import { computed, onActivated, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { useSettingsStore } from '@/stores/settings'
import { useToastStore } from '@/stores/toast'
import { api, sseUrl, type Visitor, type OpencodeStatus, type WorkspaceInfo } from '@/serverapi'
import { uiErrText, uiText, useI18n } from '@/composables/useI18n'
import { useEventStream } from '@/composables/useEventStream'
import { useBodyScrollLock } from '@/composables/useBodyScrollLock'
import ConfirmDialog from '@/components/ConfirmDialog.vue'
import UpdateSection from '@/components/UpdateSection.vue'
import PageHeader from '@/components/PageHeader.vue'
import ConnectionCard from '@/components/overview/ConnectionCard.vue'
import VisitorsCard from '@/components/overview/VisitorsCard.vue'
import { isFnosApp } from '@/utils/fnosApp'
import { trimAppReady } from '@/utils/trimApp'
import { icons } from '@/utils/icons'

defineOptions({ name: 'OverviewView' })

const store = useSettingsStore()
const { status, loading, runtime } = storeToRefs(store)
const toast = useToastStore()
const { t } = useI18n()

// 顶栏「标签页进入」的目标：当前访问环境下经飞牛网关访问 opencode 服务的地址。
// 优先后端按请求头换算的结果（控制台访问源 + 控制台入口下的 /opencode/ 反代）；后端推不出
// 时退回浏览器自身地址 —— document.baseURI 就是控制台当前地址，origin 拼上
// consoleOpencodeURL（/app/Opencode/opencode/）即可。
// 注意：`/app/Opencode/opencode` 是**控制台 entry 下的子路径**（gatewayPrefix 仍是
// /app/Opencode、socket 仍是 app.sock），不是另一个 opencode 网关入口 —— 飞牛 App 的网关
// 鉴权按入口注入，跨入口的凭据带不过去（会先看到 trim_http_cgi 的 invalid token）。
const fnosEntry = computed(() => {
  const fromServer = runtime.value?.fnosEntryURL || ''
  if (fromServer) return fromServer
  const consoleOpencode = runtime.value?.consoleOpencodeURL || ''
  if (!consoleOpencode || !document.baseURI) return ''
  try {
    return new URL(document.baseURI).origin + consoleOpencode
  } catch {
    return ''
  }
})

// 「标签页进入」：桌面浏览器新标签页打开；飞牛 App 内用全屏 iframe 承载 opencode。
//
// 历史原因：早先 opencode 是**独立的网关入口**（另一个 gatewayPrefix + opencode.sock），
// App 的网关鉴权按入口（gatewayPrefix）注入，控制台入口的凭据带不过去 ——
// window.open 新建的 WebView 首个导航、以及同窗口 location.assign 都会被
// trim_http_cgi 以 `200 + 13 字节 "invalid token"` 拒绝（实测）。
//
// 现在 opencode 已收进控制台入口之下的 /opencode/（由控制台的 app.sock 反代到 opencode，见
// backend/admin.go 的 opencodeUI），跨入口问题从结构上消失；但 App 内仍保留 iframe
// 承载：它留在控制台这个 WebView / 请求栈里，返回手势、重试面板与历史记录都好
// 处理。若之后实测 App 内新标签页已能直接打开，可再简化这条路径。
// 如果网关仍然拒绝（iframe 里出现 13 字节错误页），只显示一个全屏的重试面板。
const entryFrameVisible = ref(false)
const entryFrameUrl = ref('')
const entryFrameError = ref(false)
const entryFrameKey = ref(0)
// 打开覆盖层时压入一条同 URL 的历史记录，返回手势/浏览器后退会把它弹掉 ——
// 我们据此关闭覆盖层、回到控制台（而不是被 App 的返回手势直接带出控制台）。
//
// 飞牛 App / 桌面上的这一页是 portal 的 `/appview?anchor=…`（同一个文档里用 iframe 承载
// 控制台），返回键的逻辑是「**挂载时**读一次 window.history.length，>1 就 history.back()，
// 否则 navigate('/index')」（appview 的 createAppViewCloseHandler）。所以：
//   - 这里 pushState 的是控制台自己的 window（= portal 里那个 iframe）。同源 iframe 的
//     same-document 条目属于 joint session history：顶层 history.back() 会先把它弹掉，
//     popstate 派发给我们这个 window，正好用来关覆盖层；再返回一次才回应用列表。
//   - 那一次读数是闭包捕获的，之后再 pushState 也改不了它：若 App 把 `/appview` 当首个
//     历史条目打开（length=1），返回键会直接 navigate('/index')，前端无从拦截。正常从
//     应用列表点进来时 length ≥ 2，走的才是 history.back()。
// App.vue 里那条「后退不切子页面」的守卫在 URL 未变时只是 replace 同一地址，不冲突。
// opencode 内部自己的前进/后退发生在 iframe 的历史里（popstate 派发给 iframe 的 window），
// 因此不会提前关掉覆盖层。
let entryHistoryPushed = false

function closeEntryFrame() {
  entryFrameVisible.value = false
  entryFrameError.value = false
  entryFrameUrl.value = ''
  entryHistoryPushed = false
}

function onEntryPopState() {
  if (!entryFrameVisible.value) return
  closeEntryFrame()
}

function normalizeEntryURL(url: string): string {
  const u = url.trim()
  if (!u) return ''
  return /^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(u) ? u : 'http://' + u
}

function openOpencodeEntry() {
  // 优先用网关地址（就是桌面图标打开的那个 /app/<app>/opencode/）：
  // opencode 把「上次停留的页面 / 会话」记在自己 origin 的 localStorage 里，
  // 「标签页进入」如果走端口直连（另一个 origin），两个入口就各记一份状态 ——
  // 图标打开是一个页面、标签页打开是另一个，关掉再打开也对不上。
  // 统一走网关后两边是同一个 origin、同一份状态，行为与 Opencode 一致。
  // 只有拿不到网关地址（端口直连部署、没有 AdminBaseURL）时才退回端口直连。
  const final = normalizeEntryURL(fnosEntry.value || directEntry.value)
  if (!final) return
  if (!isFnosApp()) {
    window.open(final, '_blank', 'noopener')
    return
  }
  entryFrameUrl.value = final
  entryFrameError.value = false
  entryFrameKey.value++
  if (!entryHistoryPushed) {
    // 同 URL 压栈：不改变当前页面，只是给返回手势一个「先关覆盖层」的落点。
    const prevState = typeof history.state === 'object' && history.state ? history.state : {}
    history.pushState({ ...prevState, opencodeOpencodeEntry: true }, '', location.href)
    entryHistoryPushed = true
  }
  entryFrameVisible.value = true
}

function retryEntryFrame() {
  entryFrameError.value = false
  entryFrameKey.value++
}

function onEntryFrameLoad(ev: Event) {
  const el = ev.target as HTMLIFrameElement
  let text: string
  try {
    text = (el.contentDocument?.body?.innerText || '').trim()
  } catch {
    return // 理论上同源；读不到就不动
  }
  if (text === 'invalid token') {
    entryFrameError.value = true
  }
}

const visitors = ref<Visitor[]>([])
const visitorsLoading = ref(false)
const deleting = ref<string | null>(null)

// Hero 的 cwd/运行目录：单独取一次，失败时保留「—」，不影响主状态流。
const workspace = ref<WorkspaceInfo | null>(null)
async function loadWorkspace() {
  try {
    workspace.value = await api.workspace()
  } catch {
    /* 只影响一行展示，不弹错 */
  }
}
const cwdLabel = computed(() => workspace.value?.effective || '—')

// opencode 是否在运行：状态未知（status 尚未拉到）时按「运行中」渲染，与旧版按钮逻辑一致
// （旧版只在 running === false 时显示「启动」）。
const running = computed(() => status.value?.running !== false)
// 资源指标只有在拿到明确的 running=true 时才可信：服务停止/状态未知时后端会回 0，
// 直接显示「0.0% / 0 MB + 正常」会让人误以为在采样。
const statsActive = computed(() => status.value?.running === true)

// CPU / 内存 sparkline：保留最近 24 个 SSE 采样点（后端每 2 秒推一帧）。
// 预览里的曲线不是装饰，必须随真实资源变化；服务停止或数值为 0 时用平线。
const SPARK_SAMPLES = 24
const cpuHistory = ref<number[]>([])
const memHistory = ref<number[]>([])

function pushSpark(history: number[], value?: number) {
  const v = typeof value === 'number' && Number.isFinite(value) ? Math.max(0, value) : 0
  history.push(v)
  if (history.length > SPARK_SAMPLES) history.splice(0, history.length - SPARK_SAMPLES)
}

function resetSpark() {
  cpuHistory.value = []
  memHistory.value = []
}

// 把历史点铺满 120×26 的视口；不足 24 点时用最早值补齐，避免刚进页面只画一个点。
function sparkPoints(history: number[], floor: number): string {
  const width = 120
  const height = 26
  const pad = 3
  const values = history.length ? history.slice(-SPARK_SAMPLES) : []
  while (values.length < SPARK_SAMPLES) values.unshift(values[0] ?? 0)
  const maxValue = Math.max(floor, ...values, 1) * 1.15
  const step = width / (SPARK_SAMPLES - 1)
  return values
    .map((v, i) => {
      const x = (i * step).toFixed(1)
      const y = (height - pad - (v / maxValue) * (height - pad * 2)).toFixed(1)
      return `${x},${y}`
    })
    .join(' ')
}

const cpuSpark = computed(() => sparkPoints(cpuHistory.value, 10))
const memSpark = computed(() => sparkPoints(memHistory.value, 256))

// 停止后立刻拉平，不必等下一帧 SSE。
watch(statsActive, (active) => {
  if (!active) resetSpark()
})

// 「标签页进入」在桌面浏览器上直接开端口直连地址（opencode 挂在反代根路径，
// 走网关子路径时它的绝对资源路径会 404）。飞牛 App 内仍走网关 iframe。
//
// 注意：通过域名/反代访问时 location.hostname 是域名，不是局域网地址；
// 必须用后端探测的本机 lanIP，否则「局域网直连」会显示成域名:端口。
function isIPv4Host(host: string): boolean {
  return /^\d{1,3}(\.\d{1,3}){3}$/.test(host)
}
const directEntry = computed(() => {
  const port = status.value?.proxyPort
  if (!port) return ''
  const host = runtime.value?.lanIP || (isIPv4Host(location.hostname) ? location.hostname : '')
  if (!host) return ''
  return `http://${host}:${port}/`
})

// 停止/重启的二次确认弹窗：无论是否忙碌，每次点击都先弹窗确认
const lifecycleAction = ref<'stop' | 'restart' | null>(null)
const lifecycleDialogVisible = ref(false)

// 停止/重启确认弹窗或 App 内的 opencode 全屏容器打开期间锁定页面滚动
useBodyScrollLock(
  () => lifecycleDialogVisible.value || entryFrameVisible.value
)

function openLifecycleConfirm(action: 'stop' | 'restart') {
  lifecycleAction.value = action
  lifecycleDialogVisible.value = true
}

// 与目录页「在文件管理打开」一致：飞牛 App 内调用宿主文件管理器；普通浏览器明确提示。
async function openCwdInFileManager() {
  const path = workspace.value?.effective
  if (!path) return
  const sdk = await trimAppReady()
  if (!sdk) {
    toast.show(t('directory_host_bridge_lost'), 'error')
    return
  }
  if (sdk.isStandaloneWeb) {
    toast.show(t('directory_open_requires_app'), 'info', 5000)
    return
  }
  try {
    await new Promise<void>((resolve, reject) => {
      const timer = window.setTimeout(() => reject(new Error('timeout')), 15_000)
      sdk.openFileManager(path).then(
        () => { window.clearTimeout(timer); resolve() },
        (err) => { window.clearTimeout(timer); reject(err) }
      )
    })
  } catch (err) {
    const msg = err instanceof Error && err.message === 'timeout'
      ? t('directory_open_timeout')
      : uiErrText(err)
    toast.show(t('directory_open_failed', { msg }), 'error')
  }
}

async function executeLifecycle(action: 'stop' | 'restart') {
  if (action === 'stop') {
    await store.stopOpencode()
    await loadWorkspace()
  } else {
    const ok = await store.restartOpencode()
    if (ok) await loadWorkspace()
  }
}

function onLifecycleConfirm() {
  const action = lifecycleAction.value
  lifecycleAction.value = null
  if (action) executeLifecycle(action)
}

// 格式化 CPU 使用率（%）/ 内存占用（MB）
function fmtCpu(v?: number): string {
  if (v === undefined || v === null || isNaN(v)) return '—'
  return v.toFixed(1) + '%'
}
function fmtMem(v?: number): string {
  if (v === undefined || v === null || isNaN(v)) return '—'
  return v + ' MB'
}
// 格式化 opencode 进程 PID：进程未运行时后端返回 0（或字段缺失），统一显示「—」
function fmtPid(v?: number): string {
  if (v === undefined || v === null || isNaN(v) || v <= 0) return '—'
  return String(v)
}
// 格式化进程运行时间：只取最大的两个单位（天+小时 / 小时+分 / 分+秒 / 秒），
// 小面板一行放得下，也不会每秒都在跳数字。传 undefined（未运行 / 还没拿到基准）显示「—」。
function fmtUptime(sec?: number): string {
  if (sec === undefined || sec === null || isNaN(sec) || sec < 0) return '—'
  const s = Math.floor(sec)
  if (s < 60) return t('uptime_s', { s })
  const m = Math.floor(s / 60)
  if (m < 60) return t('uptime_m_s', { m, s: s % 60 })
  const h = Math.floor(m / 60)
  if (h < 24) return t('uptime_h_m', { h, m: m % 60 })
  return t('uptime_d_h', { d: Math.floor(h / 24), h: h % 24 })
}

// --- 运行时间：基准只取「新鲜的一拍」，之后由前端自己走表 ---
//
// 状态流（/api/opencode/stream）每秒都会推 CPU / 内存，但**运行时间不跟着这些推送换算**：
// 拿到一次基准值（该 PID 已运行的秒数）后，本机按时间差自己推进，后续每秒推来的秒数一律忽略。
// 需要重新定基准的只有三种情况：opencode 启动/停止、重启（含装插件自重启，表现为 pid 变化），
// 以及**从其他子页面切回概览后的第一拍推送** —— 见下面那段「踩过的坑」。
//
// 踩过的坑（这段逻辑存在的理由）：本页**不在** ViewSwitcher 的 KeepAlive 白名单里
// （那里只缓存 TerminalView），切到别的子页面时本组件会被**卸载** —— SSE 连接随之关闭，
// store 里的 status 冻结在「离开的那一刻」；切回来则是**重新挂载**。若直接拿 store 里那份
// 旧快照当基准，计时就会从离开时的秒数接着走，表现为「切回来像暂停过、时间对不上」。
// 因此进入页面后必须用第一拍**推送**重新定基准（SSE 连上时后端会立刻补发初始快照，
// 见 backend/sse.go 的 handleOpencodeStream）。
//
// 用本机时钟推进而不是每拍 +1：页面被切到后台时定时器会被节流，按真实时间差算回来才不会走慢。
type UptimeBase = { pid: number; seconds: number; at: number }
const uptimeBase = ref<UptimeBase | null>(null)
const uptimeTick = ref(Date.now())
let uptimeTimer: number | null = null
// 是否还欠一次「用推送重定基准」：组件每次建立（含切回概览）都为 true。
// 注意：本视图没有进 KeepAlive 的 include，切回来一定是重新挂载，初始值就够用；
// 将来若把它加进 ViewSwitcher 的 keep-alive 名单，必须在 onActivated 里再置回 true。
let needsReanchor = true

// 采纳一份状态作为计时基准。fromPush 表示它来自 SSE 推送（新鲜数据）而不是 store 里的旧值。
function adoptStatus(s: OpencodeStatus | null, fromPush: boolean) {
  const pid = s?.pid ?? 0
  const up = s?.uptimeSeconds
  // 未运行 / 后端读不到该 PID 的启动时刻 → 显示「—」，并等下次运行重新定基准
  if (s?.running !== true || up === undefined) {
    uptimeBase.value = null
    needsReanchor = true
    return
  }
  const samePid = uptimeBase.value !== null && uptimeBase.value.pid === pid
  // 同一 PID 的常规状态：不采纳，展示值继续由本机秒表推进。
  // 唯一例外是「刚进入页面后的第一拍推送」——store 里那份快照可能已经过期，必须用它纠正。
  if (samePid && !(fromPush && needsReanchor)) return
  uptimeBase.value = { pid, seconds: up, at: Date.now() }
  if (fromPush) needsReanchor = false
}

// 展示值 = 基准秒数 + 本机已过去的秒数；没有基准（未运行 / 读不到）时 undefined → 「—」
const uptimeSeconds = computed(() => {
  const b = uptimeBase.value
  if (!b) return undefined
  return b.seconds + Math.max(0, Math.floor((uptimeTick.value - b.at) / 1000))
})

// 本页发起的启停 / 重启会写回 store.status：这里兜住「生命周期变化」（running 翻转 / pid 变化）。
// 刚挂载时 store 里可能还是上次离开时的旧快照，先用它顶一下（避免数字闪成「—」），
// needsReanchor 仍为 true，等第一拍推送到达即被纠正。
watch(() => status.value, (cur) => adoptStatus(cur, false), { immediate: true })

// CPU 占用阈值颜色：0-20% 绿 / 20-50% 橙 / 50% 以上红；未知用黑色（—）
function cpuColor(v?: number): string {
  if (v === undefined || v === null || isNaN(v)) return 'text-ink dark:text-[#F8FAFC]'
  if (v < 20) return 'text-success-ink dark:text-[#10B981]'
  if (v < 50) return 'text-warning-ink dark:text-[#F59E0B]'
  return 'text-danger-ink'
}

// 访客列表只在每次进入概览页时查询一次；已有数据时保留旧列表，避免刷新时闪“加载中”。
async function initialLoad() {
  if (visitors.value.length === 0) visitorsLoading.value = true
  try {
    const p = await api.visitors()
    visitors.value = p.visitors
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    visitorsLoading.value = false
  }
}

// onMounted 与 onActivated 在首次进入都会触发，用时间戳去重；
// KeepAlive 下从别的页签切回时只有 onActivated 会触发。
let lastVisitorsLoad = 0
function loadVisitorsOnEnter() {
  const now = Date.now()
  if (now - lastVisitorsLoad < 500) return
  lastVisitorsLoad = now
  void initialLoad()
}

// 通过 SSE 每 2 秒接收 opencode 运行状态（CPU 使用率 / 内存占用），实现自动刷新
const statusStream = useEventStream(
  () => sseUrl('/api/opencode/stream'),
  {
    status: (data) => {
      const s = data as OpencodeStatus
      // 先按「推送」采纳计时基准（进入页面后的第一拍就是靠它纠正过期快照的），再写入 store
      adoptStatus(s, true)
      // 资源曲线只用真实运行数据；停止/未知时清空为平线。
      if (s.running === true) {
        pushSpark(cpuHistory.value, s.cpuPercent)
        pushSpark(memHistory.value, s.memoryMB)
      } else {
        resetSpark()
      }
      status.value = s
    }
  },
  // 后端每 2 秒推一帧；超过 8 秒没有任何事件说明连接被网关/中继静默攒住了，
  // 主动重连以拿回初始快照（否则页面会一直停在旧资源数据）。
  { idleTimeoutMs: 8000 }
)

async function removeVisitor(id: string) {
  deleting.value = id
  try {
    const p = await api.deleteVisitor(id)
    // Remove locally right away; otherwise the row stays until the page is re-entered.
    visitors.value = visitors.value.filter((v) => v.id !== id)
    toast.show(uiText(p.msg, { code: p.msgCode }, p.deleted ? t('visitor_kicked_fallback') : ''), p.deleted ? 'success' : 'info')
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    deleting.value = null
  }
}


onMounted(() => {
  store.load()
  loadVisitorsOnEnter()
  void loadWorkspace()
  statusStream.start()
  // 运行时间的本机秒表（见上面的 uptimeSeconds）：只在页面存活期间走，卸载时清掉
  uptimeTimer = window.setInterval(() => {
    uptimeTick.value = Date.now()
  }, 1000)
  window.addEventListener('popstate', onEntryPopState)
})

onActivated(() => {
  loadVisitorsOnEnter()
  // 从目录页切回时工作目录可能刚改过，重新取一次才能显示/清除「需重启」提示。
  void loadWorkspace()
})

// 后端重启完成后 running 会从 false 变回 true；此时再取一次 workspace，
// 让「工作目录已变更，重启后生效」提示立即消失（SSE 可能比工作目录快照先到）。
watch(() => status.value?.running, (now, prev) => {
  if (now === true && prev === false) void loadWorkspace()
})

onBeforeUnmount(() => {
  if (uptimeTimer !== null) {
    clearInterval(uptimeTimer)
    uptimeTimer = null
  }
  window.removeEventListener('popstate', onEntryPopState)
})
</script>

<template>
  <div class="pt-3.5 sm:pt-4 pb-8 sm:pb-12 px-3.5 sm:px-6 max-w-[1120px] mx-auto">
    <!-- 普通页头：大标题 + 副标题 + 右侧操作（桌面端显示，照预览） -->
    <PageHeader class="mb-4" :title="t('overview_title')" :subtitle="t('page_sub_overview')">
      <RouterLink
        to="/?view=logs"
        class="hidden sm:inline-flex g-btn-secondary h-[38px] px-3 text-[13px] items-center"
      >{{ t('overview_view_logs') }}</RouterLink>
    </PageHeader>

    <!-- 工作目录变更后需重启才生效 -->
    <div
      v-if="workspace?.restartRequired"
      class="mb-4 flex flex-wrap items-center justify-between gap-3 rounded-md border border-warning/30 bg-warning/10 px-4 py-3 text-xs text-warning-ink"
    >
      <span>{{ t('cwd_restart_notice') }}</span>
      <button class="g-btn-warning h-7 px-2.5 text-[11px]" :disabled="loading" @click="openLifecycleConfirm('restart')">
        {{ t('cwd_restart_action') }}
      </button>
    </div>

    <div class="g-fade-in">
      <!-- ① Hero：服务状态 / 操作 / 两个实时 KPI（对应预览的 .hero-card） -->
      <section class="g-card g-hero p-5 mb-4">
        <div class="grid gap-5 lg:grid-cols-[1.25fr_1fr] lg:items-center">
          <div class="min-w-0">
            <div class="flex flex-wrap items-center gap-2 mb-2">
              <span class="g-badge" :class="running ? 'g-badge-ok' : 'g-badge-bad'">
                <span class="t-live-dot" :class="running ? '' : '!bg-danger'"></span>
                {{ running ? t('oc_running') : t('oc_stopped') }}
              </span>
              <span class="g-badge g-badge-neutral font-mono">PID {{ fmtPid(status?.pid) }}</span>
              <span class="g-badge g-badge-accent font-mono">opencode v{{ status?.version || '—' }}</span>
            </div>

            <h2 class="text-xl font-bold text-ink leading-tight">{{ t('overview_core_service') }}</h2>

            <div class="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-ink-faint mt-2 mb-4 min-w-0">
              <span class="inline-flex items-center gap-1.5 whitespace-nowrap">
                <span class="w-3.5 h-3.5 inline-block shrink-0" v-html="icons.clock"></span>
                {{ t('opencode_uptime') }}
                <strong class="font-mono text-ink font-semibold">{{ fmtUptime(uptimeSeconds) }}</strong>
              </span>
              <span class="flex items-center gap-1.5 min-w-0">
                <button
                  type="button"
                  class="w-5 h-5 -m-0.5 p-0.5 shrink-0 rounded text-ink-faint hover:text-brand hover:bg-brand-soft"
                  :title="t('directory_open')"
                  :aria-label="t('directory_open')"
                  @click="openCwdInFileManager"
                >
                  <span class="w-3.5 h-3.5 inline-block" v-html="icons.folder"></span>
                </button>
                <span class="font-mono text-ink-soft truncate" :title="cwdLabel">{{ cwdLabel }}</span>
              </span>
            </div>

            <div class="flex flex-wrap items-center gap-2 w-full sm:w-auto">
              <button
                v-if="fnosEntry || directEntry"
                class="g-btn-primary h-[42px] sm:h-[38px] px-2 sm:px-3 text-[12px] sm:text-[13px] whitespace-nowrap inline-flex items-center justify-center gap-1 sm:gap-1.5 flex-1 sm:flex-none"
                @click="openOpencodeEntry"
              >
                <span class="w-3.5 h-3.5 inline-block" v-html="icons.externalLink"></span>
                {{ t('overview_open_workspace') }}
              </button>
              <button v-if="!running" class="g-btn-primary h-[42px] sm:h-[38px] px-2 sm:px-3 text-[12px] sm:text-[13px] whitespace-nowrap flex-1 sm:flex-none" :disabled="loading" @click="store.startOpencode()">{{ t('opencode_start') }}</button>
              <button v-if="running" class="g-btn-secondary h-[42px] sm:h-[38px] px-2 sm:px-3 text-[12px] sm:text-[13px] whitespace-nowrap inline-flex items-center justify-center gap-1 sm:gap-1.5 flex-1 sm:flex-none" :disabled="loading" @click="openLifecycleConfirm('restart')">
                <span class="w-3.5 h-3.5 inline-block" v-html="icons.refresh"></span>
                {{ t('opencode_restart') }}
              </button>
              <button v-if="running" class="g-btn-danger h-[42px] sm:h-[38px] px-2 sm:px-3 text-[12px] sm:text-[13px] whitespace-nowrap flex-1 sm:flex-none" :disabled="loading" @click="openLifecycleConfirm('stop')">{{ t('overview_stop_service') }}</button>
            </div>
          </div>

          <!-- 右侧 KPI：CPU / 内存，各带一条静态 sparkline（实时数值仍来自 SSE） -->
          <div class="grid grid-cols-2 gap-2.5 min-w-0">
            <div class="g-kpi">
              <div class="flex items-center justify-between gap-1 sm:gap-2 text-[10.5px] sm:text-[11.5px] text-ink-faint">
                <span class="whitespace-nowrap">{{ t('cpu_usage') }}</span>
                <span class="font-mono whitespace-nowrap" :class="statsActive ? cpuColor(status?.cpuPercent) : ''">{{ statsActive ? t('metric_normal') : t('metric_stopped') }}</span>
              </div>
              <div class="font-mono text-xl font-bold leading-tight mt-0.5 text-ink">{{ statsActive ? fmtCpu(status?.cpuPercent) : '—' }}</div>
              <svg class="w-full h-7 mt-1.5" viewBox="0 0 120 26" preserveAspectRatio="none" aria-hidden="true">
                <polyline :points="cpuSpark"
                  fill="none" stroke="var(--color-brand)" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" />
              </svg>
            </div>
            <div class="g-kpi">
              <div class="flex items-center justify-between gap-1 sm:gap-2 text-[10.5px] sm:text-[11.5px] text-ink-faint">
                <span class="whitespace-nowrap">{{ t('mem_usage') }}</span>
                <span class="font-mono whitespace-nowrap text-[10px] sm:text-[11.5px]">{{ statsActive ? t('metric_limit', { mb: runtime?.nodeHeapLimitMB ?? '—' }) : t('metric_stopped') }}</span>
              </div>
              <div class="font-mono text-xl font-bold leading-tight mt-0.5 text-ink">{{ statsActive ? fmtMem(status?.memoryMB) : '—' }}</div>
              <svg class="w-full h-7 mt-1.5" viewBox="0 0 120 26" preserveAspectRatio="none" aria-hidden="true">
                <polyline :points="memSpark"
                  fill="none" stroke="var(--color-success)" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" />
              </svg>
            </div>
          </div>
        </div>
      </section>

      <!-- ② 连接信息 + 部署版本：桌面两列，移动端单列 -->
      <div class="grid grid-cols-1 md:grid-cols-2 gap-4 mb-4 min-w-0">
        <ConnectionCard
          class="min-w-0"
          :password="status?.password"
          :direct-url="directEntry"
          :gateway-url="fnosEntry"
        />
        <UpdateSection class="min-w-0" />
      </div>

      <!-- ③ 登录列表：全宽 -->
      <VisitorsCard
        :visitors="visitors"
        :loading="visitorsLoading"
        :deleting-id="deleting"
        :active-count="visitors.length"
        @remove="removeVisitor"
      />
    </div>

    <!-- 停止/重启确认弹窗 -->
    <ConfirmDialog
      v-model:visible="lifecycleDialogVisible"
      :title="lifecycleAction === 'restart' ? t('confirm_restart_title') : t('confirm_stop_title')"
      :confirm-text="t('confirm_ok')"
      :cancel-text="t('confirm_cancel')"
      danger
      @confirm="onLifecycleConfirm"
    >
      <p class="text-sm text-ink-soft dark:text-[#A8B6C9] leading-relaxed whitespace-pre-line mb-6">
        {{ lifecycleAction === 'restart' ? t('confirm_restart_msg') : t('confirm_stop_msg') }}
      </p>
    </ConfirmDialog>

    <!-- App 内的全屏 opencode 容器：走控制台 WebView 的请求栈，避免新 WebView 的入口凭据缺失。
         按要求不保留顶栏：没有「在浏览器打开」，也没有返回控制台的按钮。 -->
    <Teleport to="body">
      <div v-if="entryFrameVisible" class="fixed inset-0 z-[200] bg-bg dark:bg-[#090B10]">
        <div v-if="entryFrameError" class="h-full flex items-center justify-center p-6">
          <div class="g-card p-5 w-full max-w-sm text-center">
            <p class="text-sm text-ink-soft dark:text-[#A8B6C9] leading-relaxed">{{ t('opencode_enter_blocked') }}</p>
            <div class="flex items-center justify-center gap-2 mt-4">
              <button class="g-btn-secondary" @click="retryEntryFrame">{{ t('opencode_enter_retry') }}</button>
            </div>
          </div>
        </div>
        <iframe
          v-else
          :key="entryFrameKey"
          :src="entryFrameUrl"
          class="w-full h-full border-0 bg-white dark:bg-[#090B10]"
          @load="onEntryFrameLoad"
        ></iframe>
      </div>
    </Teleport>
  </div>
</template>