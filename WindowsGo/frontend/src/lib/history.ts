// history.ts —— 移动端与浏览器原生返回栈协调器（M2-1）。
//
// 设计目标：
//  1. 手机端左缘右滑 / Android 返回键不再把整个 PWA 或浏览器标签直接退出，
//     而是按直观层级逐层回退：最顶层模态/看图灯箱 → 手机全屏预览 → 上级目录 → 上一个 Tab；
//  2. 不把加密库的明文目录名放进 URL Hash（仅写安全路由 `#/files` 等，目录信息放在
//     history.state 内部），避免地址栏与浏览器历史泄露文件名；
//  3. 弹窗或全屏预览通过页面按钮关闭时，同步弹出我们自己压入的哨兵历史条目（并用
//     suppressPop 跳过对应的一次 popstate），保持历史栈干净无“空按返回”。

export interface HistoryNavState {
  cp: true
  overlay?: 'modal' | 'preview'
  overlayId?: number
  page: string
  remote: string
  crumbs: {label: string; remote: string}[]
}

export interface HistoryHooks {
  getPage: () => string
  getRemote: () => string
  getCrumbs: () => {label: string; remote: string}[]
  isMobilePreviewOpen: () => boolean
  closeMobilePreview: () => void
  hasModal: () => boolean
  closeTopModal: () => boolean
  applyNavState: (st: {page: string; remote: string; crumbs: {label: string; remote: string}[]}) => void
}

let hooks: HistoryHooks | null = null
let active = false
// 主动调用 history.back() 清理已关闭浮层的哨兵记录时，忽略随之触发的 popstate
let suppressPopCount = 0
// 内存态浮层历史栈：支持多层嵌套模态在同 tick 连续关闭时不因 history.back() 异步性误弹底层导航
let nextOverlayId = 1
const overlayStack: Array<{id: number; kind: 'modal' | 'preview'}> = []

function isHistoryState(v: unknown): v is HistoryNavState {
  return !!v && typeof v === 'object' && (v as {cp?: unknown}).cp === true
}

function safeHash(page: string): string {
  return `#/${page || 'vaults'}`
}

function cloneCrumbs(crumbs: {label: string; remote: string}[]) {
  return crumbs.map((c) => ({label: c.label, remote: c.remote}))
}

/** 当前是否处于手机端单栏视口（≤640px 时 PreviewPanel 是全屏覆盖浮层）。 */
export function isMobileViewport(): boolean {
  if (typeof window === 'undefined' || !window.matchMedia) return false
  return window.matchMedia('(max-width: 640px)').matches
}

/** 挂载全局 popstate 监听并初始化基础历史条目（幂等）。 */
export function startHistory(h: HistoryHooks) {
  hooks = h
  if (active || typeof window === 'undefined') return
  active = true
  try {
    const cur = window.history.state
    if (!isHistoryState(cur)) {
      const base: HistoryNavState = {
        cp: true,
        page: h.getPage(),
        remote: h.getRemote(),
        crumbs: cloneCrumbs(h.getCrumbs()),
      }
      window.history.replaceState(base, '', safeHash(base.page))
    }
  } catch {
    /* 部分受限 WebView 禁止 replaceState 时静默降级 */
  }
  window.addEventListener('popstate', onPopState)
}

/** 卸载全局 popstate 监听。 */
export function stopHistory() {
  if (!active || typeof window === 'undefined') return
  active = false
  window.removeEventListener('popstate', onPopState)
  hooks = null
  overlayStack.length = 0
  suppressPopCount = 0
}

/** 读取当前浏览器历史状态里保存的页面与目录（用于刷新/前进恢复）。 */
export function readCurrentHistoryState(): HistoryNavState | null {
  if (typeof window === 'undefined') return null
  return isHistoryState(window.history.state) ? window.history.state : null
}

