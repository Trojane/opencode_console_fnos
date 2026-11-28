<script setup lang="ts">
import { computed, defineAsyncComponent, onMounted, ref, watch } from 'vue'
import { api, sseUrl, type ManagedPluginKind, type UpdateKind, type ServerVersions, type UpdateStatus } from '@/serverapi'
import { useToastStore } from '@/stores/toast'
import { usePluginsStore } from '@/stores/plugins'
import { useSettingsStore } from '@/stores/settings'
import { uiErrText, uiText, useI18n } from '@/composables/useI18n'
import { useEventStream } from '@/composables/useEventStream'
import CheckUpdateButton from '@/components/CheckUpdateButton.vue'

// 两个弹窗按需加载：它们连同 marked（插件更新日志的 Markdown 渲染）原本都打进
// 概览页的 chunk，而用户可能整场都不打开它们。改为异步组件后，OverviewView 的
// chunk 从 ~104KB 降到 ~40KB（gzip 30KB → 12KB）。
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
    onDialogLoadError('server')
    fail()
  }
})
const ManagedPluginDialog = defineAsyncComponent({
  loader: () => import('@/components/ManagedPluginDialog.vue'),
  onError: (_error, _retry, fail) => {
    onDialogLoadError('managed')
    fail()
  }
})

// 概览页「部署版本」卡片：三个版本（opencode 服务 / 插件市场 / 增强插件）的当前版本、检查更新
// 入口与各自的弹窗。
//
// 控制台自身的版本不在这里展示，也不支持就地自我更新：升级只走 fpk 安装包。
// 三条链路的形态：
//   - opencode 服务：本机多版本（npm install 到 `<数据目录>/server/<版本>`，可下载/删除/切换）
//     —— 弹窗见 ServerVersionsDialog.vue；
//   - 插件市场 / 增强插件：同一形态的普通 profile 插件（未安装 → 安装最新版，已安装 →
//     更新/卸载），共用 ManagedPluginDialog.vue。
//
// 本组件是这三者的**唯一数据源**：它持有 /api/update/stream 的 SSE 快照并按 kind 分发，
// 子弹窗只收 props、只发意图事件。
const toast = useToastStore()
// 插件页的列表是「缓存优先」（stores/plugins.ts）：市场 / 增强插件在这里装完或卸掉后，
// 必须把那份缓存作废，否则切到插件页看到的还是旧列表，直到用户手动点刷新。
const pluginsStore = usePluginsStore()
// 切换 opencode 版本会停旧进程、起新进程：首页的服务卡片按钮（启动/停止/重启）由
// settings store 的 status 决定，切换后必须主动拉一次，不能等下一次 SSE 推送。
const settingsStore = useSettingsStore()
const { t } = useI18n()

// 后端推送的更新状态（opencode 服务 / 插件市场 / 增强插件 各一份）。本地版本号由
// `/api/update/status` 统一提供。
const opencodeStatus = ref<UpdateStatus>({ kind: 'opencode', localVersion: '', latestVersion: '', hasUpdate: false, checkedAt: '', releaseNotes: '' })
// 受管插件（opencodemarket / opencode-fnos-advanced）：普通 profile 插件，localVersion 为空即
// 「未安装」；unavailable 为真表示「这次查不到」，不能当成未安装。
const marketStatus = ref<UpdateStatus>({ kind: 'market', localVersion: '', latestVersion: '', hasUpdate: false, checkedAt: '' })
const advancedStatus = ref<UpdateStatus>({ kind: 'advanced', localVersion: '', latestVersion: '', hasUpdate: false, checkedAt: '' })
// opencode 服务版本快照（可选版本列表 + 已安装 + 选中 + 安装进度）。
const serverVersions = ref<ServerVersions | null>(null)

// 各目标是否正在“检查更新”
const checking = ref<Record<UpdateKind, boolean>>({ opencode: false, market: false, advanced: false })

// 按 kind 取对应的状态对象：三条链路的字段完全一致，只有数据来源不同。
function statusOf(kind: UpdateKind): UpdateStatus {
  if (kind === 'opencode') return opencodeStatus.value
  if (kind === 'advanced') return advancedStatus.value
  return marketStatus.value
}

