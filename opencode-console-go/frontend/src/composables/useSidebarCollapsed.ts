// src/composables/useSidebarCollapsed.ts —— 桌面侧边栏「折叠为仅图标」的浏览器偏好。
//
// 与主题 / 语言同一类：只写 localStorage，不落后端。默认展开；折叠状态只影响 md 及
// 以上（移动端本来就是底部导航，没有侧边栏）。
import { ref } from 'vue'

const STORAGE_KEY = 'sidebar-collapsed'

function readStored(): boolean {
  try {
    return localStorage.getItem(STORAGE_KEY) === '1'
  } catch {
    // 隐私模式 / 禁用存储：读不到就按默认展开，不让一个布局偏好把页面拖崩。
    return false
  }
}

// 模块级共享：App 的侧栏与 main 留白必须看到同一份值。
const collapsed = ref(readStored())

export function useSidebarCollapsed() {
  return collapsed
}

export function setSidebarCollapsed(value: boolean) {
  collapsed.value = value
  try {
    localStorage.setItem(STORAGE_KEY, value ? '1' : '0')
  } catch {
    // 存储被禁用：本次会话内仍生效，刷新后回默认。
  }
}
