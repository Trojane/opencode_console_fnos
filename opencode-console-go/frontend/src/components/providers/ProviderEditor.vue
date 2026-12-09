<script setup lang="ts">
import { computed, nextTick, ref } from 'vue'
import { api, type ProviderEntry, type ProviderModel, type ProviderPricing } from '@/serverapi'
import { uiErrText, useI18n, type I18nKey } from '@/composables/useI18n'
import { useToastStore } from '@/stores/toast'
import ModelPickerDialog from '@/components/providers/ModelPickerDialog.vue'
import { icons } from '@/utils/icons'

// 供应商编辑器：基本信息 + 模型目录 + 每个模型的推理档位与价格。
//
// 三种口径要分清（后端 providers.go 有同样的注释）：
//   · 界面输入的是**基础价**（可按人民币）+ 倍率；
//   · 生效价 = 基础价 × 倍率，人民币再按汇率折成美元；
//   · 写进 opencode.json 的 cost 就是生效价（opencode 只认 USD / 每百万 token）。
//
// 这里只在界面上做「预览」，真正的折算与落盘在后端：两边用同一套公式，但以后端为准
// （保存成功后父组件会用接口返回的快照覆盖草稿）。
const draft = defineModel<ProviderEntry>({ required: true })
const props = defineProps<{
  isNew: boolean
  saving: boolean
}>()
const emit = defineEmits<{
  (e: 'save'): void
  (e: 'cancel'): void
}>()

const { t } = useI18n()
const toast = useToastStore()

const apiKeyVisible = ref(false)
const pickerVisible = ref(false)
const fetched = ref<Array<{ id: string; name: string }>>([])
const fetching = ref(false)
// 展开的模型用下标标识：编辑中的模型 id 可能为空/重复，拿 id 当 key 会串。
const expanded = ref<number[]>([])
const editorRoot = ref<HTMLElement | null>(null)

// 协议选项：常规四种 + 手写配置里的「其它适配器」（只在读取到 custom 时出现，只读）。
const protocolOptions = computed(() => {
  const list: Array<{ value: string; key: I18nKey }> = [
    { value: 'openai-chat', key: 'prov_protocol_openai_chat' },
    { value: 'openai-responses', key: 'prov_protocol_openai_responses' },
    { value: 'anthropic', key: 'prov_protocol_anthropic' },
    { value: 'gemini', key: 'prov_protocol_gemini' }
  ]
  if (draft.value.protocol === 'custom') {
    list.push({ value: 'custom', key: 'prov_protocol_custom' })
  }
  return list
})

const modelCount = computed(() => draft.value.models.length)
const modelCountText = computed(() =>
  modelCount.value === 1 ? t('prov_models_count_one') : t('prov_models_count', { n: modelCount.value })
)
// 运行期补进来的模型（还没写进配置）：在模型目录里单独说明，免得用户以为它们已落盘。
const runtimeModelCount = computed(() => draft.value.models.filter((m) => m.fromRuntime).length)

function newModel(id = ''): ProviderModel {
  return {
    id,
    name: id,
    context: 0,
    maxOutput: 0,
    inputs: ['text'],
    reasoning: false,
    tiers: [],
    pricing: {
      currency: 'USD',
      rate: 7.2,
      multiplier: 1,
      input: 0,
      cacheRead: 0,
      cacheWrite: 0,
      output: 0
    },
    effective: {
      currency: 'USD',
      rate: 7.2,
      multiplier: 1,
      input: 0,
      cacheRead: 0,
      cacheWrite: 0,
      output: 0
    }
  }
}

function addModel() {
  draft.value.models.push(newModel())
  expandModel(draft.value.models.length - 1)
}

function removeModel(index: number) {
  draft.value.models.splice(index, 1)
  expanded.value = expanded.value
    .filter((i) => i !== index)
    .map((i) => (i > index ? i - 1 : i))
}

