<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { api, type ProviderEntry, type ProvidersPayload } from '@/serverapi'
import { uiErrText, useI18n } from '@/composables/useI18n'
import { useBodyScrollLock } from '@/composables/useBodyScrollLock'
import { useDialogA11y } from '@/composables/useDialogA11y'
import { useToastStore } from '@/stores/toast'
import DialogCloseButton from '@/components/DialogCloseButton.vue'
import ConfirmDialog from '@/components/ConfirmDialog.vue'
import ProviderEditor from '@/components/providers/ProviderEditor.vue'

// 供应商管理弹窗：「列表 ↔ 编辑器」两级。
//
// 为什么不拆成一页一个供应商的表单：供应商配置是一份 JSON 里的一个键，改一个就等于改整份
// 文件；用弹窗能把「读取 → 编辑 → 保存 → 提示重启」收在同一个上下文里，也避免在侧边栏
// 多一个只有装了插件才出现的页签（移动端底栏已经排满）。
const props = defineProps<{ visible: boolean }>()
const emit = defineEmits<{
  (e: 'close'): void
  (e: 'changed', payload: ProvidersPayload): void
}>()

const { t } = useI18n()
const toast = useToastStore()

const payload = ref<ProvidersPayload | null>(null)
const loading = ref(false)
const loadError = ref('')
const mode = ref<'list' | 'edit'>('list')
const draft = ref<ProviderEntry | null>(null)
const previousId = ref('')
const saving = ref(false)
const restarting = ref(false)
// 删除确认：removeVisible 只管弹窗显隐，removeTarget 保留数据。
// ConfirmDialog 的 onConfirm 会先 close()（触发 cancel）再 emit('confirm')，
// 如果两者共用一个 ref，确认时目标已经被 cancel 清空，删除就变成空操作。
const removeVisible = ref(false)
const removeTarget = ref<ProviderEntry | null>(null)

const providers = computed(() => payload.value?.providers ?? [])
const restartRequired = computed(() => payload.value?.restartRequired === true)
const hasProviders = computed(() => providers.value.length > 0)
const dialogTitle = computed(() => {
  if (mode.value === 'list') return t('prov_dialog_title')
  return previousId.value ? t('prov_edit_title') : t('prov_new_title')
})

function emptyProvider(): ProviderEntry {
  return {
    id: '',
    name: '',
    protocol: 'openai-chat',
    package: '@ai-sdk/openai-compatible',
    baseURL: '',
    apiKey: '',
    apiKeySet: false,
    models: []
  }
}

// 后端旧版本会给没有推理档位的模型返回 "tiers": null；统一收成空数组，
// 避免打开「推理等级」时对 null 调用 .some/.map 导致整页报错。
function normalizePayload(res: ProvidersPayload): ProvidersPayload {
  return {
    ...res,
    providers: (res.providers ?? []).map((p) => ({
      ...p,
      models: (p.models ?? []).map((m) => ({
        ...m,
        inputs: m.inputs ?? ['text'],
        tiers: m.tiers ?? []
      }))
    }))
  }
}
async function load() {
  if (loading.value) return
  loading.value = true
  loadError.value = ''
  try {
    const res = normalizePayload(await api.providers())
    payload.value = res
    emit('changed', res)
  } catch (e) {
    loadError.value = uiErrText(e, t('prov_load_failed'))
  } finally {
    loading.value = false
  }
}

// 每次打开都重新拉：供应商配置可能在别的标签页/手改文件里变过。
watch(
  () => props.visible,
  (v) => {
    if (!v) return
    mode.value = 'list'
    draft.value = null
    void load()
  }
)

function startNew() {
  draft.value = emptyProvider()
  previousId.value = ''
  mode.value = 'edit'
}

function startEdit(p: ProviderEntry) {
  // 深拷贝：编辑期间不污染列表里的快照（取消就真的取消）。
  draft.value = JSON.parse(JSON.stringify(p)) as ProviderEntry
  previousId.value = p.id
  mode.value = 'edit'
}

function backToList() {
  mode.value = 'list'
  draft.value = null
}

function toInt(v: unknown): number {
  const n = Number(v)
  return Number.isFinite(n) && n > 0 ? Math.floor(n) : 0
}

function toNum(v: unknown): number {
  const n = Number(v)
  return Number.isFinite(n) && n > 0 ? n : 0
}

