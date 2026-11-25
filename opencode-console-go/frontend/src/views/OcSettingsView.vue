<script setup lang="ts">
import { computed, onActivated, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import ProviderManagerDialog from '@/components/providers/ProviderManagerDialog.vue'
import { api, type PairResult, type ProvidersPayload, type WorkspaceInfo } from '@/serverapi'
import { useSettingsStore } from '@/stores/settings'
import { useConsolePluginsStore } from '@/stores/consolePlugins'
import { useToastStore } from '@/stores/toast'
import { uiErrText, useI18n } from '@/composables/useI18n'
import { copyText } from '@/utils/clipboard'
import { icons } from '@/utils/icons'

// 「OpenCode 设置」页：只放 opencode 服务本身的东西（运行状态、绑定地址、工作目录、
// 设备配对）。控制台自己的主题/语言/鉴权/镜像源仍在「设置」页，两类配置不混在一起。
//
// 「模型供应商」卡片由控制台插件 opencode-fnos-provider 点亮（features.providers）：
// 没装插件就没有这张卡，装了才出现 —— 与「目录」页签同一套机制（见 stores/consolePlugins）。

const { t } = useI18n()
const toast = useToastStore()
const router = useRouter()
const settings = useSettingsStore()
const consolePlugins = useConsolePluginsStore()

const ws = ref<WorkspaceInfo | null>(null)
const lanBusy = ref(false)
const remoteBusy = ref(false)
const restarting = ref(false)

const pair = ref<PairResult | null>(null)
const pairing = ref(false)
const fixing = ref(false)
const remaining = ref(0)
let ticker: number | undefined

// ===== 模型供应商（插件 features.providers）=====
// 卡片只放「有多少供应商 / 要不要重启」这种一眼信息，增删改在弹窗里做：
// 供应商配置是一整份 JSON，编辑面比这张卡片大得多。
const providersEnabled = computed(() => consolePlugins.hasFeature('providers'))
const providersPayload = ref<ProvidersPayload | null>(null)
const providersOpen = ref(false)
const providerCount = computed(() => providersPayload.value?.providers.length ?? 0)
const providerModelCount = computed(() =>
  (providersPayload.value?.providers ?? []).reduce((n, p) => n + p.models.length, 0)
)
const providersRestart = computed(() => providersPayload.value?.restartRequired === true)

// 拉取失败（老后端没有这个接口 / 没装插件）时保持空快照：卡片显示「尚未配置」而不是报错。
async function loadProviders() {
  if (!providersEnabled.value) return
  try {
    providersPayload.value = await api.providers()
  } catch {
    providersPayload.value = null
  }
}

function onProvidersChanged(p: ProvidersPayload) {
  providersPayload.value = p
}

// 页面被 KeepAlive 缓存：装完插件（features 变化）或从别的页签切回来时补拉一次，
// 否则卡片会停在「尚未配置」或旧的供应商数量上。
watch(providersEnabled, (on) => {
  if (on && !providersPayload.value) void loadProviders()
})
onActivated(() => {
  if (providersEnabled.value) void loadProviders()
})

const running = computed(() => settings.status?.running === true)
const lanDirect = computed(() => settings.config.lanDirect === true)
const remoteTunnel = computed(() => settings.config.remoteTunnel === true)
const tunnelURL = computed(() => settings.status?.tunnelURL || '')

// 网关自检页地址（/app/<应用>/opencode/_diag）：与 opencode 同源同前缀，
// 用来判断远程访问打不开是「普通请求不通」还是「长连接被中间层缓冲」。
const diagURL = computed(() => {
  const base = settings.runtime?.fnosEntryURL || settings.runtime?.consoleOpencodeURL || ''
  if (!base) return ''
  return base.replace(/\/+$/, '') + '/_diag'
})

function openDiag() {
  if (!diagURL.value) return
  window.open(diagURL.value, '_blank', 'noopener')
}

// 局域网直连卡片的状态文案：隧道模式同样会把 opencode 绑到 0.0.0.0，
// 只看 lanDirect 会显示成「只监听 127.0.0.1」，与事实不符。
const lanStateText = computed(() => {
  if (lanDirect.value) return t('oc_lan_state_on')
  if (remoteTunnel.value) return t('oc_lan_state_tunnel')
  return t('oc_lan_state_off')
})
// 后端保证 links 是数组；这里再兜一层 —— 任何原因拿到 null 时，模板里的 .length
// 会直接抛错并让整页变白（页面级兜底见 ViewSwitcher 的 onErrorCaptured）。
const pairLinks = computed(() => pair.value?.links ?? [])

// 剩余时间：配对码 5 分钟有效，过期后按钮变成「重新生成」，二维码留在原地但不可用。
const remainingText = computed(() => {
  if (!pair.value) return ''
  if (remaining.value <= 0) return t('oc_pair_expired')
  const m = Math.floor(remaining.value / 60)
  const s = remaining.value % 60
  return t('oc_pair_expires', { t: `${m}:${String(s).padStart(2, '0')}` })
})

function startTicker(seconds: number) {
  if (ticker) window.clearInterval(ticker)
  remaining.value = seconds
  ticker = window.setInterval(() => {
    if (remaining.value > 0) remaining.value -= 1
    if (remaining.value <= 0 && ticker) {
      window.clearInterval(ticker)
      ticker = undefined
    }
  }, 1000)
}

async function refresh() {
  // 先确保插件列表已就绪：features.providers 决定要不要请求/显示供应商卡片。
  await Promise.all([settings.load(), consolePlugins.load()])
  await loadProviders()
  try {
    ws.value = await api.workspace()
  } catch {
    ws.value = null
  }
}

async function onLanToggle(e: Event) {
  const on = (e.target as HTMLInputElement).checked
  lanBusy.value = true
  try {
    await api.setLanDirect(on)
    settings.config.lanDirect = on
    toast.show(on ? t('oc_lan_on_toast') : t('oc_lan_off_toast'), 'success')
    if (running.value) toast.show(t('oc_lan_restart'), 'info', 5000)
  } catch (err) {
    toast.show(uiErrText(err, t('common_op_failed')), 'error')
    // 回滚开关视觉：重新拉一次配置，避免 UI 与后端不一致
    await settings.load()
  } finally {
    lanBusy.value = false
  }
}

async function restartOpencode() {
  if (restarting.value) return
  restarting.value = true
  try {
    await api.opencodeRestart()
    toast.show(t('oc_restarted'), 'success')
    await settings.load()
    // 重启后「供应商待重启」标记会随进程启动时间一起消失，重新拉一次让卡片同步。
    await loadProviders()
    // 隧道模式下地址是异步出现的：轮询几次让界面尽快从「建立中」变成实际地址。
    if (remoteTunnel.value) {
      for (let i = 0; i < 20; i++) {
        await new Promise((resolve) => setTimeout(resolve, 3000))
        await settings.load()
        if (tunnelURL.value) break
      }
      if (!tunnelURL.value) {
        // 进程都没起来：多半是这台机器上 service 模式不可用，引导关掉隧道；
        // 进程在跑但地址还没出来：多半是出网不通或证书签发慢，等一会儿重新生成即可。
        toast.show(
          settings.status?.running ? t('oc_remote_not_ready') : t('oc_remote_start_failed'),
          'error',
          8000
        )
      }
    }
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    restarting.value = false
  }
}

async function onRemoteToggle(e: Event) {
  const on = (e.target as HTMLInputElement).checked
  remoteBusy.value = true
  try {
    await api.setRemoteTunnel(on)
    settings.config.remoteTunnel = on
    toast.show(on ? t('oc_remote_on_toast') : t('oc_remote_off_toast'), 'success')
    if (running.value) toast.show(t('oc_remote_restart_hint'), 'info', 5000)
  } catch (err) {
    toast.show(uiErrText(err, t('common_op_failed')), 'error')
    await settings.load()
  } finally {
    remoteBusy.value = false
  }
}

async function generatePair() {
  if (pairing.value) return
  pairing.value = true
  try {
    pair.value = await api.pair()
    startTicker(pair.value.expiresIn || 300)
  } catch (e) {
    pair.value = null
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    pairing.value = false
  }
}

// 一键把配对的前置条件补齐：打开局域网直连 → 重启 opencode → 等凭据就绪 → 重新生成。
// 之所以要用户点一下而不是自动做：重启会终止 opencode 里正在跑的会话，不能偷偷来。
async function enableLanAndRestart() {
  if (fixing.value) return
  fixing.value = true
  try {
    if (!lanDirect.value) {
      await api.setLanDirect(true)
      settings.config.lanDirect = true
    }
    if (running.value) await api.opencodeRestart()
    else await api.opencodeStart()
    // 重启后服务密码是异步从启动日志里捕获的，/api/pair 要等它才有凭据可用。
    for (let i = 0; i < 12; i++) {
      await new Promise((resolve) => setTimeout(resolve, 1500))
      const st = await api.opencodeStatus().catch(() => null)
      if (st?.running && st?.password) break
    }
    await settings.load()
    await generatePair()
    if (pair.value?.urls.length) toast.show(t('oc_pair_ready'), 'success')
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    fixing.value = false
  }
}

async function copy(text: string) {
  try {
    await copyText(text)
    toast.show(t('oc_copied'), 'success')
  } catch {
    toast.show(t('common_op_failed'), 'error')
  }
}

function goto(view: 'directory' | 'settings') {
  router.replace({ path: '/', query: { view } })
}

onMounted(refresh)
onBeforeUnmount(() => {
  if (ticker) window.clearInterval(ticker)
})
</script>

<template>
  <div class="pt-3 sm:pt-4 pb-8 sm:pb-12 px-4 sm:px-8 max-w-6xl mx-auto">
    <PageHeader sticky class="mb-3" :title="t('nav_oc_settings')" :icon="icons.opencode" />

    <div class="g-card-grid g-card-grid-2 g-fade-in">
      <!-- ① 配对设备 -->
      <section class="g-card p-5 col-span-full flex flex-col">
        <div class="flex flex-wrap items-start justify-between gap-3">
          <div class="min-w-0">
            <h2 class="font-display text-base font-semibold text-ink dark:text-white">{{ t('oc_pair_title') }}</h2>
            <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1">{{ t('oc_pair_desc') }}</p>
          </div>
          <button class="g-btn-primary h-9 px-4 text-xs flex-shrink-0" :disabled="pairing" @click="generatePair">
            <span
              v-if="pairing"
              class="w-3 h-3 rounded-full border-2 border-white/40 border-t-white animate-spin"
            ></span>
            {{ pair ? t('oc_pair_again') : t('oc_pair_btn') }}
          </button>
        </div>

        <div v-if="pair" class="mt-5 flex flex-wrap items-start gap-6">
          <div v-if="pair.qr" class="shrink-0">
            <img
              :src="pair.qr"
              :alt="t('oc_pair_title')"
              class="w-[180px] h-[180px] rounded-xl border border-line dark:border-[#2A2A32] bg-white p-2"
            >
          </div>
          <div class="flex-1 min-w-[240px] flex flex-col gap-3">
            <div>
              <div class="text-[11px] text-ink-soft dark:text-[#A6A6AD]">{{ t('oc_pair_code') }}</div>
              <div class="font-mono text-base font-semibold text-ink dark:text-white break-all mt-0.5">{{ pair.code }}</div>
              <div class="text-[11px] mt-1" :class="remaining > 0 ? 'text-ink-faint dark:text-[#8A8A92]' : 'text-warning-ink'">
                {{ remainingText }}
              </div>
            </div>

            <div v-if="pairLinks.length">
              <div class="text-[11px] text-ink-soft dark:text-[#A6A6AD] mb-1">{{ t('oc_pair_links') }}</div>
              <div v-for="link in pairLinks" :key="link" class="flex items-center gap-2 mb-1">
                <span
                  v-if="link.includes('.opentunnel.')"
                  class="px-1.5 py-0.5 rounded text-[10px] bg-brand/10 text-brand flex-shrink-0"
                >{{ t('oc_pair_public') }}</span>
                <code class="flex-1 min-w-0 truncate font-mono text-xs text-ink dark:text-[#EDEDF0]">{{ link }}</code>
                <button class="g-btn-secondary h-7 px-2 text-[11px]" @click="copy(link)">{{ t('oc_copy') }}</button>
              </div>
            </div>

            <div v-if="pair.warning" class="rounded-lg border border-warning/40 bg-warning/[0.06] px-3 py-2.5">
              <p class="text-xs text-warning-ink leading-relaxed">{{ pair.warning }}</p>
              <button
                class="g-btn-secondary h-8 px-3 text-xs mt-2"
                :disabled="fixing"
                @click="enableLanAndRestart"
              >
                <span
                  v-if="fixing"
                  class="w-3 h-3 rounded-full border-2 border-line dark:border-[#2A2A32] border-t-brand animate-spin"
                ></span>
                {{ lanDirect ? t('oc_pair_apply_restart') : t('oc_pair_enable_lan') }}
              </button>
            </div>
          </div>
        </div>

        <p v-else class="mt-4 text-xs text-ink-faint dark:text-[#8A8A92]">{{ t('oc_pair_empty') }}</p>
      </section>

      <!-- ② 局域网直连 -->
      <section class="g-card g-card-hover p-5 flex flex-col">
        <div class="flex items-start justify-between gap-3">
          <div class="min-w-0">
            <h2 class="font-display text-base font-semibold text-ink dark:text-white">{{ t('oc_lan_title') }}</h2>
            <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1">{{ t('oc_lan_desc') }}</p>
          </div>
          <label class="relative inline-flex items-center cursor-pointer select-none flex-shrink-0 mt-1">
            <input
              type="checkbox"
              class="sr-only peer"
              :checked="lanDirect"
              :disabled="lanBusy"
              :aria-label="t('oc_lan_title')"
              @change="onLanToggle"
            >
            <span class="w-11 h-6 bg-[#E8E8EC] dark:bg-[#2A2A32] rounded-full peer peer-checked:bg-brand transition-colors"></span>
            <span class="absolute left-0.5 top-0.5 w-5 h-5 bg-white rounded-full transition-transform peer-checked:translate-x-5"></span>
          </label>
        </div>

        <div class="mt-4 rounded-lg px-3 py-2.5 text-xs leading-relaxed"
          :class="lanDirect
            ? 'bg-brand/[0.06] text-ink-soft dark:text-[#A6A6AD]'
            : 'bg-black/[0.03] dark:bg-white/[0.05] text-ink-soft dark:text-[#A6A6AD]'"
        >
          <p>{{ lanStateText }}</p>
          <p class="mt-1 text-[11px] text-ink-faint dark:text-[#8A8A92]">{{ t('oc_lan_risk') }}</p>
        </div>

        <div class="mt-auto pt-4 flex flex-wrap items-center gap-2">
          <button class="g-btn-secondary h-8 px-3 text-xs" :disabled="restarting" @click="restartOpencode">
            {{ t('oc_apply_restart') }}
          </button>
          <span class="text-[11px] text-ink-faint dark:text-[#8A8A92]">{{ t('oc_apply_hint') }}</span>
        </div>
      </section>

      <!-- ③ 公网访问（OpenTunnel）：opencode 自带的隧道，配对地址会变成 https 子域名 -->
      <section class="g-card g-card-hover p-5 flex flex-col">
        <div class="flex items-start justify-between gap-3">
          <div class="min-w-0">
            <h2 class="font-display text-base font-semibold text-ink dark:text-white">{{ t('oc_remote_title') }}</h2>
            <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1">{{ t('oc_remote_desc') }}</p>
          </div>
          <label class="relative inline-flex items-center cursor-pointer select-none flex-shrink-0 mt-1">
            <input
              type="checkbox"
              class="sr-only peer"
              :checked="remoteTunnel"
              :disabled="remoteBusy"
              :aria-label="t('oc_remote_title')"
              @change="onRemoteToggle"
            >
            <span class="w-11 h-6 bg-[#E8E8EC] dark:bg-[#2A2A32] rounded-full peer peer-checked:bg-brand transition-colors"></span>
            <span class="absolute left-0.5 top-0.5 w-5 h-5 bg-white rounded-full transition-transform peer-checked:translate-x-5"></span>
          </label>
        </div>

        <div class="mt-4 rounded-lg bg-black/[0.03] dark:bg-white/[0.05] px-3 py-2.5 text-xs leading-relaxed">
          <template v-if="remoteTunnel">
            <p class="flex items-center gap-1.5 text-ink-soft dark:text-[#A6A6AD]">
              <span class="w-2 h-2 rounded-full" :class="tunnelURL ? 'bg-[#12B76A]' : 'bg-[#EF9F27]'"></span>
              {{ tunnelURL ? t('oc_remote_ready') : t('oc_remote_building') }}
            </p>
            <div v-if="tunnelURL" class="mt-1 flex items-center gap-2">
              <code class="flex-1 min-w-0 truncate font-mono text-[11px] text-ink dark:text-[#EDEDF0]">{{ tunnelURL }}</code>
              <button class="g-btn-secondary h-7 px-2 text-[11px]" @click="copy(tunnelURL)">{{ t('oc_copy') }}</button>
            </div>
          </template>
          <p v-else class="text-ink-soft dark:text-[#A6A6AD]">{{ t('oc_remote_state_off') }}</p>
          <p class="mt-1 text-[11px] text-ink-faint dark:text-[#8A8A92]">{{ t('oc_remote_risk') }}</p>
          <p class="mt-1 text-[11px] text-ink-faint dark:text-[#8A8A92]">{{ t('oc_remote_lan_note') }}</p>
        </div>

        <div class="mt-auto pt-4 flex flex-wrap items-center gap-2">
          <button class="g-btn-secondary h-8 px-3 text-xs" :disabled="restarting" @click="restartOpencode">
            <span
              v-if="restarting"
              class="w-3 h-3 rounded-full border-2 border-line dark:border-[#2A2A32] border-t-brand animate-spin"
            ></span>
            {{ t('oc_apply_restart') }}
          </button>
          <span class="text-[11px] text-ink-faint dark:text-[#8A8A92]">{{ t('oc_apply_hint') }}</span>
        </div>
      </section>

      <!-- ④ 模型供应商：由控制台插件 opencode-fnos-provider 点亮（features.providers）。
           卡片只给「有几个 / 要不要重启」，增删改都在弹窗里（一份 JSON 的编辑面比卡片大）。 -->
      <section v-if="providersEnabled" class="g-card g-card-hover p-5 flex flex-col">
        <div class="flex items-start justify-between gap-3">
          <div class="min-w-0">
            <h2 class="font-display text-base font-semibold text-ink dark:text-white">{{ t('prov_card_title') }}</h2>
            <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1">{{ t('prov_card_desc') }}</p>
          </div>
          <span
            v-if="providersRestart"
            class="shrink-0 rounded-full bg-warning/15 text-warning-ink px-2 py-0.5 text-[10px] font-medium"
          >{{ t('prov_card_restart') }}</span>
        </div>

        <div class="mt-4 rounded-lg bg-black/[0.03] dark:bg-white/[0.05] px-3 py-2.5">
          <p class="text-xs leading-relaxed" :class="providerCount ? 'text-ink-soft dark:text-[#A6A6AD]' : 'text-ink-faint dark:text-[#8A8A92]'">
            {{ providerCount ? t('prov_card_count', { p: providerCount, m: providerModelCount }) : t('prov_card_empty') }}
          </p>
          <p
            v-if="providersPayload?.path"
            class="mt-1 text-[11px] font-mono text-ink-faint dark:text-[#8A8A92] truncate"
            :title="providersPayload.path"
          >{{ providersPayload.path }}</p>
        </div>

        <div class="mt-auto pt-4 flex flex-wrap items-center gap-2">
          <button class="g-btn-secondary h-8 px-3 text-xs" @click="providersOpen = true">{{ t('prov_card_manage') }}</button>
          <button v-if="providersRestart" class="g-btn-secondary h-8 px-3 text-xs" :disabled="restarting" @click="restartOpencode">
            {{ t('oc_apply_restart') }}
          </button>
        </div>
      </section>

      <!-- ⑤ 工作目录 -->
      <section class="g-card g-card-hover p-5 flex flex-col">
        <h2 class="font-display text-base font-semibold text-ink dark:text-white">{{ t('oc_workdir') }}</h2>
        <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1">{{ t('oc_workdir_desc') }}</p>
        <div class="mt-3 rounded-lg bg-black/[0.03] dark:bg-white/[0.05] px-3 py-2.5">
          <div class="font-mono text-xs text-ink dark:text-[#EDEDF0] break-all">
            {{ ws?.effective || '—' }}
          </div>
          <div v-if="ws?.restartRequired" class="text-[11px] text-warning-ink mt-1">{{ t('oc_workdir_pending') }}</div>
        </div>
        <div class="mt-auto pt-4">
          <button class="g-btn-secondary h-8 px-3 text-xs" @click="goto('directory')">{{ t('oc_workdir_manage') }}</button>
        </div>
      </section>

      <!-- ⑥ 更多设置：与工作目录并排，凑满两列 -->
      <section class="g-card g-card-hover p-5 flex flex-col">
        <h2 class="font-display text-base font-semibold text-ink dark:text-white">{{ t('oc_more') }}</h2>
        <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1">{{ t('oc_more_desc') }}</p>
        <div class="mt-auto pt-4 flex flex-wrap gap-2">
          <button class="g-btn-secondary h-8 px-3 text-xs" @click="goto('settings')">{{ t('oc_more_go') }}</button>
          <button v-if="diagURL" class="g-btn-secondary h-8 px-3 text-xs" @click="openDiag">{{ t('oc_diag') }}</button>
        </div>
      </section>
    </div>

    <!-- 供应商管理弹窗（列表 ↔ 编辑器）：用弹窗而不是新页签，见组件顶部说明 -->
    <ProviderManagerDialog
      v-if="providersEnabled"
      :visible="providersOpen"
      @close="providersOpen = false"
      @changed="onProvidersChanged"
    />
  </div>
</template>