function toggleExpand(index: number) {
  const at = expanded.value.indexOf(index)
  if (at >= 0) expanded.value.splice(at, 1)
  else expanded.value.push(index)
}

function isExpanded(index: number): boolean {
  return expanded.value.includes(index)
}

// Expand the new model and scroll it into view; otherwise the settings open below the fold.
function expandModel(index: number) {
  if (!expanded.value.includes(index)) expanded.value.push(index)
  void nextTick(() => {
    const card = editorRoot.value?.querySelectorAll<HTMLElement>('[data-model-card]')[index]
    card?.scrollIntoView({ block: 'nearest', behavior: 'smooth' })
  })
}

// ===== 输入类型 =====
function hasInput(m: ProviderModel, kind: 'text' | 'image'): boolean {
  return m.inputs.includes(kind)
}
function toggleInput(m: ProviderModel, kind: 'text' | 'image') {
  const at = m.inputs.indexOf(kind)
  if (at >= 0) {
    // 文本是必选项：opencode 的模型至少要接受文本
    if (kind === 'text') return
    m.inputs.splice(at, 1)
    return
  }
  m.inputs.push(kind)
}

// ===== 推理档位（档位 + API 参数值）=====
// 与 opencode 原生供应商弹窗同构：一行一个档位，左边选档位名、右边填该档位发给 API 的
// 参数值（如 off → none、high → high）。落盘时写成 variants[{id, settings.reasoningEffort}]。
const tierPresets = ['off', 'low', 'medium', 'high', 'max']

function tierUsed(m: ProviderModel, level: string): boolean {
  return (m.tiers ?? []).some((x) => x.level.toLowerCase() === level.toLowerCase())
}

function canAddTier(m: ProviderModel): boolean {
  return tierPresets.some((p) => !tierUsed(m, p))
}

function addTier(m: ProviderModel) {
  const next = tierPresets.find((p) => !tierUsed(m, p))
  if (!next) return
  // off 的默认参数值用 none（多数 OpenAI 兼容网关的写法），其余档位与档位名一致。
  (m.tiers ??= []).push({ level: next, value: next === 'off' ? 'none' : next })
}

// Enable reasoning: fill every preset tier once; the user can edit or delete tiers.
function toggleReasoning(m: ProviderModel, event: Event) {
  const checkbox = event.target as HTMLInputElement | null
  if (!(checkbox?.checked ?? m.reasoning)) return
  m.tiers ??= []
  for (const preset of tierPresets) {
    if (!tierUsed(m, preset)) {
      m.tiers.push({ level: preset, value: preset === 'off' ? 'none' : preset })
    }
  }
}

function removeTier(m: ProviderModel, index: number) {
  (m.tiers ?? []).splice(index, 1)
}

function tierOptions(m: ProviderModel, level: string): string[] {
  // 配置里已有、但不在预设里的档位（手写/gateway 自有档位）也要能选回来。
  return level && !tierPresets.includes(level) ? [...tierPresets, level] : tierPresets
}

// ===== 价格预览 =====
function round6(v: number): number {
  if (!Number.isFinite(v) || v <= 0) return 0
  return Math.round(v * 1e6) / 1e6
}

function effectiveOf(p: ProviderPricing): { input: number; cacheRead: number; output: number } {
  const multiplier = Number(p.multiplier) > 0 ? Number(p.multiplier) : 1
  const rate = Number(p.rate) > 0 ? Number(p.rate) : 7.2
  const factor = p.currency === 'CNY' ? multiplier / rate : multiplier
  return {
    input: round6(Number(p.input) * factor),
    cacheRead: round6(Number(p.cacheRead) * factor),
    output: round6(Number(p.output) * factor)
  }
}

function priceText(v: number): string {
  if (!v) return '0'
  return String(round6(v))
}

