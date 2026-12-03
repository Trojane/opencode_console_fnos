<script setup lang="ts">
import { onMounted, onBeforeUnmount, ref } from 'vue'
import { storeToRefs } from 'pinia'
import { useDirectoriesStore } from '@/stores/directories'
import { useSettingsStore } from '@/stores/settings'
import { useToastStore } from '@/stores/toast'
import { useOpencodeBackup } from '@/composables/useOpencodeBackup'
import { uiErrText, useI18n } from '@/composables/useI18n'
import { api, type DirectoryCard, type WorkspaceInfo } from '@/serverapi'
import { trimAppReady } from '@/utils/trimApp'
import { fnosAppNeedsWebDirectoryAuth } from '@/utils/fnosApp'
import {
  buildFnosAuthURL,
  fnosAuthReturnURL,
  readFnosAuthReturn,
  rememberFnosAuthPurpose,
  rememberFnosAuthState,
  stripFnosAuthReturn,
  takeFnosAuthPurpose,
  takeFnosAuthState,
} from '@/utils/fnosAuth'
import { randomId } from '@/utils/randomId'
import { normalizeBackupPath } from '@/utils/backupPath'
import ConfirmDialog from '@/components/ConfirmDialog.vue'
import BackupDialog from '@/components/directories/BackupDialog.vue'
import RestoreDialog from '@/components/directories/RestoreDialog.vue'
import PageHeader from '@/components/PageHeader.vue'
import { icons } from '@/utils/icons'

const store = useDirectoriesStore()
const settings = useSettingsStore()
const { cards, loading, saving, convertedPaths } = storeToRefs(store)
const toast = useToastStore()
const { t } = useI18n()
// 只观察备份是否在跑（页头小转圈）；进度/结果在 BackupDialog 内部。
const { running: backupRunning, sync: syncBackup } = useOpencodeBackup()

// 飞牛 App 内置 WebView 的目录授权按版本分流（见 openPicker）：
// 1.38.0 之前 App 的宿主桥接 pickUserFile 会按共享授权处理并报鉴权异常，改走平台的
// 网页授权页（同窗口跳过去，选完由平台整页跳回本页，结果参数由 handleFnosAuthReturn
// 解析）；1.38.0 起官方修复，直接用原生选择器。

// 宿主 SDK（@trimjs/web-app）是 utils/trimApp.ts 里的单例，且在页面加载时（main.ts）
// 就已开始握手 —— 不能在这里 new：宿主桌面的握手监听只保留 60 秒，等本页挂载再握手，
// 打开应用一段时间后进来的用户就永远握不上了（详见该文件头注释）。

// 主目录信息（来自后端 settings API 的 runtime）。主目录固定为本应用的 shares 目录，
// 不可切换，因此没有「当前主目录 vs 默认主目录」之分。
const homeDir = ref('') // 主目录（opencode 的 HOME）实际系统路径
const homeDirConverted = ref('') // 主目录 sdk 转换后的语义路径

// 备份 / 恢复弹窗的显示开关：进度、列表、恢复轮询都在各自组件内部。
const backupDialogVisible = ref(false)
const restoreVisible = ref(false) // 恢复备份选择弹窗

// 备份目录（统一备份路径 + sdk 转换后的语义路径）
const backupDirPath = ref('')
const backupDirConverted = ref('')
// 正在选/改备份目录（防重复点击）
const backupDirBusy = ref(false)
// 备份目录的 GET/语义转换可能晚于一次新的保存返回，丢弃过期响应，避免旧路径覆盖新路径。
let backupDirLoadSeq = 0
// 独立 Web 弹窗通路里「这次授权是为了什么」：页面不刷新，弹窗回传时据此判断。
// 同窗口跳转的通路会整页刷新，用途记在 sessionStorage（见 utils/fnosAuth.ts）。
let popupPurpose: 'authorize' | 'backup-dir' = 'authorize'

// 「添加」正在进行（含打开原生选择器）时防重复点击；saving 由 store 提供，
// 覆盖网页授权回跳后正在落盘的那一段。
const addBusy = ref(false)

// 移除卡片的确认弹窗状态（确认框由 ConfirmDialog 自己锁滚动/焦点）
const removeDirDialogVisible = ref(false)
const removeDirTarget = ref<DirectoryCard | null>(null)

