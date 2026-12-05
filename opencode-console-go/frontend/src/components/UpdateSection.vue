<script setup lang="ts">
import { computed, defineAsyncComponent, onActivated, onBeforeUnmount, onDeactivated, onMounted, ref, watch } from 'vue'
import { api, type ServerVersions, type UpdateStatus } from '@/serverapi'
import { useToastStore } from '@/stores/toast'
import { useSettingsStore } from '@/stores/settings'
import { uiErrText, uiText, useI18n } from '@/composables/useI18n'
import { icons } from '@/utils/icons'

// 版本列表弹窗按需加载：它连同 marked（更新日志的 Markdown 渲染）原本都打进概览页的
// chunk，而用户可能整场都不打开它。改为异步组件后，OverviewView 的 chunk 明显变小。
//
// **只加 defineAsyncComponent 不够**：异步组件一旦被渲染（哪怕内部 v-if 不显示）
// 就会立刻加载。因此模板里用 mounted 标记控制首次挂载 —— 否则请求一个不少，
// 只是把静态 import 换成了异步请求。
//
// **必须给 onError**：chunk 取不到时 Vue 只把 error 记在内部、组件保持挂载并渲染空白，
// 而父组件的 mounted 标记仍为 true —— 本会话这个弹窗就再也打不开了（只能整页刷新）。
// 这里把标记置回 false，下次点开就是一次全新的加载。
const ServerVersionsDialog = defineAsyncComponent({
  loader: () => import('@/components/ServerVersionsDialog.vue'),
  onError: (_error, _retry, fail) => {
    onDialogLoadError()
    fail()
  }
})

// 概览页「部署版本」卡片：opencode 服务的当前版本、检查更新入口与版本列表弹窗。
//
// 控制台自身的版本不在这里展示，也不支持就地自我更新：升级只走 fpk 安装包。
// opencode 服务是本机多版本（npm install 到 `<数据目录>/server/<版本>`，可下载/删除/切换），
// 弹窗见 ServerVersionsDialog.vue。
//
// 本组件是版本列表与安装状态的**唯一数据源**：状态用 GET 拉取，
// 安装进行中按 1.5s 轮询；子弹窗只收 props、只发意图事件。
const toast = useToastStore()
// 切换 opencode 版本会停旧进程、起新进程：首页的服务卡片按钮（启动/停止/重启）由
// settings store 的 status 决定，切换后必须主动拉一次，不能等下一次 SSE 推送。
const settingsStore = useSettingsStore()
const { t } = useI18n()

// 后端推送的更新状态。本地版本号由 `/api/update/status` 统一提供。
const opencodeStatus = ref<UpdateStatus>({ kind: 'opencode', localVersion: '', latestVersion: '', hasUpdate: false, checkedAt: '', releaseNotes: '' })
// opencode 服务版本快照（可选版本列表 + 已安装 + 选中 + 安装进度）。
const serverVersions = ref<ServerVersions | null>(null)

// 是否正在“检查更新”
const checking = ref<Record<'opencode', boolean>>({ opencode: false })

// 异步弹窗的 chunk 加载失败：把 mounted 标记置回 false —— 否则组件会带着内部的
// error 状态一直挂着（渲染空白），本会话该弹窗再也打不开。置回后下次点开就是一次
// 全新的加载；同时给一句可读提示，别让用户以为「按钮坏了」。
function onDialogLoadError() {
  serverDialogMounted.value = false
  serverDialogVisible.value = false
  toast.show(t('dialog_load_failed'), 'error')
}

// --- opencode 服务版本弹窗 ---
const serverDialogVisible = ref(false)
const serverDialogMounted = ref(false)
const serverLoading = ref(false)

// openServerDialog 打开 opencode 版本列表：先用后端快照兜底显示，同时**强制刷新一次**。
// 列表会随上游发版变化，缓存可能是几分钟前的；有旧快照时先显示旧数据、刷新后替换，
// 不会白屏。用户明确要求「打开就刷新」，所以不再判断 serverVersions 是否为空。
async function openServerDialog() {
  serverDialogMounted.value = true
  serverDialogVisible.value = true
  await refreshServerVersions(true)
}

// refreshServerVersions 拉取版本列表；force 为 true 时强制联网刷新镜像源列表。
async function refreshServerVersions(force: boolean) {
  serverLoading.value = true
  try {
    const res = await api.opencodeVersions(force)
    serverVersions.value = res.server
    // opencode 版本与选中状态同时影响版本行与红点，这里顺带同步一次状态。
    const snap = await api.updateStatus()
    merge(snap)
    if (installInProgress(serverVersions.value)) startInstallPolling()
  } catch (e) {
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
  } finally {
    serverLoading.value = false
  }
}

