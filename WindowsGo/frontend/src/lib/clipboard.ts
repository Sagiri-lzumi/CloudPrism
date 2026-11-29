// clipboard.ts —— 兼容 HTTP 局域网 / WireGuard 非安全上下文的剪贴板工具。
//
// 浏览器在非 HTTPS 且非 localhost/127.0.0.1 的来源下（如 http://10.x.x.x）
// 会禁用 navigator.clipboard，因此优先尝试 Clipboard API，失败后自动回退到
// 临时 textarea + execCommand('copy')，避免复制按钮在手机/远程页面静默失效。

export async function copyTextCompat(text: string): Promise<boolean> {
  if (!text) return false
  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch {
      /* 非 HTTPS 或权限受限：走下方回退 */
    }
  }
  if (typeof document === 'undefined') return false
  const ta = document.createElement('textarea')
  ta.value = text
  ta.setAttribute('readonly', '')
  ta.style.position = 'fixed'
  ta.style.top = '-9999px'
  ta.style.left = '-9999px'
  ta.style.opacity = '0'
  document.body.appendChild(ta)
  ta.select()
  ta.setSelectionRange(0, text.length)
  let ok = false
  try {
    ok = document.execCommand('copy')
  } catch {
    ok = false
  } finally {
    ta.remove()
  }
  return ok
}