// 工作目录：opencode 进程的 cwd（`opencode serve` 的实例目录），决定它的「新建项目 /
// 新会话」默认落在哪个目录。它**不是** HOME —— 配置、凭据、缓存仍在本应用的 shares 下。
// 改动只写配置，opencode 的 cwd 在 exec 时就固定了，必须重启才生效（restartRequired）。
const workspaceInfo = ref<WorkspaceInfo | null>(null)
const workspaceBusy = ref('') // 正在提交的目录路径（防重复点击）
const restartingOpencode = ref(false)

async function loadWorkspace() {
  try {
    workspaceInfo.value = await api.workspace()
  } catch {
    // 读不到就当没设置：卡片仍显示「设为工作目录」，不阻塞目录列表本身
    workspaceInfo.value = null
  }
}

function isWorkspace(path: string): boolean {
  return workspaceInfo.value?.path === path
}

async function setAsWorkspace(path: string) {
  if (workspaceBusy.value) return
  workspaceBusy.value = path
  try {
    workspaceInfo.value = await api.setWorkspace(path)
    toast.show(t('directory_workspace_set_ok'), 'success')
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    workspaceBusy.value = ''
  }
}

async function clearWorkspace() {
  if (workspaceBusy.value) return
  workspaceBusy.value = '-'
  try {
    workspaceInfo.value = await api.clearWorkspace()
    toast.show(t('directory_workspace_cleared'), 'success')
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    workspaceBusy.value = ''
  }
}

async function restartOpencode() {
  if (restartingOpencode.value) return
  restartingOpencode.value = true
  try {
    await api.opencodeRestart()
    toast.show(t('directory_workspace_restarted'), 'success')
    await loadWorkspace()
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    restartingOpencode.value = false
  }
}

async function loadHomeInfo() {
  if (!settings.runtime) await settings.load()
  const r = settings.runtime
  homeDir.value = r?.defaultHomeDir || ''
  // 主目录的语义路径后端已经在 runtime 里给了，能省一次平台调用；只有缺失时才去转换。
  homeDirConverted.value = r?.defaultHomeSemantic || ''
  if (homeDir.value && !homeDirConverted.value) {
    try {
      const language = navigator.language || 'zh-CN'
      const res = await api.convertPath([homeDir.value], language)
      homeDirConverted.value = res?.result?.[0]?.semanticPath || ''
    } catch {
      homeDirConverted.value = ''
    }
  }
}

function onRemoveDirClick(card: DirectoryCard) {
  removeDirTarget.value = card
  removeDirDialogVisible.value = true
}

// 移除成功后再读一次工作目录：若删掉的是该路径最后一张卡，后端会顺手清空
// workspace 配置，这里跟着刷新，避免卡片没了、状态还显示「当前工作目录」。
async function confirmRemoveDir() {
  const card = removeDirTarget.value
  if (!card) return
  if (await store.remove(card)) await loadWorkspace()
}

// 拉取备份目录实际路径并转换语义路径。
// 语义路径只是卡片上的辅助信息：转换失败（平台偶发慢/报错）不能把路径也清掉，
// 否则备份卡会整张消失，用户以为备份目录没了。
async function loadBackupDir() {
  const seq = ++backupDirLoadSeq
  try {
    const res = await api.backupDir()
    if (seq !== backupDirLoadSeq) return
    backupDirPath.value = res.path || ''
  } catch {
    if (seq !== backupDirLoadSeq) return
    backupDirPath.value = ''
    backupDirConverted.value = ''
    return
  }
  backupDirConverted.value = ''
  if (!backupDirPath.value) return
  const path = backupDirPath.value
  try {
    const language = navigator.language || 'zh-CN'
    const converted = await api.convertPath([path], language)
    if (seq !== backupDirLoadSeq) return
    backupDirConverted.value = converted?.result?.[0]?.semanticPath || ''
  } catch {
    if (seq === backupDirLoadSeq) backupDirConverted.value = ''
  }
}