// 安装/取消/删除是写操作：成功后主动 GET 一次状态与版本列表；安装进行中再按
// 1.5s 轮询 /api/update/status，直到进入 done/error/取消等终态。
// 不再依赖常驻的 /api/update/stream：远程访问时小帧会被网关攒住，列表和进度反而
// 不能及时更新。
const INSTALL_POLL_MS = 1500
let installPollTimer: number | null = null

function installInProgress(st: ServerVersions | null): boolean {
  const inst = st?.install
  if (!inst || inst.cancelled) return false
  const phase = inst.phase || ''
  return phase !== '' && phase !== 'done' && phase !== 'error'
}

function stopInstallPolling() {
  if (installPollTimer !== null) {
    clearTimeout(installPollTimer)
    installPollTimer = null
  }
}

function startInstallPolling() {
  stopInstallPolling()
  const tick = async () => {
    installPollTimer = null
    try {
      const snap = await api.updateStatus()
      merge(snap)
      if (installInProgress(serverVersions.value)) {
        installPollTimer = window.setTimeout(tick, INSTALL_POLL_MS)
      }
    } catch {
      // 一次网络抖动不能让进度永远停在原地：稍后再试，直到终态。
      installPollTimer = window.setTimeout(tick, INSTALL_POLL_MS * 2)
    }
  }
  installPollTimer = window.setTimeout(tick, INSTALL_POLL_MS)
}

// 写操作后 GET 一次：同时追平版本列表与安装进度；若安装已开始，继续轮询。
async function refreshAfterVersionChange() {
  try {
    const snap = await api.updateStatus()
    merge(snap)
    if (installInProgress(serverVersions.value)) startInstallPolling()
  } catch (e) {
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
  }
}

async function onInstallVersion(version: string) {
  try {
    await api.opencodeVersionInstall(version)
    await refreshAfterVersionChange()
  } catch (e) {
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
  }
}

async function onCancelVersion() {
  try {
    await api.opencodeVersionCancel()
    toast.show(t('opencode_ver_cancelled'), 'info')
    await refreshAfterVersionChange()
  } catch (e) {
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
  }
}

// 关闭版本弹窗：如果停在终态（成功/失败/已取消），顺手把结果收起 —— 概览页切走会卸载、
// 切回会重新挂载，状态留着就会把同一条提示再弹一次。
function closeServerDialog() {
  serverDialogVisible.value = false
  const ph = serverVersions.value?.install?.phase || ''
  const cancelled = serverVersions.value?.install?.cancelled
  if (ph === 'done' || ph === 'error' || cancelled) {
    api.opencodeVersionAck().catch(() => { /* 只是清状态，失败不影响用户 */ })
  }
}

async function onRemoveVersion(version: string) {
  try {
    await api.opencodeVersionDelete(version)
    toast.show(t('opencode_ver_deleted', { v: version }), 'success')
    // 删除后立即 GET 一次：不能等下一次 SSE（远程访问时可能很久都不到）。
    await refreshAfterVersionChange()
  } catch (e) {
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
  }
}

async function onSwitchVersion(version: string) {
  try {
    await api.opencodeVersionSwitch(version)
    toast.show(t('opencode_ver_switched', { v: version }), 'success')
    // 后端在切换后会自己停旧、起新（见 server.go 的 Switch）；这里只把弹窗关掉，
    // 不再整页刷新 —— 整页重载会正好撞上 opencode 的启动窗口，反而停在等待页。
    closeServerDialog()
    // 首页的「启动 / 停止 / 重启」按钮取自 settings store 的 status；切换后必须主动拉，
    // 不能指望 SSE（切换瞬间旧进程已停、新进程还没起来，推来的那一拍就是「未运行」）。
    await refreshOpencodeStatusAfterSwitch()
    setTimeout(() => void refreshServerVersions(false), 2500)
  } catch (e) {
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
    // 切换可能已经生效、只是随后启动失败（后端会回一条「已切换到 …，但启动失败」）：
    // 仍刷一次状态，让首页显示真实的「启动」按钮而不是停留在旧版本的运行态。
    void refreshOpencodeStatusAfterSwitch()
  }
}

