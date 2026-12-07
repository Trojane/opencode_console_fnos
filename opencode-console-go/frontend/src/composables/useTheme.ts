// src/composables/useTheme.ts
import { ref, computed, onMounted } from 'vue'

type ThemeMode = 'light' | 'dark'

// 主题色的两套值：与 index.html 首屏内联脚本、style.css 的页面底色保持一致。
// 深色是 App.vue 根节点的 #090B10，浅色是 body 的 #F4F6F8。
const THEME_COLOR_DARK = '#090B10'
const THEME_COLOR_LIGHT = '#F4F6F8'

function isThemeMode(v: unknown): v is ThemeMode {
  return v === 'light' || v === 'dark'
}

// localStorage 在隐私模式/被禁用时会抛错：主题回退到 dark，而不是让整个应用起不来。
// 极客仪表盘以深色为主视觉；没有显式选择过的用户首次打开直接进深色。
// 旧版本存过 'system'：现在只保留深/浅两档，按默认深色处理。
function readStoredTheme(): ThemeMode {
  try {
    const v = localStorage.getItem('theme-mode')
    return isThemeMode(v) ? v : 'dark'
  } catch {
    return 'dark'
  }
}

// 从 localStorage 读取，若无效则默认为 'dark'
const themeMode = ref<ThemeMode>(readStoredTheme())

// 控制台是否处于深色模式（供各视图 —— 尤其终端 xterm 配色 —— 跟随切换）
const isDark = computed(() => themeMode.value === 'dark')

function applyTheme(mode: ThemeMode) {
  const dark = mode === 'dark'
  const root = document.documentElement
  if (dark) {
    root.classList.add('dark')
    root.style.colorScheme = 'dark'
  } else {
    root.classList.remove('dark')
    root.style.colorScheme = 'light'
  }
  // 移动端地址栏/状态栏颜色跟随主题；首屏那次由 index.html 的内联脚本先做。
  const meta = document.querySelector('meta[name="theme-color"]')
  if (meta) meta.setAttribute('content', dark ? THEME_COLOR_DARK : THEME_COLOR_LIGHT)
}

function setTheme(mode: ThemeMode) {
  themeMode.value = mode
  try {
    localStorage.setItem('theme-mode', mode)
  } catch {
    /* 隐私模式：本次会话内仍生效 */
  }
  applyTheme(mode)
}

export function useTheme() {
  const cycleTheme = () => {
    setTheme(themeMode.value === 'dark' ? 'light' : 'dark')
  }

  onMounted(() => {
    // 只应用模块级已读到的主题，**不要**在这里重读 localStorage：存储被禁用时
    // readStoredTheme() 会回退 dark，把用户本次会话里刚选的主题顶掉（与 setTheme 的注释矛盾）。
    applyTheme(themeMode.value)
  })

  return {
    themeMode, // 只读，使用 setTheme 修改
    isDark, // 深色模式指示（终端配色等跟随控制台切换）
    setTheme,
    cycleTheme,
    applyTheme,
  }
}