// 选择器只返回用户点中的目录（可能是 /a/b/c）。实际备份落点是
// /a/b/c/opencode备份；原生宿主里再补一次实际目录授权，保证平台 ACL 里也是这个路径。
// 独立 Web 没有宿主桥接，只能依赖选择器对父目录的授权，后端仍会建目录/写探针。
async function authorizeActualBackupDir(selected: string, actual: string) {
  const selectedClean = selected.trim().replace(/\/+$/, '') || '/'
  if (selectedClean === actual) return true
  const sdk = await trimAppReady()
  if (!sdk || sdk.isStandaloneWeb) return true
  try {
    const res = await withTimeout(
      sdk.authorizeUserFile(actual),
      15_000,
      t('directory_backup_dir_auth_timeout'),
    )
    if (res && (res.code !== 0 || res.data === false)) {
      return false
    }
  } catch (e) {
    // 老版本宿主可能没有 authorizeUserFile；此时不能挡住保存：选择器对父目录的
    // 授权通常可继承到子目录，后端写探针还会再验证一次。
    console.warn('[backup-dir] authorize actual directory failed', e)
  }
  return true
}

// 把选中的目录设为备份目录。后端会顺带把旧目录里的备份包搬过来，响应里的
// migrated / failed 的提示与迁移结果一致。
async function applyBackupDir(next: string) {
  const actual = normalizeBackupPath(next)
  if (!actual) return
  try {
    const res = await api.setBackupDir(actual)
    // 保存响应已经带了实际路径，先更新卡片并给出结果。后续的语义转换、补授权都可能
    // 等待平台约 10 秒，不能再放进 backupDirBusy 的临界区，否则按钮会额外卡住。
    backupDirPath.value = res.path || actual
    backupDirConverted.value = ''
    const moved = res.migrated ?? 0
    const failed = res.failed?.length ?? 0
    if (failed > 0) {
      toast.show(t('directory_backup_dir_migrate_partial', { n: moved, f: failed }), 'error', 6000)
    } else if (moved > 0) {
      toast.show(t('directory_backup_dir_migrate_done', { n: moved }), 'success', 4000)
    } else {
      toast.show(t('directory_backup_dir_saved'), 'success')
    }

    // 后端已经建好实际子目录；此时再请宿主把 actual 授权给本应用。放在保存之后，
    // 是因为部分宿主的 authorizeUserFile 要求路径已存在。它是补充动作，不阻塞保存结果。
    void authorizeActualBackupDir(next, actual)
      .then((authorized) => {
        if (!authorized) {
          toast.show(t('directory_backup_dir_saved_auth_failed'), 'error', 6000)
        }
      })
      .catch((e) => console.warn('[backup-dir] background authorization failed', e))
    // 重新拉一次以拿到语义路径；不 await，避免 convertPath 的平台超时拖住按钮。
    void loadBackupDir()
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  }
}

// 「备份目录 → 修改」：直接弹飞牛原生目录选择器，选中即保存。
// 用选择器而不是让用户手填路径：选目录的同时平台会把该目录授权给本应用，手填的路径
// 控制台进程往往没有读写权限。
async function chooseBackupDir() {
  if (backupDirBusy.value) return
  if (backupRunning.value) {
    toast.show(t('err_backup_dir_running'), 'info')
    return
  }
  backupDirBusy.value = true
  try {
    const picked = await openPicker('backup-dir')
    if (picked) {
      // 选择器会顺带把目录授权给本应用，但卡片只由「添加」产生，这里只改备份目录。
      // applyBackupDir 会先把父目录补成 opencode备份，再补实际目录授权。
      await applyBackupDir(picked)
    }
  } finally {
    backupDirBusy.value = false
  }
}

onMounted(async () => {
  // 后端可能正在跑一次备份（例如本页在上一次备份途中被刷新）：同步一次状态，
  // 页头转圈能接上；没有备份在跑时这次同步没有副作用。
  syncBackup()
  // 消息回调先挂上：授权回跳/弹窗回传的判断不能因为下面的请求慢而丢掉。
  window.addEventListener('message', handleAuthCallback)
  // 主目录、备份目录、工作目录与「卡片列表」互不依赖，先并行发出去。
  // 以前这里先 await 卡片列表（以及授权回跳时的 store.add + 路径转换），
  // 慢网络下会把备份卡拖后好几秒才出现，页面看起来像少了张卡。
  const homePromise = loadHomeInfo()
  const backupPromise = loadBackupDir()
  const workspacePromise = loadWorkspace()
  // 飞牛网页授权（App 内「独立 Web」通路）会整页跳回本页并带上结果参数：
  // 先消费结果（toast + 清地址栏），再照常拉列表。
  // 网页授权回跳时结果里带着「这次授权是为了什么」：添加目录就补卡，不能再走
  // 一次普通的 load（否则会把刚加的卡覆盖成旧列表）。
  const handled = await handleFnosAuthReturn()
  if (!handled) await store.load()
  await Promise.allSettled([homePromise, backupPromise, workspacePromise])
})

