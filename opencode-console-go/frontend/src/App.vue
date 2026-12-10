<script setup lang="ts">
import { RouterView, useRoute } from 'vue-router'
import { computed, ref, watch, onMounted, onBeforeUnmount } from 'vue'
import { useTheme } from '@/composables/useTheme'
import { useI18n } from '@/composables/useI18n'
import { useKeyboardInset } from '@/composables/useKeyboardInset'
import { applySidebarInstance, useSidebarCollapsed, setSidebarCollapsed } from '@/composables/useSidebarCollapsed'
import Toast from '@/components/Toast.vue'
import AboutDialog from '@/components/AboutDialog.vue'
import WorkspaceSetupGate from '@/components/WorkspaceSetupGate.vue'
import router from './router'
import { icons } from '@/utils/icons'
import { storeToRefs } from 'pinia'
import { useSettingsStore } from '@/stores/settings'
import { api } from '@/serverapi'

const route = useRoute()
const { t, locale, setLocale } = useI18n()
const { themeMode, cycleTheme } = useTheme() // 初始化/跟随系统主题 + 侧边栏主题切换

// 侧栏/移动头部的服务状态：概览页的 SSE 会持续更新 store，其它页面靠这一次快照。
const settingsStore = useSettingsStore()
const { status } = storeToRefs(settingsStore)
const running = computed(() => status.value?.running !== false)
const proxyPort = computed(() => status.value?.proxyPort ?? '—')
const appVersion = __APP_VERSION__
const aboutVisible = ref(false)
// 桌面侧边栏折叠为仅图标（md 及以上；移动端一直是底部导航）。
const sidebarCollapsed = useSidebarCollapsed()
function toggleSidebar() {
  setSidebarCollapsed(!sidebarCollapsed.value)
}
// 首次安装必须先选工作目录；之后配置锁定，不再提供修改/删除入口。
const workspaceChecked = ref(false)
const workspaceReady = ref(false)

async function checkWorkspaceSetup() {
  try {
    const ws = await api.workspace()
    workspaceReady.value = !!ws.path
  } catch {
    // 读不到状态时不挡住整个控制台，避免后端短暂不可用时连日志都看不了。
    workspaceReady.value = true
  } finally {
    workspaceChecked.value = true
  }
}

function onWorkspaceReady() {
  // 首次选择后整页重载，让概览/目录/OpenCode 设置都拿到新的工作目录状态。
  window.location.reload()
}
// 顶栏遥测：是否有新版本；由 App 首次拉取 + UpdateSection 检查后通过事件同步。
const hasUpdate = ref(false)
const nowMs = ref(Date.now())
let telemetryTimer: number | null = null

async function loadUpdateBadge() {
  try {
    const s = await api.updateStatus()
    hasUpdate.value = !!s.opencode?.hasUpdate
  } catch {
    /* 顶栏提示失败不影响主界面 */
  }
}

// 「运行时间」用 startedAt 在本机累计，避免只靠 SSE 快照导致停在同一秒。
// 顶栏是运行状态的持续指示，精确到秒；超过一天时用「N 天 HH:MM:SS」，
// 否则直接用 HH:MM:SS。秒数由下面的 1s 定时器推进，不依赖 SSE 推送频率。
const uptimeLabel = computed(() => {
  if (!status.value?.running || !status.value.startedAt) return '—'
  const started = Date.parse(status.value.startedAt)
  if (!Number.isFinite(started)) return '—'
  const sec = Math.max(0, Math.floor((nowMs.value - started) / 1000))
  const days = Math.floor(sec / 86400)
  const pad = (n: number) => String(n).padStart(2, '0')
  const clock = `${pad(Math.floor((sec % 86400) / 3600))}:${pad(Math.floor((sec % 3600) / 60))}:${pad(sec % 60)}`
  if (!days) return clock
  return locale.value === 'zh' ? `${days} 天 ${clock}` : `${days}d ${clock}`
})
// 控制台插件：决定侧边栏显示哪些页签（例如供应商插件出现「模型供应商」入口）。
// 「目录」页签自 2.3.14 起是控制台自带能力，不再由插件门控（见下方 nav）。

// 软键盘遮挡量（--kb-inset）：底部导航栏据此抬到键盘之上，
// 否则固定底栏会停在键盘背后（见 composable 内的说明）。
useKeyboardInset()