function modelSummary(m: ProviderModel): string {
  const parts: string[] = []
  if (m.context > 0) parts.push(`${tokenText(m.context)} ctx`)
  if (m.maxOutput > 0) parts.push(`${tokenText(m.maxOutput)} out`)
  const eff = effectiveOf(m.pricing)
  if (eff.input || eff.output) parts.push(`$${priceText(eff.input)} / $${priceText(eff.output)}`)
  return parts.join(' · ')
}

function tokenText(v: number): string {
  if (v >= 1_000_000) {
    const m = v / 1_000_000
    return `${Number.isInteger(m) ? m : m.toFixed(1)}M`
  }
  if (v >= 1000) return `${Math.round(v / 1000)}K`
  return String(v)
}

// 把后端/渠道返回的原始错误压成用户能看懂的一句话：优先识别 HTTP 状态与
// JSON body 里的 error.message，避免把 requestId、整段 JSON 直接甩到 toast 上。
function friendlyFetchError(e: unknown): string {
  const raw = uiErrText(e, t('prov_fetch_failed'))
  const status = Number(raw.match(/HTTP\s*(\d{3})/i)?.[1] || 0)
  let detail = ''
  const body = raw.match(/\{[\s\S]*\}/)?.[0]
  if (body) {
    try {
      const parsed = JSON.parse(body) as { error?: { message?: string } | string; message?: string }
      detail =
        (typeof parsed.error === 'string' ? parsed.error : parsed.error?.message) ||
        parsed.message ||
        ''
    } catch {
      // 不是完整 JSON：继续用原始文本判断。
    }
  }
  const text = `${detail} ${raw}`.toLowerCase()
  if (status === 401 || /unauthorized|missing api token|invalid[^\n]*(?:token|key)|api key[^\n]*(?:missing|invalid)/.test(text)) {
    return t('prov_fetch_auth')
  }
  if (status === 403 || /forbidden/.test(text)) return t('prov_fetch_forbidden')
  if (status === 404 || /not found/.test(text)) return t('prov_fetch_notfound')
  if (status === 429 || /too many requests|rate limit/.test(text)) return t('prov_fetch_rate')
  if (status >= 500) return t('prov_fetch_server', { status: String(status) })
  if (status === 400) return t('prov_fetch_bad')
  if (/timeout|timed out|time out|deadline exceeded/.test(text)) return t('prov_fetch_timeout')
  if (detail && !/^\s*$/.test(detail)) {
    return detail.length > 140 ? `${t('prov_fetch_failed')}：${detail.slice(0, 140)}…` : detail
  }
  if (raw.length > 140) return `${t('prov_fetch_failed')}：${raw.slice(0, 140)}…`
  return raw
}

// ===== 拉取可用模型 =====
async function fetchModels() {
  if (fetching.value) return
  if (!draft.value.baseURL.trim()) {
    toast.show(t('prov_err_baseurl'), 'error')
    return
  }
  if (draft.value.protocol === 'custom') {
    toast.show(t('prov_fetch_unsupported'), 'error')
    return
  }
  fetching.value = true
  try {
    const res = await api.fetchProviderModels({
      providerId: props.isNew ? '' : draft.value.id,
      baseURL: draft.value.baseURL.trim(),
      protocol: draft.value.protocol,
      apiKey: draft.value.apiKey.includes('••') ? '' : draft.value.apiKey
    })
    fetched.value = res.models || []
    pickerVisible.value = true
  } catch (e) {
    toast.show(friendlyFetchError(e), 'error', 6000)
  } finally {
    fetching.value = false
  }
}

function onPicked(ids: string[]) {
  const existing = new Set(draft.value.models.map((m) => m.id))
  for (const id of ids) {
    if (existing.has(id)) continue
    const found = fetched.value.find((m) => m.id === id)
    const model = newModel(id)
    model.name = found?.name || id
    draft.value.models.push(model)
    expandModel(draft.value.models.length - 1)
  }
}

function submit() {
  if (props.saving) return
  emit('save')
}
</script>

