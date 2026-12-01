// modalStack.ts —— 模态栈（**真·模块级单例**）。
//
// 为什么必须单独成文件，而不是写在 ModalShell.vue 的 <script setup> 里：
// `<script setup>` 的顶层代码会被编译进 setup() 函数体，是**每个组件实例跑一次**，
// 不是每个模块跑一次。所以 `const stack = []` 写在那个块里，等于每个浮层各自持
// 有一份栈 —— 「谁在最上层」这件事根本无法跨浮层共享，两个后果都是静默的：
//
//   1. 层级打平：每个浮层入栈都得到深度 1 → z-index 全是 calc(--z-modal + 10)
//      → 谁盖住谁只剩 DOM 顺序决定。
//   2. Esc 失守：isTop() 在单元素数组里恒真 ⇒ 每个浮层都以为自己是最上层
//      ⇒ 一次 Esc 把同屏所有浮层一起关掉（本栈存在的唯一理由就是防这个）。
//
// 移动端返回键（M2-1）：每个入栈模态可选注册一个关闭回调 onClose，
// 供 browser history popstate 优先收起最顶层弹窗/灯箱，防止直接退出页面。

interface ModalEntry {
  id: symbol
  onClose?: () => void
}

const stack: ModalEntry[] = []
// 单调递增层级序号：非 LIFO 关闭底层浮层时，后续新开的浮层仍严格压在现存顶层之上
let zSeq = 0

/** 入栈并返回本次入栈分配的层级序号（1 起）。序号决定 z-index，必须来自同一个栈。 */
export function pushModal(id: symbol, onClose?: () => void): number {
  stack.push({id, onClose})
  return ++zSeq
}

/** 出栈（重复出栈/未入栈都是安全的空操作）；栈清空时复位序号防无限增长。 */
export function popModal(id: symbol): void {
  const i = stack.findIndex((e) => e.id === id)
  if (i >= 0) stack.splice(i, 1)
  if (stack.length === 0) zSeq = 0
}

/** 是否存在任一打开中的模态/全屏浮层 —— 供 App 全局快捷键判断是否让位。 */
export function hasOpenModal(): boolean {
  return stack.length > 0
}

/** 是否当前最上层 —— 只有它该响应 Esc。 */
export function isTopModal(id: symbol): boolean {
  return stack.length > 0 && stack[stack.length - 1].id === id
}

/** 尝试关闭当前最顶层模态（供移动端系统返回手势/popstate 调用）；返回是否已消费。 */
export function closeTopModal(): boolean {
  if (stack.length === 0) return false
  const top = stack[stack.length - 1]
  top.onClose?.()
  return true
}