// 解析平台授权页带回的 status / state / path。
// 失败（state 对不上）时只提示、不当作授权成功 —— 同窗口回跳时 sessionStorage 里的
// state 一定还在，对不上说明不是本次点击发起的授权。
// 返回 true 表示这次回跳已经处理完（调用方不要再 load 覆盖）。
async function handleFnosAuthReturn(): Promise<boolean> {
  const result = readFnosAuthReturn()
  if (!result) return false

  const expected = takeFnosAuthState()
  const purpose = takeFnosAuthPurpose()
  stripFnosAuthReturn()

  if (expected && result.state !== expected) {
    toast.show(t('directory_auth_failed'), 'error')
    return false
  }

  if (result.status === 'success') {
    // 这次授权是为了改备份目录：平台已把目录授权给本应用，这里把它设为备份目录。
    // 回跳页面的卡片列表还没拉过，返回 false 让 onMounted 继续 store.load()。
    if (purpose === 'backup-dir' && result.path[0]) {
      await applyBackupDir(result.path[0])
      return false
    }
    if (!result.path[0]) {
      toast.show(t('directory_auth_failed'), 'error')
      return false
    }
    // 网页授权通路没有调用方：选中即视为「添加目录」，补一张卡片。
    if (await store.add(result.path[0])) {
      toast.show(t('directory_auth_success'), 'success')
      return true
    }
    // 添加失败时 store.add 已提示；返回 false 让 onMounted 拉一次完整列表，
    // 避免页面停在只有主目录/备份目录、缺已有卡片的状态。
    return false
  }
  if (result.status === 'cancel' || result.error === 'access_denied') {
    toast.show(t('directory_auth_cancel'), 'info')
    return false
  }
  toast.show(t('directory_auth_failed'), 'error')
  return false
}

async function handleAuthCallback(event: MessageEvent) {
  if (event.origin !== window.location.origin) return
  if (event.data?.type !== 'opencode:auth-result') return
  const result = event.data.result
  // 独立 Web 环境下通过 OAuth 授权页回传的结果
  if (result) {
    if (result.status === 'success' && result.method === 'pickUserFile') {
      const purpose = popupPurpose
      popupPurpose = 'authorize'
      // 这次弹窗是为了改备份目录：只改 base，不产生卡片。
      if (purpose === 'backup-dir' && result.path?.[0]) {
        await applyBackupDir(result.path[0])
        return
      }
      // 网页授权没有调用方：选中即视为「添加目录」，补一张卡片。
      if (result.path?.[0]) {
        // add 失败时它自己已经弹过错误，这里不能再补一个「授权成功」。
        if (await store.add(result.path[0])) {
          toast.show(t('directory_auth_success'), 'success')
        }
        return
      }
      await store.load()
      toast.show(t('directory_auth_updated'), 'success')
      return
    }
    popupPurpose = 'authorize'
    if (result.status === 'cancel' || result.error === 'access_denied') {
      toast.show(t('directory_auth_cancel'), 'info')
      return
    }
  }
  void store.load()
  toast.show(t('directory_auth_updated'), 'success')
}

// 飞牛 App（1.38.0 之前）：把内置 WebView 当作「独立 Web」，打开平台的目录授权页。
// 授权完成后平台整页跳回本页，结果由 onMounted 里的 handleFnosAuthReturn 消费。
async function startFnosAppAuth(purpose: 'authorize' | 'backup-dir') {
  let appName = settings.runtime?.appName || ''
  if (!appName) {
    await settings.load()
    appName = settings.runtime?.appName || ''
  }
  if (!appName) {
    toast.show(t('directory_appid_missing'), 'error')
    return
  }

  const state = randomId()
  rememberFnosAuthState(state)
  rememberFnosAuthPurpose(purpose)
  const url = buildFnosAuthURL({
    appName,
    redirectUri: fnosAuthReturnURL(),
    state,
    directory: true,
  })
  // 同窗口跳转：App 的 WebView 没有可靠的 window.open/opener，弹窗方案会静默失败。
  // 用 replace 而不是 assign，授权完成后 history 里不留一页已经用过的授权页。
  window.location.replace(url)
}

