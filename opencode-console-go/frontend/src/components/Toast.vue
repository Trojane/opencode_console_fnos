<script setup lang="ts">
import { useToastStore } from '@/stores/toast'
import { computed } from 'vue'

const toast = useToastStore()

const typeAccent = computed(() => {
  // 面板式提示：左侧 4px 语义色信号条 + 同色图标，不再整块实心填充。
  switch (toast.type) {
    case 'success': return 'var(--color-success-ink)'
    case 'error': return 'var(--color-danger-ink)'
    default: return 'var(--color-brand)'
  }
})

const typeIcon = computed(() => {
  switch (toast.type) {
    case 'success':
      return '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="w-4 h-4"><polyline points="20 6 9 17 4 12"/></svg>'
    case 'error':
      return '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="w-4 h-4"><circle cx="12" cy="12" r="10"/><line x1="15" y1="9" x2="9" y2="15"/><line x1="9" y1="9" x2="15" y2="15"/></svg>'
    default:
      return '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="w-4 h-4"><circle cx="12" cy="12" r="10"/><line x1="12" y1="16" x2="12" y2="12"/><line x1="12" y1="8" x2="12.01" y2="8"/></svg>'
  }
})
</script>

<template>
  <!-- 必须 Teleport 到 body：弹窗打开时 useDialogA11y 会把 #app 设成 inert，
       留在 #app 里的 toast 会变成「看得见、点不动」，role="alert" 也不再被读屏器播报。 -->
  <Teleport to="body">
    <Transition
      enter-active-class="transition duration-300 ease-out"
      enter-from-class="transform opacity-0 translate-y-4 scale-95"
      enter-to-class="transform opacity-100 translate-y-0 scale-100"
      leave-active-class="transition duration-200 ease-in"
      leave-from-class="transform opacity-100 translate-y-0 scale-100"
      leave-to-class="transform opacity-0 translate-y-4 scale-95"
    >
      <div
        v-if="toast.visible"
        class="fixed top-5 left-1/2 -translate-x-1/2 z-[100] w-auto max-w-[calc(100vw-2rem)] sm:max-w-sm shadow-pop rounded-md pointer-events-auto flex items-start p-3 sm:p-4 bg-surface dark:bg-[#11151E] border border-line dark:border-[#222C3D] border-l-4 text-ink dark:text-[#F8FAFC]"
        :style="{ borderLeftColor: typeAccent }"
        role="alert"
      >
        <span class="mr-3 mt-0.5 flex-shrink-0 w-4 h-4 inline-block" :style="{ color: typeAccent }" v-html="typeIcon"></span>
        <!-- 长错误里常有无空格的路径 / 英文标识（/vol2/@appdata/...），只加 break-words
             不会生效：flex 子项的 min-width:auto 取的是「最长单词」的 min-content。
             必须 min-w-0 让它可以收缩，再用 overflow-wrap:anywhere 允许在任意字符处断行。 -->
        <span class="flex-1 min-w-0 text-sm font-medium break-words [overflow-wrap:anywhere]">{{ toast.message }}</span>
        <button
          @click="toast.hide"
          class="ml-3 flex-shrink-0 text-ink-faint hover:text-ink dark:hover:text-white focus:outline-none"
        >
          <svg xmlns="http://www.w3.org/2000/svg" class="h-4 w-4 sm:h-5 sm:w-5" viewBox="0 0 20 20" fill="currentColor">
            <path fill-rule="evenodd" d="M4.293 4.293a1 1 0 011.414 0L10 8.586l4.293-4.293a1 1 0 111.414 1.414L11.414 10l4.293 4.293a1 1 0 01-1.414 1.414L10 11.414l-4.293 4.293a1 1 0 01-1.414-1.414L8.586 10 4.293 5.707a1 1 0 010-1.414z" clip-rule="evenodd" />
          </svg>
        </button>
      </div>
    </Transition>
  </Teleport>
</template>