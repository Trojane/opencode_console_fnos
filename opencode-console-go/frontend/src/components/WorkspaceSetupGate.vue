<script setup lang="ts">
// 首次安装的工作目录引导：必须在飞牛宿主里选一次目录，选完即锁定。
// 这里只负责选择 + 授权成卡片 + 写入配置；真正的锁定在后端 /api/workspace 校验。
import { ref } from 'vue'
import { api, type WorkspaceInfo } from '@/serverapi'
import { useDirectoriesStore } from '@/stores/directories'
import { useI18n, uiErrText } from '@/composables/useI18n'
import { trimAppReady } from '@/utils/trimApp'
import { fnosAppNeedsWebDirectoryAuth } from '@/utils/fnosApp'
import { icons } from '@/utils/icons'

const emit = defineEmits<{ done: [info: WorkspaceInfo] }>()
const { t } = useI18n()
const dirs = useDirectoriesStore()
const busy = ref(false)
const error = ref('')

function normalizePath(p: string) {
  return p.trim().replace(/\/+$/, '') || '/'
}

function withTimeout<T>(promise: Promise<T>, ms: number, message: string): Promise<T> {
  return new Promise((resolve, reject) => {
    const timer = window.setTimeout(() => reject(new Error(message)), ms)
    promise.then(
      (value) => {
        window.clearTimeout(timer)
        resolve(value)
      },
      (err) => {
        window.clearTimeout(timer)
        reject(err)
      },
    )
  })
}

async function pickDirectory(): Promise<string | null> {
  const sdk = await trimAppReady()
  // 网页/独立窗口没有宿主桥接；引导页不展开 OAuth 跳转，避免回跳后无法确认选择结果。
  if (!sdk || sdk.isStandaloneWeb || fnosAppNeedsWebDirectoryAuth()) {
    error.value = t('ws_setup_host_required')
    return null
  }
  const result = await withTimeout(
    sdk.pickUserFile({
      directory: true,
      title: t('directory_pick_title'),
      okText: t('directory_pick_ok'),
      sidebarGroup: ['myFiles', 'external', 'favorites', 'team'],
    }),
    30_000,
    t('directory_pick_timeout'),
  )
  return result?.data?.[0] || null
}

async function choose() {
  if (busy.value) return
  busy.value = true
  error.value = ''
  try {
    const picked = await pickDirectory()
    if (!picked) {
      if (!error.value) error.value = t('ws_setup_no_selection')
      return
    }
    await dirs.load()
    const exists = dirs.cards.some((c) => normalizePath(c.path) === normalizePath(picked))
    if (!exists && !(await dirs.add(picked))) {
      // store.add 已经给出具体错误，这里只保留引导页不前进。
      return
    }
    const info = await api.setWorkspace(picked)
    emit('done', info)
  } catch (e) {
    error.value = uiErrText(e, t('common_op_failed'))
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="fixed inset-0 z-[100] telemetry-shell bg-bg dark:bg-[#090B10] flex items-center justify-center p-4">
    <div class="w-full max-w-md g-card p-6">
      <div class="flex items-center gap-3 mb-5">
        <span class="w-10 h-10 rounded-md bg-[linear-gradient(135deg,var(--color-brand),var(--color-brand-2))] text-brand-fg flex items-center justify-center shrink-0">
          <span class="w-5 h-5 inline-block" v-html="icons.folder"></span>
        </span>
        <div class="min-w-0">
          <h1 class="text-[18px] font-bold text-ink dark:text-white">{{ t('ws_setup_title') }}</h1>
          <p class="text-[11.5px] text-ink-faint mt-0.5">OpenCode 控制台 · fnOS</p>
        </div>
      </div>

      <p class="text-sm text-ink-soft leading-relaxed">{{ t('ws_setup_desc') }}</p>
      <p class="mt-3 rounded-md border border-warning/30 bg-warning/10 px-3 py-2 text-xs text-warning-ink">
        {{ t('ws_setup_locked_hint') }}
      </p>

      <p v-if="error" class="mt-3 text-xs text-danger-ink">{{ error }}</p>

      <button
        class="g-btn-primary w-full h-[42px] mt-5 inline-flex items-center justify-center gap-2"
        :disabled="busy"
        @click="choose"
      >
        <span v-if="busy" class="w-3.5 h-3.5 rounded-full border-2 border-brand-fg/30 border-t-brand-fg animate-spin"></span>
        {{ busy ? t('ws_setup_pick') + '…' : t('ws_setup_pick') }}
      </button>
    </div>
  </div>
</template>