<template>
  <div ref="editorRoot" class="flex flex-col min-h-0">
    <div class="flex items-center gap-2">
      <button class="g-btn-secondary h-8 px-2.5 text-xs" @click="emit('cancel')">
        <span class="w-3.5 h-3.5 inline-block align-[-2px]" v-html="icons.chevronLeft"></span>
        {{ t('prov_back') }}
      </button>
      <span class="text-sm font-medium text-ink-soft dark:text-[#A8B6C9] truncate">
        {{ isNew ? t('prov_new') : draft.name || draft.id }}
      </span>
    </div>

    <!-- 内容来自运行中的 opencode（runtime-only 条目 / 运行期补进的模型）：
         保存等于把别处添加的供应商和模型吸收进配置文件，先把这件事说清楚。 -->
    <div
      v-if="!isNew && draft.source === 'runtime-only'"
      class="mt-3 rounded-lg border border-brand/30 bg-brand/[0.06] px-3 py-2.5 text-[11px] leading-relaxed text-ink-soft dark:text-[#A8B6C9]"
    >
      {{ t('prov_runtime_edit_hint') }}
    </div>

    <div class="mt-4 flex flex-col gap-5">
      <!-- 基本信息 -->
      <section>
        <div class="grid grid-cols-1 sm:grid-cols-2 gap-4">
          <div>
            <label class="block text-xs text-ink-soft dark:text-[#A8B6C9] mb-1.5">{{ t('prov_id') }}</label>
            <input v-model.trim="draft.id" type="text" autocomplete="off" class="g-input font-mono" :placeholder="t('prov_id_ph')" />
            <p class="text-[11px] text-ink-faint dark:text-[#8A9BB2] mt-1">{{ t('prov_id_hint') }}</p>
          </div>
          <div>
            <label class="block text-xs text-ink-soft dark:text-[#A8B6C9] mb-1.5">{{ t('prov_name') }}</label>
            <input v-model.trim="draft.name" type="text" autocomplete="off" class="g-input" :placeholder="t('prov_name_ph')" />
          </div>
          <div class="sm:col-span-2">
            <label class="block text-xs text-ink-soft dark:text-[#A8B6C9] mb-1.5">{{ t('prov_baseurl') }}</label>
            <input v-model.trim="draft.baseURL" type="url" autocomplete="off" class="g-input font-mono" :placeholder="t('prov_baseurl_ph')" />
          </div>
          <div>
            <label class="block text-xs text-ink-soft dark:text-[#A8B6C9] mb-1.5">{{ t('prov_protocol') }}</label>
            <select v-model="draft.protocol" class="g-input" :disabled="draft.protocol === 'custom'">
              <option v-for="opt in protocolOptions" :key="opt.value" :value="opt.value">{{ t(opt.key) }}</option>
            </select>
            <p class="text-[11px] text-ink-faint dark:text-[#8A9BB2] mt-1">{{ t('prov_protocol_hint') }}</p>
          </div>
          <div>
            <label class="block text-xs text-ink-soft dark:text-[#A8B6C9] mb-1.5">{{ t('prov_apikey') }}</label>
            <div class="relative">
              <input
                v-model="draft.apiKey"
                :type="apiKeyVisible ? 'text' : 'password'"
                autocomplete="new-password"
                class="g-input font-mono pr-14"
                :placeholder="draft.apiKeySet ? t('prov_apikey_keep') : t('prov_apikey_ph')"
              />
              <button
                type="button"
                class="absolute right-1 top-1/2 -translate-y-1/2 h-7 px-2 text-[11px] rounded-md text-ink-soft dark:text-[#A8B6C9] hover:bg-black/5 dark:hover:bg-white/10"
                @click="apiKeyVisible = !apiKeyVisible"
              >{{ apiKeyVisible ? t('prov_apikey_hide') : t('prov_apikey_show') }}</button>
            </div>
            <p class="text-[11px] text-ink-faint dark:text-[#8A9BB2] mt-1">{{ t('prov_apikey_hint') }}</p>
          </div>
        </div>
      </section>

      <!-- 模型目录 -->
      <section class="border-t border-line dark:border-[#222C3D] pt-4">
        <div class="flex flex-wrap items-start justify-between gap-2">
          <div class="min-w-0">
            <h4 class="text-sm font-semibold text-ink dark:text-white">{{ t('prov_models') }}</h4>
            <p class="text-[11px] text-ink-faint dark:text-[#8A9BB2] mt-0.5">{{ modelCountText }}</p>
            <p v-if="runtimeModelCount > 0" class="text-[11px] text-brand mt-0.5">
              {{ t('prov_model_runtime_hint', { n: runtimeModelCount }) }}
            </p>
          </div>
          <div class="flex items-center gap-2 shrink-0">
            <button class="g-btn-secondary h-8 px-3 text-xs" :disabled="fetching" @click="fetchModels">
              <span v-if="fetching" class="inline-block w-3 h-3 mr-1.5 rounded-full border-2 border-line border-t-brand animate-spin align-[-1px]"></span>
              {{ t('prov_fetch_models') }}
            </button>
            <button class="g-btn-secondary h-8 px-3 text-xs" @click="addModel">＋ {{ t('prov_add_model') }}</button>
          </div>
        </div>

        <p v-if="modelCount === 0" class="mt-3 rounded-lg border border-dashed border-line dark:border-[#222C3D] px-3 py-4 text-center text-xs text-ink-faint dark:text-[#8A9BB2]">
          {{ t('prov_models_empty') }}
        </p>

        <div v-else class="mt-3 flex flex-col gap-2">
          <div
            v-for="(m, i) in draft.models"
            :key="i"
            data-model-card
            class="rounded-xl border border-line dark:border-[#222C3D] overflow-hidden"
          >
            <!-- 折叠头：模型 id + 摘要 -->
            <div class="flex items-center gap-2 px-3 py-2 bg-black/[0.015] dark:bg-white/[0.02]">
              <button class="flex-1 min-w-0 flex items-center gap-2 text-left" @click="toggleExpand(i)">
                <span
                  class="w-3.5 h-3.5 shrink-0 text-ink-faint transition-transform"
                  :class="isExpanded(i) ? 'rotate-90' : ''"
                  v-html="icons.chevronRight"
                ></span>
                <span class="min-w-0">
                  <span class="block truncate text-sm font-medium text-ink dark:text-[#F8FAFC]">{{ m.id || t('prov_model_untitled') }}</span>
                  <span class="block truncate text-[11px] text-ink-faint dark:text-[#8A9BB2]">{{ modelSummary(m) || t('prov_model_no_meta') }}</span>
                </span>
              </button>
              <button
                class="w-7 h-7 shrink-0 rounded-md flex items-center justify-center text-ink-faint hover:text-danger-ink hover:bg-danger/10"
                :title="t('prov_remove')"
                :aria-label="t('prov_remove')"
                @click="removeModel(i)"
              >✕</button>
            </div>

            <!-- 展开：模型元信息 / 输入类型 / 推理档位 / 价格 -->
            <div v-if="isExpanded(i)" class="px-3 pb-3 pt-2 flex flex-col gap-3">
              <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div>
                  <label class="block text-[11px] text-ink-soft dark:text-[#A8B6C9] mb-1">{{ t('prov_model_id') }}</label>
                  <input v-model.trim="m.id" type="text" autocomplete="off" class="g-input font-mono !text-xs" :placeholder="t('prov_model_id_ph')" />
                </div>
                <div>
                  <label class="block text-[11px] text-ink-soft dark:text-[#A8B6C9] mb-1">{{ t('prov_model_name') }}</label>
                  <input v-model.trim="m.name" type="text" autocomplete="off" class="g-input !text-xs" />
                </div>
                <div>
                  <label class="block text-[11px] text-ink-soft dark:text-[#A8B6C9] mb-1">{{ t('prov_model_ctx') }}</label>
                  <input v-model.number="m.context" type="number" min="0" autocomplete="off" class="g-input !text-xs" placeholder="200000" />
                </div>
                <div>
                  <label class="block text-[11px] text-ink-soft dark:text-[#A8B6C9] mb-1">{{ t('prov_model_out') }}</label>
                  <input v-model.number="m.maxOutput" type="number" min="0" autocomplete="off" class="g-input !text-xs" placeholder="64000" />
                </div>
              </div>

              <div>
                <div class="text-[11px] text-ink-soft dark:text-[#A8B6C9] mb-1">{{ t('prov_model_inputs') }}</div>
                <div class="flex items-center gap-4">
                  <label class="flex items-center gap-1.5 text-xs text-ink dark:text-[#F8FAFC]">
                    <input type="checkbox" :checked="hasInput(m, 'text')" disabled />
                    {{ t('prov_input_text') }}
                  </label>
                  <label class="flex items-center gap-1.5 text-xs text-ink dark:text-[#F8FAFC] cursor-pointer">
                    <input type="checkbox" :checked="hasInput(m, 'image')" @change="toggleInput(m, 'image')" />
                    {{ t('prov_input_image') }}
                  </label>
                </div>
              </div>

              <div>
                <div class="flex items-center justify-between gap-2">
                  <div class="text-[11px] text-ink-soft dark:text-[#A8B6C9]">{{ t('prov_reasoning') }}</div>
                  <label class="relative inline-flex items-center cursor-pointer select-none">
                    <input type="checkbox" class="sr-only peer" v-model="m.reasoning" :aria-label="t('prov_reasoning')" @change="toggleReasoning(m, $event)" />
                    <span class="w-9 h-5 bg-[#D9E2DF] dark:bg-[#222C3D] rounded-full peer-checked:bg-brand transition-colors"></span>
                    <span class="absolute left-0.5 top-0.5 w-4 h-4 bg-white rounded-full transition-transform peer-checked:translate-x-4"></span>
                  </label>
                </div>
                <div v-if="m.reasoning" class="mt-2">
                  <div class="grid grid-cols-[6.5rem_minmax(0,1fr)_1.75rem] gap-2 items-center mb-1 text-[11px] text-ink-faint dark:text-[#8A9BB2]">
                    <span>{{ t('prov_tier_level') }}</span>
                    <span>{{ t('prov_tier_value') }}</span>
                    <span></span>
                  </div>
                  <div
                    v-for="(tier, ti) in m.tiers || []"
                    :key="ti"
                    class="grid grid-cols-[6.5rem_minmax(0,1fr)_1.75rem] gap-2 items-center mb-1.5"
                  >
                    <select v-model="tier.level" class="g-input !h-8 !py-0 !text-xs">
                      <option v-for="opt in tierOptions(m, tier.level)" :key="opt" :value="opt">{{ opt }}</option>
                    </select>
                    <input
                      v-model.trim="tier.value"
                      type="text"
                      class="g-input !h-8 !py-0 !text-xs font-mono"
                      :placeholder="t('prov_tier_value_ph')"
                    />
                    <button
                      class="w-7 h-7 rounded-md flex items-center justify-center text-ink-faint hover:text-danger-ink hover:bg-danger/10"
                      :aria-label="t('prov_remove')"
                      @click="removeTier(m, ti)"
                    >✕</button>
                  </div>
                  <button
                    class="g-btn-secondary h-7 px-2 text-[11px]"
                    :disabled="!canAddTier(m)"
                    @click="addTier(m)"
                  >＋ {{ t('prov_tier_add') }}</button>
                  <p class="text-[11px] text-ink-faint dark:text-[#8A9BB2] mt-1">{{ t('prov_tier_hint') }}</p>
                </div>
              </div>

              <!-- 价格 -->
              <div class="rounded-lg bg-black/[0.025] dark:bg-white/[0.04] px-3 py-2.5">
                <div class="flex flex-wrap items-center justify-between gap-2">
                  <div class="text-[11px] font-medium text-ink-soft dark:text-[#A8B6C9]">{{ t('prov_price_title') }}</div>
                  <div class="flex items-center gap-2">
                    <select v-model="m.pricing.currency" class="g-input !h-7 !py-0 !text-[11px] !w-auto">
                      <option value="USD">USD · {{ t('prov_currency_usd') }}</option>
                      <option value="CNY">CNY · {{ t('prov_currency_cny') }}</option>
                    </select>
                    <label class="flex items-center gap-1 text-[11px] text-ink-soft dark:text-[#A8B6C9]">
                      {{ t('prov_price_multiplier') }}
                      <input v-model.number="m.pricing.multiplier" type="number" min="0.01" step="0.1" class="g-input !h-7 !py-0 !text-[11px] w-16" />
                    </label>
                    <label v-if="m.pricing.currency === 'CNY'" class="flex items-center gap-1 text-[11px] text-ink-soft dark:text-[#A8B6C9]">
                      {{ t('prov_price_rate') }}
                      <input v-model.number="m.pricing.rate" type="number" min="0.01" step="0.01" class="g-input !h-7 !py-0 !text-[11px] w-16" />
                    </label>
                  </div>
                </div>
                <div class="mt-2 grid grid-cols-1 sm:grid-cols-3 gap-2">
                  <label class="block">
                    <span class="block text-[11px] text-ink-faint dark:text-[#8A9BB2] mb-0.5">{{ t('prov_price_input') }}</span>
                    <input v-model.number="m.pricing.input" type="number" min="0" step="0.001" autocomplete="off" class="g-input !h-8 !text-xs" placeholder="0" />
                  </label>
                  <label class="block">
                    <span class="block text-[11px] text-ink-faint dark:text-[#8A9BB2] mb-0.5">{{ t('prov_price_cache_read') }}</span>
                    <input v-model.number="m.pricing.cacheRead" type="number" min="0" step="0.001" autocomplete="off" class="g-input !h-8 !text-xs" placeholder="0" />
                  </label>
                  <label class="block">
                    <span class="block text-[11px] text-ink-faint dark:text-[#8A9BB2] mb-0.5">{{ t('prov_price_output') }}</span>
                    <input v-model.number="m.pricing.output" type="number" min="0" step="0.001" autocomplete="off" class="g-input !h-8 !text-xs" placeholder="0" />
                  </label>
                </div>
                <p class="mt-2 text-[11px] text-ink-faint dark:text-[#8A9BB2]">
                  {{ t('prov_price_effective', {
                    input: priceText(effectiveOf(m.pricing).input),
                    cache: priceText(effectiveOf(m.pricing).cacheRead),
                    output: priceText(effectiveOf(m.pricing).output)
                  }) }}
                </p>
              </div>
            </div>
          </div>
        </div>
      </section>
    </div>

    <div class="g-dialog-actions">
      <button class="g-btn-secondary" @click="emit('cancel')">{{ t('prov_cancel') }}</button>
      <button class="g-btn-secondary" :disabled="saving" @click="submit">
        <span v-if="saving" class="inline-block w-3 h-3 mr-1.5 rounded-full border-2 border-line border-t-brand animate-spin align-[-1px]"></span>
        {{ saving ? t('prov_saving') : t('prov_save') }}
      </button>
    </div>

    <ModelPickerDialog
      :visible="pickerVisible"
      :models="fetched"
      :existing="draft.models.map((m) => m.id)"
      @close="pickerVisible = false"
      @confirm="onPicked"
    />
  </div>
</template>
