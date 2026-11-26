<script setup lang="ts">
// 首次启动的工作目录引导。
//
// 为什么不在安装向导里选：飞牛 wizard 只有 text/password/radio/checkbox/select/
// switch/tips 七种控件，没有目录选择器。
// 为什么不用 SDK 的原生选择器：在扩展宿主（飞牛桌面 iframe）里
//   - pickUserFile / pickSharedFile 是 `Te()` 占位，调用即抛 NotSupportedInExtensionHost；
//   - pickFile 走 request 但宿主不应答（timeoutMs 为 null），Promise 永久 pending。
// 唯一可靠的通路是平台网页授权页 `/app-auth/pick-user-file`（见 utils/fnosAuth.ts）：
// 打开它选目录 → 平台带着 status/path 跳回控制台 → 这里解析并写入 workspace。
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { api, type WorkspaceInfo } from '@/serverapi'
import {
  buildFnosAuthURL,
  readFnosAuthReturn,
  rememberFnosAuthState,
  stripFnosAuthReturn,
  takeFnosAuthState
} from '@/utils/fnosAuth'
import { randomId } from '@/utils/randomId'
import { useSettingsStore } from '@/stores/settings'
import { uiErrText, useI18n } from '@/composables/useI18n'
import { useToastStore } from '@/stores/toast'

const { t } = useI18n()
const toast = useToastStore()
const settings = useSettingsStore()

const ws = ref<WorkspaceInfo | null>(null)
const checking = ref(true)
const picking = ref(false)
// 错误直接显示在卡片里，不走 toast：遮罩层级高于 toast，弹在下面用户看不见。
const errorText = ref('')
let pollTimer: number | undefined

async function refresh() {
  try {
    ws.value = await api.workspace()
  } catch {
    // 未登录 / 后端未就绪：保持 null，不弹引导（登录后轮询会再试）
    ws.value = null
  } finally {
    checking.value = false
  }
}

/** 控制台自身的回跳地址：授权完成后平台把结果拼到这里。 */
function workspaceReturnURL(): string {
  const url = new URL(document.baseURI)
  url.searchParams.set('ws_pick', '1')
  return url.toString()
}

/**
 * 消费平台授权页带回的结果（status / path / state）。
 * 授权页可能在新标签完成（见 choose），也可能同窗口跳回来，两种都走这里。
 *
 * 一个入口服务两种用途，用 URL 标记区分：
 *   ws_pick=1     → 选择好的目录写入 workspace
 *   plugin_pick=1 → 选择好的 zip/目录当作插件包安装
 */
async function consumeAuthReturn() {
  const ret = readFnosAuthReturn()
  if (!ret) return
  const isPluginPick = new URLSearchParams(window.location.search).get('plugin_pick') === '1'
  const expected = takeFnosAuthState()
  stripFnosAuthReturn()
  // 两个用途标记只用于识别回跳，用完清掉（stripFnosAuthReturn 不管它们）
  try {
    const url = new URL(window.location.href)
    let dirty = false
    for (const key of ['ws_pick', 'plugin_pick']) {
      if (url.searchParams.has(key)) {
        url.searchParams.delete(key)
        dirty = true
      }
    }
    if (dirty) window.history.replaceState(window.history.state, '', url.toString())
  } catch {
    /* 地址栏清理失败不影响结果 */
  }

  if (expected && ret.state && ret.state !== expected) {
    errorText.value = t('common_op_failed')
    return
  }
  if (ret.status === 'success' && ret.path[0]) {
    try {
      if (isPluginPick) {
        await api.installConsolePluginPath(ret.path[0])
        toast.show(t('console_plugin_installed'), 'success')
      } else {
        ws.value = await api.setWorkspace(ret.path[0])
        toast.show(t('oc_workdir_saved'), 'success')
        // opencode 之前因为没有工作目录启动失败：设好后自动拉起。
        if (ws.value && !ws.value.running) {
          await api.opencodeStart().catch(() => undefined)
        }
      }
    } catch (e) {
      errorText.value = uiErrText(e, t('common_op_failed'))
    }
    return
  }
  if (ret.status === 'cancel') {
    errorText.value = t('ws_setup_no_selection')
    return
  }
  errorText.value = ret.error || t('common_op_failed')
}

async function choose() {
  if (picking.value) return
  errorText.value = ''
  picking.value = true
  try {
    let appName = settings.runtime?.appName || ''
    if (!appName) {
      await settings.load()
      appName = settings.runtime?.appName || 'opencodeconsole'
    }
    const state = randomId()
    rememberFnosAuthState(state)
    const url = buildFnosAuthURL({
      appName,
      redirectUri: workspaceReturnURL(),
      state,
      directory: true
    })
    // 优先新标签：授权页在 iframe 里可能被平台的 sandbox / X-Frame-Options 拒绝。
    // 弹窗被拦截时退回同窗口跳转（授权完成后整页回到控制台）。
    let opened: Window | null = null
    try {
      opened = window.open(url, '_blank')
    } catch {
      opened = null
    }
    if (!opened) window.location.replace(url)
  } catch (e) {
    errorText.value = uiErrText(e, t('common_op_failed'))
  } finally {
    picking.value = false
  }
}

onMounted(async () => {
  await consumeAuthReturn()
  await refresh()
  // 授权可能在新标签页完成：轮询后端，配置好了就自动收起遮罩。
  pollTimer = window.setInterval(() => {
    if (ws.value?.effective) {
      if (pollTimer) {
        window.clearInterval(pollTimer)
        pollTimer = undefined
      }
      return
    }
    void refresh()
  }, 2500)
})

onBeforeUnmount(() => {
  if (pollTimer) window.clearInterval(pollTimer)
})
</script>

<template>
  <div
    v-if="!checking && ws && !ws.effective"
    class="fixed inset-0 z-[200] flex items-center justify-center bg-black/50 backdrop-blur-sm p-4"
  >
    <div
      class="w-full max-w-md rounded-2xl border border-line bg-white p-6 shadow-2xl dark:border-[#2A2A32] dark:bg-[#1C1C22]"
    >
      <h2 class="font-display text-lg font-semibold text-ink dark:text-white">
        {{ t('ws_setup_title') }}
      </h2>
      <p class="mt-2 text-sm leading-relaxed text-ink-soft dark:text-[#A6A6AD]">
        {{ t('ws_setup_desc') }}
      </p>
      <p v-if="ws.error" class="mt-2 font-mono text-[11px] text-ink-faint dark:text-[#8A8A92]">
        {{ ws.error }}
      </p>
      <p v-if="errorText" class="mt-3 rounded-lg bg-warning/[0.08] px-3 py-2 text-xs leading-relaxed text-warning-ink">
        {{ errorText }}
      </p>
      <div class="mt-5 flex justify-end">
        <button class="g-btn-primary h-9 px-4 text-sm" :disabled="picking" @click="choose">
          {{ picking ? t('oc_workdir_picking') : t('ws_setup_pick') }}
        </button>
      </div>
    </div>
  </div>
</template>
