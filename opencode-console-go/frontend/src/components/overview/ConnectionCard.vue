<script setup lang="ts">
// 概览页「连接信息」卡片：替代 Opencode 留下的「DeepSeek 账号」。
// 展示局域网直连地址、固定用户名与服务密码（控制台从 opencode 启动日志捕获）。
// 反代会自动注入 Basic 凭据，所以从控制台/网关打开 opencode 不需要再登录；
// 其他设备直接用这里的地址 + 密码接入。
import { computed, ref } from 'vue'
import { useI18n } from '@/composables/useI18n'

const props = defineProps<{
  password?: string
  proxyPort?: number
  running: boolean
}>()

const { t } = useI18n()
const revealed = ref(false)
const copied = ref('')

const directURL = computed(() => {
  if (!props.proxyPort) return ''
  const host = location.hostname || '127.0.0.1'
  return `http://${host}:${props.proxyPort}/`
})

const maskedPassword = computed(() =>
  props.password ? '•'.repeat(Math.min(props.password.length, 24)) : ''
)

async function copyText(text: string, key: string) {
  if (!text) return
  try {
    if (!navigator.clipboard?.writeText) throw new Error('clipboard unavailable')
    await navigator.clipboard.writeText(text)
  } catch {
    // HTTP 页面（非安全上下文）没有 Clipboard API，退回 execCommand。
    const ta = document.createElement('textarea')
    ta.value = text
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    try {
      document.execCommand('copy')
    } catch {
      // 复制失败不阻塞展示
    }
    document.body.removeChild(ta)
  }
  copied.value = key
  window.setTimeout(() => {
    if (copied.value === key) copied.value = ''
  }, 1500)
}
</script>

<template>
  <section class="g-card g-card-hover p-5 flex flex-col">
    <div class="mb-4">
      <h2 class="font-display text-base font-semibold text-ink dark:text-white">
        {{ t('connect_title') }}
      </h2>
      <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1">{{ t('connect_desc') }}</p>
    </div>

    <div class="space-y-3">
      <div>
        <div class="text-[11px] text-ink-soft dark:text-[#A6A6AD] mb-1">{{ t('connect_url') }}</div>
        <div class="flex items-center gap-2">
          <code
            class="flex-1 min-w-0 truncate rounded-lg bg-black/[0.03] dark:bg-white/[0.05] px-3 py-2 font-mono text-xs text-ink dark:text-[#EDEDF0]"
          >{{ directURL || '—' }}</code>
          <button
            class="g-btn-secondary h-8 px-2.5 text-xs shrink-0"
            :disabled="!directURL"
            @click="copyText(directURL, 'url')"
          >{{ copied === 'url' ? t('connect_copied') : t('connect_copy') }}</button>
          <a
            class="g-btn-secondary h-8 px-2.5 text-xs shrink-0"
            :class="directURL ? '' : 'pointer-events-none opacity-50'"
            :href="directURL || undefined"
            target="_blank"
            rel="noopener"
          >{{ t('connect_open') }}</a>
        </div>
      </div>

      <div class="grid grid-cols-2 gap-3">
        <div>
          <div class="text-[11px] text-ink-soft dark:text-[#A6A6AD] mb-1">{{ t('connect_user') }}</div>
          <div class="flex items-center gap-1.5">
            <code
              class="flex-1 min-w-0 truncate rounded-lg bg-black/[0.03] dark:bg-white/[0.05] px-3 py-2 font-mono text-xs text-ink dark:text-[#EDEDF0]"
            >opencode</code>
            <button
              class="g-btn-secondary h-8 px-2 text-xs shrink-0"
              @click="copyText('opencode', 'user')"
            >{{ copied === 'user' ? t('connect_copied') : t('connect_copy') }}</button>
          </div>
        </div>
        <div>
          <div class="text-[11px] text-ink-soft dark:text-[#A6A6AD] mb-1">{{ t('connect_password') }}</div>
          <div class="flex items-center gap-1.5">
            <code
              class="flex-1 min-w-0 truncate rounded-lg bg-black/[0.03] dark:bg-white/[0.05] px-3 py-2 font-mono text-xs text-ink dark:text-[#EDEDF0]"
            >{{ password ? (revealed ? password : maskedPassword) : t('connect_no_password') }}</code>
            <button
              v-if="password"
              class="g-btn-secondary h-8 px-2 text-xs shrink-0"
              @click="revealed = !revealed"
            >{{ revealed ? t('connect_hide') : t('connect_show') }}</button>
            <button
              v-if="password"
              class="g-btn-secondary h-8 px-2 text-xs shrink-0"
              @click="copyText(password, 'password')"
            >{{ copied === 'password' ? t('connect_copied') : t('connect_copy') }}</button>
          </div>
        </div>
      </div>

      <p class="text-[11px] leading-relaxed text-ink-faint dark:text-[#8A8A92]">
        {{ running ? t('connect_hint') : t('connect_no_password') }}
      </p>
    </div>
  </section>
</template>
