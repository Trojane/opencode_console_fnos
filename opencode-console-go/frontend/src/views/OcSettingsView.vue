<script setup lang="ts">
import { computed, onActivated, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import ConfirmDialog from '@/components/ConfirmDialog.vue'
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
const remoteBusy = ref(false)
const restarting = ref(false)
// 远程访问开关只是「意图」：真正生效要重启 opencode，所以先弹确认。
const remoteConfirmOpen = ref(false)
const remotePending = ref(false)

const pair = ref<PairResult | null>(null)
const pairing = ref(false)
// 一键配对的阶段：idle=没在跑；restart=正在开远程访问/重启 opencode；
// prepare=只发码、不重启；tunnel=码已申请、正在等公网隧道地址（此时不出二维码，
// 与桌面端点「Pair a device」后的「Setting up remote access…」一致）。
const pairStep = ref<'idle' | 'restart' | 'prepare' | 'tunnel'>('idle')
const pairConfirmOpen = ref(false)
// 等隧道期间暂存配对码：这段时间 pair 为空（不展示局域网二维码），轮询拿到
// 公网地址后再一次性渲染二维码与链接。
const pendingCode = ref('')
const remaining = ref(0)
let ticker: number | undefined
let pairPoll: number | undefined
let pairPollStart = 0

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
const remoteTunnel = computed(() => settings.config.remoteTunnel === true)
const tunnelURL = computed(() => settings.status?.tunnelURL || '')

// 这次点「生成 / 重新生成」是否真的会重启 opencode：
//   公网访问还没开 → pairQuick 会先打开它，需要重启（进程带 --service 重新起）；
//   已开、但当前进程启动时没带 --service → 也要重启一次才生效；
//   已开且进程本来就是 --service 起的 → 只发码，不重启。
// 进度文案按这个判断走。以前无条件显示「正在开启公网访问并重启 opencode…」，
// 实际没重启也这么写，用户会以为每点一次就断一次会话。
const pairNeedsRestart = computed(
  () => running.value && (!remoteTunnel.value || settings.status?.remoteAtStart !== true)
)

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

// 远程访问是 opencode 服务的设置（service.json 的 remote），与桌面端一致：
// 切换开关就是一次「保存 + 重启」——绑定地址和隧道都在进程启动时确定。
// 重启会中断正在跑的会话，所以先弹确认；取消时开关弹回原状态。
function onRemoteToggle(e: Event) {
  const el = e.target as HTMLInputElement
  const on = el.checked
  if (remoteBusy.value || restarting.value) {
    el.checked = remoteTunnel.value
    return
  }
  remotePending.value = on
  if (!running.value) {
    void applyRemote(on)
    return
  }
  // 先复位：确认前开关保持原状态，避免界面撒谎
  el.checked = remoteTunnel.value
  remoteConfirmOpen.value = true
}

async function applyRemote(on: boolean) {
  remoteConfirmOpen.value = false
  remoteBusy.value = true
  try {
    await api.setRemoteTunnel(on)
    settings.config.remoteTunnel = on
    if (running.value) {
      // restartOpencode() 自带「已重启」提示，并在远程开启时轮询隧道地址。
      await restartOpencode()
    } else {
      toast.show(on ? t('oc_remote_on_toast') : t('oc_remote_off_toast'), 'success')
      await settings.load()
    }
  } catch (err) {
    toast.show(uiErrText(err, t('common_op_failed')), 'error')
    await settings.load()
  } finally {
    remoteBusy.value = false
  }
}

// 进度文案：请求进行中显示分步状态；等隧道那段由卡片里的居中面板负责，这里不再重复。
const pairBusyText = computed(() => {
  if (!pairing.value) return ''
  return pairStep.value === 'restart' ? t('oc_pair_step_restart') : t('oc_pair_step_prepare')
})

// 一键配对主入口：不再要求用户先手动打开「公网访问」、再点「应用重启」、再回来点一次。
// 远程访问没开时先弹确认 —— 开隧道会把 opencode 暴露到公网，且需要重启（正在跑的
// 会话会中断），这两件事必须让用户明确同意，不能偷偷做。
function pairNow() {
  if (pairing.value) return
  // 需要明确同意的两种情况：这次会把 opencode 暴露到公网（远程访问原本关着），
  // 或远程已开但当前进程不是服务模式、点下去要重启一次（会打断正在生成的回复）。
  if (!remoteTunnel.value || pairNeedsRestart.value) {
    pairConfirmOpen.value = true
    return
  }
  void runPair()
}

async function runPair() {
  pairConfirmOpen.value = false
  if (pairing.value) return
  pairing.value = true
  stopPairPoll()
  pendingCode.value = ''
  // 先在本地判定这一步会不会重启（翻转开关会改变 pairNeedsRestart 的结果）。
  const needsRestart = pairNeedsRestart.value
  pairStep.value = needsRestart ? 'restart' : 'prepare'
  // 后端进入 /api/pair/quick 后第一件事就是写 remoteTunnel=true 并保存；把开关先翻过去，
  // 用户不必等二维码/隧道生成完才看到「远程访问已开启」。失败时 catch 里重新 load 纠正。
  if (!remoteTunnel.value) settings.config.remoteTunnel = true
  try {
    // 后端一条链路做完：开远程访问（幂等）→ 需要时重启 → 发码 → 等几秒隧道。
    const res = await api.pairQuick(5)
    if (res.expiresIn && res.expiresIn > 0) startTicker(res.expiresIn)
    // 真的重启过才提示：让用户知道现有会话为什么断，也说明这次只是发码。
    if (res.restarted) toast.show(t('oc_pair_restarted'), 'info', 4000)
    await settings.load()
    if (res.tunnelPending) {
      // 隧道还在建立：和桌面端一样只显示「正在设置远程访问…」。这里**不给**局域网
      // 二维码 —— 那种码换个网络就失效，而且用户会以为「要再点一次重新生成才出公网」。
      pair.value = null
      pendingCode.value = res.code
      pairStep.value = 'tunnel'
      startPairPoll(res.code)
    } else {
      pair.value = res
      pairStep.value = 'idle'
      if (res.urls.length) toast.show(t('oc_pair_ready'), 'success')
    }
  } catch (e) {
    pairStep.value = 'idle'
    // 失败时远程访问可能已经写进配置（后端先开远程再重启/发码），按真实状态纠正开关。
    void settings.load()
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    pairing.value = false
  }
}

// 隧道就绪前每 2 秒用同一个码重算地址：公网地址一出现就渲染二维码并提示。
// 3 分钟还没出现就停下并提示检查出网（配对码本身 5 分钟有效，仍可重试）。
function startPairPoll(code: string) {
  stopPairPoll()
  pairPollStart = Date.now()
  pairPoll = window.setInterval(async () => {
    if (pendingCode.value !== code) {
      stopPairPoll()
      return
    }
    if (Date.now() - pairPollStart > 180_000) {
      pendingCode.value = ''
      pairStep.value = 'idle'
      stopPairPoll()
      toast.show(t('oc_pair_tunnel_failed'), 'error', 8000)
      return
    }
    try {
      const res = await api.pairStatus(code)
      if (res.tunnelURL || res.urls.length) {
        pair.value = res
        pendingCode.value = ''
        pairStep.value = 'idle'
        stopPairPoll()
        toast.show(t('oc_pair_ready'), 'success')
      }
    } catch {
      // 网络抖动：下一轮再试，不清掉正在等待的状态。
    }
  }, 2000)
}

function stopPairPoll() {
  if (pairPoll) {
    window.clearInterval(pairPoll)
    pairPoll = undefined
  }
}

// 关闭远程访问后，已经生成的配对码与隧道地址都失效了：立刻清掉二维码与轮询，
// 否则开关明明已经关了，页面上还挂着一个公网链接，用户会以为它还能扫。
watch(remoteTunnel, (on) => {
  if (on) return
  stopPairPoll()
  pendingCode.value = ''
  pair.value = null
  pairStep.value = 'idle'
  remaining.value = 0
})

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
  stopPairPoll()
})
</script>