// 宿主桥接调用统一加超时：SDK 在「宿主不答」时可能既不 resolve 也不 reject，
// 按钮就会永远停在“点了没反应”的状态。超时后给出可读提示，至少让用户知道
// 该回桌面重开应用窗口，而不是反复点。
function withTimeout<T>(promise: Promise<T>, ms: number, message: string): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error(message)), ms)
    promise.then(
      (value) => {
        clearTimeout(timer)
        resolve(value)
      },
      (err) => {
        clearTimeout(timer)
        reject(err)
      },
    )
  })
}

// 页头「添加」：选中目录后把卡片乐观插进列表，POST 在后台落盘。
async function onAddDirClick() {
  if (addBusy.value || saving.value) return
  addBusy.value = true
  try {
    const picked = await openPicker('authorize')
    if (picked && (await store.add(picked))) {
      toast.show(t('directory_auth_success'), 'success')
    }
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    addBusy.value = false
  }
}

// 打开飞牛原生目录选择器。purpose 说明这次选目录是为了什么：
//   - authorize：「添加」授权目录（默认）——选中后目录出现在列表里；
//   - backup-dir：「备份目录 → 修改」——选中后设为备份目录。
// 只有宿主桥接的原生选择器能把选中路径直接返回给调用方；两条网页授权通路要么整页
// 跳转、要么开新窗口，结果分别由 handleFnosAuthReturn / handleAuthCallback 按用途处理，
// 此时返回 null。
async function openPicker(purpose: 'authorize' | 'backup-dir' = 'authorize'): Promise<string | null> {
  // 飞牛 App（1.38.0 之前或版本未知）：官方桥接的 pickUserFile 会按「应用共享授权」
  // 处理并报应用鉴权异常（个人目录授权不可用），改走平台的网页授权通路。
  // 1.38.0 起官方已修复，继续走下面的原生选择器（App 内 SDK 的 isWeb 为 false，
  // 不会命中 isStandaloneWeb 的网页授权分支）。
  if (fnosAppNeedsWebDirectoryAuth()) {
    await startFnosAppAuth(purpose)
    return null
  }

  // 顶层浏览器（非 fnOS 桌面 iframe）没有宿主桥接，只能走网页授权。授权页必须在
  // 点击的同一个任务里先开一个空白窗口 —— 等到 await 之后再 window.open，浏览器
  // 会按弹窗拦截处理，表现就是「添加按钮点了没反应」。
  const topLevel = window.parent === window
  let authWindow: Window | null = null
  if (topLevel) {
    try {
      authWindow = window.open('about:blank', '_blank')
    } catch {
      authWindow = null
    }
  }

  // 等宿主桥接就绪；返回 null = 宿主的握手监听已销毁（重开应用窗口才能恢复）
  const sdk = await trimAppReady()
  if (!sdk) {
    authWindow?.close()
    toast.show(t('directory_host_bridge_lost'), 'error')
    return null
  }
  try {
    if (sdk.isStandaloneWeb) {
      // 独立 Web 环境（移动端直达/桌面独立窗口）：无宿主桥接，
      // 需打开 OAuth 授权页，结果经 callback.html 回传
      let appName = settings.runtime?.appName
      if (!appName) {
        await settings.load()
        appName = settings.runtime?.appName
      }
      if (!appName) {
        authWindow?.close()
        toast.show(t('directory_appid_missing'), 'error')
        return null
      }
      // 回调地址指向本应用基路径下的 callback.html（由后端托管提供）
      const basePath = document.baseURI ? new URL(document.baseURI).pathname.replace(/\/$/, '') : ''
      const redirectUri = window.location.origin + basePath + '/callback.html'
      // 注意：openAppAuth 的 pickUserFile 只支持 appName / redirectUri / state /
      // directory / accept / sidebarGroup（见 SDK 的 buildAppAuthUrl），title 与
      // okText 不在 AppAuthPickFileParams 内、也不会被拼进 URL；弹窗标题由宿主
      // 授权页自行决定，故此处不传（桥接模式 pickUserFile 仍支持，见下方分支）。
      const url = await withTimeout(
        sdk.buildAppAuthUrl('pickUserFile', {
          appName,
          redirectUri,
          directory: true,
          sidebarGroup: ['myFiles', 'external', 'favorites', 'team'],
        }),
        10_000,
        t('directory_auth_timeout'),
      )
      if (authWindow) {
        authWindow.location.replace(url)
      } else {
        // 预开窗被拦截时再试一次（有些浏览器会放行用户手势里的直接打开）
        authWindow = window.open(url, '_blank')
        if (!authWindow) {
          toast.show(t('directory_auth_popup_blocked'), 'error', 5000)
          return null
        }
      }
      // 授权窗口已打开：回传时按这个用途处理结果
      popupPurpose = purpose
      toast.show(t('directory_open_window'), 'info', 4000)
      return null
    } else {
      // iframe/桥接模式（含飞牛 App 原生 WebView）：SDK 选择用户文件并授权给当前应用。
      // 顶层浏览器预开的空白窗口在这里没有用，先关掉，避免留下一个空白标签页。
      authWindow?.close()
      const isBackup = purpose === 'backup-dir'
      const result = await withTimeout(
        sdk.pickUserFile({
          directory: true,
          title: isBackup ? t('directory_backup_dir_pick_title') : t('directory_pick_title'),
          okText: isBackup ? t('directory_backup_dir_pick_ok') : t('directory_pick_ok'),
          sidebarGroup: ['myFiles', 'external', 'favorites', 'team'],
        }),
        30_000,
        t('directory_pick_timeout'),
      )
      // 用户取消时没有数据，静默返回 null
      return result?.data?.[0] || null
    }
  } catch (err) {
    authWindow?.close()
    toast.show(uiErrText(err, t('common_op_failed')), 'error')
    return null
  }
}