// 导航项：label 用 i18n 翻译。用 as const 固定 icon 为字面量联合类型，
// 模板里 icons[item.icon] 才能被 vue-tsc 正确推导（否则 icon 退化为 string）。
// 顺序与预览主题 2 一致：概览 / OpenCode / 目录 / 日志 / 设置。
const allNav = [
  { name: 'overview', labelKey: 'nav_overview', icon: 'overview' },
  // OpenCode 服务本身的设置（端口 / 局域网直连 / 工作目录 / 配对设备），
  // 与控制台的「设置」（主题、语言、鉴权、镜像源…）分开，避免两类东西混在一页。
  { name: 'ocsettings', labelKey: 'nav_oc_settings', icon: 'settings' },
  { name: 'directory', labelKey: 'nav_directory', icon: 'folder' },
  { name: 'logs', labelKey: 'nav_logs', icon: 'terminal' },
  { name: 'settings', labelKey: 'nav_settings', icon: 'sliders' }
] as const

// 目录页是控制台自带能力（授权共享目录、备份/恢复、添加目录、设为 opencode 工作目录），
// 恒常显示。终端功能已整体移除，不再有 terminal 导航项。
const nav = allNav

// 当前子页面：优先 URL 查询参数，否则固定为概览页。
// 「打开时的默认页面」设置已移除：控制台打开就是概览，页面切换只走 ?view=。
const current = computed(() => {
  const q = typeof route.query.view === 'string' ? route.query.view : ''
  if (q && nav.some((n) => n.name === q)) return q
  return 'overview'
})

// 控制台 HTML 标题随子页面切换动态显示（只显示子页面标题，如“概览/设置”，无前缀）
watch(
  [current, () => locale.value],
  () => {
    const item = nav.find((n) => n.name === current.value)
    document.title = item ? t(item.labelKey) : ''
  },
  { immediate: true }
)

// 子页面统一在 / 路径下通过 ?view= 切换；用 replace 避免产生历史记录。
function navigate(name: string) {
  router.replace({ path: '/', query: { view: name } })
}

let appliedDefault = false
// URL 未指定子页面时补上 ?view=overview（让地址栏始终反映当前子页面）。
// 必须等 `router.isReady()` 再判断：初始导航（含子页面懒加载 chunk）解析完成之前
// `route.query` 还是 START_LOCATION 的空 Query —— 那时判断会把 `?view=logs`
// 这类直达链接（含 /logs、/terminal 旧路径的 302 目标）覆盖成概览。
// isReady() 在初始导航失败时会 reject（chunk 取不到等），那种情况下保持现状即可，别抛未处理拒绝。
function applyDefaultView() {
  if (appliedDefault) return
  appliedDefault = true
  if (!route.query.view) {
    router.replace({ path: '/', query: { view: 'overview' } })
  }
}

// ===== 图标：统一放在 utils/icons.ts（侧边栏与子页面标题栏共用同一套） =====

// 主题图标与提示文案随当前模式变化：light=太阳 / dark=月亮 / system=显示器
const themeIcon = computed(() => (themeMode.value === 'dark' ? icons.moon : icons.sun))
// 用一张字面量表把 ThemeMode 映射到 i18n key：`'theme_' + mode` 会被 TS 推成 string，
// 在 t() 收窄为 I18nKey 之后无法通过类型检查。
const THEME_TITLE_KEYS = {
  light: 'theme_light',
  dark: 'theme_dark'
} as const
const themeTitle = computed(() => t(THEME_TITLE_KEYS[themeMode.value]))

// 语言切换：点击在 中文 ↔ English 之间循环（与设置页语言选择共享同一 locale）
function cycleLanguage() {
  setLocale(locale.value === 'zh' ? 'en' : 'zh')
}
// 语言提示文案：显示当前语言名
const languageTitle = computed(() => t(locale.value === 'zh' ? 'lang_zh' : 'lang_en'))