// --- 受管插件（插件市场 / 增强插件） ---
//
// 两个插件的后端动作完全同构（安装 / 更新 / 卸载 / 收起结果），差异只有接口前缀与
// 弹窗上的名字，因此这里用 kind 参数化，避免把同一套逻辑写两遍。
// 2.2.6 起不再内置增强插件（opencode-fnos-advanced），概览页只保留插件市场这一项；
// 增强插件需要时从「插件」页上传安装，不再由控制台代管版本。
const managedKinds: ManagedPluginKind[] = ['market']
const managedDialogVisible = ref<Record<ManagedPluginKind, boolean>>({ market: false, advanced: false })
// 首次打开后保持挂载：异步 chunk 只加载一次，且弹窗自己的 Transition 仍能播关闭动画
// （若用 `v-if="visible"` 直接卸载，关闭会瞬间消失）。
const managedDialogMounted = ref<Record<ManagedPluginKind, boolean>>({
  market: false,
  advanced: false
})
const pendingManagedAction = ref<Record<ManagedPluginKind, 'install' | 'update' | 'remove' | null>>({
  market: null,
  advanced: null
})
// 每个插件各自记「上一条已提示过的结果」，避免 SSE 重复推同一份快照时重复弹 toast。
const announcedManagedOp: Record<ManagedPluginKind, string> = { market: '', advanced: '' }

function managedStatusOf(kind: ManagedPluginKind): UpdateStatus {
  return statusOf(kind)
}

// 异步弹窗的 chunk 加载失败：把 mounted 标记置回 false —— 否则组件会带着内部的
// error 状态一直挂着（渲染空白），本会话该弹窗再也打不开。置回后下次点开就是一次
// 全新的加载；同时给一句可读提示，别让用户以为「按钮坏了」。
function onDialogLoadError(scope: 'server' | 'managed') {
  if (scope === 'server') {
    serverDialogMounted.value = false
    serverDialogVisible.value = false
  } else {
    managedDialogMounted.value = { market: false, advanced: false }
    managedDialogVisible.value = { market: false, advanced: false }
  }
  toast.show(t('dialog_load_failed'), 'error')
}

async function runManagedAction(kind: ManagedPluginKind, action: 'install' | 'update' | 'remove') {
  pendingManagedAction.value[kind] = action
  // 操作一开始就作废插件页缓存：用户可能在安装/卸载完成前切到插件页，
  // 那时本组件的 SSE 已随概览页卸载，等不到 done 事件。
  pluginsStore.clearPluginsCache()
  try {
    if (action === 'install') await api.pluginInstall(kind)
    else if (action === 'update') await api.pluginUpdate(kind)
    else await api.pluginRemove(kind)
  } catch (e) {
    pendingManagedAction.value[kind] = null
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
  }
}

// managedActionLabel 把动作翻成两字动词（直接复用弹窗按钮文案，避免再维护一份）。
function managedActionLabel(action: 'install' | 'update' | 'remove'): string {
  if (action === 'update') return t('plugin_dialog_update_btn')
  if (action === 'remove') return t('plugin_dialog_remove_btn')
  return t('plugin_dialog_install_btn')
}

function managedName(kind: ManagedPluginKind): string {
  return kind === 'advanced' ? t('plugin_dialog_advanced_name') : t('plugin_dialog_market_name')
}

// 收起某个插件操作的终态（成功提示已 toast / 失败详情已看过 / 弹窗已关闭）。
async function onManagedAck(kind: ManagedPluginKind) {
  try {
    await api.pluginDone(kind)
  } catch { /* 忽略：只是清状态，失败不影响用户 */ }
}

function closeManagedDialog(kind: ManagedPluginKind) {
  managedDialogVisible.value[kind] = false
}

function managedOpSig(kind: ManagedPluginKind): string {
  const st = managedStatusOf(kind)
  return `${st.seq || 0}|${st.phase || ''}|${st.error || ''}`
}

function handleManagedResult(kind: ManagedPluginKind) {
  const st = managedStatusOf(kind)
  const sig = managedOpSig(kind)
  if (sig === announcedManagedOp[kind]) return
  if (st.phase === 'done') {
    announcedManagedOp[kind] = sig
    const action = pendingManagedAction.value[kind]
    pendingManagedAction.value[kind] = null
    // 装/卸都会改变 profile 里的插件集合：作废插件页的列表缓存。
    pluginsStore.clearPluginsCache()
    toast.show(
      action
        ? t('plugin_dialog_toast_done', { action: managedActionLabel(action) })
        : t('plugin_dialog_toast_done_generic', { name: managedName(kind) }),
      'success'
    )
    // 与 opencode 版本安装同一条约定：成功只提示一次，立刻收起后端那份终态。
    api.pluginDone(kind).catch(() => { /* 忽略：只是清状态 */ })
  } else if (st.error) {
    announcedManagedOp[kind] = sig
    pendingManagedAction.value[kind] = null
    toast.show(uiText(st.error, st.errorRef), 'error')
    // 失败不清：错误详情留在弹窗里，等用户关闭弹窗时再收起。
  }
}