<template>
  <div class="pt-3 sm:pt-4 pb-8 sm:pb-12 px-4 sm:px-8 max-w-6xl mx-auto">
    <PageHeader sticky class="mb-3" :title="t('nav_oc_settings')" :icon="icons.opencode" />

    <div class="g-card-grid g-card-grid-2 g-fade-in">
      <!-- ① 配对：版式对齐 OpenCode 桌面端 Settings → Pairing ——
           一段说明 +「配对设备」（一次性配对码）与「远程访问」（常驻开关）两行。 -->
      <section class="g-card p-5 col-span-full flex flex-col">
        <h2 class="font-display text-base font-semibold text-ink dark:text-white">{{ t('oc_pair_title') }}</h2>
        <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1">{{ t('oc_pair_desc') }}</p>

        <!-- 配对设备：一次性配对码（5 分钟）。二维码与链接在下面单独一块，没有码时只占一行。 -->
        <div class="mt-4 pt-4 border-t border-line dark:border-[#2A2A32] flex flex-wrap items-start justify-between gap-3">
          <div class="min-w-0 flex-1">
            <h3 class="text-sm font-semibold text-ink dark:text-white">{{ t('oc_pair_device_title') }}</h3>
            <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1 max-w-2xl">{{ t('oc_pair_device_desc') }}</p>
            <p
              v-if="pairBusyText"
              class="text-xs text-brand mt-1.5 flex items-center gap-1.5"
            >
              <span class="w-3 h-3 rounded-full border-2 border-brand/30 border-t-brand animate-spin"></span>
              {{ pairBusyText }}
            </p>
          </div>
          <button class="g-btn-primary h-9 px-4 text-xs flex-shrink-0" :disabled="pairing" @click="pairNow">
            <span
              v-if="pairing"
              class="w-3 h-3 rounded-full border-2 border-white/40 border-t-white animate-spin"
            ></span>
            {{ pair ? t('oc_pair_again') : t('oc_pair_btn') }}
          </button>
        </div>

        <!-- 等隧道：与桌面端点「Pair a device」后的状态一致 —— 居中转圈，隧道就绪前
             不给二维码（先给局域网码会让人以为「再点一次才出公网」）。 -->
        <div
          v-if="pairStep === 'tunnel'"
          class="mt-5 rounded-xl border border-line dark:border-[#2A2A32] bg-black/[0.02] dark:bg-white/[0.03] px-6 py-10 flex flex-col items-center text-center"
        >
          <span class="w-7 h-7 rounded-full border-2 border-brand/25 border-t-brand animate-spin"></span>
          <p class="mt-3 text-sm font-medium text-ink dark:text-white">{{ t('oc_pair_setup_title') }}</p>
          <p class="mt-1 text-xs text-ink-faint dark:text-[#8A8A92]">{{ t('oc_pair_setup_hint') }}</p>
        </div>

        <div v-if="pair && pairStep !== 'tunnel'" class="mt-5 flex flex-wrap items-start gap-6">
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
                v-if="pair.tunnelPending"
                class="g-btn-secondary h-8 px-3 text-xs mt-2"
                :disabled="pairing"
                @click="pairNow"
              >
                {{ t('oc_pair_again') }}
              </button>
            </div>
          </div>
        </div>

        <p v-else-if="pairStep !== 'tunnel'" class="mt-4 text-xs text-ink-faint dark:text-[#8A8A92]">{{ t('oc_pair_empty') }}</p>

        <!-- 远程访问：常驻开关（service.json 的 remote），与桌面端一致 —— 切换即保存
             并重启 opencode（确认后），没有「先改再点重启」这一步。关掉后已配对的
             设备会断开，直到重新配对。 -->
        <div class="mt-4 pt-4 border-t border-line dark:border-[#2A2A32] flex flex-wrap items-start justify-between gap-3">
          <div class="min-w-0 flex-1">
            <h3 class="text-sm font-semibold text-ink dark:text-white">{{ t('oc_remote_title') }}</h3>
            <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1 max-w-2xl">{{ t('oc_remote_desc') }}</p>

            <!-- 远程访问开着时只留一行状态 + 隧道地址（桌面端这里没有额外说明文字）；
                关闭时不放任何灰底提示块 —— 「开启会暴露公网」这类内容已经写在开关的
                确认弹窗里，常驻三行只会把卡片撑长。 -->
            <div
              v-if="remoteTunnel"
              class="mt-3 rounded-lg bg-black/[0.03] dark:bg-white/[0.05] px-3 py-2.5 text-xs leading-relaxed"
            >
              <p class="flex items-center gap-1.5 text-ink-soft dark:text-[#A6A6AD]">
                <span class="w-2 h-2 rounded-full" :class="tunnelURL ? 'bg-[#12B76A]' : 'bg-[#EF9F27]'"></span>
                {{ tunnelURL ? t('oc_remote_ready') : t('oc_remote_building') }}
              </p>
              <div v-if="tunnelURL" class="mt-1 flex items-center gap-2">
                <code class="flex-1 min-w-0 truncate font-mono text-[11px] text-ink dark:text-[#EDEDF0]">{{ tunnelURL }}</code>
                <button class="g-btn-secondary h-7 px-2 text-[11px]" @click="copy(tunnelURL)">{{ t('oc_copy') }}</button>
              </div>
            </div>
          </div>
          <label class="relative inline-flex items-center cursor-pointer select-none flex-shrink-0 mt-1">
            <input
              type="checkbox"
              class="sr-only peer"
              :checked="remoteTunnel"
              :disabled="remoteBusy || restarting || pairing"
              :aria-label="t('oc_remote_title')"
              @change="onRemoteToggle"
            >
            <span class="w-11 h-6 bg-[#E8E8EC] dark:bg-[#2A2A32] rounded-full peer peer-checked:bg-brand transition-colors"></span>
            <span class="absolute left-0.5 top-0.5 w-5 h-5 bg-white rounded-full transition-transform peer-checked:translate-x-5"></span>
          </label>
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
          <div
            class="font-mono text-xs break-all"
            :class="ws?.effective ? 'text-ink dark:text-[#EDEDF0]' : 'text-warning-ink'"
          >
            {{ ws?.effective || t('oc_workdir_unset') }}
          </div>
          <div v-if="ws?.restartRequired" class="text-[11px] text-warning-ink mt-1">{{ t('oc_workdir_pending') }}</div>
        </div>
        <p class="mt-auto pt-4 text-[11px] text-ink-faint dark:text-[#8A8A92]">
          {{ t('oc_workdir_default_hint') }}
        </p>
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

    <!-- 一键配对首次开启远程访问前的确认：会暴露到公网并重启 opencode，
         正在跑的会话会中断，必须让用户明确同意（不偷偷做）。 -->
    <ConfirmDialog
      :visible="pairConfirmOpen"
      :title="t('oc_pair_confirm_title')"
      :message="t('oc_pair_confirm_msg')"
      :confirm-text="t('oc_pair_confirm_ok')"
      :cancel-text="t('confirm_cancel')"
      :confirm-loading="pairing"
      @update:visible="pairConfirmOpen = $event"
      @confirm="runPair"
      @cancel="pairConfirmOpen = false"
    />

    <!-- 远程访问开关的确认：切换后要重启 opencode，正在跑的会话会中断。 -->
    <ConfirmDialog
      :visible="remoteConfirmOpen"
      :title="t('oc_remote_confirm_title')"
      :message="t('oc_remote_confirm_msg')"
      :confirm-text="t('oc_remote_confirm_ok')"
      :cancel-text="t('confirm_cancel')"
      :confirm-loading="remoteBusy"
      @update:visible="remoteConfirmOpen = $event"
      @confirm="applyRemote(remotePending)"
      @cancel="remoteConfirmOpen = false"
    />

    <!-- 供应商管理弹窗（列表 ↔ 编辑器）：用弹窗而不是新页签，见组件顶部说明 -->
    <ProviderManagerDialog
      v-if="providersEnabled"
      :visible="providersOpen"
      @close="providersOpen = false"
      @changed="onProvidersChanged"
    />
  </div>
</template>