// normalizeDraft 把界面上的空串 / NaN 收成后端能接受的值（数字输入框清空会变成 ''）。
function normalizeDraft(p: ProviderEntry): ProviderEntry {
  return {
    ...p,
    id: (p.id || '').trim(),
    name: (p.name || '').trim(),
    baseURL: (p.baseURL || '').trim(),
    apiKey: (p.apiKey || '').trim(),
    models: p.models.map((m) => {
      const id = (m.id || '').trim()
      return {
        ...m,
        id,
        name: (m.name || '').trim() || id,
        context: toInt(m.context),
        maxOutput: toInt(m.maxOutput),
        inputs: (m.inputs ?? []).filter((v) => v === 'text' || v === 'image'),
        tiers: m.reasoning
          ? (m.tiers ?? [])
              .map((tier) => ({
                level: (tier.level || '').trim(),
                value: (tier.value || '').trim()
              }))
              .filter((tier) => tier.level)
          : [],
        pricing: {
          currency: m.pricing.currency === 'CNY' ? 'CNY' : 'USD',
          rate: toNum(m.pricing.rate) || 7.2,
          multiplier: toNum(m.pricing.multiplier) || 1,
          input: toNum(m.pricing.input),
          cacheRead: toNum(m.pricing.cacheRead),
          cacheWrite: toNum(m.pricing.cacheWrite),
          output: toNum(m.pricing.output)
        }
      }
    })
  }
}

