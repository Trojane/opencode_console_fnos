<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useBodyScrollLock } from '@/composables/useBodyScrollLock'
import { useDialogA11y } from '@/composables/useDialogA11y'
import { useI18n } from '@/composables/useI18n'
import DialogCloseButton from '@/components/DialogCloseButton.vue'

// 「获取可用模型」之后的挑选弹窗：只负责勾选，不落盘、不改配置。
// 已经在本供应商里的模型默认勾选但标为「已添加」，取消勾选不会删掉它们（那是编辑器的职责）。
const props = defineProps<{
  visible: boolean
  models: Array<{ id: string; name: string }>
  existing: string[]
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'confirm', ids: string[]): void
}>()

const { t } = useI18n()

const keyword = ref('')
const selected = ref<string[]>([])

// 每次打开都重置：上一次的勾选不该带进下一次。
watch(
  () => props.visible,
  (v) => {
    if (v) {
      keyword.value = ''
      selected.value = []
    }
  }
)

const existingSet = computed(() => new Set(props.existing))
const filtered = computed(() => {
  const kw = keyword.value.trim().toLowerCase()
  if (!kw) return props.models
  return props.models.filter(
    (m) => m.id.toLowerCase().includes(kw) || m.name.toLowerCase().includes(kw)
  )
})
const selectable = computed(() => filtered.value.filter((m) => !existingSet.value.has(m.id)))
const allSelected = computed(
  () => selectable.value.length > 0 && selectable.value.every((m) => selected.value.includes(m.id))
)

function toggle(id: string) {
  if (existingSet.value.has(id)) return
  const i = selected.value.indexOf(id)
  if (i >= 0) selected.value.splice(i, 1)
  else selected.value.push(id)
}

function toggleAll() {
  if (allSelected.value) selected.value = []
  else selected.value = selectable.value.map((m) => m.id)
}

function confirm() {
  emit('confirm', [...selected.value])
  emit('close')
}

function close() {
  emit('close')
}

useBodyScrollLock(() => props.visible)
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
      <div v-if="visible" class="fixed inset-0 z-[60] flex items-center justify-center p-3 backdrop-blur-sm">
        <div class="g-modal-mask" @click="close"></div>
        <div
          ref="panel"
          tabindex="-1"
          role="dialog"
          aria-modal="true"
          :aria-label="t('prov_picker_title')"
          class="relative w-full max-w-lg max-h-[88dvh] flex flex-col bg-white dark:bg-[#11151E] border border-[#D9E2DF] dark:border-[#222C3D] rounded-xl shadow-card p-5 outline-none"
        >
          <DialogCloseButton :label="t('dialog_close')" @close="close" />
          <h3 class="g-dialog-title">{{ t('prov_picker_title') }}</h3>
          <p class="mt-1 text-xs text-ink-faint dark:text-[#8A9BB2]">
            {{ t('prov_picker_desc', { n: models.length }) }}
          </p>

          <div class="mt-3 flex items-center gap-2">
            <input
              v-model="keyword"
              type="search"
              autocomplete="off"
              class="g-input flex-1"
              :placeholder="t('prov_picker_search')"
            />
            <button class="g-btn-secondary h-9 px-3 text-xs shrink-0" @click="toggleAll">
              {{ allSelected ? t('prov_picker_none') : t('prov_picker_all') }}
            </button>
          </div>

          <div class="mt-3 flex-1 min-h-0 overflow-y-auto rounded-lg border border-line dark:border-[#222C3D] divide-y divide-line dark:divide-[#222C3D]">
            <p v-if="filtered.length === 0" class="px-3 py-6 text-center text-xs text-ink-faint dark:text-[#8A9BB2]">
              {{ t('prov_picker_empty') }}
            </p>
            <label
              v-for="m in filtered"
              :key="m.id"
              class="flex items-center gap-2.5 px-3 py-2 transition-colors"
              :class="existingSet.has(m.id)
                ? 'opacity-55 cursor-not-allowed'
                : 'cursor-pointer hover:bg-black/[0.03] dark:hover:bg-white/[0.04]'"
            >
              <input
                type="checkbox"
                class="shrink-0"
                :checked="existingSet.has(m.id) || selected.includes(m.id)"
                :disabled="existingSet.has(m.id)"
                @change="toggle(m.id)"
              />
              <span class="min-w-0 flex-1">
                <span class="block truncate text-sm text-ink dark:text-[#F8FAFC]">{{ m.id }}</span>
                <span v-if="m.name && m.name !== m.id" class="block truncate text-xs text-ink-faint dark:text-[#8A9BB2]">
                  {{ m.name }}
                </span>
              </span>
              <span v-if="existingSet.has(m.id)" class="g-chip shrink-0 !px-2 !py-0.5 !text-[10px]">
                {{ t('prov_picker_existing') }}
              </span>
            </label>
          </div>

          <div class="g-dialog-actions">
            <button class="g-btn-secondary" @click="close">{{ t('prov_cancel') }}</button>
            <button class="g-btn-secondary" :disabled="selected.length === 0" @click="confirm">
              {{ t('prov_picker_add', { n: selected.length }) }}
            </button>
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>