async function openFileManager(path: string) {
  // 同 openPicker：桥接未就绪时给明确提示，而不是按钮点了没反应
  const sdk = await trimAppReady()
  if (!sdk) {
    toast.show(t('directory_host_bridge_lost'), 'error')
    return
  }
  // 顶层浏览器没有文件管理器宿主；直接说明，不要发一个永远等不到回应的请求。
  if (sdk.isStandaloneWeb) {
    toast.show(t('directory_open_requires_app'), 'info', 5000)
    return
  }
  try {
    await withTimeout(sdk.openFileManager(path), 15_000, t('directory_open_timeout'))
  } catch (err) {
    toast.show(t('directory_open_failed', { msg: uiErrText(err) }), 'error')
  }
}

onBeforeUnmount(() => {
  window.removeEventListener('message', handleAuthCallback)
})
</script>

<template>
  <div class="pt-3 sm:pt-4 pb-8 sm:pb-12 px-4 sm:px-8 max-w-6xl mx-auto">
    <!-- 页头（图标 + 标题 + 恢复备份 / 备份 / 添加；标题栏按钮统一样式：
         小一号字号 + 细边框 + 不填充底色） -->
    <PageHeader sticky class="mb-3" :title="t('nav_directory')" :icon="icons.folder">
      <!-- 恢复备份（红色边框红色文字，位于备份按钮左侧） -->
      <button class="g-btn-danger h-8 px-3 text-xs flex-shrink-0" @click="restoreVisible = true">{{ t('directory_restore') }}</button>
      <!-- 备份：备份进行中时按钮不置灰（点开就是进度视图），只加一个小转圈 -->
      <button class="g-btn-secondary h-8 px-3 text-xs flex-shrink-0" @click="backupDialogVisible = true">
        <span
          v-if="backupRunning"
          class="w-3 h-3 rounded-full border-2 border-line dark:border-[#2A2A32] border-t-brand animate-spin"
        ></span>
        {{ t('directory_backup') }}
      </button>
      <button
        class="g-btn-secondary h-8 px-3 text-xs flex-shrink-0"
        :disabled="addBusy || saving"
        @click="onAddDirClick"
      >
        <span
          v-if="addBusy || saving"
          class="w-3 h-3 rounded-full border-2 border-line dark:border-[#2A2A32] border-t-brand animate-spin"
        ></span>
        {{ t('directory_add') }}
      </button>
    </PageHeader>

    <!-- 工作目录已改、但正在运行的 opencode 还是旧目录（cwd 在 exec 时固定）：
         明确提示并提供一次重启，避免用户以为“设了没生效”。 -->
    <div
      v-if="workspaceInfo?.restartRequired"
      class="g-card mb-3 px-4 py-3 flex flex-wrap items-center gap-3 border-brand/40 dark:border-brand/40 bg-brand/[0.04] dark:bg-brand/[0.08]"
    >
      <span class="w-2 h-2 rounded-full bg-brand flex-shrink-0"></span>
      <span class="text-xs text-ink-soft dark:text-[#A6A6AD] flex-1 min-w-0">{{ t('directory_workspace_restart_hint') }}</span>
      <button
        class="g-btn-secondary h-8 px-3 text-xs flex-shrink-0"
        :disabled="restartingOpencode"
        @click="restartOpencode"
      >
        <span
          v-if="restartingOpencode"
          class="w-3 h-3 rounded-full border-2 border-line dark:border-[#2A2A32] border-t-brand animate-spin"
        ></span>
        {{ t('directory_workspace_restart_now') }}
      </button>
    </div>

    <!-- 每个目录一张卡片，按容器宽度自适应分栏（.g-card-grid）：
         主目录固定为第一张，备份目录紧随其后，其余为已授权目录；加载/空态卡片占满整行。 -->
    <div class="g-card-grid items-stretch g-fade-in">
      <!-- 主目录（固定第一张，不可移除、不可切换） -->
      <div v-if="homeDir" class="g-card g-card-hover p-4 flex flex-col border-brand/40 dark:border-brand/40 bg-brand/[0.03] dark:bg-brand/[0.05]">
        <div class="flex flex-col gap-1 min-w-0">
          <span class="font-mono text-sm text-ink dark:text-white break-all">{{ homeDir }}</span>
          <span v-if="homeDirConverted" class="text-xs text-ink-soft dark:text-[#A6A6AD] truncate">
            {{ homeDirConverted }}
          </span>
        </div>
        <div class="flex flex-wrap items-center gap-2 mt-auto pt-3 border-t border-line dark:border-[#2A2A32]">
          <span
            class="inline-flex items-center gap-1 px-2 py-1 rounded-full text-xs font-medium bg-brand/10 text-brand dark:bg-brand/20 dark:text-brand"
            :title="t('directory_home_label')"
          >{{ t('directory_home_label') }}</span>
          <button class="g-btn-secondary h-8 px-3 text-xs" @click="openFileManager(homeDir)">{{ t('directory_open') }}</button>
        </div>
      </div>

      <!-- 备份目录（独立卡片，结构与主目录卡片一致：上方路径 + 下方操作行） -->
      <div v-if="backupDirPath" class="g-card g-card-hover p-4 flex flex-col">
        <div class="flex flex-col gap-1 min-w-0">
          <span class="font-mono text-sm text-ink dark:text-white break-all">{{ backupDirPath }}</span>
          <span v-if="backupDirConverted" class="text-xs text-ink-soft dark:text-[#A6A6AD] truncate">{{ backupDirConverted }}</span>
        </div>
        <div class="flex flex-wrap items-center gap-2 mt-auto pt-3 border-t border-line dark:border-[#2A2A32]">
          <span
            class="inline-flex items-center gap-1 px-2 py-1 rounded-full text-xs font-medium bg-black/5 text-ink-soft dark:bg-white/10 dark:text-[#A6A6AD]"
            :title="t('directory_backup_dir')"
          >{{ t('directory_backup_dir') }}</span>
          <button
            class="g-btn-secondary h-8 px-3 text-xs"
            :title="t('directory_backup_dir_open')"
            @click="openFileManager(backupDirPath)"
          >{{ t('directory_open') }}</button>
          <button
            class="g-btn-secondary h-8 px-3 text-xs"
            :title="backupRunning ? t('err_backup_dir_running') : t('directory_backup_dir_edit_hint')"
            :disabled="backupDirBusy || backupRunning"
            @click="chooseBackupDir"
          >{{ t('directory_backup_dir_edit') }}</button>
        </div>
      </div>

      <div
        v-if="loading && cards.length === 0"
        class="col-span-full flex items-center justify-center py-16 text-ink-faint text-sm"
      >
        <span class="w-4 h-4 rounded-full border-2 border-line border-t-brand animate-spin mr-2"></span>
        {{ t('directory_loading') }}
      </div>

      <div v-else-if="cards.length === 0 && !backupDirPath"
        class="g-card p-10 flex flex-col items-center justify-center text-center py-16 col-span-full">
        <div class="w-12 h-12 rounded-full bg-brand/10 flex items-center justify-center mb-4">
          <svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" class="w-6 h-6 text-brand" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"/></svg>
        </div>
        <p class="text-sm font-medium text-ink dark:text-white">{{ t('directory_empty') }}</p>
        <p class="text-sm text-ink-soft dark:text-[#A6A6AD] mt-1">{{ t('directory_empty_desc') }}</p>
      </div>

      <template v-else>
        <div
          v-for="card in cards"
          :key="card.id"
          class="g-card g-card-hover p-4 flex flex-col"
          :class="{ 'opacity-80': card.pending }"
        >
          <div class="flex flex-col gap-1 min-w-0">
            <span class="font-mono text-sm text-ink dark:text-white break-all">{{ card.path }}</span>
            <span v-if="convertedPaths[card.path]" class="text-xs text-ink-soft dark:text-[#A6A6AD] truncate">
              {{ convertedPaths[card.path] }}
            </span>
            <!-- 当前工作目录标记：与主目录/备份目录的标签同一套视觉 -->
            <span v-if="isWorkspace(card.path)" class="mt-1">
              <span
                class="inline-flex items-center gap-1 px-2 py-1 rounded-full text-xs font-medium bg-brand/10 text-brand dark:bg-brand/20 dark:text-brand"
                :title="t('directory_workspace_hint')"
              >{{ t('directory_workspace_label') }}</span>
            </span>
          </div>
          <div class="flex flex-wrap items-center gap-2 mt-auto pt-3 border-t border-line dark:border-[#2A2A32]">
            <!-- 乐观卡片：POST 还没回来，先显示「保存中」，不给出会打空的操作按钮 -->
            <span v-if="card.pending" class="inline-flex items-center gap-1 text-xs text-ink-faint">
              <span class="w-3 h-3 rounded-full border-2 border-line dark:border-[#2A2A32] border-t-brand animate-spin"></span>
              {{ t('directory_saving') }}
            </span>
            <template v-else>
              <button class="g-btn-secondary h-8 px-3 text-xs" @click="openFileManager(card.path)">{{ t('directory_open') }}</button>
              <button
                v-if="!isWorkspace(card.path)"
                class="g-btn-secondary h-8 px-3 text-xs"
                :disabled="!!workspaceBusy"
                :title="t('directory_workspace_hint')"
                @click="setAsWorkspace(card.path)"
              >{{ t('directory_workspace_set') }}</button>
              <button
                v-else
                class="g-btn-secondary h-8 px-3 text-xs"
                :disabled="!!workspaceBusy"
                :title="t('directory_workspace_clear_hint')"
                @click="clearWorkspace"
              >{{ t('directory_workspace_clear') }}</button>
              <button class="g-btn-danger h-8 px-3 text-xs" @click="onRemoveDirClick(card)">{{ t('directory_remove') }}</button>
            </template>
          </div>
        </div>
      </template>
    </div>
    <!-- 移除卡片确认弹窗 -->
    <ConfirmDialog
      v-model:visible="removeDirDialogVisible"
      :title="t('confirm_directory_remove_title')"
      :message="t('confirm_directory_remove_msg', { path: removeDirTarget?.path || '' })"
      :confirm-text="t('confirm_ok')"
      :cancel-text="t('confirm_cancel')"
      danger
      @confirm="confirmRemoveDir"
    />

    <!-- 备份 / 恢复弹窗（内部各自处理滚动锁、焦点与嵌套确认） -->
    <BackupDialog v-model:visible="backupDialogVisible" />
    <RestoreDialog v-model:visible="restoreVisible" />
  </div>
</template>