// 阻止浏览器后退/滑动返回切换子页面
onMounted(() => {
  void checkWorkspaceSetup()
  // 打开时一律先到概览页；带 ?view= 的直达链接由 current/applyDefaultView 保留。
  router.isReady().then(applyDefaultView, () => {})

  // 侧栏状态点需要一份初始快照；概览页的 SSE 到达后会继续覆盖它。
  if (!status.value) {
    api.opencodeStatus().then((s) => { status.value = s }).catch(() => {})
  }
  // 侧栏折叠偏好的存储键要带安装实例 ID：卸载「删除全部」后重装 = 新实例 = 默认展开。
  api.settings()
    .then((p) => applySidebarInstance(p.uiInstance || '', !!p.uiInheritPrefs))
    .catch(() => {})
  // 顶栏「有新版本」：首次拉一次，之后由 UpdateSection 检查/加载后广播事件更新。
  void loadUpdateBadge()
  const onUpdateStatus = (ev: Event) => {
    const detail = (ev as CustomEvent<{ hasUpdate?: boolean }>).detail
    if (typeof detail?.hasUpdate === 'boolean') hasUpdate.value = detail.hasUpdate
  }
  window.addEventListener('opencode-update-status', onUpdateStatus)
  // 顶栏运行时间按秒走表：SSE 只负责 running/startedAt，秒数不能等下一次推送。
  telemetryTimer = window.setInterval(() => { nowMs.value = Date.now() }, 1_000)
  onBeforeUnmount(() => {
    window.removeEventListener('opencode-update-status', onUpdateStatus)
    if (telemetryTimer !== null) {
      window.clearInterval(telemetryTimer)
      telemetryTimer = null
    }
  })

  // 用 replace 切换子页面，URL 始终保持在 / 路径下；兜底处理浏览器后退/手势，
  // 若触发 popstate 则把当前子页面重新压回，阻断切页
  const blockBack = () => {
    router.replace({ path: '/', query: { view: current.value } })
  }
  window.addEventListener('popstate', blockBack)
  onBeforeUnmount(() => {
    window.removeEventListener('popstate', blockBack)
  })

  // 全局禁止鼠标「按住拖动」触发原生拖拽：控制台是应用式 UI，拖动任何东西都不该冒出
  // 浏览器的半透明拖拽快照（最典型的是拖内联 SVG 图标 —— Chromium 把内联 <svg> 当图片
  // 一样可拖，而整个控制台到处是 v-html 注入的图标）。这里在**捕获阶段**拦掉 dragstart，
  // 比逐个元素写 draggable="false" 可靠：新加的元素自动生效。
  //
  // 只拦 dragstart，不碰 dragover/drop —— 从系统里拖文件进页面（将来若做拖放上传）不受影响；
  // 将来要加拖拽排序之类的功能，给对应元素标上 data-allow-drag 即可放行。
  const blockDrag = (ev: DragEvent) => {
    const target = ev.target as HTMLElement | null
    if (target && typeof target.closest === 'function' && target.closest('[data-allow-drag]')) return
    ev.preventDefault()
  }
  document.addEventListener('dragstart', blockDrag, true)
  onBeforeUnmount(() => {
    document.removeEventListener('dragstart', blockDrag, true)
  })
})
</script>

