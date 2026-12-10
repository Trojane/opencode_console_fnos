// src/composables/useSidebarCollapsed.ts —— 桌面侧边栏「折叠为仅图标」的浏览器偏好。
//
// 与主题 / 语言同一类：只写 localStorage，不落后端。默认展开；折叠状态只影响 md 及
// 以上（移动端本来就是底部导航，没有侧边栏）。
//
// 存储键带**安装实例 ID**（后端数据目录里的 ui-instance，卸载「删除全部」会一起删掉）：
//   - 升级 / 卸载时保留数据 → 同一个实例 ID，折叠偏好保留；
//   - 卸载时删除全部数据 → 重装后是新实例 ID，旧键不会被读到，默认展开。
// 这样浏览器 localStorage 里不会留下「重装后还是折叠」的隐蔽残留。
import { ref } from 'vue'

const KEY_PREFIX = 'sidebar-collapsed:'
const PENDING_KEY = KEY_PREFIX + 'pending'
const LEGACY_KEY = 'sidebar-collapsed'
// 记住上一次的实例 ID：首屏在 /api/settings 返回前就能读到对应偏好，避免折叠用户
// 每次刷新都先闪一下展开态。实例变化（卸载删光后重装）时旧键不会被读到。
const LAST_INSTANCE_KEY = 'sidebar-instance-last'

function read(key: string): string | null {
  try {
    return localStorage.getItem(key)
  } catch {
    // 隐私模式 / 禁用存储：读不到就按默认展开，不让一个布局偏好把页面拖崩。
    return null
  }
}

function write(key: string, value: string) {
  try {
    localStorage.setItem(key, value)
  } catch {
    // 存储被禁用：本次会话内仍生效，刷新后回默认。
  }
}

function remove(key: string) {
  try {
    localStorage.removeItem(key)
  } catch {
    // ignore
  }
}

// 清掉其他安装实例留下的键：卸载重装后旧实例的偏好不再有用，留着只是隐蔽残留。
function removeOtherInstanceKeys(keep: string) {
  try {
    const stale: string[] = []
    for (let i = 0; i < localStorage.length; i++) {
      const key = localStorage.key(i)
      if (!key || !key.startsWith(KEY_PREFIX)) continue
      if (key === KEY_PREFIX + keep || key === PENDING_KEY) continue
      stale.push(key)
    }
    for (const key of stale) localStorage.removeItem(key)
  } catch {
    // ignore
  }
}

// 模块级共享：App 的侧栏与 main 留白必须看到同一份值。
// 没有「上次实例」时（首次打开 1.3.7、或从 1.3.5 升级）先用旧版固定键兜个底，
// 后端返回 uiInheritPrefs 后再决定是否正式继承；删光数据重装最终会回到展开。
const lastInstance = read(LAST_INSTANCE_KEY) || ''
const collapsed = ref(
  lastInstance ? read(KEY_PREFIX + lastInstance) === '1' : read(LEGACY_KEY) === '1'
)
let instance = lastInstance

/** 当前加载到的安装实例 ID（仅用于拼存储键；空串表示后端还没返回）。 */
export function useSidebarCollapsed() {
  return collapsed
}

/**
 * App 启动拿到 /api/settings 的 uiInstance 后调用：
 * 切换到这个安装实例对应的偏好。同一实例重复调用是空操作。
 */
export function applySidebarInstance(id: string, inheritLegacy = false) {
  const next = (id || '').trim()
  if (!next || next === instance) {
    if (next) remove(LEGACY_KEY)
    return
  }
  instance = next
  write(LAST_INSTANCE_KEY, next)
  removeOtherInstanceKeys(next)

  const stored = read(KEY_PREFIX + next)
  if (stored !== null) {
    collapsed.value = stored === '1'
    remove(LEGACY_KEY)
    return
  }
  // 设置接口返回前用户已经点过折叠：把那次操作带进新实例。
  const pending = read(PENDING_KEY)
  if (pending !== null) {
    collapsed.value = pending === '1'
    write(KEY_PREFIX + next, pending)
    remove(PENDING_KEY)
    remove(LEGACY_KEY)
    return
  }
  // 升级 / 保留数据重装：把 1.3.5 的无实例键迁移到当前实例，升级不改折叠状态。
  // 删光数据重装没有这个标记，旧键直接丢弃（默认展开）。
  const legacy = read(LEGACY_KEY)
  if (inheritLegacy && (legacy === '1' || legacy === '0')) {
    collapsed.value = legacy === '1'
    write(KEY_PREFIX + next, legacy)
  } else {
    collapsed.value = false
  }
  remove(LEGACY_KEY)
}

export function setSidebarCollapsed(value: boolean) {
  collapsed.value = value
  const encoded = value ? '1' : '0'
  if (instance) {
    write(KEY_PREFIX + instance, encoded)
  } else {
    // 实例 ID 还没到（设置接口在飞）：先记 pending，applySidebarInstance 会接管。
    write(PENDING_KEY, encoded)
  }
}
