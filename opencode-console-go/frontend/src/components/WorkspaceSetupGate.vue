<script setup lang="ts">
// 首次启动的工作目录引导。
//
// 为什么不在安装向导里选：飞牛 wizard 只有 text/password/radio/checkbox/select/
// switch/tips 七种控件，**没有目录选择器**，只能让用户手填绝对路径 —— 既容易写错，
// 也不会完成目录授权。这里改成「装完首次打开控制台时强制选一次」：
//   - 调飞牛宿主目录选择器（pickUserFile directory:true），选择动作本身完成授权；
//   - 没选之前盖一层不可关闭的遮罩，opencode 也不会启动（后端同样拒绝启动）；
//   - 浏览器直连（无宿主）时给出明确提示，而不是让按钮点了没反应。
import { onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { api, type WorkspaceInfo } from '@/serverapi'
import { trimAppReady } from '@/utils/trimApp'
import { uiErrText, useI18n } from '@/composables/useI18n'
import { useToastStore } from '@/stores/toast'

const { t } = useI18n()
const toast = useToastStore()
const route = useRoute()

const ws = ref<WorkspaceInfo | null>(null)
const checking = ref(true)
const picking = ref(false)
const hostMissing = ref(false)
// 错误直接显示在卡片里，不走 toast：遮罩层级高于 toast，弹在下面用户看不见。
const errorText = ref('')

async function refresh() {
  try {
    ws.value = await api.workspace()
  } catch {
    // 未登录 / 后端未就绪：保持 null，不弹引导（登录后路由变化会再试）
    ws.value = null
  } finally {
    checking.value = false
  }
}

onMounted(refresh)
// 登录成功后会跳转一次路由：之前因 401 没拿到状态的，这里补一次。
watch(
  () => route.fullPath,
  () => {
    if (!ws.value) void refresh()
  }
)

async function choose() {
  if (picking.value) return
  hostMissing.value = false
  errorText.value = ''
  // 先置 picking：等待宿主握手最多 10 秒，不给反馈用户会以为按钮坏了。
  picking.value = true
  try {
    const sdk = await trimAppReady()
    if (!sdk) {
      hostMissing.value = true
      return
    }
    // pickFile 是飞牛桌面（extension host）里唯一可用的选择接口：
    // pickUserFile / pickSharedFile 是 NotSupportedInExtensionHost 占位，调用即抛错。
    // 返回值直接是路径数组，不需要 AppBridgeResponse 包装。
    const paths = await sdk.pickFile({ directory: true })
    const path = paths?.[0]
    if (!path) {
      errorText.value = t('ws_setup_no_selection')
      return
    }
    ws.value = await api.setWorkspace(path)
    toast.show(t('oc_workdir_saved'), 'success')
    // opencode 之前因为没有工作目录启动失败：设好后自动拉起，用户不用再点一次。
    if (ws.value && !ws.value.running) {
      await api.opencodeStart().catch(() => undefined)
    }
    await refresh()
  } catch (e) {
    errorText.value = uiErrText(e, t('common_op_failed'))
  } finally {
    picking.value = false
  }
}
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
      <p v-if="hostMissing" class="mt-3 rounded-lg bg-warning/[0.08] px-3 py-2 text-xs leading-relaxed text-warning-ink">
        {{ t('ws_setup_host_required') }}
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