/** 推入一条导航历史（切 Tab 或进入/回退子目录）。 */
export function pushNavHistory(page: string, remote: string, crumbs: {label: string; remote: string}[]) {
  if (!active || typeof window === 'undefined') return
  const cur = window.history.state
  // 幂等去重：同页同目录且非浮层时不重复压栈
  if (
    isHistoryState(cur) &&
    !cur.overlay &&
    cur.page === page &&
    cur.remote === remote &&
    cur.crumbs.length === crumbs.length
  ) {
    return
  }
  try {
    const next: HistoryNavState = {
      cp: true,
      page,
      remote,
      crumbs: cloneCrumbs(crumbs),
    }
    window.history.pushState(next, '', safeHash(page))
    // 压入真实页面导航后，此前悬空的浮层哨兵不再位于栈顶，清空跟踪栈防止后续误退
    overlayStack.length = 0
  } catch {
    /* 忽略受限环境异常 */
  }
}

/** 用当前页面/目录覆盖当前历史条目（例如启动自动跳到 files 页或锁库回 vaults 时）。 */
export function replaceNavHistory(page: string, remote: string, crumbs: {label: string; remote: string}[]) {
  if (!active || typeof window === 'undefined') return
  try {
    const next: HistoryNavState = {
      cp: true,
      page,
      remote,
      crumbs: cloneCrumbs(crumbs),
    }
    window.history.replaceState(next, '', safeHash(page))
    overlayStack.length = 0
  } catch {
    /* 忽略受限环境异常 */
  }
}

/** 为模态/灯箱或手机全屏预览压入一条轻量级历史哨兵，返回唯一标识供精准弹出。 */
export function pushOverlayHistory(kind: 'modal' | 'preview'): number {
  if (!active || !hooks || typeof window === 'undefined') return 0
  const id = nextOverlayId++
  try {
    const next: HistoryNavState = {
      cp: true,
      overlay: kind,
      overlayId: id,
      page: hooks.getPage(),
      remote: hooks.getRemote(),
      crumbs: cloneCrumbs(hooks.getCrumbs()),
    }
    window.history.pushState(next, '', safeHash(next.page))
    overlayStack.push({id, kind})
    return id
  } catch {
    /* 忽略受限环境异常 */
    return 0
  }
}

/** 当用户通过页面内关闭按钮或状态清理收起模态/手机预览时，清理栈顶匹配的哨兵记录。 */
export function popOverlayHistory(kind: 'modal' | 'preview', id?: number) {
  if (!active || typeof window === 'undefined') return
  if (overlayStack.length === 0) return
  const top = overlayStack[overlayStack.length - 1]
  if (id !== undefined) {
    if (id <= 0) return
    if (top.id === id && top.kind === kind) {
      overlayStack.pop()
      suppressPopCount++
      window.history.back()
      return
    }
    // 非栈顶浮层被提前关闭（如底层弹窗卸载而顶层弹窗仍在）：仅从内存栈摘除，不误弹顶层历史
    const idx = overlayStack.findIndex((x) => x.id === id)
    if (idx >= 0) overlayStack.splice(idx, 1)
    return
  }
  if (top.kind === kind) {
    overlayStack.pop()
    suppressPopCount++
    window.history.back()
  }
}

function onPopState(ev: PopStateEvent) {
  if (!hooks) return
  if (suppressPopCount > 0) {
    suppressPopCount--
    return
  }
  // 1. 最优先消费最顶层模态或全屏看图灯箱
  if (hooks.hasModal()) {
    if (overlayStack.length > 0 && overlayStack[overlayStack.length - 1].kind === 'modal') {
      overlayStack.pop()
    }
    hooks.closeTopModal()
    return
  }
  // 2. 其次消费手机端全屏预览面板（≤640px）
  if (hooks.isMobilePreviewOpen()) {
    if (overlayStack.length > 0 && overlayStack[overlayStack.length - 1].kind === 'preview') {
      overlayStack.pop()
    }
    hooks.closeMobilePreview()
    return
  }
  // 3. 其余情况按弹出后的历史记录同步 Tab 与目录栈
  overlayStack.length = 0
  if (isHistoryState(ev.state)) {
    hooks.applyNavState({
      page: ev.state.page,
      remote: ev.state.remote,
      crumbs: ev.state.crumbs ?? [],
    })
  }
}