// validate 只做「提交前能立刻发现」的校验；权威校验在后端（同一套规则）。
// ID 不限制大小写与前缀（用户要求）：只挡空格、斜杠、井号、引号这些会破坏引用的字符。
function validate(p: ProviderEntry): string {
  if (!p.id || p.id.length > 64 || /[\s/#"'\\]/.test(p.id)) return t('prov_err_id')
  if (!p.name) return t('prov_err_name')
  if (!/^https?:\/\/[^\s]+$/i.test(p.baseURL)) return t('prov_err_baseurl')
  const seen = new Set<string>()
  for (const m of p.models) {
    if (!m.id) return t('prov_err_model_id')
    if (seen.has(m.id)) return t('prov_err_dup_model', { id: m.id })
    seen.add(m.id)
  }
  return ''
}

async function submit() {
  if (!draft.value || saving.value) return
  const normalized = normalizeDraft(draft.value)
  const err = validate(normalized)
  if (err) {
    toast.show(err, 'error')
    return
  }
  saving.value = true
  try {
    const res = normalizePayload(await api.saveProvider(normalized, previousId.value))
    payload.value = res
    emit('changed', res)
    mode.value = 'list'
    draft.value = null
    toast.show(t('prov_saved'), 'success')
    if (res.restartRequired) toast.show(t('prov_restart_needed'), 'info', 6000)
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error', 6000)
  } finally {
    saving.value = false
  }
}

function askRemove(p: ProviderEntry) {
  removeTarget.value = p
  removeVisible.value = true
}

async function removeProvider() {
  const target = removeTarget.value
  if (!target) return
  try {
    const res = normalizePayload(await api.deleteProvider(target.id))
    payload.value = res
    emit('changed', res)
    toast.show(t('prov_deleted'), 'success')
    if (res.restartRequired) toast.show(t('prov_restart_needed'), 'info', 6000)
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error', 6000)
  } finally {
    removeVisible.value = false
    removeTarget.value = null
  }
}

async function restart() {
  if (restarting.value) return
  restarting.value = true
  try {
    await api.opencodeRestart()
    toast.show(t('oc_restarted'), 'success')
    await load()
  } catch (e) {
    toast.show(uiErrText(e, t('common_op_failed')), 'error')
  } finally {
    restarting.value = false
  }
}

function close() {
  emit('close')
}

function protocolLabel(protocol: string): string {
  const key = `prov_protocol_${protocol.replace(/-/g, '_')}`
  const text = t(key as 'prov_protocol_openai_chat')
  return text === key ? protocol : text
}

function modelSummary(p: ProviderEntry): string {
  if (p.models.length === 0) return t('prov_models_empty_short')
  // 英文的「1 models」很扎眼：单数单独一条文案，中文两者同形。
  const base = p.models.length === 1
    ? t('prov_models_count_one')
    : t('prov_models_count', { n: p.models.length })
  // 运行中的 opencode 比配置文件多出来的模型单独标一下：它们还没写进配置。
  const fromRuntime = p.models.filter((m) => m.fromRuntime).length
  if (fromRuntime > 0) return `${base} · ${t('prov_model_runtime_hint', { n: fromRuntime })}`
  return base
}

// sourceBadge 只给「不是直接写在配置文件里」的条目出徽标：
// runtime-only（auth login / 环境变量 / 内置）与旧版 provider 块。
function sourceBadge(p: ProviderEntry): { key: 'prov_source_builtin' | 'prov_source_runtime' | 'prov_source_legacy'; title: string } | null {
  if (p.builtin) return { key: 'prov_source_builtin', title: t('prov_source_builtin_title') }
  if (p.source === 'runtime-only') return { key: 'prov_source_runtime', title: t('prov_source_runtime_title') }
  if (p.legacy) return { key: 'prov_source_legacy', title: t('prov_source_runtime_title') }
  return null
}

// 内置供应商不允许在控制台里改写（会顶掉它自带的适配器）：只能「复制为新供应商」。
function canEdit(p: ProviderEntry): boolean {
  return !p.builtin
}

function startCopy(p: ProviderEntry) {
  const copy = JSON.parse(JSON.stringify(p)) as ProviderEntry
  copy.id = `${p.id}-copy`
  copy.models = copy.models.map((m) => ({ ...m, fromRuntime: false }))
  draft.value = copy
  previousId.value = ''
  mode.value = 'edit'
}

useBodyScrollLock(() => props.visible || removeVisible.value)
const panel = ref<HTMLElement | null>(null)
useDialogA11y(() => props.visible, panel, { onClose: close })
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
      <div v-if="visible" class="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-4 backdrop-blur-sm">
        <div class="g-modal-mask" @click="close"></div>
        <div
          ref="panel"
          tabindex="-1"
          role="dialog"
          aria-modal="true"
          :aria-label="t('prov_dialog_title')"
          class="relative w-full max-w-3xl max-h-[92dvh] flex flex-col bg-white dark:bg-[#11151E] border border-[#D9E2DF] dark:border-[#222C3D] rounded-xl shadow-card p-5 outline-none"
        >
          <DialogCloseButton :label="t('dialog_close')" @close="close" />
          <!-- 标题行两种模式都保留：右上角的 X 是绝对定位的，编辑器态若没有标题行，
               提示条/首行内容会直接顶到 X 下面（见 .g-dialog-close 的注释）。 -->
          <h3 class="g-dialog-title">{{ dialogTitle }}</h3>

          <!-- 改了没重启：常驻在内容区顶部，连重启按钮一起给，避免用户改完以为已经生效 -->
          <div
            v-if="restartRequired"
            class="mt-2 mb-3 rounded-lg border border-warning/40 bg-warning/[0.08] px-3 py-2.5 flex flex-wrap items-center justify-between gap-2"
          >
            <p class="text-xs text-warning-ink leading-relaxed">{{ t('prov_restart_needed') }}</p>
            <button class="g-btn-secondary h-8 px-3 text-xs" :disabled="restarting" @click="restart">
              <span v-if="restarting" class="inline-block w-3 h-3 mr-1.5 rounded-full border-2 border-line border-t-brand animate-spin align-[-1px]"></span>
              {{ restarting ? t('prov_restarting') : t('prov_restart_now') }}
            </button>
          </div>

          <div class="flex-1 min-h-0 overflow-y-auto pr-0.5">
            <!-- 列表 -->
            <template v-if="mode === 'list'">
              <div class="flex items-center justify-between gap-2 mt-1">
                <div class="min-w-0">
                  <p class="text-xs text-ink-faint dark:text-[#8A9BB2]">{{ t('prov_dialog_desc') }}</p>
                  <p class="mt-0.5 text-[11px] text-ink-faint dark:text-[#8A9BB2]">{{ t('prov_dialog_desc_runtime') }}</p>
                </div>
                <button class="g-btn-secondary h-8 px-3 text-xs shrink-0" @click="startNew">＋ {{ t('prov_new') }}</button>
              </div>

              <div v-if="loading" class="py-10 flex items-center justify-center gap-2 text-sm text-ink-soft dark:text-[#A8B6C9]">
                <span class="inline-block w-4 h-4 rounded-full border-2 border-line border-t-brand animate-spin"></span>
                {{ t('prov_loading') }}
              </div>
              <p v-else-if="loadError" class="mt-4 rounded-lg border border-danger/30 bg-danger/10 px-3 py-2.5 text-xs text-danger-ink break-words">
                {{ loadError }}
              </p>
              <template v-else>
                <p v-if="!hasProviders" class="mt-4 rounded-lg border border-dashed border-line dark:border-[#222C3D] px-3 py-8 text-center text-xs text-ink-faint dark:text-[#8A9BB2]">
                  {{ t('prov_list_empty') }}
                </p>
                <div v-else class="mt-3 flex flex-col gap-2">
                  <div
                    v-for="p in providers"
                    :key="p.id"
                    class="rounded-xl border border-line dark:border-[#222C3D] p-3 flex items-start gap-3"
                  >
                    <div class="w-9 h-9 shrink-0 rounded-lg bg-brand/10 text-brand flex items-center justify-center text-sm font-semibold uppercase">
                      {{ (p.name || p.id).slice(0, 1) }}
                    </div>
                    <div class="min-w-0 flex-1">
                      <div class="flex flex-wrap items-center gap-1.5">
                        <span class="text-sm font-medium text-ink dark:text-[#F8FAFC] truncate max-w-full">{{ p.name || p.id }}</span>
                        <span class="g-chip !px-2 !py-0.5 !text-[10px]">{{ protocolLabel(p.protocol) }}</span>
                        <span v-if="p.apiKeySet" class="g-chip !px-2 !py-0.5 !text-[10px]">KEY</span>
                        <span
                          v-if="sourceBadge(p)"
                          class="g-chip !px-2 !py-0.5 !text-[10px] !bg-brand/10 !text-brand"
                          :title="sourceBadge(p)?.title"
                        >{{ t(sourceBadge(p)!.key) }}</span>
                      </div>
                      <div class="mt-0.5 text-[11px] font-mono text-ink-faint dark:text-[#8A9BB2] truncate" :title="p.baseURL">
                        {{ p.id }} · {{ p.baseURL || '—' }}
                      </div>
                      <div class="mt-0.5 text-[11px] text-ink-faint dark:text-[#8A9BB2]">{{ modelSummary(p) }}</div>
                    </div>
                    <div class="shrink-0 flex items-center gap-1.5">
                      <button v-if="canEdit(p)" class="g-btn-secondary h-7 px-2.5 text-[11px]" @click="startEdit(p)">{{ t('prov_edit') }}</button>
                      <button v-else class="g-btn-secondary h-7 px-2.5 text-[11px]" @click="startCopy(p)">{{ t('prov_edit_as_custom') }}</button>
                      <!-- 只存在于运行期（内置 / auth login / 环境变量）的条目不在配置文件里，
                           这里删不掉，只给复制入口，避免点了删除却什么都没发生。 -->
                      <button
                        v-if="!p.builtin && p.source !== 'runtime-only'"
                        class="g-btn-secondary h-7 px-2.5 text-[11px] !text-danger-ink"
                        @click="askRemove(p)"
                      >{{ t('prov_delete') }}</button>
                    </div>
                  </div>
                </div>
                <p v-if="payload?.path" class="mt-3 text-[11px] text-ink-faint dark:text-[#8A9BB2] break-all">
                  {{ t('prov_config_path') }}<code class="font-mono">{{ payload.path }}</code>
                </p>
              </template>
            </template>

            <!-- 编辑器 -->
            <ProviderEditor
              v-else-if="draft"
              v-model="draft"
              :is-new="!previousId"
              :saving="saving"
              @cancel="backToList"
              @save="submit"
            />
          </div>

          <div v-if="mode === 'list'" class="g-dialog-actions">
            <button class="g-btn-secondary" @click="close">{{ t('prov_close') }}</button>
          </div>
        </div>
      </div>
    </Transition>

    <ConfirmDialog
      v-model:visible="removeVisible"
      :title="t('prov_delete_title')"
      :message="t('prov_delete_msg', { name: removeTarget?.name || removeTarget?.id || '' })"
      :confirm-text="t('prov_delete')"
      :cancel-text="t('prov_cancel')"
      danger
      @confirm="removeProvider"
    />
  </Teleport>
</template>
