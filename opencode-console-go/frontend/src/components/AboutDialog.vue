<script setup lang="ts">
import { ref } from 'vue'
import { useI18n } from '@/composables/useI18n'
import { useBodyScrollLock } from '@/composables/useBodyScrollLock'
import { useDialogA11y } from '@/composables/useDialogA11y'
import DialogCloseButton from '@/components/DialogCloseButton.vue'
import GithubIconLink from '@/components/GithubIconLink.vue'
import { repoSlugs, repoURL } from '@/constants/repos'

// 设置页「关于」弹窗（标题栏「保存配置」左侧的按钮打开）：只读信息面板，没有任何可执行动作。
const props = defineProps<{ visible: boolean }>()
const emit = defineEmits<{ (e: 'update:visible', v: boolean): void }>()

const { t } = useI18n()

useBodyScrollLock(() => props.visible)

const panel = ref<HTMLElement | null>(null)
useDialogA11y(() => props.visible, panel, { onClose: close })

// 特性介绍按类别分组，条目为简短词组，对应 useI18n 里的 about_group_* / about_feature_* 键。
// 只列当前页面真正能用的功能：账号、账号库、Web 终端等已从界面移除，不再写进介绍。
const aboutFeatureGroups = [
  {
    title: 'about_group_runtime',
    features: [
      'about_feature_lifecycle',
      'about_feature_monitor',
      'about_feature_update',
      'about_feature_backup',
    ],
  },
  {
    title: 'about_group_access',
    features: [
      'about_feature_auth',
      'about_feature_proxy',
      'about_feature_dirs',
    ],
  },
  {
    title: 'about_group_tools',
    features: [
      'about_feature_logs',
      'about_feature_console',
    ],
  },
] as const

// 鸣谢里的可点链接：label 走 i18n（中英成对），href 是项目主页（slug 在 constants/repos.ts）。
const credits = [
  { label: 'about_credits_dsh', href: repoURL(repoSlugs.dsh) },
] as const

function close() {
  emit('update:visible', false)
}
</script>

<template>
  <Teleport to="body">
    <Transition
      enter-active-class="transition duration-200 ease-out"
      enter-from-class="opacity-0"
      enter-to-class="opacity-100"
      leave-active-class="transition duration-150 ease-in"
      leave-from-class="opacity-100"
      leave-to-class="opacity-0"
    >
      <div v-if="props.visible" class="fixed inset-0 z-50 flex items-center justify-center p-4 backdrop-blur-sm">
        <div class="g-modal-mask" @click="close"></div>
        <!-- 比默认弹窗略宽：特性按类别双列排布，窄了会大量折行 -->
        <div
          ref="panel"
          tabindex="-1"
          role="dialog"
          aria-modal="true"
          :aria-label="t('about_title')"
          class="relative w-full max-w-md bg-white dark:bg-[#11151E] border border-[#D9E2DF] dark:border-[#222C3D] rounded-xl shadow-card p-6 outline-none"
        >
          <DialogCloseButton :label="t('dialog_close')" @close="close" />
          <!-- 标题 + 本仓库的 GitHub 裸图标（紧靠标题；右侧留出 X 的位置） -->
          <div class="flex items-center gap-2 pr-11 mb-5">
            <h3 class="g-dialog-title !pr-0">{{ t('about_title') }}</h3>
            <GithubIconLink :href="repoURL(repoSlugs.console)" :label="t('about_github')" />
          </div>

          <!-- 特性介绍：按类别分组，条目双列排布（窄弹窗里省高度） -->
          <div class="mb-5">
            <div class="text-sm font-medium text-ink dark:text-white mb-2.5">{{ t('about_features') }}</div>
            <div v-for="g in aboutFeatureGroups" :key="g.title" class="mb-3 last:mb-0">
              <div class="text-xs font-medium text-ink-faint dark:text-[#8A9BB2] mb-1.5">{{ t(g.title) }}</div>
              <ul class="grid grid-cols-2 gap-x-3 gap-y-1.5">
                <li v-for="f in g.features" :key="f" class="flex items-start gap-1.5">
                  <svg class="mt-0.5 w-3 h-3 text-brand shrink-0" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round"><polyline points="20 6 9 17 4 12"/></svg>
                  <span class="text-xs text-ink-soft dark:text-[#A8B6C9] leading-snug">{{ t(f) }}</span>
                </li>
              </ul>
            </div>
          </div>

          <!-- 鸣谢：正文 + 逐项可点的主页链接（新增致谢对象时在这里补一行） -->
          <div>
            <div class="text-sm font-medium text-ink dark:text-white mb-2">{{ t('about_credits') }}</div>
            <p class="text-xs text-ink-soft dark:text-[#A8B6C9] leading-relaxed">
              {{ t('about_credits_text') }}
            </p>
            <ul class="mt-2 space-y-1">
              <li v-for="c in credits" :key="c.href">
                <a
                  :href="c.href"
                  target="_blank"
                  rel="noreferrer noopener"
                  class="inline-flex items-center gap-1.5 text-xs text-brand hover:underline break-all"
                >
                  <svg class="w-3 h-3 shrink-0" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82a7.5 7.5 0 0 1 2-.27c.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.01 8.01 0 0 0 16 8c0-4.42-3.58-8-8-8Z"/></svg>
                  <span>{{ t(c.label) }}</span>
                </a>
              </li>
            </ul>
          </div>

          <!-- 关闭入口只有右上角的 X（底部不再放「关闭」按钮） -->
        </div>
      </div>
    </Transition>
  </Teleport>
</template>
