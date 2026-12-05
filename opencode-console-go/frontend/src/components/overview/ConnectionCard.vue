<script setup lang="ts">
// 概览页「连接信息」卡片：替代 Opencode 留下的「DeepSeek 账号」。
// 展示局域网直连地址、固定用户名与服务密码（控制台从 opencode 启动日志捕获）。
// 反代会自动注入 Basic 凭据，所以从控制台/网关打开 opencode 不需要再登录；
// 其他设备直接用这里的地址 + 密码接入。
import { computed, ref } from 'vue'
import { useI18n } from '@/composables/useI18n'
import { useToastStore } from '@/stores/toast'
import { copyText as writeClipboard } from '@/utils/clipboard'
import { icons } from '@/utils/icons'

const props = defineProps<{
  password?: string
  directUrl?: string
  gatewayUrl?: string
}>()

const { t } = useI18n()
const toast = useToastStore()
const revealed = ref(false)
const copied = ref('')

const directURL = computed(() => props.directUrl || '')

const maskedPassword = computed(() =>
  props.password ? '•'.repeat(Math.min(props.password.length, 24)) : ''
)

async function copyValue(text: string, key: string) {
  if (!text) return
  const ok = await writeClipboard(text)
  if (!ok) {
    toast.show(t('common_op_failed'), 'error')
    return
  }
  copied.value = key
  toast.show(t('connect_copied'), 'success')
  window.setTimeout(() => {
    if (copied.value === key) copied.value = ''
  }, 1500)
}
</script>

<template>
  <section class="g-card p-5 flex flex-col min-w-0">
    <div class="flex items-start gap-2.5 mb-3.5">
      <span class="g-card-icon"><span class="w-4 h-4 inline-block" v-html="icons.link"></span></span>
      <div class="min-w-0 flex-1">
        <h2 class="text-[15px] font-semibold text-ink leading-snug">{{ t('connect_title') }}</h2>
        <p class="text-xs text-ink-faint mt-0.5">{{ t('connect_desc') }}</p>
      </div>
      <span v-if="gatewayUrl" class="g-badge g-badge-info shrink-0">{{ t('connect_auth_on') }}</span>
    </div>

    <div class="g-kv-list">
      <div v-if="gatewayUrl" class="g-kv-row">
        <span class="g-kv-key">{{ t('connect_gateway') }}</span>
        <span class="g-kv-val font-mono">
          <span class="min-w-0 break-all">{{ gatewayUrl }}</span>
          <button
            class="g-kv-btn"
            :title="copied === 'gateway' ? t('connect_copied') : t('connect_copy')"
            :aria-label="copied === 'gateway' ? t('connect_copied') : t('connect_copy')"
            @click="copyValue(gatewayUrl, 'gateway')"
          ><span class="w-3.5 h-3.5 inline-block" v-html="icons.copy"></span></button>
        </span>
      </div>
      <div class="g-kv-row">
        <span class="g-kv-key">{{ t('connect_url') }}</span>
        <span class="g-kv-val font-mono">
          <span class="min-w-0 break-all">{{ directURL || '—' }}</span>
          <button
            class="g-kv-btn"
            :disabled="!directURL"
            :title="copied === 'url' ? t('connect_copied') : t('connect_copy')"
            :aria-label="copied === 'url' ? t('connect_copied') : t('connect_copy')"
            @click="copyValue(directURL, 'url')"
          ><span class="w-3.5 h-3.5 inline-block" v-html="icons.copy"></span></button>
        </span>
      </div>
      <div class="g-kv-row">
        <span class="g-kv-key">{{ t('connect_user') }}</span>
        <span class="g-kv-val font-mono">opencode</span>
      </div>
      <div class="g-kv-row">
        <span class="g-kv-key">{{ t('connect_password') }}</span>
        <span class="g-kv-val font-mono">
          <span class="min-w-0 break-all">{{ password ? (revealed ? password : maskedPassword) : t('connect_no_password') }}</span>
          <button
            v-if="password"
            class="g-kv-btn"
            :title="revealed ? t('connect_hide') : t('connect_show')"
            :aria-label="revealed ? t('connect_hide') : t('connect_show')"
            @click="revealed = !revealed"
          ><span class="w-3.5 h-3.5 inline-block" v-html="revealed ? icons.eyeOff : icons.eye"></span></button>
          <button
            v-if="password"
            class="g-kv-btn"
            :title="copied === 'password' ? t('connect_copied') : t('connect_copy')"
            :aria-label="copied === 'password' ? t('connect_copied') : t('connect_copy')"
            @click="copyValue(password, 'password')"
          ><span class="w-3.5 h-3.5 inline-block" v-html="icons.copy"></span></button>
        </span>
      </div>
    </div>
  </section>
</template>
