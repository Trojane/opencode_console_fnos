<script setup lang="ts">
// PageHeader.vue —— 子页面普通标题区（不再是卡片）。
//
// 极客仪表盘参考稿里，页头是「21px 大标题 + 13px 副标题 + 右侧操作」的普通排版，
// 顶部遥测信息统一放在 App.vue 的全局遥测条里，不在每页重复。
// `icon` / `sticky` 仍保留在 props 里，避免改动六个页面的调用签名；视觉上不再使用。
defineProps<{ title: string; subtitle?: string; icon?: string; sticky?: boolean }>()

// 标题本身可点（有页面拿它做隐藏入口：连续点 5 下显示「网络自检」）。
const emit = defineEmits<{ (e: 'title-click'): void }>()
</script>

<template>
  <header class="flex flex-wrap items-start justify-between gap-3 mb-4">
    <div class="min-w-0">
      <h1
        class="font-display text-[19px] sm:text-[21px] font-bold leading-tight tracking-[-0.02em] text-ink truncate"
        @click="emit('title-click')"
      >{{ title }}</h1>
      <p v-if="subtitle" class="text-[13px] text-ink-faint mt-1">{{ subtitle }}</p>
    </div>
    <div class="flex flex-wrap items-center gap-2 shrink-0">
      <slot />
    </div>
  </header>
</template>
