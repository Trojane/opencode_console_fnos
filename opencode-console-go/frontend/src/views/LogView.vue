<script setup lang="ts">
import { computed, ref, onMounted, onBeforeUnmount, nextTick, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { useToastStore } from '@/stores/toast'
import { useSettingsStore } from '@/stores/settings'
import { useLogViewStore } from '@/stores/logView'
import { api, sseUrl, type LogSource } from '@/serverapi'
import { uiErrText, useI18n } from '@/composables/useI18n'
import { useEventStream } from '@/composables/useEventStream'
import PageHeader from '@/components/PageHeader.vue'
import { icons } from '@/utils/icons'

const toast = useToastStore()
const settings = useSettingsStore()
const logView = useLogViewStore()
// 清除状态放在 store 里：切页签会卸载本组件，local ref 会把「已清除」忘掉。
const { hiddenBefore } = storeToRefs(logView)
const { t } = useI18n()

// 运行日志 / 操作审计切换。操作日志是 JSONL，保留原始行显示。
const logSource = ref<LogSource>('runtime')
const logArchives = ref<{ name: string; size: number; modTime: string }[]>([])
const selectedArchive = ref('')
const archiveBusy = ref(false)

// ===== 网络自检（隐藏入口：连续点标题「日志」5 下显示按钮）=====
//
// 用途：远程访问（域名 / FN Connect）打开 OpenCode 报「无法访问此服务器」时，在**出问题的
// 那个浏览器**里点一下，结果写进控制台日志 —— 日志页原本就能滚动、截图、导出，比另做
// 结果面板省事，也不会因为刷新页面而丢掉。
//
// 检查项与 opencode 的实际依赖一一对应：
//   GET api/info      普通请求的最小闭环（前缀、鉴权、网关路由）
//   GET api/session   会话列表请求
//   SSE api/event     长连接：能建立且能持续收到事件，opencode 才算「服务器在」
const diagVisible = ref(false)
const diagBusy = ref(false)
let titleClicks = 0
let titleClickTimer: ReturnType<typeof setTimeout> | null = null

function onTitleClick() {
  titleClicks++
  if (titleClickTimer) clearTimeout(titleClickTimer)
  titleClickTimer = setTimeout(() => {
    titleClicks = 0
    titleClickTimer = null
  }, 2500)
  if (titleClicks >= 5) {
    titleClicks = 0
    if (!diagVisible.value) {
      diagVisible.value = true
      toast.show(t('log_diag_revealed'), 'success')
    }
  }
}

// 自检要打的是「图标打开的那个地址」：网关部署下就是 runtime.fnosEntryURL
// （绝对地址，形如 https://host/app/opencodeconsole/opencode/）；端口直连部署没有网关
// 地址，此时 opencode 挂在站点根上。
function diagBase(): string {
  const entry = settings.runtime?.fnosEntryURL || ''
  if (entry) return entry.replace(/\/+$/, '') + '/'
  return location.origin + '/'
}

async function timeFetch(url: string, limitMs: number) {
  const ctl = new AbortController()
  const timer = setTimeout(() => ctl.abort(), limitMs)
  const t0 = performance.now()
  try {
    const res = await fetch(url, { cache: 'no-store', signal: ctl.signal })
    const text = await res.text()
    return { status: res.status, ms: Math.round(performance.now() - t0), len: text.length }
  } finally {
    clearTimeout(timer)
  }
}

function probeSSE(url: string, waitMs: number) {
  return new Promise<{ opened: boolean; events: number; ms: number; err: string }>((resolve) => {
    const t0 = performance.now()
    let opened = false
    let events = 0
    let done = false
    let es: EventSource | null = null
    const finish = (err: string) => {
      if (done) return
      done = true
      try {
        es?.close()
      } catch {
        /* ignore */
      }
      resolve({ opened, events, ms: Math.round(performance.now() - t0), err })
    }
    try {
      es = new EventSource(url)
    } catch (e) {
      resolve({ opened: false, events: 0, ms: 0, err: (e as Error)?.message || 'EventSource 创建失败' })
      return
    }
    es.onopen = () => {
      opened = true
    }
    es.onmessage = () => {
      events++
    }
    es.onerror = () => finish('连接被关闭或失败')
    setTimeout(() => finish(''), waitMs)
  })
}

async function runDiag() {
  if (diagBusy.value) return
  diagBusy.value = true
  const base = diagBase()
  const lines: string[] = [`页面 ${location.href}`, `前缀 ${base}`, `UA ${navigator.userAgent}`]
  const conn = (navigator as unknown as { connection?: { effectiveType?: string; rtt?: number; downlink?: number } })
    .connection
  if (conn?.effectiveType) {
    lines.push(`网络 ${conn.effectiveType} rtt=${conn.rtt ?? '-'} downlink=${conn.downlink ?? '-'}`)
  }
  try {
    const a = await timeFetch(base + 'api/info', 12000)
    lines.push(`GET api/info → ${a.status} ${a.ms}ms ${a.len}B`)
  } catch (e) {
    lines.push(`GET api/info → 失败 ${(e as Error)?.name || ''} ${(e as Error)?.message || e}`)
  }
  try {
    const b = await timeFetch(base + 'api/session', 12000)
    lines.push(`GET api/session → ${b.status} ${b.ms}ms ${b.len}B`)
  } catch (e) {
    lines.push(`GET api/session → 失败 ${(e as Error)?.name || ''} ${(e as Error)?.message || e}`)
  }
  const s = await probeSSE(base + 'api/event', 8000)
  lines.push(
    `SSE api/event → ${s.opened ? '已建立' : '未建立'} ${s.ms}ms 事件 ${s.events} 个${s.err ? ' · ' + s.err : ''}`
  )
  try {
    await api.clientLog(lines)
    toast.show(t('log_diag_done'), 'success')
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    diagBusy.value = false
  }
}

const logContent = ref('')
const logPath = ref('')
// 后端明确说日志文件不存在（数据目录不可写等）。此时后端仍会给出路径，但页面
// 要提示「文件不可用」，而不是显示一个看着正常的路径加一片空白。
const fileMissing = ref(false)
const loading = ref(true)
// 是否跟随新内容自动滚到底。**唯一判据**：由「自动滚动」按钮切换，也由用户主动上翻/回到底部维护
// （见 onScroll）。不能再由「内容到达时的滚动位置」推断 —— 那样按钮对行为毫无影响。
const stickToBottom = ref(true)
// 程序性滚动到尾部时置位：这次 scroll 事件是我们自己造成的，不能拿它当成「用户回到底部」
// 而恢复跟随（否则用户在内容到达与滚动之间主动上翻的暂停会被立刻冲掉）。
let programmaticScroll = false
let programmaticScrollTimer: ReturnType<typeof setTimeout> | null = null
// 拉取失败提示（区分「没有日志」与「拉不到日志」）。SSE 从未连上、也没收到过任何快照时才有值，
// 已经在显示旧内容的情况下断线不报错（useEventStream 会自动重连，回来后会补发快照）。
const streamDown = ref(false)
const gotSnapshot = ref(false)
const error = computed(() => (streamDown.value && !gotSnapshot.value ? t('log_stream_failed') : ''))

// 导出当前活动日志原文件：浏览器下载后端附件。
function exportLog() {
  if (!logPath.value) {
    toast.show(t('log_not_configured'), 'error')
    return
  }
  const a = document.createElement('a')
  a.href = sseUrl(`/api/logs/download?source=${logSource.value}`)
  a.download = ''
  document.body.appendChild(a)
  a.click()
  a.remove()
}

async function loadArchives() {
  archiveBusy.value = true
  const src = logSource.value
  try {
    const r = await api.logArchives(src)
    if (logSource.value === src) logArchives.value = r.archives || []
  } catch {
    if (logSource.value === src) logArchives.value = []
  } finally {
    archiveBusy.value = false
  }
}

function downloadArchive() {
  const name = selectedArchive.value
  if (!name) return
  const a = document.createElement('a')
  a.href = sseUrl(`/api/logs/archive?source=${logSource.value}&name=${encodeURIComponent(name)}`)
  a.download = ''
  document.body.appendChild(a)
  a.click()
  a.remove()
}

function switchLogSource(src: LogSource) {
  if (src === logSource.value) return
  logSource.value = src
  logContent.value = ''
  logPath.value = ''
  fileMissing.value = false
  gotSnapshot.value = false
  streamDown.value = false
  loading.value = true
  hiddenBefore.value = 0
  selectedArchive.value = ''
  logArchives.value = []
}

const el = ref<HTMLElement | null>(null)

// 日志过大时仅保留尾部，避免渲染超大文本卡顿
const MAX_LEN = 500 * 1024
const MAX_LINES = 2000

// 日志行着色。行格式与后端 logging.go 的约定一致：
//   - `[Console] <时间> [LEVEL] message` → 控制台自己的日志，INFO 用日志区域的默认
//     前景色 / WARN 黄 / ERROR 红；
//   - 其余行（没有 [Console] 前缀）是 opencode 子进程的原样输出 → 固定黄色，
//     内容不做任何加工（后端也是原样透传的）。
//
// 1.0.13 起控制台前缀从 `[OpenCode]` 改成 `[Console]`：同一个日志文件里两类日志并存，
// 旧前缀和服务同名，用户会以为「日志里只有 opencode 的」。旧日志文件（升级前留下的）
// 仍按 [OpenCode] 解析，所以正则两个都认。
// 具体颜色写在 style.css 的 .log-* 里（浅色主题用深一档的语义色），这样底色与行色
// 都跟随主题；这里只给类名，不再写死十六进制颜色。
const CONSOLE_LINE = /^\[(?:Console|OpenCode)\] \d{4}\/\d{2}\/\d{2} \d{2}:\d{2}:\d{2} \[(INFO|WARN|ERROR)\] (.*)$/

// 日志分级 / 分类：
//   - 级别：INFO / WARN / ERROR 来自控制台自己的日志行；opencode 子进程的原样输出
//     没有级别，归为「原始」。
//   - 分类：控制台日志、其中的「[selfcheck] 网络自检」、以及 opencode 服务输出。
// 两者独立筛选（级别 × 分类），便于在大日志里只看错误或只看某一类。
type LogLevel = 'INFO' | 'WARN' | 'ERROR' | 'RAW'
type LogCategory = 'console' | 'selfcheck' | 'opencode'

const LEVELS: LogLevel[] = ['INFO', 'WARN', 'ERROR', 'RAW']
const SOURCES: LogCategory[] = ['console', 'selfcheck', 'opencode']
// 显式映射（不要用字符串拼接），t() 的键是字面量联合类型，拼出来的 string 过不了类型检查
const SOURCE_LABEL = {
  console: 'log_source_console',
  selfcheck: 'log_source_selfcheck',
  opencode: 'log_source_opencode'
} as const

const LEVEL_CLASS: Record<string, string> = {
  INFO: '', // 继承 .log-viewer 的主题前景色
  WARN: 'log-line-warn',
  ERROR: 'log-line-error'
}
const RAW_CLASS = 'log-line-opencode'

const levelOn = ref<Record<LogLevel, boolean>>({ INFO: true, WARN: true, ERROR: true, RAW: true })
const sourceOn = ref<Record<LogCategory, boolean>>({ console: true, selfcheck: true, opencode: true })
const allLevelsOn = computed(() => LEVELS.every((lv) => levelOn.value[lv]))
const allSourcesOn = computed(() => SOURCES.every((src) => sourceOn.value[src]))
const allFiltersOn = computed(() => allLevelsOn.value && allSourcesOn.value)

function toggleLevel(lv: LogLevel) {
  levelOn.value = { ...levelOn.value, [lv]: !levelOn.value[lv] }
}
function enableAllLevels() {
  levelOn.value = { INFO: true, WARN: true, ERROR: true, RAW: true }
}
function toggleSource(src: LogCategory) {
  sourceOn.value = { ...sourceOn.value, [src]: !sourceOn.value[src] }
}
function enableAllFilters() {
  enableAllLevels()
  sourceOn.value = { console: true, selfcheck: true, opencode: true }
}
// 只开了某一项（其余同组全关）——再点它一次就恢复该组全部。
function onlyLevel(lv: LogLevel): boolean {
  return LEVELS.every((x) => levelOn.value[x] === (x === lv))
}
function onlySource(src: LogCategory): boolean {
  return SOURCES.every((x) => sourceOn.value[x] === (x === src))
}
// 点击级别/分类：默认「只看这一项」，再点恢复全部；Ctrl/⌘/Shift 点击仍可多选。
// 之前是纯开关，用户点 ERROR 时以为在「只看 ERROR」，实际把它关掉了，看到空列表。
function soloLevel(lv: LogLevel, ev: MouseEvent) {
  if (ev.ctrlKey || ev.metaKey || ev.shiftKey) {
    toggleLevel(lv)
    return
  }
  if (onlyLevel(lv)) {
    enableAllLevels()
    return
  }
  levelOn.value = { INFO: lv === 'INFO', WARN: lv === 'WARN', ERROR: lv === 'ERROR', RAW: lv === 'RAW' }
}
function soloSource(src: LogCategory, ev: MouseEvent) {
  if (ev.ctrlKey || ev.metaKey || ev.shiftKey) {
    toggleSource(src)
    return
  }
  if (onlySource(src)) {
    sourceOn.value = { console: true, selfcheck: true, opencode: true }
    return
  }
  sourceOn.value = { console: src === 'console', selfcheck: src === 'selfcheck', opencode: src === 'opencode' }
}

interface ParsedLine {
  text: string
  cls: string
  level: LogLevel
  source: LogCategory
}

function parseLine(text: string): ParsedLine {
  const m = CONSOLE_LINE.exec(text)
  if (m) {
    const level = m[1] as 'INFO' | 'WARN' | 'ERROR'
    const body = m[2] || ''
    return {
      text,
      cls: LEVEL_CLASS[level] ?? '',
      level,
      source: body.startsWith('[selfcheck]') ? 'selfcheck' : 'console'
    }
  }
  return { text, cls: RAW_CLASS, level: 'RAW', source: 'opencode' }
}

// 解析 + 计数（计数用于筛选按钮上的数字，避免为了看有没有 ERROR 去逐条翻）
const parsed = computed(() => {
  let c = logContent.value.slice(hiddenBefore.value)
  let truncated = false
  if (c.length > MAX_LEN) {
    c = c.slice(-MAX_LEN)
    // 从行首开始，避免首行被截成半截（会被误判成 opencode 输出）
    const nl = c.indexOf('\n')
    if (nl >= 0) c = c.slice(nl + 1)
    truncated = true
  }
  let ls = c.split('\n')
  if (ls.length > MAX_LINES) {
    ls = ls.slice(-MAX_LINES)
    truncated = true
  }
  const counts: Record<LogLevel, number> = { INFO: 0, WARN: 0, ERROR: 0, RAW: 0 }
  const sourceCounts: Record<LogCategory, number> = { console: 0, selfcheck: 0, opencode: 0 }
  const lines: ParsedLine[] = []
  for (const text of ls) {
    if (!text) {
      lines.push({ text, cls: '', level: 'INFO', source: 'console' })
      continue
    }
    const p = parseLine(text)
    counts[p.level]++
    sourceCounts[p.source]++
    lines.push(p)
  }
  return { truncated, lines, counts, sourceCounts }
})

// 筛选后仍保留原始 text / cls；空行保持空行（不参与筛选）。
// 操作日志是 JSONL，不做级别/分类筛选，原样显示。
const logLines = computed(() => {
  const { truncated, lines, counts, sourceCounts } = parsed.value
  if (logSource.value === 'ops') {
    return { truncated, lines, counts, sourceCounts }
  }
  // 数字必须和「点下去会看到什么」一致：级别上的数字叠加当前分类筛选，
  // 分类上的数字叠加当前级别筛选。否则分类关掉后仍显示「ERROR 1」，
  // 点开却什么都没有。
  const visibleCounts: Record<LogLevel, number> = { INFO: 0, WARN: 0, ERROR: 0, RAW: 0 }
  const visibleSourceCounts: Record<LogCategory, number> = { console: 0, selfcheck: 0, opencode: 0 }
  for (const l of lines) {
    if (!l.text) continue
    if (sourceOn.value[l.source]) visibleCounts[l.level]++
    if (levelOn.value[l.level]) visibleSourceCounts[l.source]++
  }
  return {
    truncated,
    lines: lines.filter((l) => !l.text || (levelOn.value[l.level] && sourceOn.value[l.source])),
    counts: visibleCounts,
    sourceCounts: visibleSourceCounts
  }
})

// 有日志，但被当前筛选全部挡住：给一句明确提示 + 一键重置，
// 不能只留一块空白让用户以为日志丢了。
const filterEmpty = computed(
  () => logSource.value === 'runtime' && parsed.value.lines.length > 0 && logLines.value.lines.length === 0
)

function applySnapshot(snap: { path?: string; source?: LogSource; content?: string; exists?: boolean }) {
  // 切换来源时旧连接的快照可能晚到，不能覆盖新来源的内容。
  if (snap.source && snap.source !== logSource.value) return
  if (snap.path !== undefined) logPath.value = snap.path
  fileMissing.value = snap.exists === false
  gotSnapshot.value = true
  const content = snap.content || ''
  if (content !== logContent.value) {
    logContent.value = content
    // 日志被轮转或清空：偏移失效，恢复全部显示
    if (hiddenBefore.value > content.length) hiddenBefore.value = 0
    // 只有「自动滚动」处于开启状态才跟随；用户暂停后即使新内容到达也保持当前视口
    if (stickToBottom.value) {
      nextTick().then(scrollToBottom)
    }
  }
  loading.value = false
}

// 程序性滚到底：先置标记，让随之而来的 scroll 事件不被误判成用户操作。
// 兜底定时器处理「本来就在底部、scrollTop 没变、浏览器不发 scroll 事件」的情况，
// 避免标记悬挂把之后一次真实的用户滚动吞掉。
function scrollToBottom() {
  const box = el.value
  if (!box) return
  programmaticScroll = true
  box.scrollTop = box.scrollHeight
  if (programmaticScrollTimer) clearTimeout(programmaticScrollTimer)
  programmaticScrollTimer = setTimeout(() => {
    programmaticScroll = false
    programmaticScrollTimer = null
  }, 200)
}

function onScroll() {
  const box = el.value
  if (!box) return
  const atBottom = box.scrollHeight - box.scrollTop - box.clientHeight < 40
  if (programmaticScroll) {
    // 程序滚动命中的就是底部：消费掉这次事件，不改跟随状态
    if (atBottom) {
      programmaticScroll = false
      return
    }
    // 目标不是底部 → 这是一次真实（被排在我们之后）的用户滚动，按用户操作处理
    programmaticScroll = false
  }
  // 用户主动上翻查看历史时暂停自动滚动；回到底部附近时恢复
  stickToBottom.value = atBottom
}

// 清除视图：把当前内容整体折叠掉，只保留之后新产生的行
function clearView() {
  hiddenBefore.value = logContent.value.length
  nextTick().then(() => {
    const box = el.value
    if (box) box.scrollTop = 0
  })
  toast.show(t('log_cleared'), 'success')
}

// 恢复显示被清除的内容
function showAll() {
  hiddenBefore.value = 0
  nextTick().then(() => {
    if (stickToBottom.value) scrollToBottom()
  })
}

// 「自动滚动」按钮：立即生效 —— 切到开启时先滚到底，切到关闭时停止跟随
function toggleStickToBottom() {
  stickToBottom.value = !stickToBottom.value
  if (stickToBottom.value) scrollToBottom()
}

// 通过 SSE 监听后端主动推送，替换 2 秒轮询。
// 用 useEventStream：日志内容长时间不变时后端只发心跳，若连接被反代掐断，
// 重连后会立刻补发一份快照，日志页不会卡在旧内容上不再刷新。
// GET 兜底：SSE 的首帧只有几百字节，经飞牛网关/中继时可能一直被攒着不转发
// （后端已补 64KB 填充，但老版本后端或个别中继仍可能卡住）。一份快照都没收到时
// 用普通请求拉一次，日志页不至于只剩「日志文件不可用」。成功后不再重复：之后的
// 增量靠 SSE；SSE 一直连不上时每次宽限到期再拉一次。
async function loadOnce() {
  if (gotSnapshot.value) return
  const src = logSource.value
  try {
    const r = await api.logs(src)
    if (!gotSnapshot.value && logSource.value === src) applySnapshot(r)
  } catch {
    // 拉不到就保持 SSE 的错误提示，这里不额外弹窗
  }
}

const logStream = useEventStream(
  () => sseUrl(`/api/logs/stream?source=${logSource.value}`),
  {
    log: (data) =>
      applySnapshot(data as { path?: string; source?: LogSource; content?: string; exists?: boolean })
  }
)

// 首帧宽限：EventSource 首次连接需要一点时间，不能一挂载就报「拉不到日志」。
// 宽限内既没连上、也一份快照都没收到 → 判定为「拉不到日志」，页面给可读提示
// （此前 error 永远是空串，该分支不可达，连不上时页面只显示「暂无日志内容」）。
const STREAM_DOWN_GRACE_MS = 8000
let streamDownTimer: ReturnType<typeof setTimeout> | null = null

function armStreamDownCheck() {
  if (streamDownTimer) return
  streamDownTimer = setTimeout(() => {
    streamDownTimer = null
    // 页面在后台时流是**按设计**断开的（useEventStream 的 pauseWhenHidden）：
    // 这时候没连上不是故障，别在回到前台的一瞬间闪一句「拉不到日志」。
    if (document.hidden) return
    if (!logStream.connected.value && !gotSnapshot.value) {
      // 先用 GET 兜一次：拉到了就不算「拉不到日志」
      void loadOnce().then(() => {
        if (!logStream.connected.value && !gotSnapshot.value) streamDown.value = true
      })
    }
  }, STREAM_DOWN_GRACE_MS)
}

// 连上即清除失败提示（重连成功会立刻收到一份快照）；断开则重新开始宽限计时
watch(
  () => logStream.connected.value,
  (up) => {
    if (up) streamDown.value = false
    else armStreamDownCheck()
  }
)

// 来源切换后重新拉取快照与归档列表；SSE 会由 useEventStream 的 url watcher 重建。
watch(logSource, () => {
  void loadOnce()
  void loadArchives()
})

onMounted(() => {
  // 先用普通请求拿一份快照（不依赖 SSE 首帧能否穿过中继），再起流
  void loadOnce()
  void loadArchives()
  logStream.start()
  armStreamDownCheck()
  // 自检要用 runtime.fnosEntryURL 拼 opencode 的实际入口；日志页可能是这次会话的
  // 第一个页面，store 还没加载过配置。没有就补一次（失败时 load 自己会提示）。
  if (!settings.runtime) void settings.load()
})

onBeforeUnmount(() => {
  if (streamDownTimer) clearTimeout(streamDownTimer)
  if (programmaticScrollTimer) clearTimeout(programmaticScrollTimer)
  if (titleClickTimer) clearTimeout(titleClickTimer)
})
</script>

<template>
  <!-- 整页铺满：标题栏与日志卡片各占一段，日志卡片 flex-1 撑满剩余高度（内部 pre 自己滚动）。
       高度式子与终端页一致：移动端扣掉底部导航占用高度（含 iPhone 安全区），桌面端占满视口；
       与 main 的 padding-bottom 相加正好等于一个视口，因此本页自身不产生滚动条。
       标题栏的上下留白与终端页保持一致（各子页面的标题栏因此贴在同一高度上）：
       顶部 pt-3/sm:pt-4（12/16px，同终端页外壳的 pt-3/sm:pt-4）、标题栏下方 gap-3（12px，
       同终端页的 gap-3；标题栏本身各页都是同一张 min-h-14 卡片）；底部维持紧凑的
       pb-4/sm:pb-6，把高度尽量留给日志。横向内缩与限宽 `px-4 sm:px-8 max-w-6xl mx-auto`
       同样与终端页及其他子页面一致（本页的滚动条因此不贴窗口边）。 -->
  <div class="log-page flex flex-col gap-3 px-3.5 sm:px-6 pt-3.5 sm:pt-4 pb-4 sm:pb-6 max-w-[1120px] mx-auto w-full h-[calc(100dvh_-_var(--bottom-nav-h))] md:h-[100dvh]">
    <!-- 页头（图标 + 标题 + 来源切换 + 导出日志；标题栏按钮统一样式：小一号字号 + 细边框 + 不填充底色） -->
    <PageHeader :title="t('logs_title')" :subtitle="t('page_sub_logs')" :icon="icons.logs" @title-click="onTitleClick">
      <div class="flex items-center rounded-md border border-line bg-surface-2 p-0.5 mr-1">
        <button
          class="h-7 rounded px-2.5 text-xs transition-colors"
          :class="logSource === 'runtime' ? 'bg-surface text-ink dark:text-white shadow-sm' : 'text-ink-faint hover:text-ink'"
          @click="switchLogSource('runtime')"
        >{{ t('log_runtime') }}</button>
        <button
          class="h-7 rounded px-2.5 text-xs transition-colors"
          :class="logSource === 'ops' ? 'bg-surface text-ink dark:text-white shadow-sm' : 'text-ink-faint hover:text-ink'"
          @click="switchLogSource('ops')"
        >{{ t('log_operations') }}</button>
      </div>
      <button
        v-if="diagVisible"
        class="g-btn-secondary h-8 px-3 text-xs"
        :disabled="diagBusy"
        @click="runDiag"
      >{{ diagBusy ? t('log_diag_running') : t('log_diag') }}</button>
      <button class="g-btn-secondary h-8 px-3 text-xs" @click="exportLog">{{ t('log_export') }}</button>
    </PageHeader>

    <div v-if="error && !logContent" class="g-card p-8 text-center text-ink-soft dark:text-[#A8B6C9] text-sm">
      {{ error }}
    </div>

    <div v-else class="g-card flex-1 min-h-0 flex flex-col overflow-hidden">
      <div class="flex flex-wrap items-center justify-between gap-2.5 border-b border-line px-4 py-3 shrink-0">
        <div class="flex min-w-0 flex-wrap items-center gap-2">
          <span class="g-badge g-badge-neutral max-w-full truncate font-mono">{{ !logPath || fileMissing ? t('log_no_file') : logPath }}</span>
          <span class="g-badge g-badge-ok">{{ t('log_retention_badge') }}</span>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <select
            v-model="selectedArchive"
            class="g-input h-8 max-w-[12rem] !py-0 px-2 text-[12px]"
            :disabled="archiveBusy || logArchives.length === 0"
            :title="t('log_archive_hint')"
          >
            <option value="">{{ t('log_archive_placeholder') }}</option>
            <option v-for="a in logArchives" :key="a.name" :value="a.name">{{ a.name }}</option>
          </select>
          <button
            class="g-btn-secondary h-8 px-2.5 text-xs"
            :disabled="!selectedArchive"
            @click="downloadArchive"
          >{{ t('log_archive_download') }}</button>
          <button class="g-btn-ghost text-xs" @click="clearView">{{ t('log_clear_view') }}</button>
          <!-- 始终占位，只在有被清除内容时显示：避免点击「清除/显示全部」时
               按钮出现或消失，导致页头换行、其他按钮位移。 -->
          <button
            class="g-btn-ghost text-xs"
            :class="{ invisible: hiddenBefore === 0 }"
            :disabled="hiddenBefore === 0"
            :aria-hidden="hiddenBefore === 0"
            :title="t('log_show_all_hint')"
            @click="showAll"
          >{{ t('log_show_all') }}</button>
        </div>
      </div>
      <!-- 运行日志：级别 × 分类两组筛选。单击只看该项（再点恢复该类全部），
           Ctrl/⌘ 单击可多选；按钮数字叠加另一组筛选，和点下去看到的内容一致。
           操作日志是 JSONL，不做筛选，给一行说明。 -->
      <div v-if="logSource === 'runtime'" class="flex flex-col gap-2 border-b border-line px-4 py-2.5 shrink-0">
        <div class="flex flex-wrap items-center gap-2">
          <button
            class="rounded-full border px-2.5 h-6 text-[11px] font-mono transition-colors"
            :class="allFiltersOn ? 'border-brand bg-brand-soft text-brand' : 'border-line text-ink-faint'"
            :title="t('log_filter_reset_hint')"
            @click="enableAllFilters"
          >{{ t('log_all') }}</button>
          <button
            v-for="lv in LEVELS"
            :key="lv"
            class="rounded-full border px-2.5 h-6 text-[11px] font-mono transition-colors"
            :class="levelOn[lv]
              ? 'border-brand bg-brand-soft text-brand'
              : 'border-line text-ink-faint line-through'"
            :title="t('log_filter_hint')"
            :aria-pressed="levelOn[lv]"
            @click="soloLevel(lv, $event)"
          >{{ lv === 'RAW' ? t('log_level_raw') : lv }} {{ logLines.counts[lv] }}</button>
          <label class="ml-auto inline-flex items-center gap-1.5 text-[11px] text-ink-faint cursor-pointer select-none">
            <span>{{ t('log_auto_scroll') }}</span>
            <span class="relative inline-flex items-center">
              <input type="checkbox" class="sr-only peer" :checked="stickToBottom" @change="toggleStickToBottom()">
              <span class="w-9 h-5 rounded-full bg-line peer-checked:bg-brand transition-colors"></span>
              <span class="absolute left-0.5 top-0.5 w-4 h-4 rounded-full bg-white transition-transform peer-checked:translate-x-4"></span>
            </span>
          </label>
        </div>
        <div class="flex items-center gap-1.5 flex-wrap">
          <span class="text-[11px] text-ink-faint mr-1">{{ t('log_source') }}</span>
          <button
            v-for="src in SOURCES"
            :key="src"
            class="rounded-full border px-2.5 h-6 text-[11px] transition-colors"
            :class="sourceOn[src]
              ? 'border-brand bg-brand-soft text-brand'
              : 'border-line text-ink-faint line-through'"
            :title="t('log_filter_hint')"
            :aria-pressed="sourceOn[src]"
            @click="soloSource(src, $event)"
          >{{ t(SOURCE_LABEL[src]) }} {{ logLines.sourceCounts[src] }}</button>
        </div>
        <div
          v-if="filterEmpty"
          class="flex flex-wrap items-center gap-2 rounded-md border border-warning/30 bg-warning/10 px-3 py-2 text-[11.5px] text-warning-ink"
        >
          <span>{{ t('log_filter_empty') }}</span>
          <button
            class="rounded border border-warning/40 px-2 py-0.5 text-[11px] hover:bg-warning/10"
            @click="enableAllFilters"
          >{{ t('log_filter_reset') }}</button>
        </div>
      </div>
      <div v-else class="px-4 py-3 border-b border-line shrink-0">
        <div class="rounded-md border border-info/30 bg-info-soft px-3 py-2 text-[11.5px] leading-relaxed text-info">
          {{ t('log_ops_hint') }}
        </div>
      </div>
      <!-- 日志内容（只有这一块允许拖选复制；上面的日志路径与「自动滚动」状态刻意不放）。
           逐行着色：等级见 logLines；opencode 子进程输出固定黄色。
           底色与行色都由 style.css 的 .log-viewer / .log-line-* 提供，跟随主题
           （浅色主题浅底深字，暗色主题深底浅字）；截断提示沿用 WARN 黄。 -->
      <pre
        ref="el"
        @scroll="onScroll"
        class="log-viewer select-text flex-1 min-h-0 overflow-auto p-4 text-xs leading-5 font-mono whitespace-pre-wrap break-all m-0"
      ><span v-if="!logLines.lines.length && !filterEmpty">{{ t('log_empty') }}</span><template v-else-if="logLines.lines.length"><span v-if="logLines.truncated" class="block log-line-warn">{{ t('log_truncated') }}</span><span v-for="(l, i) in logLines.lines" :key="i" :class="[l.cls, 'block']">{{ l.text }}</span></template></pre>
    </div>
  </div>
</template>
