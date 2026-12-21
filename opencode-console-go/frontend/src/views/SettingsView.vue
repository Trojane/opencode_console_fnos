<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { useSettingsStore } from '@/stores/settings'
import { useToastStore } from '@/stores/toast'
import { useI18n, setLocale } from '@/composables/useI18n'
import { useTheme } from '@/composables/useTheme'
import PageHeader from '@/components/PageHeader.vue'
import OpencodeEnvDialog from '@/components/OpencodeEnvDialog.vue'
import AboutDialog from '@/components/AboutDialog.vue'
import { icons } from '@/utils/icons'
import { api } from '@/serverapi'

// 设置页的字段分**两类**，动之前先看清属于哪一类（新增字段时同样要归到某一类）：
//
// ① 即时保存 —— 改动/增删立刻 store.save() 落盘，不需要点「保存配置」：
//    · 「代理opencode」开关 —— 重启 opencode 生效（代理是 opencode 启动时下发的环境变量）
//    · 「自动设置」（堆内存）开关 —— 重启 opencode 生效
//    · 「启用登录鉴权」开关 —— 立即生效
//    · 控制台设置（主题/语言）—— 只写浏览器 localStorage，连后端都不过
//    这些项各自弹的提示见下面各 on* 处理函数。
//
// ② 需点「保存配置」才落盘 —— 只改本地 config，改动后**不生效也不落盘**：
//    · 代理地址（proxyAddr）—— 保存后落盘；opencode 需重启才用上新地址
//    · npm 镜像源（npmRegistry）—— 保存后落盘；opencode / 插件下一次安装、更新与版本检测即用新源
//    · opencode 端口（opencodePort）—— 保存后落盘；opencode 运行中时该输入框禁用（后端保存时保留旧值）
//    · 反代监听端口（proxyPort）与 IPv6 通配监听开关（proxyListenIPv6）——
//      保存时**即时重绑**监听（绑定失败则整次拒绝保存）
//    · node 堆内存上限（opencodeMemLimit）—— 保存后落盘；重启 opencode 生效
//    · 自定义环境变量开关（opencodeEnvEnabled）—— 保存后落盘；重启 opencode 生效
//      （变量表本身由弹窗单独加密落盘，见 OpencodeEnvDialog；开关只决定要不要注入）
//    · 访问密码（password）—— 保存后落盘；下次登录校验用新密码
//    · 登录有效期（authTTLHours）—— 保存后落盘；立即影响后续签发/校验
//    这一类统一走 onPendingChange()：改动后在标题栏显示「未保存」，并弹一次「保存后生效」。
//
// 注意：即时保存提交的是**整份配置**，所以它会把②类里未点保存的改动一并写下去 ——
// 因此任何一次保存成功都要清掉「未保存」状态（见下面 watch store.savedSeq）。

const store = useSettingsStore()
const { config, runtime, locked, loading, memLimitLevel } = storeToRefs(store)
const toast = useToastStore()
const { t } = useI18n()
const { themeMode, setTheme } = useTheme()
const { locale } = useI18n()

// 「自定义环境变量」弹窗：变量表单独落盘（变量值加密），开关走设置页的「保存配置」
const envDialogOpen = ref(false)
const envCount = ref<number | null>(null)
const envSummary = computed(() => {
  if (envCount.value === null) return t('settings_opencode_env_hint')
  if (envCount.value === 0) return t('settings_opencode_env_empty')
  return t('settings_opencode_env_configured', { n: envCount.value })
})

async function loadEnvCount() {
  try {
    const p = await api.opencodeEnv()
    envCount.value = p.variables?.length ?? 0
  } catch {
    envCount.value = null
  }
}

function onOpencodeEnvSaved() {
  // 预览没有启用开关：保存变量即视为启用，仍需点「保存配置」落盘。
  config.value.opencodeEnvEnabled = true
  store.markOpencodeEnvDirty()
  void loadEnvCount()
  onPendingChange()
  toast.show(t('opencode_env_saved_plain'), 'success')
}