for (const kind of managedKinds) {
  watch(() => managedOpSig(kind), () => handleManagedResult(kind))
}

// --- opencode 服务版本弹窗 ---
const serverDialogVisible = ref(false)
const serverDialogMounted = ref(false)
const serverLoading = ref(false)

// hasServerVersions 用函数包一层，绕开 TS 对 ref.value 的控制流收窄：
// 上面的 `if (serverVersions.value) return` 之后，TS 会把 `.value` 收窄成 null，
// 直接写 `serverVersions.value?.versions` 会被判成 never（编译能过，typecheck 报错）。
function hasServerVersions(): boolean {
  return (serverVersions.value?.versions?.length ?? 0) > 0
}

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
  } catch (e) {
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
  } finally {
    serverLoading.value = false
  }
}

// onInstallVersion / onCancelVersion / onRemoveVersion / onSwitchVersion 是弹窗发上来的
// 意图：这里只负责调接口 + 提示，实际状态变化由后端 SSE 推回 serverVersions。
async function onInstallVersion(version: string) {
  try {
    await api.opencodeVersionInstall(version)
  } catch (e) {
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
  }
}

async function onCancelVersion() {
  try {
    await api.opencodeVersionCancel()
    toast.show(t('opencode_ver_cancelled'), 'info')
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
  } catch (e) {
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
  }
}

async function onSwitchVersion(version: string) {
  try {
    await api.opencodeVersionSwitch(version)
    // 不同 opencode 版本的插件可用性不同，插件页缓存一并作废（它会重新跑 opencode plugin list）。
    pluginsStore.clearPluginsCache()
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
      /* 拉不到就交给 SSE 重连后补发的快照 */
    }
  }
}

// 从后端快照合并到本地响应式状态（允许只带部分 kind 的快照）
function merge(snap: { opencode?: UpdateStatus; market?: UpdateStatus; advanced?: UpdateStatus; server?: ServerVersions }) {
  if (snap.opencode) {
    opencodeStatus.value = { ...snap.opencode, localVersion: snap.opencode.localVersion || '' }
  }
  if (snap.market) {
    marketStatus.value = { ...snap.market, localVersion: snap.market.localVersion || '' }
  }
  if (snap.advanced) {
    advancedStatus.value = { ...snap.advanced, localVersion: snap.advanced.localVersion || '' }
  }
  // opencode 版本快照（列表 + 安装进度）也随同一条 SSE 推送更新 —— 版本弹窗里那一行的
  // 下载/包处理进度就来自这里，不需要额外开一条通道。
  if (snap.server) {
    serverVersions.value = snap.server
  }
}

// 版本号右上角红点：有更新时显示。
function hasUpdateDot(kind: UpdateKind): boolean {
  return statusOf(kind).hasUpdate
}
// 版本行的显示文本。空版本号有两种含义，必须分开：
//   - 「查不了」（unavailable，只有两个受管插件会置位：opencode 服务未就绪 / 没选中版本 /
//     `opencode plugin list` 报错）→ 显示「—」：这时我们**不知道**装没装，写「未安装」
//     就是在说假话（opencode 还没起来时最容易看到）；
//   - 明确查到了、只是没装 → 「未安装」。
function versionLabel(kind: UpdateKind): string {
  const st = statusOf(kind)
  if (st.localVersion) return st.localVersion
  return st.unavailable ? '—' : t('not_installed')
}

// 通过 SSE 监听后端推送的更新检测结果。
// 用 useEventStream 而非裸 EventSource：断线（反代掐断空闲长连接、后端重启等）
// 后会自动重连；重连成功时后端立刻补发一份初始快照，安装进度随即追平。
const updateStream = useEventStream(() => sseUrl('/api/update/stream'), {
  update: (data) => {
    const d = data as { opencode?: UpdateStatus; market?: UpdateStatus; advanced?: UpdateStatus; server?: ServerVersions }
    if (d && (d.opencode || d.market || d.advanced || d.server)) merge(d)
  }
})

// “检查更新”按钮：通知后端执行一次检测，随后 SSE 推送最新结果
async function doCheck(kind: UpdateKind) {
  checking.value[kind] = true
  try {
    // 后端同步执行检测并返回最新结果（含 opencode 版本列表快照）
    const snap = await api.updateCheck()
    merge(snap)
    const st = statusOf(kind)
    if (st?.error) {
      toast.show(uiText(st.error, st.errorRef), 'error')
    } else if (st && !st.hasUpdate) {
      toast.show(t('update_no_new'), 'success')
    }
  } catch (e) {
    toast.show(uiErrText(e, t('update_error_unknown')), 'error')
  } finally {
    checking.value[kind] = false
  }
}