// refreshOpencodeStatusAfterSwitch 切换版本后刷新首页的 opencode 状态。
//
// 后端在切换响应前已经同步启动新进程（见 server.go 的 Switch），但进程要一点时间才
// 真正监听端口，且随后还有 node-pty 校正（必要时会再重启一次）。因此先立刻拉一次，
// 若还没运行起来，再在 2s / 6s 各补一次；一旦运行就提前结束，避免无谓请求。
async function refreshOpencodeStatusAfterSwitch() {
  for (const wait of [0, 2000, 6000]) {
    if (wait > 0) await new Promise((resolve) => setTimeout(resolve, wait))
    try {
      const s = await api.opencodeStatus()
      settingsStore.status = s
      if (s.running) return
    } catch {
      /* 拉不到就等下一次进入概览页/手动刷新 */
    }
  }
}

// 从后端快照合并到本地响应式状态（允许只带部分字段的快照）
function merge(snap: { opencode?: UpdateStatus; server?: ServerVersions }) {
  if (snap.opencode) {
    opencodeStatus.value = { ...snap.opencode, localVersion: snap.opencode.localVersion || '' }
  }
  // opencode 版本快照（列表 + 安装进度）也随同一份 GET/轮询结果更新 —— 版本弹窗里那一行的
  // 下载/包处理进度就来自这里。
  if (snap.server) {
    serverVersions.value = snap.server
  }
}

// 版本行的显示文本：有选中版本就显示它，否则显示「未安装」
// （LocalVersion 直接取自当前选中的版本，见后端 server.go 的 refreshOpencodeStatus）。
function versionLabel(): string {
  const st = opencodeStatus.value
  if (st.localVersion) return `opencode-ai@${st.localVersion}`
  return t('not_installed')
}

// 本地已装版本数量与占用空间（后端在 ServerVersions 快照里一并返回）。
const installedCount = computed(() => serverVersions.value?.installed?.length ?? 0)
const installedSize = computed(() => {
  const bytes = serverVersions.value?.installedSizeBytes ?? 0
  if (!bytes) return '—'
  if (bytes >= 1024 * 1024 * 1024) return `${(bytes / 1024 / 1024 / 1024).toFixed(1)} GB`
  return `${Math.max(1, Math.round(bytes / 1024 / 1024))} MB`
})
const nodeRuntime = computed(() => {
  const v = serverVersions.value?.nodeVersion || ''
  return v ? `nodejs_v24 (${v})` : 'nodejs_v24 (—)'
})
const upToDate = computed(() => !!opencodeStatus.value.checkedAt && !opencodeStatus.value.hasUpdate)
// 有新版本时卡头也要有提示；检查按钮的 toast 只是瞬时反馈，不能作为唯一提示。
const hasUpdate = computed(
  () => !!opencodeStatus.value.checkedAt && opencodeStatus.value.hasUpdate && !!opencodeStatus.value.latestVersion
)
// 顶栏「有新版本」与概览卡共享同一份状态：状态变化时广播给 App，避免两处各拉一次。
watch(hasUpdate, (v) => {
  window.dispatchEvent(new CustomEvent('opencode-update-status', { detail: { hasUpdate: v } }))
})

// 进入概览页 / 每次从别的页签切回时拉一次状态（含版本列表快照）。
// onMounted 与 onActivated 在首次进入都会触发，用时间戳去重，避免重复请求。
let lastEnterLoad = 0
function loadOnEnter() {
  const now = Date.now()
  if (now - lastEnterLoad < 500) return
  lastEnterLoad = now
  void (async () => {
    try {
      const snap = await api.updateStatus()
      merge(snap)
      if (installInProgress(serverVersions.value)) startInstallPolling()
    } catch {
      /* 版本卡片不是关键路径：失败静默，用户点刷新或重新进入会再试 */
    }
  })()
}

// “检查更新”按钮：通知后端执行一次检测，随后 SSE 推送最新结果
async function doCheck() {
  checking.value.opencode = true
  try {
    // 后端同步执行检测并返回最新结果（含 opencode 版本列表快照）
    const snap = await api.updateCheck()
    merge(snap)
    const st = opencodeStatus.value
    if (st?.error) {
      toast.show(uiText(st.error, st.errorRef), 'error')
    } else if (!st.hasUpdate) {
      toast.show(t('update_no_new'), 'success')
    } else {
      toast.show(t('update_found', { v: st.latestVersion }), 'info', 6000)
    }
  } catch (e) {
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
  } finally {
    checking.value.opencode = false
  }
}