// 「关于」弹窗（标题栏「保存配置」左侧的按钮打开）：只读信息面板，与设置项无关
const aboutVisible = ref(false)

// npm 镜像源选项：value 必须与后端 npmMirrors 的 Slug 一致（server.go）。
// 默认阿里云；官方源只有用户主动选中时才会被使用。
const npmRegistryOptions = [
  { value: 'aliyun', label: 'settings_npm_registry_aliyun', host: 'registry.npmmirror.com' },
  { value: 'tencent', label: 'settings_npm_registry_tencent', host: 'mirrors.cloud.tencent.com' },
  { value: 'huawei', label: 'settings_npm_registry_huawei', host: 'repo.huaweicloud.com' },
  { value: 'npmjs', label: 'settings_npm_registry_official', host: 'registry.npmjs.org' }
] as const

// 访问密码明文/密文切换
const showPassword = ref(false)

// 控制台设置变更：实时生效，仅保存在浏览器 localStorage，不持久化到后端
function onThemeChange() {
  setTheme(themeMode.value)
}
function onLanguageChange() {
  setLocale(locale.value)
}

// 安全标点：与后端 auth.go 的 safePunctStr 保持一致
const SAFE_PUNCT = new Set('.,-_:/@%^=+~')

// 前端密码校验：至少 8 位，且必须同时含字母、数字、标点；
// 危险标点（ASCII 中不属于安全集合的字符）会拒绝，非 ASCII 字符允许。
function validatePassword(pwd: string): string {
  if (pwd.length < 8) return t('pwd_too_short')
  let hasLetter = false
  let hasDigit = false
  let hasPunct = false
  for (const ch of pwd) {
    if (ch >= '0' && ch <= '9') { hasDigit = true; continue }
    if ((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')) { hasLetter = true; continue }
    if (SAFE_PUNCT.has(ch)) { hasPunct = true; continue }
    if (ch.charCodeAt(0) < 128) return t('pwd_danger_punct', { ch })
  }
  if (!hasLetter) return t('pwd_missing_letter')
  if (!hasDigit) return t('pwd_missing_digit')
  if (!hasPunct) return t('pwd_missing_punct')
  return ''
}

// 用户可配置端口（opencode 端口 / 反代监听端口）的取值范围，与后端 config.go 的
// minListenPort/maxListenPort 保持一致：下限 1025 是刻意的 —— 应用以自身 uid
// （非 root）运行，绑定 <1025 的特权端口需要 CAP_NET_BIND_SERVICE，注定失败。
const PORT_MIN = 1025
const PORT_MAX = 65535

// 保存前校验：仅当开启登录鉴权且填写了密码时，才要求满足强度要求（≥8位，含字母、数字、标点）；
// 关闭鉴权时不校验，与后端 handleSaveSettings 保持一致
function submit() {
  const pwd = config.value.password
  if (config.value.authEnabled && pwd) {
    const err = validatePassword(pwd)
    if (err) {
      toast.show(err, 'error')
      return
    }
  }
  // 端口校验（后端 handleSaveSettings 有同一套校验，这里先拦一道给出可读提示）：
  // 两个端口都必须落在 1025-65535，且不能相同 —— 相同会争抢同一个 TCP 端口。
  const validPort = (p: unknown) => Number.isInteger(p) && (p as number) >= PORT_MIN && (p as number) <= PORT_MAX
  if (!validPort(config.value.opencodePort)) {
    toast.show(t('settings_port_invalid', { min: PORT_MIN, max: PORT_MAX }), 'error')
    return
  }
  if (!validPort(config.value.proxyPort)) {
    toast.show(t('settings_port_invalid', { min: PORT_MIN, max: PORT_MAX }), 'error')
    return
  }
  if (config.value.proxyPort === config.value.opencodePort) {
    toast.show(t('settings_port_same'), 'error')
    return
  }
  // 保存成功的「已保存 / 需重启」提示由 store.save() 内置（这里不传 false）
  store.save()
}

// --- ② 类字段（需点保存）的统一提示 ---
//
// 这类字段（代理地址 / 两个端口 / 堆内存上限 / 密码 / 登录有效期）只改本地 config，
// 必须点右上角「保存配置」才落盘生效，因此改动后统一提示一次「保存后生效」，
// 并在标题栏挂一个「未保存」标记（toast 只停几秒，标题栏标记会一直留到保存成功）。
//
// 只绑 @change（失焦/回车/下拉提交时触发），不绑 @input —— 否则边打字边弹，既吵也会
// 把提示消费掉（同一次未保存期间只提示一次，靠 saveHintShown 去重）。
const unsaved = ref(false)
let saveHintShown = false
// 「上次保存/加载」的配置快照。只按 JSON 深比较，用户把值改回原样后能自动清掉未保存标记。
const savedConfigJson = ref('')
function snapshotConfig(): string {
  try {
    return JSON.stringify(config.value)
  } catch {
    return ''
  }
}
// 后端可能省略空密码/空代理地址；补成空串，保证「改回原值」时与基准一致。
function normalizeConfig() {
  if (typeof config.value.password !== 'string') config.value.password = ''
  if (typeof config.value.proxyAddr !== 'string') config.value.proxyAddr = ''
}
function refreshSavedConfig() {
  normalizeConfig()
  savedConfigJson.value = snapshotConfig()
}

function onPendingChange() {
  const dirty = snapshotConfig() !== savedConfigJson.value
  unsaved.value = dirty
  if (!dirty) {
    // 改回原值：下次再修改时重新允许弹一次「保存后生效」提示。
    saveHintShown = false
    return
  }
  if (saveHintShown) return
  saveHintShown = true
  toast.show(t('settings_need_save'), 'info', 5000)
}

// 任何一次保存成功（含①类那些即时保存 —— 它们提交整份配置，会把这些字段一并落盘）
// 都清掉「未保存」：store.savedSeq 在 store.save() 成功返回前自增。
watch(
  () => store.savedSeq,
  () => {
    unsaved.value = false
    saveHintShown = false
    refreshSavedConfig()
  }
)

onMounted(async () => {
  await store.load()
  refreshSavedConfig()
  void loadEnvCount()
})

// --- 开关即时保存 ---
// 以下即时保存都要看 store.save() 的返回值：返回 false 表示这次保存被拒绝
// （如堆内存上限过低）或后端报错，此时不能再弹「已保存」的成功提示。

// 「代理opencode」开关：即时保存，提示需重启 opencode 生效（代理是 opencode 启动时下发的环境变量）
async function onProxyToggle() {
  if (!(await store.save(false))) return
  toast.show(t('saved_proxy_restart'), 'info', 5000)
}

// 堆内存「自动设置」开关：即时保存，提示需重启 opencode 生效。
// 注意：保存被拒时（手动值 < MEM_LIMIT_MIN_MB）**不把开关回滚**，与鉴权开关的处理
// 相反 —— 回滚成「自动设置」会让上面的输入框重新禁用，用户就没法把值改大了。
async function onMemAutoToggle() {
  if (!(await store.save(false))) return
  toast.show(t('saved_mem_restart'), 'info', 5000)
}

// 堆内存上限输入框的展示值：
//  - 「自动设置」打开时，输入框（禁用）展示当前 node 自身的堆上限 —— 后端用
//    `v8.getHeapStatistics().heap_size_limit` 折算出的 MB 数（runtime.nodeHeapLimitMB），
//    这才是自动设置实际生效的上限；不再展示持久化的手动值；
//  - 关闭时展示并编辑持久化的手动值。
// 写入只发生在关闭状态下（禁用时不会触发 setter），因此展示值不会覆盖手动值。
// 探测不到（后端返回 0）时显示空，避免让用户以为上限是 0。
const memLimit = computed<number | string>({
  get: () =>
    config.value.opencodeMemAuto
      ? (runtime.value?.nodeHeapLimitMB || '')
      : config.value.opencodeMemLimit,
  set: (v) => {
    config.value.opencodeMemLimit = Number(v) || 0
  }
})

// 鉴权登录开关：即时保存。开启前先做前端密码强度校验（i18n 提示，失败回滚开关）；
// 关闭鉴权时不校验密码，允许直接关闭。
async function onAuthToggle() {
  const pwd = config.value.password
  if (config.value.authEnabled && pwd) {
    const err = validatePassword(pwd)
    if (err) {
      config.value.authEnabled = false // 回滚开关，避免 UI 与后端状态不一致
      toast.show(err, 'error')
      return
    }
  }
  if (!(await store.save(false))) return
  toast.show(t('settings_toggle_saved'), 'success')
}
</script>

<template>
  <div class="pt-3.5 sm:pt-4 pb-8 sm:pb-12 px-3.5 sm:px-6 max-w-[1120px] mx-auto">
    <!-- 页头（图标 + 标题 + 未保存标记 + 关于 + 保存按钮；标题栏按钮统一样式：小一号字号 + 细边框 + 不填充底色） -->
    <PageHeader sticky class="mb-3" :title="t('settings_title')" :subtitle="t('page_sub_settings')" :icon="icons.settings">
      <!-- ② 类字段（需点保存才生效）改动后的常驻标记：toast 只停几秒，这个留到保存成功 -->
      <span v-if="unsaved" class="g-badge g-badge-warn flex-shrink-0">{{ t('settings_unsaved') }}</span>
      <button class="g-btn-secondary h-[42px] sm:h-[38px] px-3.5 text-[13px]" @click="aboutVisible = true">{{ t('about') }}</button>
      <button class="g-btn-primary h-[42px] sm:h-[38px] px-3.5 text-[13px]" :disabled="loading" @click="submit()">{{ t('settings_save') }}</button>
    </PageHeader>

    <!-- 五个卡片：端口 / 运行环境 / 登录鉴权 / 加速设置 / 控制台设置。
         桌面固定两列（2×2：控制台设置卡片在桌面隐藏），窄屏沿用 .g-card-grid
         的自适应列数（手机为单列）。 -->
    <div class="g-card-grid g-card-grid-2 items-stretch g-fade-in">
      <!-- ① 端口：opencode 端口 / 反代监听端口 -->
      <section class="g-card g-card-hover p-5 flex flex-col">
        <div class="flex items-center gap-2.5 mb-3.5">
          <span class="g-card-icon"><span class="w-4 h-4 inline-block" v-html="icons.server"></span></span>
          <div class="min-w-0">
            <h2 class="font-display text-[15px] font-semibold text-ink dark:text-white">{{ t('settings_card_port') }}</h2>
            <p class="text-xs text-ink-faint mt-0.5">{{ t('settings_card_port_desc') }}</p>
          </div>
        </div>

        <div class="flex flex-col gap-4">
          <div>
            <div class="mb-1.5 flex items-center justify-between gap-2">
              <label class="block text-sm text-ink-soft dark:text-[#A8B6C9]">{{ t('settings_opencode_port') }}</label>
              <span class="g-badge g-badge-neutral">{{ locked ? t('settings_port_locked') : t('settings_port_editable') }}</span>
            </div>
            <input
              v-model.number="config.opencodePort"
              type="number"
              :min="PORT_MIN"
              :max="PORT_MAX"
              autocomplete="off"
              :disabled="locked"
              class="g-input font-mono disabled:cursor-not-allowed"
              @change="onPendingChange"
              @keyup.enter="submit()"
            />
            <p class="text-xs text-ink-faint dark:text-[#8A9BB2] mt-1.5">{{ t('settings_opencode_port_hint') }}</p>
          </div>

          <!-- 反向代理监听端口（外部端口访问）：由 opencode 自己监听，保存后即时重绑生效 -->
          <div>
            <div class="mb-1.5 flex items-center justify-between gap-2">
              <label class="block text-sm text-ink-soft dark:text-[#A8B6C9]">{{ t('settings_proxy_port') }}</label>
              <span class="g-badge g-badge-ok">{{ t('settings_port_instant') }}</span>
            </div>
            <input
              v-model.number="config.proxyPort"
              type="number"
              :min="PORT_MIN"
              :max="PORT_MAX"
              autocomplete="off"
              class="g-input font-mono"
              @change="onPendingChange"
              @keyup.enter="submit()"
            />
            <p class="text-xs text-ink-faint dark:text-[#8A9BB2] mt-1.5">{{ t('settings_proxy_port_hint') }}</p>
          </div>

          <!-- IPv6 通配监听开关：默认关闭，只绑定 IPv4 0.0.0.0（应用商店审核要求）。
               开启后绑定 [::]（双栈），存在把服务暴露到 IPv6 网络的风险，必须由用户主动打开。 -->
          <div class="pt-1 border-t border-line dark:border-[#222C3D]">
            <div class="flex items-center justify-between gap-3">
              <div class="min-w-0">
                <div class="text-sm font-medium text-ink dark:text-[#F8FAFC]">{{ t('settings_proxy_ipv6') }}</div>
                <p class="text-xs text-ink-faint dark:text-[#8A9BB2] mt-0.5">{{ t('settings_proxy_ipv6_hint') }}</p>
              </div>
              <label class="relative inline-flex items-center cursor-pointer flex-shrink-0">
                <input
                  type="checkbox"
                  v-model="config.proxyListenIPv6"
                  class="sr-only peer"
                  @change="onPendingChange"
                />
                <span class="w-11 h-6 bg-[#D9E2DF] dark:bg-[#222C3D] rounded-full peer peer-checked:bg-brand transition-colors"></span>
                <span class="absolute left-0.5 top-0.5 w-5 h-5 bg-white rounded-full transition-transform peer-checked:translate-x-5"></span>
              </label>
            </div>
            <p v-if="config.proxyListenIPv6" class="text-xs text-danger-ink mt-1.5">
              {{ t('settings_proxy_ipv6_warn') }}
            </p>
          </div>
        </div>
      </section>

      <!-- ② 运行环境：node 堆内存上限（含自动设置）+ 自定义环境变量开关 -->
      <section class="g-card g-card-hover p-5 flex flex-col">
        <div class="flex items-center gap-2.5 mb-3.5">
          <span class="g-card-icon"><span class="w-4 h-4 inline-block" v-html="icons.code"></span></span>
          <div class="min-w-0">
            <h2 class="font-display text-[15px] font-semibold text-ink dark:text-white">{{ t('settings_card_node') }}</h2>
            <p class="text-xs text-ink-faint mt-0.5">{{ t('settings_card_node_desc') }}</p>
          </div>
        </div>

        <div class="flex flex-col gap-4">
          <!-- 自动设置开关：关闭时传 NODE_OPTIONS，由系统 node 自动分配内存 -->
          <div class="flex items-center justify-between gap-3">
            <div>
              <div class="text-sm font-medium text-ink dark:text-[#F8FAFC]">{{ t('settings_opencode_mem_auto') }}</div>
              <div class="text-xs text-ink-faint mt-0.5">{{ t('settings_opencode_mem_auto_hint') }}</div>
            </div>
            <label class="relative inline-flex items-center cursor-pointer flex-shrink-0">
              <input type="checkbox" v-model="config.opencodeMemAuto" class="sr-only peer" @change="onMemAutoToggle">
              <span class="w-11 h-6 bg-[#D9E2DF] dark:bg-[#222C3D] rounded-full peer peer-checked:bg-brand transition-colors"></span>
              <span class="absolute left-0.5 top-0.5 w-5 h-5 bg-white rounded-full transition-transform peer-checked:translate-x-5"></span>
            </label>
          </div>

          <!-- node 堆内存上限（MB，单位已在标签里说明，输入框内不再重复） -->
          <div class="pt-1">
            <label class="block text-sm text-ink-soft dark:text-[#A8B6C9] mb-1.5">
              {{ t('settings_opencode_mem_limit') }} <span class="text-ink-faint">{{ t('settings_opencode_mem_mb') }}</span>
            </label>
            <input
              v-model.number="memLimit"
              type="number"
              min="1"
              max="65536"
              autocomplete="off"
              :disabled="config.opencodeMemAuto"
              class="g-input font-mono disabled:cursor-not-allowed"
              @change="onPendingChange"
            />
            <!-- 输入框下的说明/告警（两者互斥）：
                 - 手动设置且过低：「<800」黄字提醒但不阻止保存，「<500」红字并阻止保存
                   （阻止逻辑在 store.save()，后端有同阈值校验兜底）；
                 - 其余情况：自动设置时说明当前上限由系统 node 决定，手动时给一般提示。 -->
            <p v-if="memLimitLevel === 'danger'" class="text-xs text-danger-ink mt-1.5">
              {{ t('settings_opencode_mem_too_low') }}
            </p>
            <p v-else-if="memLimitLevel === 'warn'" class="text-xs text-warning-ink mt-1.5">
              {{ t('settings_opencode_mem_warn') }}
            </p>
            <p v-else-if="!config.opencodeMemAuto" class="text-xs text-ink-faint dark:text-[#8A9BB2] mt-1.5">
              {{ t('settings_opencode_mem_hint') }}
            </p>
          </div>

          <!-- 自定义环境变量：开关只决定 buildEnv 要不要注入；变量表由齿轮弹窗单独
               落盘（变量值加密，见 OpencodeEnvDialog）。改完需点「保存配置」并重启 opencode 才生效。 -->
          <div class="pt-1">
            <div class="flex items-start justify-between gap-3">
              <div class="min-w-0">
                <div class="text-sm font-medium text-ink dark:text-[#F8FAFC]">{{ t('settings_opencode_env') }}</div>
                <p class="text-xs text-ink-faint dark:text-[#8A9BB2] mt-0.5">{{ envSummary }}</p>
              </div>
              <button
                class="g-btn-secondary h-8 px-3 text-xs shrink-0"
                @click="envDialogOpen = true"
              >{{ t('settings_opencode_env_edit') }}</button>
            </div>
          </div>
        </div>
      </section>

      <!-- ③ 登录鉴权：开关 + 访问密码 + 登录有效期 -->
      <section class="g-card g-card-hover p-5 flex flex-col">
        <div class="flex items-center gap-2.5 mb-3.5">
          <span class="g-card-icon"><span class="w-4 h-4 inline-block" v-html="icons.lock"></span></span>
          <div class="min-w-0">
            <h2 class="font-display text-[15px] font-semibold text-ink dark:text-white">{{ t('settings_card_auth') }}</h2>
            <p class="text-xs text-ink-faint mt-0.5">{{ t('settings_card_auth_desc') }}</p>
          </div>
        </div>

        <div class="flex items-center justify-between gap-3">
          <div>
            <div class="text-sm font-medium text-ink dark:text-[#F8FAFC]">{{ t('settings_enable_auth') }}</div>
            <div class="text-xs text-ink-faint dark:text-[#8A9BB2] mt-0.5">{{ t('settings_auth_gateway_hint') }}</div>
          </div>
          <label class="relative inline-flex items-center flex-shrink-0 cursor-pointer">
            <input type="checkbox" v-model="config.authEnabled" class="sr-only peer" @change="onAuthToggle">
            <span class="w-11 h-6 bg-[#D9E2DF] dark:bg-[#222C3D] rounded-full peer peer-checked:bg-brand transition-colors"></span>
            <span class="absolute left-0.5 top-0.5 w-5 h-5 bg-white rounded-full transition-transform peer-checked:translate-x-5"></span>
          </label>
        </div>

        <div class="mt-4">
          <label class="block text-sm text-ink-soft dark:text-[#A8B6C9] mb-1.5">
            {{ t('settings_password') }}
          </label>
          <div class="relative">
            <input
              :type="showPassword ? 'text' : 'password'"
              v-model="config.password"
              :placeholder="t('settings_password_placeholder')"
              autocomplete="new-password"
              class="g-input pr-16"
              @change="onPendingChange"
            />
            <button
              type="button"
              @click="showPassword = !showPassword"
              class="g-btn-secondary absolute right-1.5 top-1/2 -translate-y-1/2 !h-8 px-2.5 text-xs"
            >{{ showPassword ? t('settings_hide_password') : t('settings_show_password') }}</button>
          </div>
        </div>

        <!-- 登录有效期（小时，单位已在标签里说明，输入框内不再重复） -->
        <div class="mt-4">
          <label class="block text-sm text-ink-soft dark:text-[#A8B6C9] mb-1.5">
            {{ t('settings_auth_ttl') }} <span class="text-ink-faint">{{ t('settings_auth_ttl_hour') }}</span>
          </label>
          <input
            v-model.number="config.authTTLHours"
            type="number"
            min="1"
            max="720"
            step="1"
            autocomplete="off"
            class="g-input font-mono"
            @change="onPendingChange"
          />
        </div>
      </section>

      <!-- ④ 加速设置：「代理opencode」开关 + 代理地址（开启时显示）+ npm 镜像源。
           位置在「登录鉴权」之后（用户指定的卡片顺序）。 -->
      <section class="g-card g-card-hover p-5 flex flex-col">
        <div class="flex items-center gap-2.5 mb-3.5">
          <span class="g-card-icon"><span class="w-4 h-4 inline-block" v-html="icons.zap"></span></span>
          <div class="min-w-0">
            <h2 class="font-display text-[15px] font-semibold text-ink dark:text-white">{{ t('settings_card_proxy') }}</h2>
            <p class="text-xs text-ink-faint mt-0.5">{{ t('settings_card_proxy_desc') }}</p>
          </div>
        </div>

        <div class="flex items-center justify-between gap-3">
          <div>
            <div class="text-sm font-medium text-ink dark:text-[#F8FAFC]">{{ t('settings_enable_proxy') }}</div>
            <div class="text-xs text-ink-faint dark:text-[#8A9BB2] mt-0.5">{{ t('settings_enable_proxy_hint') }}</div>
          </div>
          <label class="relative inline-flex items-center flex-shrink-0 cursor-pointer">
            <input type="checkbox" v-model="config.proxyEnabled" class="sr-only peer" @change="onProxyToggle">
            <span class="w-11 h-6 bg-[#D9E2DF] dark:bg-[#222C3D] rounded-full peer peer-checked:bg-brand transition-colors"></span>
            <span class="absolute left-0.5 top-0.5 w-5 h-5 bg-white rounded-full transition-transform peer-checked:translate-x-5"></span>
          </label>
        </div>

        <!-- 代理地址：只在「代理opencode」开启时显示。
             opencode 版本安装与插件市场安装都是直连 npm 镜像源，不受这个开关影响。 -->
        <div v-if="config.proxyEnabled" class="mt-4">
          <label class="block text-sm text-ink-soft dark:text-[#A8B6C9] mb-1.5">{{ t('settings_proxy_addr') }}</label>
          <input v-model="config.proxyAddr" :placeholder="t('settings_proxy_addr')" class="g-input" autocomplete="off" @change="onPendingChange" />
          <p class="text-xs text-ink-faint dark:text-[#8A9BB2] mt-1.5">{{ t('settings_proxy_hint') }}</p>
        </div>

        <!-- npm 镜像源：opencode 服务与两个受管插件（市场 / 增强插件）的安装、更新与版本检测
             都使用这里选中的源（只用所选源，失败会提示换源）。改完需点「保存配置」才落盘生效。
             它和代理无关，所以不放在 v-if="config.proxyEnabled" 里面。 -->
        <div class="mt-4">
          <label class="block text-sm text-ink-soft dark:text-[#A8B6C9] mb-1.5">{{ t('settings_npm_registry') }}</label>
          <div class="grid grid-cols-2 gap-2">
            <button
              v-for="opt in npmRegistryOptions"
              :key="opt.value"
              type="button"
              class="text-left rounded-md border px-3 py-2.5 transition-colors"
              :class="config.npmRegistry === opt.value
                ? 'border-brand bg-brand-soft'
                : 'border-line bg-surface-2 hover:border-line-strong'"
              @click="config.npmRegistry = opt.value; onPendingChange()"
            >
              <div class="text-[13px] font-semibold text-ink">{{ t(opt.label) }}</div>
              <div class="mt-0.5 font-mono text-[11px] text-ink-faint truncate">{{ opt.host }}</div>
            </button>
          </div>
          <p class="text-xs text-ink-faint dark:text-[#8A9BB2] mt-1.5">{{ t('settings_npm_registry_hint') }}</p>
        </div>
      </section>

      <!-- ⑤ 控制台设置：主题 / 语言 / 显示 DeepSeek 账号卡片（都只存浏览器 localStorage）。
           只在移动端（<md，左侧边栏被隐藏时）显示：桌面端的主题/语言入口在侧边栏底部，
           这里再摆一份是重复的；「显示 DeepSeek 账号卡片」本身也只对移动端有意义
           （桌面端恒显示该卡片，见 OverviewView）。断点与侧边栏的 `hidden md:flex`
           严格互补，别改用 useMobileLayout —— 那是「触屏/窄视口」判据，iPad 横屏会同时
           出现侧边栏和本卡片。 -->
      <section class="g-card g-card-hover p-5 flex flex-col md:hidden">
        <div class="flex items-center gap-2.5 mb-3.5">
          <span class="g-card-icon"><span class="w-4 h-4 inline-block" v-html="icons.phone"></span></span>
          <h2 class="font-display text-[15px] font-semibold text-ink dark:text-white">{{ t('console_title') }}</h2>
        </div>

        <div class="flex flex-col gap-4">
          <div>
            <label class="block text-sm text-ink-soft dark:text-[#A8B6C9] mb-1.5">{{ t('console_theme') }}</label>
            <select v-model="themeMode" @change="onThemeChange" class="g-input">
              <option value="light">{{ t('theme_light') }}</option>
              <option value="dark">{{ t('theme_dark') }}</option>
            </select>
          </div>
          <div>
            <label class="block text-sm text-ink-soft dark:text-[#A8B6C9] mb-1.5">{{ t('console_language') }}</label>
            <select v-model="locale" @change="onLanguageChange" class="g-input">
              <option value="zh">{{ t('lang_zh') }}</option>
              <option value="en">{{ t('lang_en') }}</option>
            </select>
          </div>
          <!-- 概览页的「DeepSeek 账号」卡已替换为「连接信息」卡（直连地址/密码），
               原来控制它显隐的开关一并移除。 -->
        </div>
      </section>
    </div>

    <!-- 自定义环境变量弹窗：变量表由它自己落盘（变量值加密）；开关仍走设置页的「保存配置」 -->
    <OpencodeEnvDialog v-model:visible="envDialogOpen" @saved="onOpencodeEnvSaved" />

    <!-- 关于弹窗 -->
    <AboutDialog v-model:visible="aboutVisible" />
  </div>
</template>