// 打开对应目标的弹窗：opencode 用版本列表弹窗；插件市场与增强插件共用受管插件弹窗。
function openDialog(kind: UpdateKind) {
  if (kind === 'opencode') {
    openServerDialog()
    return
  }
  managedDialogMounted.value[kind] = true
  managedDialogVisible.value[kind] = true
}

// --- 安装/操作结果的一次性提示 ---
//
// 弹窗现在可以在安装过程中关闭（关掉不会中断后台任务），因此**结果必须能到达用户**：
// 完成或失败都以 toast 提示一次（成功不再常驻在弹窗里）。
//
// 只提示一次的机制有两层：①组件内按「签名」去重，SSE 重复推同一份快照不会重复弹；
// ②成功提示发出后立刻调 `opencodeVersionAck` 把后端那份终态收起 —— 概览页切走会卸载、切回会
// 重新挂载，状态留着就会把同一条成功提示再弹一次。失败不清（错误详情要留在弹窗里）。
//
// 签名里必须带**后端给的运行序号**（install.seq / 插件的 op seq）：只按 version+phase 去重时，
// 同一挂载内第二次相同结果会被静默吞掉（装成功 → 删掉 → 再装成功；市场装成功 → 卸载成功）。
// 这两个序号都是后端每次操作自增的，前端不能自己数（SSE 可能只收到终态那一帧）。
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

onMounted(() => {
  // 拉取一次后端状态快照作为初始值（含 opencode 版本快照），随后交给 SSE 增量更新
  api.updateStatus().then(merge).catch(() => {})
  updateStream.start()
})
</script>
<template>
  <!-- 概览页「部署版本」卡片：三行版本 + 各自检查更新入口；各自的弹窗挂在卡片内（Teleport 到 body） -->
  <section class="g-card g-card-hover p-5 flex flex-col">
    <h2 class="font-display text-base font-semibold text-ink dark:text-white">{{ t('overview_versions') }}</h2>
    <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1 mb-3">{{ t('overview_versions_hint') }}</p>

    <div class="divide-y divide-line dark:divide-[#2A2A32]">
      <!-- opencode 服务版本 -->
      <div class="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 py-2.5">
        <span class="text-xs text-ink-soft dark:text-[#A6A6AD]">{{ t('update_opencode_ver') }}</span>
        <div class="flex items-center gap-3 min-w-0">
          <!-- 版本号：点击打开 opencode 版本列表（下载 / 删除 / 切换）。「未安装」时同样
               可点 —— 那正是用户需要去装一个版本的入口。 -->
          <!-- 版本号可能很长（例如本地开发装的 `link:../../…/opencode-fnos-advanced`）：一律
               单行截断省略、绝不撑出卡片。min-w-0 让按钮能被压缩，内层 span 负责截断；
               红点留在按钮外侧的间隙里，不参与截断（否则会被 overflow 裁掉）。 -->
          <button
            class="relative min-w-0 text-left font-mono text-sm font-semibold text-ink dark:text-white underline underline-offset-4 decoration-ink-soft/50 dark:decoration-[#A6A6AD]/50"
            :title="versionLabel('opencode')"
            @click="openDialog('opencode')"
          >
            <span class="block truncate">{{ versionLabel('opencode') }}</span>
            <span v-if="hasUpdateDot('opencode')" class="absolute -top-1.5 -right-2.5 h-2.5 w-2.5 rounded-full bg-[#EF4444] shadow"></span>
          </button>
          <!-- 检查更新：与 opencode 回退图标成对（见 CheckUpdateButton.vue） -->
          <CheckUpdateButton :checking="checking.opencode" :label="t('update_check')" @check="doCheck('opencode')" />
        </div>
      </div>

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

    <!-- 受管插件弹窗（插件市场 / 增强插件）：安装 / 更新 / 卸载，共用同一份实现。
         v-for 与 v-if 不能写在同一个元素上（v-if 先求值，拿不到 kind），因此用
         template 包一层；mounted 标记保证首次打开才加载异步组件，之后保持挂载。 -->
    <template v-for="kind in managedKinds" :key="kind">
      <ManagedPluginDialog
        v-if="managedDialogMounted[kind]"
        :visible="managedDialogVisible[kind]"
        :status="managedStatusOf(kind)"
        :plugin="kind"
        @close="closeManagedDialog(kind)"
        @install="runManagedAction(kind, 'install')"
        @update="runManagedAction(kind, 'update')"
        @remove="runManagedAction(kind, 'remove')"
        @ack="onManagedAck(kind)"
      />
    </template>
  </section>
</template>
