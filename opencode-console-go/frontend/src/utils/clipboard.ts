// src/utils/clipboard.ts —— 剪贴板写入的唯一实现（终端复制、插件名点击复制都用它）。
//
// 优先用异步 Clipboard API；它在**非安全上下文**下不可用 —— 本项目常见：经反代端口以
// http 访问时 window.isSecureContext === false，navigator.clipboard 直接不存在。
// 因此退回 execCommand('copy') 的临时 textarea 方案；Clipboard API 自身也可能因权限
// 策略 reject，同样回落到兜底实现。
//
// 返回是否真正复制成功，调用方据此给用户明确提示。
export async function copyText(text: string): Promise<boolean> {
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch {
      return legacyCopy(text)
    }
  }
  return legacyCopy(text)
}

function legacyCopy(text: string): boolean {
  // 先记住当前焦点。临时 textarea 必须 focus 才能选中，但移除它之后焦点会落到 body：
  // xterm 只把 keydown 绑在自己的 helper textarea 上，于是 TerminalView 每次框选自动复制
  // 之后物理键盘就失效，必须再点一下终端。兜底实现因此要把焦点原样还回去。
  const prev = document.activeElement
  const ta = document.createElement('textarea')
  ta.value = text
  ta.style.position = 'fixed'
  ta.style.left = '-9999px'
  ta.style.top = '-9999px'
  ta.style.opacity = '0'
  document.body.appendChild(ta)
  ta.focus()
  ta.select()
  let ok = false
  try {
    ok = document.execCommand('copy')
  } catch {
    /* 忽略 */
  }
  document.body.removeChild(ta)
  // 还原焦点：仅当原焦点元素仍在文档里（视图可能已被卸载）才尝试，失败不影响复制结果
  if (prev instanceof HTMLElement && prev.isConnected) {
    try {
      prev.focus()
    } catch {
      /* 该元素当前不可聚焦，保持现状 */
    }
  }
  return ok
}
