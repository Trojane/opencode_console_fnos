<script setup lang="ts">
import { computed, defineAsyncComponent, onErrorCaptured, ref } from 'vue'
import type { Component } from 'vue'
import { useRoute } from 'vue-router'
import OverviewView from '@/views/OverviewView.vue'
import { useConsolePluginsStore } from '@/stores/consolePlugins'

const route = useRoute()
const consolePlugins = useConsolePluginsStore()

// 子页面按需分包，但**默认页（概览）静态引入**：它本来每次打开都要加载，再拆成一层
// 异步 chunk 只会把首屏变成 index → ViewSwitcher → Overview 三跳（本地实测多 ~40ms，
// 弱网/网关下多一个 RTT）。静态引入后 ViewSwitcher 的 chunk 直接带概览，首屏两跳。
// 其余页面保持懒加载：设置/目录/插件/终端/日志都不会拖进首屏。
const views: Record<string, Component> = {
  overview: OverviewView,
  ocsettings: defineAsyncComponent(() => import('@/views/OcSettingsView.vue')),
  settings: defineAsyncComponent(() => import('@/views/SettingsView.vue')),
  directory: defineAsyncComponent(() => import('@/views/DirectoriesView.vue')),
  plugins: defineAsyncComponent(() => import('@/views/PluginsView.vue')),
  terminal: defineAsyncComponent(() => import('@/views/TerminalView.vue')),
  logs: defineAsyncComponent(() => import('@/views/LogView.vue')),
}

// 当前子页面由 URL 的 ?view= 查询参数决定；默认进入概览页。
// 未知值必须回退到 overview，且与 App.vue 的 `current`（导航高亮）保持同一口径：
// 以前这里回退的是 settings，`?view=bogus` 会「导航高亮概览、页面却是设置」。
const view = computed(() => {
  const q = typeof route.query.view === 'string' ? route.query.view : ''
  // 无终端构建（TERMINAL=0）：`?view=terminal` 直达链接退回概览。
  // 这里的 TerminalView 仍会被 import 解析，但构建时已被 vite 的 alias 换成占位页，
  // xterm 与终端逻辑不会进入产物。
  if (q === 'terminal' && !__TERMINAL_ENABLED__) return 'overview'
  // 「目录」页由控制台插件提供：插件没装时直达链接退回概览（侧边栏也已隐藏）
  if (q === 'directory' && !consolePlugins.hasFeature('directories')) return 'overview'
  // 必须用 own property 判断：`q in views` 会把 toString / constructor / __proto__
  // 这些原型链上的键也当成合法页面，`views[q]` 拿到的是函数，component :is 会报错。
  return Object.prototype.hasOwnProperty.call(views, q) ? q : 'overview'
})

// 子页面崩溃兜底：任何一个页面在渲染/加载分包时抛错，Vue 会把整棵子树卸载 ——
// 表现就是「侧边栏还在、内容区一片空白」。这里捕获住并换成一块可操作的提示，
// 用户至少知道发生了什么、点一下就能重载（升级后旧分包 404 也走这条路）。
const renderError = ref('')
onErrorCaptured((err) => {
  console.error('[view] render failed:', err)
  renderError.value = err instanceof Error ? err.message : String(err)
  return false
})

function reloadPage() {
  window.location.reload()
}
</script>

<template>
  <!-- 渲染失败：给一句说明 + 重载按钮，不要留白屏 -->
  <div v-if="renderError" class="pt-16 px-6 flex flex-col items-center text-center">
    <div class="w-12 h-12 rounded-full bg-brand/10 flex items-center justify-center mb-4">
      <svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" class="w-6 h-6 text-brand" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="9"/><path d="M12 8v4"/><path d="M12 16h.01"/></svg>
    </div>
    <p class="text-sm font-medium text-ink dark:text-white">这个页面加载失败了</p>
    <p class="text-xs text-ink-soft dark:text-[#A6A6AD] mt-1 max-w-md break-all">{{ renderError }}</p>
    <button class="g-btn-secondary h-8 px-3 text-xs mt-4" @click="reloadPage">重新加载</button>
  </div>

  <!-- KeepAlive 缓存已挂载的子页面，切换标签时保留终端会话/输入内容，不被销毁重建 -->
  <KeepAlive v-else include="TerminalView">
    <component :is="views[view] || views.overview" />
  </KeepAlive>
</template>