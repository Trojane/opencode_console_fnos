import { defineStore } from 'pinia'
import { ref } from 'vue'

// 日志页「清除」的隐藏偏移放在 store 里，而不是组件本地 ref。
//
// 侧边导航切页签会卸载 LogView，回到日志页时组件重新创建：本地的 hiddenBefore
// 一归零，刚清掉的内容就整段又冒出来，用户必须再点一次「清除」。这个状态跟着
// 页面会话走，刷新页面后重新显示全部 —— 与「清除只影响当前视图、不动后端日志
// 文件」的语义一致。
export const useLogViewStore = defineStore('logView', () => {
  // 已隐藏内容的字符偏移：0 表示没有隐藏，模板据此决定要不要显示「显示全部」。
  const hiddenBefore = ref(0)
  return { hiddenBefore }
})