// --- 安装结果的一次性提示 ---
//
// 弹窗可以在安装过程中关闭（关掉不会中断后台任务），因此**结果必须能到达用户**：
// 完成或失败都以 toast 提示一次（成功不再常驻在弹窗里）。
//
// 只提示一次的机制有两层：①组件内按「签名」去重，轮询重复返回同一份快照不会重复弹；
// ②成功提示发出后立刻调 `opencodeVersionAck` 把后端那份终态收起 —— 概览页切走会卸载、切回会
// 重新挂载，状态留着就会把同一条成功提示再弹一次。失败不清（错误详情要留在弹窗里）。
//
// 签名里必须带**后端给的运行序号**（install.seq）：只按 version+phase 去重时，
// 同一挂载内第二次相同结果会被静默吞掉（装成功 → 删掉 → 再装成功）。
let announcedServerInstall = ''

const serverInstallSig = computed(() => {
  const st = serverVersions.value?.install
  return st ? `${st.seq || 0}|${st.version}|${st.phase || ''}|${st.cancelled ? 'c' : ''}` : ''
})

watch(serverInstallSig, () => {
  const st = serverVersions.value?.install
  if (!st) return
  const sig = serverInstallSig.value
  if (sig === announcedServerInstall) return
  if (st.phase === 'done') {
    announcedServerInstall = sig
    toast.show(t('opencode_ver_toast_done', { v: st.version }), 'success')
    // 成功只提示一次：立刻把后端那份终态收起，避免切回概览页又弹一次。
    api.opencodeVersionAck().catch(() => { /* 忽略：只是清状态 */ })
  } else if (st.phase === 'error' && st.error) {
    announcedServerInstall = sig
    toast.show(uiText(st.error, st.errorRef), 'error')
    // 失败不在这里清：错误详情要留在弹窗里给用户看，等用户关闭弹窗时再收起。
  }
})

onMounted(loadOnEnter)
onActivated(loadOnEnter)
onDeactivated(stopInstallPolling)
onBeforeUnmount(stopInstallPolling)
</script>
<template>
  <!-- 概览页「部署版本」卡片：版本行 + 检查更新入口；版本弹窗挂在卡片内（Teleport 到 body） -->
  <section class="g-card p-5 flex flex-col min-w-0">
    <div class="flex items-start gap-2.5 mb-3.5">
      <span class="g-card-icon"><span class="w-4 h-4 inline-block" v-html="icons.package"></span></span>
      <div class="min-w-0 flex-1">
        <h2 class="text-[15px] font-semibold text-ink leading-snug">{{ t('overview_versions') }}</h2>
        <p class="text-xs text-ink-faint mt-0.5">{{ t('overview_versions_hint') }}</p>
      </div>
      <span v-if="upToDate" class="g-badge g-badge-ok shrink-0">{{ t('update_up_to_date') }}</span>
      <span v-else-if="hasUpdate" class="g-badge g-badge-warn shrink-0">{{ t('update_available') }}</span>
    </div>

    <div class="g-kv-list">
      <div class="g-kv-row">
        <span class="g-kv-key">{{ t('update_local_ver') }}</span>
        <span class="g-kv-val font-mono">{{ versionLabel() }}</span>
      </div>
      <div class="g-kv-row">
        <span class="g-kv-key">{{ t('update_installed_versions') }}</span>
        <span class="g-kv-val font-mono">{{ t('update_installed_meta', { n: installedCount, size: installedSize }) }}</span>
      </div>
      <div class="g-kv-row">
        <span class="g-kv-key">{{ t('update_node_runtime') }}</span>
        <span class="g-kv-val font-mono">{{ nodeRuntime }}</span>
      </div>
    </div>

    <div class="flex flex-wrap items-center gap-2 mt-4">
      <button
        class="g-btn-soft h-[38px] px-3 text-[13px]"
        :disabled="checking.opencode"
        @click="doCheck()"
      >{{ checking.opencode ? t('update_checking') : t('update_check') }}</button>
      <button class="g-btn-secondary h-[38px] px-3 text-[13px]" @click="openServerDialog()">
        {{ t('update_manage_versions') }}
      </button>
    </div>

    <!-- opencode 服务版本列表弹窗（下载 / 删除 / 切换，行内显示下载与包处理进度）。
         首次打开才挂载异步组件（加载 chunk），之后保持挂载：关闭时仍能播 Transition。 -->
    <ServerVersionsDialog
      v-if="serverDialogMounted"
      :visible="serverDialogVisible"
      :status="serverVersions"
      :loading="serverLoading"
      @close="closeServerDialog"
      @refresh="refreshServerVersions(true)"
      @install="onInstallVersion"
      @cancel="onCancelVersion"
      @remove="onRemoveVersion"
      @switch="onSwitchVersion"
    />
  </section>
</template>