<template>
  <div class="min-h-screen telemetry-shell bg-bg dark:bg-[#090B10] text-ink dark:text-[#F8FAFC] transition-colors">
    <Toast />
    <WorkspaceSetupGate
      v-if="workspaceChecked && !workspaceReady"
      @done="onWorkspaceReady"
    />
    <!-- ===== 桌面端：左侧边栏 (md 及以上) =====
         展开 244px / 折叠 88px（仅图标）。宽度变化与 main 的左侧留白保持同一个值；
         折叠偏好存 localStorage，见 useSidebarCollapsed。 -->
    <aside
      class="hidden md:flex fixed inset-y-0 left-0 bg-sidebar border-r border-line flex-col z-10 overflow-hidden pt-4 pb-3.5 transition-[width] duration-200"
      :class="sidebarCollapsed ? 'w-[88px] px-2' : 'w-[244px] px-3'"
    >
      <!-- 品牌：36px 渐变方块 + 标题 + 版本副标题；折叠时只留方块，并把展开按钮放在它下面 -->
      <div class="flex items-center gap-2.5 px-0.5 pt-1.5 pb-4 shrink-0" :class="sidebarCollapsed ? 'flex-col' : ''">
        <span class="w-9 h-9 rounded-md bg-[linear-gradient(135deg,var(--color-brand),var(--color-brand-2))] text-brand-fg flex items-center justify-center shrink-0">
          <span class="w-5 h-5 inline-block" v-html="icons.terminal"></span>
        </span>
        <span v-if="!sidebarCollapsed" class="min-w-0 flex flex-col items-start whitespace-nowrap">
          <span class="font-display text-[15px] font-bold leading-tight text-ink">OpenCode 控制台</span>
          <span class="text-[11.5px] leading-tight text-ink-faint mt-0.5">v{{ appVersion }} · fnOS</span>
        </span>
        <!-- 折叠 / 展开：展开时在品牌行右侧，折叠时在 logo 下方居中 -->
        <button
          class="w-7 h-7 shrink-0 flex items-center justify-center rounded-md border border-line bg-surface text-ink-faint transition-colors hover:text-ink hover:border-line-strong hover:bg-surface-hover active:scale-95"
          :class="sidebarCollapsed ? 'mx-auto mt-1' : 'ml-auto'"
          :title="sidebarCollapsed ? t('sidebar_expand') : t('sidebar_collapse')"
          :aria-label="sidebarCollapsed ? t('sidebar_expand') : t('sidebar_collapse')"
          @click="toggleSidebar"
        >
          <span class="w-4 h-4 inline-block" v-html="sidebarCollapsed ? icons.chevronRight : icons.chevronLeft"></span>
        </button>
      </div>

      <!-- 导航：激活项淡绿底 + 左侧 3px 竖条，顺序照预览 -->
      <nav class="flex-1 min-h-0 overflow-y-auto flex flex-col gap-1">
        <button v-for="item in nav" :key="item.name" @click="navigate(item.name)"
          class="relative w-full min-h-[42px] flex items-center rounded-md py-2.5 text-[13.5px] font-medium transition-colors"
          :class="[current === item.name
            ? 'bg-brand-soft text-brand font-semibold'
            : 'text-ink-soft hover:bg-surface-hover hover:text-ink', sidebarCollapsed ? 'justify-center px-0' : 'gap-[11px] px-3']"
          :title="t(item.labelKey)" :aria-label="t(item.labelKey)">
          <span v-if="current === item.name" class="absolute left-0 top-2 bottom-2 w-[3px] rounded-[2px] bg-brand"></span>
          <span class="w-5 h-5 flex-shrink-0 inline-block" v-html="icons[item.icon]"></span>
          <span v-if="!sidebarCollapsed" class="whitespace-nowrap">{{ t(item.labelKey) }}</span>
        </button>
      </nav>

      <!-- 底部：服务状态卡 + 外观 / 语言 / 关于 -->
      <div class="mt-3 pt-3 border-t border-line flex flex-col gap-2 shrink-0">
        <div
          v-if="!sidebarCollapsed"
          class="flex items-center justify-between gap-2 rounded-md border border-line bg-surface-2 px-[11px] py-[9px] text-xs"
        >
          <span class="inline-flex items-center gap-1.5 text-ink-soft min-w-0">
            <span class="w-1.5 h-1.5 rounded-full shrink-0" :class="running ? 'bg-success' : 'bg-danger'"></span>
            <span class="truncate">{{ running ? t('sidebar_status_running') : t('sidebar_status_stopped') }}</span>
          </span>
          <span class="font-mono text-[10px] text-ink-faint shrink-0">:{{ proxyPort }}</span>
        </div>
        <!-- 折叠态只留状态点；完整状态与端口在 title 里 -->
        <div
          v-else
          class="flex items-center justify-center rounded-md border border-line bg-surface-2 py-2"
          :title="(running ? t('sidebar_status_running') : t('sidebar_status_stopped')) + ' :' + proxyPort"
        >
          <span class="w-1.5 h-1.5 rounded-full" :class="running ? 'bg-success' : 'bg-danger'"></span>
        </div>
        <div class="flex gap-1.5" :class="sidebarCollapsed ? 'flex-col' : ''">
          <button
            class="h-8 flex items-center justify-center rounded-md border border-line bg-surface text-ink-soft text-xs font-medium transition-colors hover:text-ink hover:border-line-strong hover:bg-surface-hover active:scale-95"
            :class="sidebarCollapsed ? 'w-full' : 'flex-1 gap-1.5'"
            :title="themeTitle" @click="cycleTheme">
            <span class="w-4 h-4 flex-shrink-0 inline-block" v-html="themeIcon"></span>
            <span v-if="!sidebarCollapsed">{{ t('sidebar_theme') }}</span>
          </button>
          <button
            class="h-8 flex items-center justify-center rounded-md border border-line bg-surface text-ink-soft text-xs font-medium transition-colors hover:text-ink hover:border-line-strong hover:bg-surface-hover active:scale-95"
            :class="sidebarCollapsed ? 'w-full' : 'flex-1 gap-1.5'"
            :title="languageTitle" @click="cycleLanguage">
            <span class="w-4 h-4 flex-shrink-0 inline-block" v-html="icons.globe"></span>
            <span v-if="!sidebarCollapsed">{{ t('sidebar_language') }}</span>
          </button>
          <button
            class="h-8 flex items-center justify-center rounded-md border border-line bg-surface text-ink-soft text-xs font-medium transition-colors hover:text-ink hover:border-line-strong hover:bg-surface-hover active:scale-95"
            :class="sidebarCollapsed ? 'w-full' : 'flex-1 gap-1.5'"
            :title="t('about_title')" @click="aboutVisible = true">
            <span class="w-4 h-4 flex-shrink-0 inline-block" v-html="icons.info"></span>
            <span v-if="!sidebarCollapsed">{{ t('sidebar_about') }}</span>
          </button>
        </div>
      </div>
    </aside>

    <AboutDialog v-model:visible="aboutVisible" />

    <!-- ===== 移动端：底部导航栏 (小于 md) =====
         每项是「图标 + 下方标签」的竖排：标签固定 12px（text-xs），24px 图标 + 2px 间隙
         + 16px 行高 = 42px，48px 按钮内仍有余量 —— 加标签**不需要**抬高底栏，也就不会
         牵动 main 那条 `100dvh - var(--bottom-nav-h)` 算式。
         box-sizing: border-box 下 padding-bottom 由安全区吃掉，内容仍居中在安全区之上；
         左右安全区（横屏刘海）一并留出，避免图标贴边或被遮挡。
         **宽度用 flex-auto**（不再固定 w-12）：按钮先按内容占位、余量再均分，12px 的
         英文标签才挤得进 —— 六项文字合计 292px，加 5×4px gap 与左右各 4px 内边距正好
         320px，等于最窄的机型；375px 上每项还能再分到 ~9px 的余量。标签上的
         `tracking-tight`（0.025em）就是用字距换这几十像素的，字号仍是 12px。
         万一某平台字体更宽，`min-w-0` + `truncate` 让超出的那一项以省略号收尾，全名
         仍在 `title` / `aria-label` 上。
         间距 gap-1（sm 以上 18px）：再压到 2px 以内六个标签会连成一串，反而更难读。
         bottom 恒为 0：底栏必须稳稳贴底 —— 拖动页面时地址栏伸缩会让视口高度变化，
         一旦拿视口量当偏移量，底栏就会上下乱窜。键盘弹起时整条底栏由 style.css 的
         html[data-kb] 规则隐去，主内容区贴合键盘。 -->
    <nav
      class="mobile-bottom-nav flex md:hidden fixed bottom-0 left-0 right-0 bg-sidebar/95 backdrop-blur-md border-t border-line items-stretch justify-around z-10 gap-1"
      style="height: var(--bottom-nav-h); padding: 6px 6px calc(6px + env(safe-area-inset-bottom));">
      <button v-for="item in nav" :key="item.name" @click="navigate(item.name)"
        class="relative flex flex-1 min-w-0 min-h-12 flex-col items-center justify-center gap-[3px] rounded-md text-[11px] font-medium transition-colors active:scale-90 cursor-pointer"
        :class="current === item.name ? 'text-brand font-semibold' : 'text-ink-faint hover:bg-surface-hover'"
        :title="t(item.labelKey)" :aria-label="t(item.labelKey)">
        <span class="w-6 h-6 inline-block shrink-0" v-html="icons[item.icon]"></span>
        <span class="w-full text-center tracking-tight truncate">{{ t(item.labelKey) }}</span>
      </button>
    </nav>

    <!-- ===== 主内容区域 =====
         移动端（<md）这里是**页面唯一的滚动容器**：高度 = 可视视口高 − 底栏占用高度、
         `overflow-y: auto`。原因是滚动条归属滚动容器 —— 若仍让文档滚动，滚动条贯穿整个
         视口，滑到底时（overlay 滚动条同样）会压在 fixed 底栏上；把滚动收进底栏上沿后，
         滚动条自然止于底栏上方。配套约束：
           · `100dvh` 与 LogView 自算高度的式子保持一致（键盘弹起时
             --bottom-nav-h 归零，main 随之变成整屏）；
           · 底部预留只剩键盘遮挡高度（--kb-inset）—— 移动端内容不再压在底栏下面，
             不需要再为底栏留白；
           · [data-scroll-lock] 是给 useBodyScrollLock 的锚点：弹窗打开时要连它一起冻住
             （锁文档对元素级滚动容器无效）；桌面端 main 是 overflow: visible，会被跳过；
           · 桌面端（md 起）恢复文档滚动：h-auto + overflow-visible。
         左侧留白 = 侧边栏宽度：展开 244px、折叠 88px，与 aside 的宽度严格对应，
         两侧必须同步改。 -->
    <main
      data-scroll-lock
      class="pl-0 h-[calc(100dvh_-_var(--bottom-nav-h))] overflow-y-auto pb-[var(--kb-inset,0px)] md:h-auto md:overflow-visible md:pb-0 transition-[padding] duration-200"
      :class="sidebarCollapsed ? 'md:pl-[88px]' : 'md:pl-[244px]'"
    >
      <!-- 移动端品牌头：与预览主题 2 的 .mobile-header 对应 -->
      <header class="md:hidden sticky top-0 z-30 flex items-center justify-between gap-3 border-b border-line bg-sidebar/95 px-4 py-2.5 backdrop-blur-md">
        <div class="flex items-center gap-2.5 min-w-0">
          <span class="w-[30px] h-[30px] rounded-md bg-[linear-gradient(135deg,var(--color-brand),var(--color-brand-2))] text-brand-fg flex items-center justify-center shrink-0">
            <span class="w-4 h-4 inline-block" v-html="icons.terminal"></span>
          </span>
          <div class="min-w-0">
            <div class="text-[14.5px] font-bold leading-tight text-ink truncate">OpenCode 控制台</div>
            <div class="flex items-center gap-1.5 text-[11px] text-ink-faint leading-tight">
              <span class="w-1.5 h-1.5 rounded-full" :class="running ? 'bg-success' : 'bg-danger'"></span>
              <span class="truncate">{{ running ? t('oc_running') : t('oc_stopped') }}</span>
              <span class="font-mono">· v{{ appVersion }}</span>
            </div>
          </div>
        </div>
      </header>

      <!-- 全局遥测条：只属于极客仪表盘主题，桌面端常驻在内容区顶部 -->
      <div class="hidden md:flex items-center gap-4 border-b border-line bg-surface px-6 lg:px-8 py-1.5 font-mono text-[11px] text-ink-faint">
        <span class="inline-flex items-center gap-1.5 whitespace-nowrap" :class="status ? (status.running ? 'text-success-ink' : 'text-danger-ink') : ''">
          <span class="t-live-dot" :class="status && !status.running ? '!bg-danger' : ''"></span>
          {{ status ? (status.running ? t('oc_running') : t('oc_stopped')) : '—' }}
        </span>
        <span class="h-3 w-px bg-line shrink-0 hidden lg:block"></span>
        <span class="whitespace-nowrap hidden lg:inline">opencode <span class="text-ink-soft">v{{ status?.version || '—' }}</span></span>
        <span class="h-3 w-px bg-line shrink-0 hidden lg:block"></span>
        <span class="whitespace-nowrap hidden lg:inline">{{ t('opencode_uptime') }} <span class="text-ink-soft">{{ uptimeLabel }}</span></span>
        <button
          v-if="hasUpdate"
          class="g-badge g-badge-warn shrink-0"
          :title="t('update_available')"
          @click="navigate('overview')"
        >{{ t('update_available') }}</button>
        <span class="ml-auto inline-flex items-center gap-1.5 whitespace-nowrap text-success-ink">
          <span class="t-live-dot"></span>{{ t('telemetry_live') }} · 2s
        </span>
      </div>

      <KeepAlive>
        <RouterView />
      </KeepAlive>
    </main>
  </div>
</template>