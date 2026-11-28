<script setup lang="ts">
import { ref, watch } from 'vue'
import { uiErrText, useI18n } from '@/composables/useI18n'
import { useBodyScrollLock } from '@/composables/useBodyScrollLock'
import { useDialogA11y } from '@/composables/useDialogA11y'
import { useToastStore } from '@/stores/toast'
import { api } from '@/serverapi'
import DialogCloseButton from '@/components/DialogCloseButton.vue'

// 修改「备份目录」的弹窗。
//
// 备份包默认写在 <数据目录>/backup，应用装在系统盘时几百 MB 的备份很容易把盘撑满。
// 这里允许改到任意可写目录（如 /vol2/backup）。改完由后端把旧目录里的备份产物
// 搬到新目录（同盘 rename、跨盘复制后删源），响应里的 migrated/failed 用来告诉
// 用户搬了多少、哪几个因目标同名而留在原处。
const props = defineProps<{
  visible: boolean
  /** 当前生效的备份目录（绝对路径）。 */
  current: string
  /** 默认备份目录，用于「留空 = 恢复默认」提示。 */
  defaultPath?: string
}>()

const emit = defineEmits<{
  (e: 'update:visible', v: boolean): void
  (e: 'saved', path: string): void
}>()

const { t } = useI18n()
const toast = useToastStore()

const path = ref('')
const saving = ref(false)
const error = ref('')

watch(
  () => props.visible,
  (visible) => {
    if (!visible) return
    path.value = props.current || ''
    error.value = ''
    saving.value = false
  }
)

useBodyScrollLock(() => props.visible)

const panel = ref<HTMLElement | null>(null)
useDialogA11y(() => props.visible, panel, { onClose: close })

function close() {
  emit('update:visible', false)
}

async function save() {
  if (saving.value) return
  const next = path.value.trim()
  // 前端先拦一次明显错误，省一次往返；真正的判定（mkdir / 可写）在后端。
  if (next && !next.startsWith('/')) {
    error.value = t('directory_backup_dir_absolute')
    return
  }
  saving.value = true
  error.value = ''
  try {
    const res = await api.setBackupDir(next)
    // 后端已经把旧目录里的备份包搬到新目录：报告搬了多少个，以及哪些因为目标目录
    // 已有同名文件而留在原处。只显示一句「已更新」会让用户以为旧备份也搬完了。
    const moved = res.migrated ?? 0
    const failed = res.failed?.length ?? 0
    if (failed > 0) {
      toast.show(t('directory_backup_dir_migrate_partial', { n: moved, f: failed }), 'error', 6000)
    } else if (moved > 0) {
      toast.show(t('directory_backup_dir_migrate_done', { n: moved }), 'success', 4000)
    } else {
      toast.show(t('directory_backup_dir_saved'), 'success')
    }
    emit('saved', res.path)
    close()
  } catch (err) {
    error.value = uiErrText(err, t('common_op_failed'))
  } finally {
    saving.value = false
  }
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
      <div v-if="visible" class="fixed inset-0 z-50 flex items-center justify-center p-4 backdrop-blur-sm">
        <div class="g-modal-mask" @click="close"></div>
        <div
          ref="panel"
          tabindex="-1"
          role="dialog"
          aria-modal="true"
          :aria-label="t('directory_backup_dir_title')"
          class="relative w-full max-w-md bg-white dark:bg-[#16161B] border border-[#E8E8EC] dark:border-[#2A2A32] rounded-xl shadow-card p-6 outline-none"
        >
          <DialogCloseButton :label="t('dialog_close')" @close="close" />
          <h3 class="g-dialog-title mb-2">{{ t('directory_backup_dir_title') }}</h3>
          <p class="text-xs text-ink-soft dark:text-[#A6A6AD] mb-4">{{ t('directory_backup_dir_desc') }}</p>

          <label class="block mb-1 text-sm font-medium text-ink dark:text-white">{{ t('directory_backup_dir_path') }}</label>
          <input
            v-model="path"
            type="text"
            class="g-input font-mono"
            placeholder="/vol2/backup"
            autocomplete="off"
            spellcheck="false"
            data-autofocus
          />
          <p v-if="error" class="text-xs text-danger-ink mt-2">{{ error }}</p>
          <p v-else-if="defaultPath" class="text-xs text-ink-faint dark:text-[#8A8A92] mt-2">
            {{ t('directory_backup_dir_default', { path: defaultPath }) }}
          </p>

          <div class="g-dialog-actions">
            <button class="g-btn-secondary" @click="close">{{ t('directory_backup_dir_cancel') }}</button>
            <button class="g-btn-secondary" :disabled="saving" @click="save">
              {{ t('directory_backup_dir_save') }}
            </button>
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>
