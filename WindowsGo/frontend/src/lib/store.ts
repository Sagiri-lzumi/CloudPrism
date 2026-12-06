// store.ts —— 前端唯一响应式全局状态（v32 起 Web 服务模式）。
//
// 数据流：SSE /api/events（st:frame 10Hz 合帧等）→ 快照/任务写入 ui；
// 视图层动作（列目录/上传/下载/建夹/改名/删除…）经 fetch /api/* 调用，
// 错误统一 unwrap 成 ApiError，按 code 分流提示。
//
// op（长操作忙碌态）约定：后端只发 st:op-progress，没有终态事件；
// busy 复位由每个 op 调用方在 finally 里调 endOp()，另有 onFrame 兜底
// （快照 connected false→true 瞬间自动清）防事件缺失卡死。
//
// 模块单例：App.vue onMounted 调 start()，onBeforeUnmount 调 stop()。

import {computed, reactive} from 'vue'
import type {appstate} from '../types/appstate'
import {
  ApiCode,
  App,
  Files,
  Preview,
  Settings,
  Transfer,
  Vault,
  unwrap,
  type UploadPlan,
} from './api'
import * as evt from './events'
import {
  isMobileViewport,
  popOverlayHistory,
  pushNavHistory,
  pushOverlayHistory,
  readCurrentHistoryState,
  replaceNavHistory,
  startHistory,
  stopHistory,
} from './history'
import {closeTopModal, hasOpenModal} from './modalStack'
import {applyThemeIndex} from './theme'
import {copyTextCompat} from './clipboard'
import {showError, showInfo, showSuccess, showWarning} from './toast'
import {collectDropped, collectFromFileList, MAX_ITEMS, type UploadItem} from './upload'
import {clearCoverCache} from './videoCover'

export type PageId = 'files' | 'transfers' | 'vaults' | 'network' | 'settings'

/** 文件浏览模式：list = 目录树（懒加载层级），grid = 当前目录缩略图网格。 */
export type ViewMode = 'list' | 'grid'

/** 明文导航链的一段（面包屑用）：label 为解密展示名，remote 为回传密文路径。
 *  后端 FileEntry.remote 是加密名拼接路径，不可直接当展示文本。 */
export interface Crumb {
  label: string
  remote: string
}

/** 上传占位（乐观条目）。为什么需要它：浏览器里的 File 在服务端列表里**还没有**
 *  对应条目（要等加密上传完成才会出现），而用户要求「上传的时候文件就在列表里」，
 *  所以由前端先占位，任务到达终态（done/failed/cancelled）即撤下 —— 对账在
 *  onFrame 的 reconcileUploads 里做，不靠定时器。
 *
 *  · name 与任务侧 `TaskView.name`（= 本地文件 basename）同源，故用 name+dir 匹配；
 *  · 只给「直接落在当前目录」的文件占位（rel 里带 '/' 的会进子目录，在当前列表里
 *    显示反而是错的位置）；
 *  · progress = null 表示还没匹配到任务（本地暂存阶段，进度未知）→ 画不定态圆环。 */
export interface UploadPlaceholder {
  key: string
  name: string
  size: number
  /** 目标目录 remote（与 ui.remote 同语义：根 = 空串） */
  dir: string
  /** 创建时刻，仅作安全阀（超时未匹配且未终结则撤下） */
  at: number
  /** 已匹配到的任务 id（0 = 未匹配） */
  taskId: number
  /** 任务进度 0~1；null = 未知（未匹配） */
  progress: number | null
  /** 任务状态；'' = 未匹配，'uploading' = 浏览器正在发 HTTP 流 */
  state: string
  /** 阶段标记：'uploading' = XHR 发送中，'queued' = 已入服务端队列等待 SSE 对账 */
  stage?: 'uploading' | 'queued'
}

/** 圆环进度的显示阈值：只给「够大、传得够久」的文件画圈（用户 2026-09-21 要求
 *  「一般可以不用这样显示」）。小文件瞬间完成，画圈只会闪一下反而干扰。 */
export const UPLOAD_RING_MIN = 8 * 1024 * 1024

/** 占位安全阀：单文件上传不该超过 30 分钟；超时未终结即撤下，避免永久幽灵条目。 */
const UPLOAD_PLACEHOLDER_TTL = 30 * 60_000

interface Ui {
  // —— 连接与会话（st:frame 驱动）——
  snap: appstate.Snapshot | null
  /** 活动传输任务明细（仅帧内 transferActive 时更新） */
  tasks: appstate.TaskView[]
  /** 上传占位（乐观条目）：文件页在当前目录里把它们渲染成「正在上传」条目 */
  uploads: UploadPlaceholder[]
  /** 长操作（向导/恢复码）阶段文案；空串=无操作 */
  opText: string
  opBusy: boolean
  /** 新建成功待展示的一次性恢复码（空串=无）；App 全局模态展示，关闭时 clearRecovery() */
  pendingRecovery: string

  // —— 页面导航 ——
  page: PageId
  viewMode: ViewMode

  // —— 文件浏览（当前目录 = remote 指向的目录）——
  remote: string // '' = 密库根；路径分隔 '/'（后端统一格式）
  /** 当前目录条目；null = 未加载/加载中 */
  entries: appstate.FileEntry[] | null
  loading: boolean
  loadError: string
  /** 代际：目录切换后旧请求结果丢弃（对照 side_panel.py _grid_seq） */
  seq: number
  /** 选中条目（文件或目录；remote path 唯一键）——最后点击的主条目，预览/单条操作使用 */
  sel: appstate.FileEntry | null
  /** 多选集合（remote path 唯一键；长度 >1 时工具栏/右键呈批量操作）。sel 恒为该集合最后一个 */
  multi: appstate.FileEntry[]
  /** 明文导航链（面包屑）：每次受管进入目录时 push，返回/跳转时截断 */
  crumbs: Crumb[]

  // —— 设置缓存（启动 Get 一次，设置页读写同一份）——
  settings: Record<string, unknown>

  // —— 访问来源（true = 本机 127.0.0.1；false = WireGuard/局域网远端设备）——
  isLocal: boolean
  /** App.Session 是否已成功确认过来源（防启动瞬态抖动误判） */
  sessionResolved: boolean
  /** SSE 长连接在线态与重连中标记（供 StatusBar 展示） */
  sseOnline: boolean
  sseReconnecting: boolean
  /** 目录树刷新代际：新建/重命名/删除目录或切换密库时递增，触发 DirTree 自动同步 */
  treeVersion: number
}

export const ui = reactive<Ui>({
  snap: null,
  tasks: [],
  uploads: [],
  opText: '',
  opBusy: false,
  pendingRecovery: '',
  page: 'vaults', // 启动默认密库页（未连接引导）
  viewMode: 'grid',
  remote: '',
  entries: null,
  loading: false,
  loadError: '',
  seq: 0,
  sel: null,
  multi: [],
  crumbs: [],
  settings: {},
  // 默认 fail-closed：在 App.Session() 返回确认前不展示仅限本机的按钮，避免远端首帧闪烁或误触 403
  isLocal: false,
  sessionResolved: false,
  sseOnline: true,
  sseReconnecting: false,
  treeVersion: 0,
})

/** 自然排序器：使 ep2 排在 ep10 之前，文件夹始终置顶。 */
const naturalCollator = new Intl.Collator('zh-CN', {numeric: true, sensitivity: 'base'})

function sortEntriesNatural(list: appstate.FileEntry[]): appstate.FileEntry[] {
  return [...list].sort((a, b) => {
    if (a.isDir !== b.isDir) return a.isDir ? -1 : 1
    return naturalCollator.compare(a.display, b.display)
  })
}

/* ---------------------------------------------------------------- 事件流 */

let started = false

// 空闲轮询定时器：文件页 + 已连接 + 距上次手动刷新 ≥ 1s → 静默刷一次；
// 传输进行中也按 1/3 频率（约 15s）低频兜底，保证多设备并发改动仍能及时呈现。
let pollTimer: ReturnType<typeof setInterval> | null = null
const POLL_MS = 5000
let pollTickCount = 0

function pollTick() {
  // 页面在后台隐藏时不轮询，避免无意义的云盘 API 空刷
  if (typeof document !== 'undefined' && document.hidden) return
  if (!ui.snap?.connected) return
  if (ui.page !== 'files') return
  if (ui.loading) return
  if (Date.now() - lastManualReloadAt < 1000) return
  pollTickCount++
  if (ui.snap.transferActive && pollTickCount % 3 !== 0) return
  refreshSilent()
}

// 上一帧传输态/任务清单/目录变更序号：onFrame 用以检测状态跃迁与远端目录变化
let wasTransferActive = false
let wasTasks: appstate.TaskView[] = []
let lastManualReloadAt = 0
let lastDirSeq = -1
let dirSeqRefreshTimer: ReturnType<typeof setTimeout> | null = null

/** 终态：与 pkg/transfer 的 State* 常量一致（完成任务即撤占位、即刷新列表） */
const TERMINAL_STATES = new Set(['done', 'failed', 'cancelled'])

/** 合并同批多设备目录变动（dirSeq 推进）的静默刷新，防止高频连刷云盘接口。 */
function scheduleDirSeqRefresh() {
  ui.treeVersion++
  if (ui.page !== 'files' || !ui.snap?.connected) return
  if (dirSeqRefreshTimer) clearTimeout(dirSeqRefreshTimer)
  dirSeqRefreshTimer = setTimeout(() => {
    dirSeqRefreshTimer = null
    refreshSilent()
  }, 250)
}

// 帧事件处理器固定引用（EventsOff 需要同一引用）
function onFrame(payload: unknown) {
  const f = payload as evt.StateFrame | null
  if (!f || !f.snap) return
  const wasConnected = !!ui.snap?.connected
  ui.snap = f.snap
  // M1-3：空闲帧 TasksOmitted=true 时后端省略未变任务，保留已有 ui.tasks 不清空
  if (!f.tasksOmitted) {
    ui.tasks = f.tasks ?? []
  }
  const tasks = ui.tasks
  // 快照权威：连接建立瞬间自动收尾 op 忙碌态（防终态事件缺失卡死）
  if (!wasConnected && f.snap.connected && ui.opBusy) endOp()
  // 锁库/连接态变化时清理遗留的浏览态（含兜底切回 vaults，防离线期间漏收 st:locked）
  if (!f.snap.connected && (wasConnected || ui.uploads.length > 0 || ui.entries !== null || ui.remote !== '')) {
    abortAllBrowserUploads()
    ui.uploads = [] // 断开后任务没了对账依据，占位一并清掉
    lastDirSeq = -1
    resetBrowse()
    // 视频封面缓存是解密流抽出的明文帧，锁库语义下属于敏感态，一并清
    clearCoverCache()
    closeUploadPlan()
    if (wasConnected && ui.page === 'files') {
      ui.page = 'vaults'
      replaceNavHistory('vaults', '', [])
    }
  }

  // M3-3：检测后端全局 dirSeq 推进（多设备新建/改名/上传/删除/同步），联动目录树与当前页刷新
  if (f.snap.connected && typeof f.snap.dirSeq === 'number') {
    if (lastDirSeq >= 0 && f.snap.dirSeq !== lastDirSeq) {
      scheduleDirSeqRefresh()
    }
    lastDirSeq = f.snap.dirSeq
  } else if (!f.snap.connected) {
    lastDirSeq = -1
  }

  // —— 上传 / 删除完成就刷新（用户 2026-09-21：不要等 5s 空闲轮询）——
  // 按「任务在本帧刚进入终态」判定（与上一帧同 id 的状态比较），而不是等整队列
  // 从 active 翻到 idle —— 批量时后者要等最后一个，先完成的会被压住。
  const prevState = new Map(wasTasks.map((t) => [t.id, t.state]))
  const finishedNames: string[] = []
  const deletedNames: string[] = []
  for (const t of tasks) {
    if (!TERMINAL_STATES.has(t.state)) continue
    if (prevState.get(t.id) === t.state) continue // 早已终结，不是「刚完成」
    if (t.remoteDir !== ui.remote) continue // 动的不是当前目录，列表无需刷新
    if (t.direction === 'delete') {
      // 失败/取消也收进来：那时刷新会把仍然存在的条目**带回来**（见
      // refreshAfterDelete 的注释），与传输页那条失败任务对照着看。
      deletedNames.push(t.name)
      continue
    }
    if (t.direction !== 'upload') continue
    if (t.state === 'done') finishedNames.push(t.name)
  }
  if (finishedNames.length) scheduleRefreshAfterUpload(finishedNames)
  if (deletedNames.length) scheduleRefreshAfterDelete(deletedNames)
  reconcileUploads(tasks)

  // 兜底：整队列 active→idle 且确实有传向当前目录的上传任务 → 再刷一次。
  // 主路径已被上面的「刚终结」覆盖，这条防的是「终结帧与任务明细恰好错帧」。
  if (
    wasTransferActive &&
    !f.snap.transferActive &&
    f.snap.connected &&
    ui.page === 'files'
  ) {
    const wantRemote = ui.remote
    const hit = wasTasks.some(
      (t) =>
        t.remoteDir === wantRemote &&
        (t.direction === 'upload' || t.direction === 'delete'),
    )
    if (hit) refreshSilent()
  }
  wasTransferActive = f.snap.transferActive
  wasTasks = tasks
}

/* ------------------------------------------------ 上传占位与完成即刷新 */

/** 占位与任务对账：优先按精确 taskId 匹配，其次按 (dir, name) 兜底；任务终结即撤下。 */
function reconcileUploads(tasks: appstate.TaskView[]) {
  if (!ui.uploads.length) return
  const kept: UploadPlaceholder[] = []
  let changed = false
  for (const p of ui.uploads) {
    // 浏览器 XHR 尚未把文件送达服务端前，保留占位并展示实时 HTTP 传输进度
    if (p.stage === 'uploading') {
      if (Date.now() - p.at > UPLOAD_PLACEHOLDER_TTL) {
        changed = true
        continue
      }
      kept.push(p)
      continue
    }
    const t =
      p.taskId > 0
        ? tasks.find((x) => x.id === p.taskId)
        : tasks.find((x) => x.direction === 'upload' && x.remoteDir === p.dir && x.name === p.name)
    if (t) {
      if (p.taskId !== t.id || p.progress !== t.progress || p.state !== t.state) {
        p.taskId = t.id
        p.progress = t.progress
        p.state = t.state
      }
      if (TERMINAL_STATES.has(t.state)) {
        changed = true // 任务已终结 → 撤下占位（真实条目由刷新补上）
        continue
      }
      kept.push(p)
      continue
    }
    // 未匹配到任务：可能还在本地暂存（正常），也可能任务已被清空 → 超时才撤
    if (Date.now() - p.at > UPLOAD_PLACEHOLDER_TTL) {
      changed = true
      continue
    }
    kept.push(p)
  }
  if (changed) ui.uploads = kept
}

let upTimer: ReturnType<typeof setTimeout> | null = null
let upWanted: string[] = []

/** 合并 300ms 内的多次完成：批量上传不能每完成一个文件就发一次列表请求。 */
function scheduleRefreshAfterUpload(names: string[]) {
  upWanted.push(...names)
  if (upTimer) clearTimeout(upTimer)
  upTimer = setTimeout(() => {
    upTimer = null
    const want = upWanted
    upWanted = []
    void refreshAfterUpload(want)
  }, 300)
}

/** 立即刷新当前目录；若期望的条目没出现（网盘侧列表索引有短暂滞后），
 *  按 0.8s / 2s 各再试一次 —— 有界重试，不做无限轮询；若期间用户切换目录则立即停止。 */
async function refreshAfterUpload(want: string[]) {
  const startRemote = ui.remote
  for (const delay of [0, 800, 2000]) {
    if (delay) await sleep(delay)
    if (ui.page !== 'files' || !ui.snap?.connected || ui.remote !== startRemote) return
    const got = await listDir(startRemote, {silent: true})
    if (!got || !want.length) return
    const names = new Set(got.map((e) => e.display))
    if (want.every((n) => names.has(n))) return
  }
}

function sleep(ms: number) {
  return new Promise<void>((r) => setTimeout(r, ms))
}

/* ------------------------------------------------ 删除终结即刷新 */

let delTimer: ReturnType<typeof setTimeout> | null = null
let delWanted: string[] = []

/** 合并 300ms 内的多次删除终结：批量删 5 项不该发 5 次列表请求。 */
function scheduleRefreshAfterDelete(names: string[]) {
  delWanted.push(...names)
  if (delTimer) clearTimeout(delTimer)
  delTimer = setTimeout(() => {
    delTimer = null
    const want = delWanted
    delWanted = []
    void refreshAfterDelete(want)
  }, 300)
}

/**
 * 删除终结后刷新当前目录，判定口径与上传相反 —— 上传等的是「条目**出现**」，
 * 删除等的是「条目**消失**」（有界重试 0 / 800ms / 2s，不做无限轮询）。
 *
 * 失败与取消也会走到这里，且此时被删条目**应该**还在 ⇒ 会老老实实刷满三次。
 * 这是有意接受的代价：三次轻量列表请求换「只用一个判定分支」，比按状态分叉
 * 更不容易出错；而用户拿到的结果正是他要的 —— 文件还在，传输页有一条红字
 * 说明为什么没删掉。
 */
async function refreshAfterDelete(want: string[]) {
  const startRemote = ui.remote
  for (const delay of [0, 800, 2000]) {
    if (delay) await sleep(delay)
    if (ui.page !== 'files' || !ui.snap?.connected || ui.remote !== startRemote) return
    const got = await listDir(startRemote, {silent: true})
    if (!got) return
    const names = new Set(got.map((e) => e.display))
    if (!want.some((n) => names.has(n))) return // 已全部消失
  }
}


// op 阶段文案：仅置忙碌（后端不发射终态；复位走调用方 finally endOp + onFrame 兜底）
function onOpProgress(msg: unknown) {
  ui.opText = String(msg ?? '')
  ui.opBusy = true
}

function onLocked() {
  // 锁库后后端已 RevokeAll，前端清空明文视频封面缓存、上传占位、清单弹窗与浏览状态
  abortAllBrowserUploads()
  clearCoverCache()
  ui.uploads = []
  lastDirSeq = -1
  resetBrowse()
  closeUploadPlan()
  ui.page = 'vaults'
  replaceNavHistory('vaults', '', [])
  showInfo('密库已锁定')
}

/* ------------------------------------------------------------ 事件订阅（SSE） */

let eventSource: EventSource | null = null
let lastAuthProbeAt = 0
let sseReconnectTimer: ReturnType<typeof setTimeout> | null = null
let sseBackoffMs = 1000
let sseConnectedOnce = false

const SSE_BACKOFF_STEPS = [1000, 2000, 5000, 15000]

/** 探测本机/远端身份（M1-9：启动抖动失败时会在 SSE onopen 或唤醒时自动补探）。 */
async function probeSession() {
  try {
    const sess = await App.Session()
    ui.isLocal = sess.isLocal === true
    ui.sessionResolved = true
  } catch {
    /* 401 已由 api.ts 触发 cp:unauthorized；短暂断网保持现状等待重试 */
  }
}

/** 前台唤醒/切网/重连后主动拉取最新快照与目录状态，避免停留在息屏前的旧界面。 */
async function reconcileAfterWake() {
  if (!started || reloadingForAuth) return
  if (!ui.sessionResolved) void probeSession()
  try {
    const snap = await Vault.State()
    const wasConnected = !!ui.snap?.connected
    ui.snap = snap
    if (wasConnected && !snap.connected) {
      onLocked()
      return
    }
    if (snap.connected && ui.page === 'files') {
      refreshSilent()
    }
  } catch {
    /* 网络仍未恢复时静默，等待下次 SSE 重连 */
  }
}

function scheduleSSEReconnect() {
  if (!started || reloadingForAuth || sseReconnectTimer) return
  const wait = sseBackoffMs
  const nextIdx = SSE_BACKOFF_STEPS.findIndex((ms) => ms > sseBackoffMs)
  sseBackoffMs = nextIdx >= 0 ? SSE_BACKOFF_STEPS[nextIdx] : SSE_BACKOFF_STEPS[SSE_BACKOFF_STEPS.length - 1]
  sseReconnectTimer = setTimeout(() => {
    sseReconnectTimer = null
    connectSSE()
  }, wait)
}

/** 建立/重建 SSE 长连接（本机与远端统一具备 CLOSED 退避重建与切回自愈）。 */
function connectSSE() {
  if (!started || reloadingForAuth) return
  if (sseReconnectTimer) {
    clearTimeout(sseReconnectTimer)
    sseReconnectTimer = null
  }
  eventSource?.close()
  const es = new EventSource('/api/events')
  eventSource = es

  es.onopen = () => {
    if (eventSource !== es || !started) return
    sseBackoffMs = SSE_BACKOFF_STEPS[0]
    ui.sseOnline = true
    ui.sseReconnecting = false
    if (!ui.sessionResolved) void probeSession()
    if (sseConnectedOnce) {
      void reconcileAfterWake()
    }
    sseConnectedOnce = true
  }

  // 断线/服务端踢断时标记重连态；若进入 CLOSED（readyState=2，如 Safari 后台回收或
  // 服务端重启后连接彻底关闭）则按指数退避重建 EventSource，同时节流探测 Session 判 401。
  es.onerror = () => {
    if (eventSource !== es || !started || reloadingForAuth) return
    ui.sseOnline = false
    ui.sseReconnecting = true
    if (!ui.isLocal || !ui.sessionResolved) {
      const now = Date.now()
      if (now - lastAuthProbeAt >= 3000) {
        lastAuthProbeAt = now
        void probeSession()
      }
    }
    if (es.readyState === EventSource.CLOSED) {
      es.close()
      eventSource = null
      scheduleSSEReconnect()
    }
  }

  // 所有 SSE 载荷先做空值与 JSON 守卫：服务端异常帧（如空 data）不得触发崩溃
  es.addEventListener(evt.EvtFrame, (ev) => {
    const raw = ev.data as string
    if (!raw) return
    try {
      onFrame(JSON.parse(raw))
    } catch {
      /* 坏帧丢弃 */
    }
  })
  es.addEventListener(evt.EvtOpProgress, (ev) => {
    const raw = ev.data as string
    if (!raw) return
    try {
      onOpProgress(JSON.parse(raw))
    } catch {
      /* 坏帧丢弃 */
    }
  })
  es.addEventListener(evt.EvtLocked, () => onLocked())
}

function onVisibilityWake() {
  if (typeof document !== 'undefined' && document.hidden) return
  if (!started || reloadingForAuth) return
  if (!eventSource || eventSource.readyState !== EventSource.OPEN) {
    sseBackoffMs = SSE_BACKOFF_STEPS[0]
    connectSSE()
  }
  void reconcileAfterWake()
}

function onPageShow(ev: PageTransitionEvent) {
  if (ev.persisted) onVisibilityWake()
}

const VALID_PAGES = new Set<PageId>(['files', 'transfers', 'vaults', 'network', 'settings'])

/** 订阅后端事件（SSE）并挂载移动端历史返回栈与唤醒自愈。幂等：重复 start 不重复注册。 */
export function start() {
  if (started) return
  started = true
  sseConnectedOnce = false
  sseBackoffMs = SSE_BACKOFF_STEPS[0]
  ui.sseOnline = true
  ui.sseReconnecting = false

  startHistory({
    getPage: () => ui.page,
    getRemote: () => ui.remote,
    getCrumbs: () => ui.crumbs,
    isMobilePreviewOpen: () => isMobileViewport() && ui.page === 'files' && ui.sel !== null,
    closeMobilePreview: () => {
      clearSel(false)
    },
    hasModal: () => hasOpenModal(),
    closeTopModal: () => closeTopModal(),
    applyNavState: (st) => {
      const targetPage = VALID_PAGES.has(st.page as PageId) ? (st.page as PageId) : 'vaults'
      ui.page = targetPage
      if (targetPage === 'files' && ui.snap?.connected) {
        ui.crumbs = st.crumbs ?? []
        if (st.remote !== ui.remote || ui.entries === null) {
          void listDir(st.remote ?? '')
        } else {
          clearSel(false)
        }
      }
    },
  })

  connectSSE()
  window.addEventListener('cp:unauthorized', onUnauthorized)
  document.addEventListener('visibilitychange', onVisibilityWake)
  window.addEventListener('pageshow', onPageShow)
  window.addEventListener('online', onVisibilityWake)
  if (!pollTimer) pollTimer = setInterval(pollTick, POLL_MS)
  void boot()
}

let reloadingForAuth = false
function onUnauthorized() {
  if (reloadingForAuth) return
  reloadingForAuth = true
  stop()
  window.location.reload()
}

/** 注销事件（应用退出前；幂等）。 */
export function stop() {
  if (!started) return
  started = false
  window.removeEventListener('cp:unauthorized', onUnauthorized)
  document.removeEventListener('visibilitychange', onVisibilityWake)
  window.removeEventListener('pageshow', onPageShow)
  window.removeEventListener('online', onVisibilityWake)
  stopHistory()
  abortAllBrowserUploads()
  if (sseReconnectTimer) {
    clearTimeout(sseReconnectTimer)
    sseReconnectTimer = null
  }
  eventSource?.close()
  eventSource = null
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
  if (dirSeqRefreshTimer) {
    clearTimeout(dirSeqRefreshTimer)
    dirSeqRefreshTimer = null
  }
  if (upTimer) {
    clearTimeout(upTimer)
    upTimer = null
  }
  upWanted = []
  if (delTimer) {
    clearTimeout(delTimer)
    delTimer = null
  }
  delWanted = []
}

/** 远端退出登录（清除 HttpOnly Cookie 并刷新回到令牌输入页）。 */
export async function logoutRemote() {
  try {
    await App.Logout()
  } catch {
    /* 忽略网络错误，直接刷新 */
  }
  stop()
  window.location.reload()
}

/** 启动引导：探测本机/远端身份 + 同步快照 + 应用设置。 */
async function boot() {
  await probeSession()
  try {
    ui.snap = await Vault.State()
    if (typeof ui.snap.dirSeq === 'number') lastDirSeq = ui.snap.dirSeq
    const hist = readCurrentHistoryState()
    // 连接态恢复浏览态（若历史栈已有合法页签则尽量保留，否则直进文件页）
    if (ui.snap.connected) {
      const targetPage =
        hist && VALID_PAGES.has(hist.page as PageId) ? (hist.page as PageId) : 'files'
      ui.page = targetPage
      if (targetPage === 'files') {
        const targetRemote = hist?.remote ?? ''
        ui.crumbs = hist?.crumbs ?? []
        void listDir(targetRemote)
        replaceNavHistory('files', targetRemote, ui.crumbs)
      } else {
        replaceNavHistory(targetPage, '', [])
      }
    } else {
      replaceNavHistory(ui.page, '', [])
    }
  } catch {
    /* 未连接时 State 返回空快照，无需处理 */
  }
  try {
    ui.settings = await Settings.Get()
    const themeIdx = Number(ui.settings.themeIndex ?? 0)
    applyThemeIndex(themeIdx)
    const fs = Number(ui.settings.fontSize ?? 14)
    if (fs >= 12 && fs <= 18) applyFontSize(fs)
  } catch (e) {
    showError('读取设置失败：' + unwrap(e).message)
  }
}

/** 设置字号：写 html 根 font-size（rem 体系整体缩放）。 */
export function applyFontSize(px: number) {
  document.documentElement.style.setProperty('--font-size', px + 'px')
}

/* ------------------------------------------------------------ 浏览与选中 */

/**
 * 列目录：seq 代际防旧结果覆盖新目录。
 * silent=true 时不置 loading、不清 sel，用于传输收敛与空闲轮询的静默刷新；
 * 静默模式仍保留 seq 代际防护，仅在条目集合确实变化时写回 ui.entries，避免闪烁。
 * 返回本次读到的条目（代际已过期/失败返回 null），供「上传完成即刷新」核对。
 */
export async function listDir(
  remote: string,
  opts: {silent?: boolean} = {},
): Promise<appstate.FileEntry[] | null> {
  // 前台列目录加载中时，静默刷新直接让位不抢 ui.seq：
  // 否则前台请求因 seq 过期无法复位 ui.loading，静默请求又不改 loading，导致永久卡死并阻断 5s 轮询
  if (opts.silent && ui.loading) return null
  ui.seq++
  const seq = ui.seq
  ui.remote = remote
  if (!opts.silent) {
    ui.loading = true
    ui.loadError = ''
    clearSel(true)
  }
  try {
    const raw = await Files.List(remote, !!opts.silent)
    const entries = sortEntriesNatural(raw ?? [])
    if (seq !== ui.seq) return null // 期间已切换目录
    if (opts.silent) {
      // 仅在条目集合变化时写回，保留当前 sel 避免闪烁
      if (!entriesEqual(ui.entries, entries)) {
        ui.entries = entries
        if (ui.sel && !entries.some((e) => e.remote === ui.sel!.remote)) {
          clearSel(true)
        } else {
          // 多选集合也按条目存活过滤（被删除/移动的 remote 移出）
          ui.multi = ui.multi.filter((m) => entries.some((e) => e.remote === m.remote))
        }
      }
    } else {
      ui.entries = entries
    }
    return entries
  } catch (e) {
    const err = unwrap(e)
    if (seq !== ui.seq) return null
    if (opts.silent) return null // 静默失败不打扰用户
    ui.entries = []
    ui.loadError = err.message
    if (err.code !== ApiCode.Locked) showError('读取目录失败：' + err.message)
    return null
  } finally {
    // 兜底复位：只要本请求仍是当前代际，无论静默或前台均复位 loading 防永久锁死
    if (seq === ui.seq) ui.loading = false
  }
}

/** 静默刷新当前目录（不闪烁、不清选择）。失败静默。 */
export function refreshSilent() {
  if (ui.page !== 'files' || !ui.snap?.connected) return
  void listDir(ui.remote, {silent: true})
}

/** 浅比较：条目集合变化（数量/remote 集合/大小）时返回 false。
 *  size 必须参与比较：同名文件内容变化后 remote 不变，只比 remote 会让
 *  列表里的尺寸长期停留在旧值（静默刷新的意义就是追上这种变化）。 */
function entriesEqual(
  a: appstate.FileEntry[] | null,
  b: appstate.FileEntry[],
): boolean {
  if (a === null) return false
  if (a.length !== b.length) return false
  const map = new Map(a.map((e) => [e.remote, e.size]))
  for (const e of b) {
    const size = map.get(e.remote)
    if (size === undefined || size !== e.size) return false
  }
  return true
}

/** 刷新当前目录（F5 / 传输结束后）；root=true 重置到密库根。 */
export function reloadDir() {
  if (ui.page !== 'files') return
  lastManualReloadAt = Date.now()
  void listDir(ui.remote)
}

// 手机端全屏预览面板压入的历史哨兵 ID；任意路径清空 ui.sel 时同步弹出防悬空
let previewHistoryId = 0

function clearSel(popHistory = true) {
  ui.sel = null
  ui.multi = []
  if (previewHistoryId > 0) {
    const id = previewHistoryId
    previewHistoryId = 0
    if (popHistory) popOverlayHistory('preview', id)
  }
}

function resetBrowse() {
  ui.remote = ''
  ui.entries = null
  clearSel(false)
  ui.crumbs = []
  ui.seq++
  ui.treeVersion++
}

/** 切换到另一个已连接密库后重置浏览态与封面缓存，并立即拉取新库根目录（VaultsView 切库复用）。 */
export function afterVaultSwitch() {
  clearCoverCache()
  resetBrowse()
  ui.page = 'files'
  replaceNavHistory('files', '', [])
  void listDir('')
}

/** 单选（普通单击 / 右键目标）：sel 与 multi 同步为该项，长度=1 即非批量态。
 *  手机端单栏下进入/退出全屏预览面板时同步维护历史哨兵，使返回手势可平滑收回列表。 */
export function selectEntry(e: appstate.FileEntry | null) {
  const willOpen = isMobileViewport() && ui.page === 'files' && e !== null
  ui.sel = e
  ui.multi = e ? [e] : []
  if (willOpen && previewHistoryId === 0) {
    previewHistoryId = pushOverlayHistory('preview')
  } else if (!willOpen && previewHistoryId > 0) {
    const id = previewHistoryId
    previewHistoryId = 0
    popOverlayHistory('preview', id)
  }
}

/** 切换多选（Ctrl/Shift+单击）：在集合中加入/移除，sel 恒指向集合最后项。 */
export function toggleMulti(e: appstate.FileEntry) {
  const i = ui.multi.findIndex((x) => x.remote === e.remote)
  if (i >= 0) {
    ui.multi.splice(i, 1) // 取消勾选
  } else {
    ui.multi.push(e)
  }
  ui.sel = ui.multi.length ? ui.multi[ui.multi.length - 1] : null
}

/** 范围多选：把 entries 中 [anchorRemote, e.remote] 区间全部加入集合。 */
export function rangeMulti(e: appstate.FileEntry, anchorRemote: string | null, entries: appstate.FileEntry[]) {
  const a = anchorRemote ? entries.findIndex((x) => x.remote === anchorRemote) : -1
  const b = entries.findIndex((x) => x.remote === e.remote)
  if (b < 0) return // 目标不在当前列表（理论不可达；旧代码此时会用 entries[-1] 崩掉）
  // 区间就是 [min(a,b), max(a,b)]：锚点缺失时退化为单选 b；
  // 旧实现里 a===b（Shift 点锚点自身）会把 hi 顶到 b+1，白多选一项
  const lo = a >= 0 ? Math.min(a, b) : b
  const hi = a >= 0 ? Math.max(a, b) : b
  const set = new Map(ui.multi.map((x) => [x.remote, x]))
  for (let i = lo; i <= hi; i++) {
    set.set(entries[i].remote, entries[i])
  }
  ui.multi = [...set.values()]
  ui.sel = ui.multi.length ? ui.multi[ui.multi.length - 1] : null
}

/** 多选集合的 remote 索引（O(1) 命中）：列表行/网格卡每次渲染都查选中态，
 *  直接 ui.multi.some 的话每次重渲染都是 O(条目数×选中数)。 */
export const multiRemotes = computed(() => new Set(ui.multi.map((x) => x.remote)))

/** 清空选择（切换目录/全不选时），若手机全屏预览哨兵在栈顶则同步弹出。 */
export function clearMulti() {
  clearSel(true)
}

/** 进入目录（双击网格/列表中的目录行）。 */
export function enterDir(e: appstate.FileEntry) {
  if (!ui.snap?.connected || !e.isDir) return
  if (ui.remote === e.remote) return // 同目录幂等（防双击重复压栈）
  ui.crumbs.push({label: e.display, remote: e.remote})
  pushNavHistory('files', e.remote, ui.crumbs)
  void listDir(e.remote)
}

/** 面包屑跳转到第 i 级目录并截断其后链（i = 0 表示根）。 */
export function crumbTo(i: number) {
  ui.crumbs = ui.crumbs.slice(0, i + 1)
  const last = ui.crumbs[ui.crumbs.length - 1]
  const nextRemote = last ? last.remote : ''
  pushNavHistory('files', nextRemote, ui.crumbs)
  void listDir(nextRemote)
}

/** 浏览器改模式（list/grid）保持选择语义。 */
export function setViewMode(m: ViewMode) {
  ui.viewMode = m
}

/** 页面导航（锁库事件会强制回密库页）。 */
export function navigate(p: PageId) {
  const prev = ui.page
  ui.page = p
  if (prev !== p) {
    pushNavHistory(p, p === 'files' ? ui.remote : '', p === 'files' ? ui.crumbs : [])
  }
  if (p === 'files' && ui.snap?.connected && ui.entries === null) void listDir(ui.remote)
}

/* ---------------------------------------------------------- 文件动作封装 */

/** 在途浏览器 XHR 上传取消表（key → AbortController），供锁库/单条目取消使用。 */
const uploadAborts = new Map<string, AbortController>()
/** 进行中的上传批次级取消器（锁库时立即终止尚未轮到并发槽位的排队项）。 */
const uploadBatchAborts = new Set<AbortController>()
/** 已被用户取消但尚未轮到并发槽位的占位 key，worker 取到后直接跳过上传。 */
const cancelledUploadKeys = new Set<string>()

function abortAllBrowserUploads() {
  for (const ctrl of uploadBatchAborts) ctrl.abort()
  uploadBatchAborts.clear()
  for (const ctrl of uploadAborts.values()) ctrl.abort()
  uploadAborts.clear()
  cancelledUploadKeys.clear()
}

/** 取消一条乐观上传占位：排队中则打取消标记；XHR 发送中则中止 HTTP 流；已入队则调 /api/transfer/cancel。 */
export async function cancelUploadPlaceholder(key: string) {
  cancelledUploadKeys.add(key)
  const ctrl = uploadAborts.get(key)
  if (ctrl) {
    ctrl.abort()
    uploadAborts.delete(key)
  }
  const p = ui.uploads.find((u) => u.key === key)
  if (p && p.taskId > 0) {
    try {
      await Transfer.Cancel(p.taskId)
    } catch {
      /* 任务可能已终结，静默 */
    }
  }
  ui.uploads = ui.uploads.filter((u) => u.key !== key)
}

/** 平铺上传同名自动编号（镜像服务端去重规则，保证手机相册同名照片如 image.jpg 互不覆盖）。 */
function dedupFlatUploadItems(items: UploadItem[]): UploadItem[] {
  const seen = new Set<string>()
  return items.map((it) => {
    if (it.rel.includes('/')) return it
    const low = it.rel.toLowerCase()
    if (!seen.has(low)) {
      seen.add(low)
      return it
    }
    const dot = it.rel.lastIndexOf('.')
    const stem = dot > 0 ? it.rel.slice(0, dot) : it.rel
    const ext = dot > 0 ? it.rel.slice(dot) : ''
    for (let i = 1; ; i++) {
      const cand = `${stem} (${i})${ext}`
      if (!seen.has(cand.toLowerCase())) {
        seen.add(cand.toLowerCase())
        return {file: it.file, rel: cand}
      }
    }
  })
}

/** 选择并上传（工具栏/拖放/右键共用；remoteDir 缺省为当前浏览目录）。
 *  M2-5 / M3-3 升级：
 *   · 浏览器上传按单文件并发（并发度 2）走 XHR，实时回报 HTTP 上传进度；
 *   · 同名平铺文件自动编号防覆盖；单文件失败仅移除自身占位，不连累整批；
 *   · 服务端返回精确 taskIds 后直接绑定 placeholder.taskId，杜绝同名错配。 */
export async function uploadFiles(items: UploadItem[], remoteDir: string = ui.remote) {
  if (!items.length) {
    showInfo('没有可上传的文件')
    return
  }
  const deduped = dedupFlatUploadItems(items)
  const stamp = Date.now()
  const phByIndex = new Map<number, UploadPlaceholder>()
  const batch: UploadPlaceholder[] = []
  deduped.forEach((it, i) => {
    if (it.rel.includes('/')) return
    const ph: UploadPlaceholder = {
      key: `${stamp}-${i}-${it.rel}`,
      name: it.rel,
      size: it.file.size,
      dir: remoteDir,
      at: stamp,
      taskId: 0,
      progress: 0,
      state: 'uploading',
      stage: 'uploading',
    }
    phByIndex.set(i, ph)
    batch.push(ph)
  })
  if (batch.length) ui.uploads.push(...batch)

  const hasSubdir = deduped.some((it) => it.rel.includes('/'))
  const CONCURRENCY = 2
  const batchAbort = new AbortController()
  uploadBatchAborts.add(batchAbort)
  let cursor = 0
  let okCount = 0
  let failCount = 0
  let lastErrMsg = ''

  async function worker() {
    for (;;) {
      if (batchAbort.signal.aborted) return
      const idx = cursor++
      if (idx >= deduped.length) return
      const it = deduped[idx]
      const ph = phByIndex.get(idx)
      if (ph && cancelledUploadKeys.has(ph.key)) {
        cancelledUploadKeys.delete(ph.key)
        continue
      }
      const ctrl = new AbortController()
      const onBatchAbort = () => ctrl.abort()
      batchAbort.signal.addEventListener('abort', onBatchAbort, {once: true})
      if (ph) uploadAborts.set(ph.key, ctrl)
      try {
        const res = await Transfer.UploadFileXHR(it, remoteDir, {
          signal: ctrl.signal,
          onProgress: (ratio) => {
            if (ph && ph.stage === 'uploading') {
              // HTTP 送达占前期进度（上限 0.95），入队后交给后端加密上传进度平滑接力
              ph.progress = Math.min(0.95, Math.round(ratio * 95) / 100)
            }
          },
        })
        if (ph && cancelledUploadKeys.has(ph.key)) {
          // 恰好在 HTTP 收尾瞬间点击了取消：立即向后端补发取消，不计入成功数
          cancelledUploadKeys.delete(ph.key)
          if (res?.taskIds && res.taskIds.length > 0) {
            void Transfer.Cancel(res.taskIds[0]).catch(() => {})
          }
          ui.uploads = ui.uploads.filter((u) => u.key !== ph.key)
          continue
        }
        if (ph) {
          ph.stage = 'queued'
          ph.state = 'waiting'
          if (res?.taskIds && res.taskIds.length > 0) {
            ph.taskId = res.taskIds[0]
          }
        }
        okCount++
      } catch (e) {
        if (ph) {
          ui.uploads = ui.uploads.filter((u) => u.key !== ph.key)
        }
        const err = unwrap(e)
        // ApiError.message 带 `[timeout]` 前缀，必须同时核对信号中止态与 rawMessage，避免把用户取消误报为失败
        const cancelled = ctrl.signal.aborted || batchAbort.signal.aborted || err.rawMessage === '已取消上传'
        if (!cancelled) {
          failCount++
          lastErrMsg = err.message
        }
      } finally {
        batchAbort.signal.removeEventListener('abort', onBatchAbort)
        if (ph) uploadAborts.delete(ph.key)
      }
    }
  }

  try {
    await Promise.all(Array.from({length: Math.min(CONCURRENCY, deduped.length)}, () => worker()))
  } finally {
    uploadBatchAborts.delete(batchAbort)
    for (const ph of batch) cancelledUploadKeys.delete(ph.key)
  }

  if (batchAbort.signal.aborted) return
  if (okCount > 0 && failCount === 0) {
    const scope = hasSubdir ? '（含文件夹，保留目录结构）' : ''
    showInfo(`已加入加密上传队列：${okCount} 个文件${scope}`)
  } else if (okCount > 0 && failCount > 0) {
    showWarning(`已入队 ${okCount} 个文件，${failCount} 个发送失败：${lastErrMsg}`)
  } else if (failCount > 0) {
    showError('上传失败：' + lastErrMsg)
  }
}

/** 全窗口拖放入口：锁定放下瞬间的目标目录 → 展开条目列表（通知 UI 释遮罩）→ 上传。 */
export async function onDropFiles(dt: DataTransfer, onEnumerated?: () => void) {
  // 入口立即锁定目标目录，防止枚举大目录期间用户切目录导致文件传错位置
  const targetDir = ui.remote
  let res: {items: UploadItem[]; truncated: boolean}
  try {
    res = await collectDropped(dt)
  } finally {
    // 枚举结束即释放全屏「正在读取」遮罩，不让随后的 HTTP 上传锁住整屏
    onEnumerated?.()
  }
  // 触顶截断必须显式告知：静默丢文件在用户视角是「传了但少了」的数据事故
  if (res.truncated) showWarning(`单次最多上传 ${MAX_ITEMS} 个条目，超出的部分未被加入队列`)
  await uploadFiles(res.items, targetDir)
}

/** 文件 / 文件夹选择器入口：`<input type=file>` 的结果收集后上传。
 *  目录选择器（webkitdirectory）会填 webkitRelativePath，故同样保留结构。 */
export async function uploadFromFileList(
  files: FileList | File[],
  remoteDir: string = ui.remote,
) {
  const items: UploadItem[] = collectFromFileList(files)
  await uploadFiles(items, remoteDir)
}

/* --------------------------------------------- 直读本机路径上传（按钮通路） */

/**
 * 「待上传清单」确认框的状态（App.vue 挂 UploadPlan，页面只调下面三个函数）。
 *
 * 为什么需要它：直读通路的文件清单只有后端知道（它 walk 的是本机路径），
 * 前端在扫描回来之前给不出任何预览；而误选一个占空间的目录代价很大
 * （几十 GB 直接进队列）。所以选完先扫描、给一份清单，确认后再入队。
 */
export interface UploadPlanState {
  open: boolean
  /** 扫描在途：后端正在 walk 本地目录，大目录可能要几秒 */
  scanning: boolean
  /** 入队在途 */
  uploading: boolean
  /** 扫描失败的原因（就地展示在确认框里，不另弹 toast） */
  error: string
  remoteDir: string
  /** 面向用户展示的明文目标路径（避免文件名加密库下直接裸显密文路径） */
  destLabel: string
  /** 用户选中的本机绝对路径（目录或文件），确认时原样回传后端 */
  paths: string[]
  plan: UploadPlan | null
}

export const uploadPlan = reactive<UploadPlanState>({
  open: false,
  scanning: false,
  uploading: false,
  error: '',
  remoteDir: '',
  destLabel: '',
  paths: [],
  plan: null,
})

/** 将远端目标目录解析为可读明文路径，避免在文件名加密库下暴露密文目录名。 */
function formatUploadDestLabel(remoteDir: string): string {
  if (!remoteDir) return ''
  const crumbPath = ui.crumbs.map((c) => c.label).filter(Boolean).join('/')
  if (remoteDir === ui.remote && crumbPath) return crumbPath
  const matched = ui.entries?.find((e) => e.remote === remoteDir)
  if (matched) return crumbPath ? `${crumbPath}/${matched.display}` : matched.display
  return ui.snap?.filenameEnc ? '当前选定目录' : remoteDir
}

// 扫描本机路径请求代际：关闭或重新发起扫描时递增，防止旧扫描晚归覆写当前弹窗状态
let uploadScanSeq = 0

/**
 * 扫描本机路径并弹出「待上传清单」。
 *
 * 这是「按钮通路」与「拖放通路」的分岔点：拖放只能拿到 File 对象（没有绝对
 * 路径），必须经浏览器读一遍；而按钮选出来的是**绝对路径**，后端可以直接打开
 * 这些文件 —— 于是整个文件夹不再先落到 C 盘的暂存目录。
 */
export async function requestUploadByPaths(
  paths: string[],
  remoteDir: string = ui.remote,
): Promise<void> {
  if (!paths.length) {
    showInfo('没有选择任何文件或文件夹')
    return
  }
  const seq = ++uploadScanSeq
  uploadPlan.open = true
  uploadPlan.scanning = true
  uploadPlan.uploading = false
  uploadPlan.error = ''
  uploadPlan.plan = null
  uploadPlan.paths = paths
  uploadPlan.remoteDir = remoteDir
  uploadPlan.destLabel = formatUploadDestLabel(remoteDir)
  try {
    const plan = await Transfer.ScanPaths(paths)
    if (seq !== uploadScanSeq) return
    uploadPlan.plan = plan
  } catch (e) {
    if (seq !== uploadScanSeq) return
    uploadPlan.error = unwrap(e).message
  } finally {
    if (seq === uploadScanSeq) uploadPlan.scanning = false
  }
}

/** 确认清单：真正入队（并照旧挂上「投递即占位」的条目）。 */
export async function confirmUploadByPaths(): Promise<void> {
  const st = uploadPlan
  const plan = st.plan
  if (!plan || st.scanning || st.uploading || !plan.totalFiles) return
  st.uploading = true
  st.error = ''

  // 快照当前待提交参数，避免请求在途状态被重置时解引用 null
  const submitPaths = [...st.paths]
  const targetDir = st.remoteDir

  // 占位规则与拖放通路完全一致：只给**直接落在目标目录**的文件占位
  // （rel 带 '/' 的会进子目录，占在当前目录是错位）。同时记录每项在 plan.items 中的原始下标，
  // 以便后端返回与 expandLocalPaths 同序的 taskIds 时，即使混含子目录也能精准绑定。
  const stamp = Date.now()
  const batch: UploadPlaceholder[] = []
  const flatIndices: number[] = []
  ;(plan.items ?? []).forEach((it, origIdx) => {
    if (it.rel.includes('/')) return
    batch.push({
      key: `${stamp}-${origIdx}-${it.rel}`,
      name: it.rel,
      size: it.size,
      dir: targetDir,
      at: stamp,
      taskId: 0,
      progress: null,
      state: '',
    })
    flatIndices.push(origIdx)
  })
  if (batch.length) ui.uploads.push(...batch)

  try {
    const res = await Transfer.UploadPaths(submitPaths, targetDir)
    // 绑定后端返回的精确 taskIds（ScanUploadPaths 与 UploadPathsWithIDs 共享 expandLocalPaths 顺序）
    if (res?.taskIds && !plan.truncated && res.taskIds.length === plan.totalFiles) {
      batch.forEach((ph, idx) => {
        const origIdx = flatIndices[idx]
        if (origIdx < res.taskIds!.length) {
          ph.taskId = res.taskIds![origIdx]
        }
      })
    }
    // 明文不由浏览器经手，后端边读边加密；净效果与拖放一致。
    const scope = plan.totalDirs ? '（含文件夹，保留目录结构）' : ''
    showInfo(`已加入加密上传队列：${plan.totalFiles} 个文件${scope}`)
    closeUploadPlan()
  } catch (e) {
    // 请求失败 → 不会产生任务，占位必须立刻撤掉（否则成幽灵条目）
    const keys = new Set(batch.map((b) => b.key))
    ui.uploads = ui.uploads.filter((u) => !keys.has(u.key))
    st.error = unwrap(e).message
  } finally {
    st.uploading = false
  }
}

/** 取消清单（入队提交在途时忽略关闭，避免打断入队状态展示）。 */
export function cancelUploadPlan(): void {
  if (uploadPlan.uploading) return
  closeUploadPlan()
}

function closeUploadPlan() {
  uploadScanSeq++
  uploadPlan.open = false
  uploadPlan.scanning = false
  uploadPlan.uploading = false
  uploadPlan.error = ''
  uploadPlan.remoteDir = ''
  uploadPlan.destLabel = ''
  uploadPlan.paths = []
  uploadPlan.plan = null
}

/** 远端浏览器原生文件/目录选择器：在手机/WireGuard 远端访问时自动接管上传按钮，
 *  绕开仅限本机的 /api/fs/* 与 /api/transfer/uploadpaths，走 /api/transfer/upload。
 *  补充 window focus 兜底清理：iOS Safari 与部分移动端浏览器取消选择时不派发 cancel 事件。 */
function pickBrowserInput(directory: boolean): Promise<FileList | null> {
  return new Promise((resolve) => {
    const input = document.createElement('input')
    input.type = 'file'
    input.multiple = true
    if (directory) {
      input.setAttribute('webkitdirectory', '')
      input.setAttribute('directory', '')
    }
    input.style.display = 'none'
    document.body.appendChild(input)
    let done = false
    let focusTimer: ReturnType<typeof setTimeout> | null = null
    const settle = (files: FileList | null) => {
      if (done) return
      done = true
      if (focusTimer) clearTimeout(focusTimer)
      window.removeEventListener('focus', onFocus)
      input.remove()
      resolve(files)
    }
    const onFocus = () => {
      // 文件选择框关闭后窗口重新获焦，给 change 事件留出 450ms 派发窗口，否则判定已取消
      if (focusTimer) clearTimeout(focusTimer)
      focusTimer = setTimeout(() => settle(input.files?.length ? input.files : null), 450)
    }
    input.addEventListener('change', () => settle(input.files))
    input.addEventListener('cancel', () => settle(null))
    window.addEventListener('focus', onFocus)
    input.click()
  })
}

/** 检测当前移动浏览器是否不支持 webkitdirectory 目录选择（iOS/iPadOS 与老旧移动 WebView）。 */
function isMobileDirPickerUnsupported(): boolean {
  if (typeof navigator === 'undefined' || typeof document === 'undefined') return false
  const ua = navigator.userAgent || ''
  const isIOS =
    /iPhone|iPad|iPod/i.test(ua) ||
    (navigator.platform === 'MacIntel' && (navigator.maxTouchPoints ?? 0) > 1)
  if (isIOS) return true
  const probe = document.createElement('input')
  return !('webkitdirectory' in probe)
}

/**
 * 「上传文件」按钮的统一入口（文件页菜单、Ctrl+U、传输页空态快捷入口共用）。
 *
 * 本机访问走「直读本机路径」（零浏览器暂存）；远端访问（WireGuard / 局域网）
 * 自动切为浏览器原生 `<input type="file" multiple>` 上传，手机与电脑均可直接点按钮。
 */
export async function pickUploadFiles(remoteDir: string = ui.remote): Promise<void> {
  if (!ui.isLocal) {
    const files = await pickBrowserInput(false)
    if (!files?.length) return
    await uploadFromFileList(files, remoteDir)
    return
  }
  const paths = await pickLocalFiles({
    title: '选择要上传的文件（可多选，可跨文件夹累计）',
    start: lastUploadDir(),
  })
  if (!paths?.length) return
  rememberUploadDir(dirOfFile(paths[0]))
  await requestUploadByPaths(paths, remoteDir)
}

/** 「上传文件夹」按钮的统一入口：本机走直读递归，远端走浏览器 webkitdirectory 上传。 */
export async function pickUploadFolder(remoteDir: string = ui.remote): Promise<void> {
  if (!ui.isLocal) {
    if (isMobileDirPickerUnsupported()) {
      showWarning('当前移动浏览器暂不支持直接选择整个文件夹，请使用「上传文件…」多选上传')
      return
    }
    const files = await pickBrowserInput(true)
    if (!files?.length) return
    await uploadFromFileList(files, remoteDir)
    return
  }
  const dir = await pickLocalDir({title: '选择要导入的文件夹', start: lastUploadDir()})
  if (!dir) return
  rememberUploadDir(dir)
  await requestUploadByPaths([dir], remoteDir)
}

/** 取当前生效的操作集合：多选 >1 用 multi，否则回退主条目。 */
function opEntries(): appstate.FileEntry[] {
  return ui.multi.length > 1 ? ui.multi : ui.sel ? [ui.sel] : []
}

/** 构造批量打包下载的友好归档名。 */
function defaultZipArchiveName(): string {
  const cur = ui.crumbs[ui.crumbs.length - 1]?.label || ui.snap?.vaultName || 'CloudPrism'
  return `${cur}-打包下载.zip`
}

/** 批量下载选中条目：
 *  · 单文件直接走 /d/ 流式解密；
 *  · 多选（≥2 文件）统一走服务端流式 Store ZIP（/d-zip/），单次用户手势仅触发一次下载，
 *    彻底避开 iOS Safari / Android Chrome 的多文件下载拦截。 */
export async function downloadSel() {
  const list = opEntries()
  if (!list.length) return
  if (list.some((e) => e.isDir)) {
    showError('暂不支持下载文件夹，请逐个选择文件')
    return
  }
  if (list.length === 1) {
    const e = list[0]
    try {
      const {url} = await Transfer.DownloadURL(e.remote, e.display)
      triggerDownload(url, e.display)
      showInfo(`已开始下载：${e.display}`)
    } catch (err) {
      showError('下载失败：' + unwrap(err).message)
    }
    return
  }
  const zipName = defaultZipArchiveName()
  try {
    showInfo(`正在准备打包下载 ${list.length} 个文件…`)
    const {url} = await Transfer.DownloadZip(
      list.map((e) => ({remote: e.remote, display: e.display})),
      zipName,
    )
    triggerDownload(url, zipName)
  } catch (err) {
    showError('打包下载失败：' + unwrap(err).message)
  }
}

/** 触发浏览器下载（动态 <a download>）。 */
function triggerDownload(url: string, filename: string) {
  const a = document.createElement('a')
  a.href = url
  a.download = filename
  document.body.appendChild(a)
  a.click()
  a.remove()
}

/** 向导/快速连接入参（字段镜像后端 appstate.OpenRequest，可选字段省略）。 */
export interface OpenVaultInput {
  kind: 'local' | 'webdav' | 'baidu'
  localDir?: string
  url?: string
  user?: string
  pass?: string
  masterPassword?: string
  recoveryCode?: string
  filenameEnc?: boolean
  vaultName?: string
  vaultPath?: string
  create?: boolean
}

/**
 * 新建/连接密库的统封装（向导与快速连接共用）：
 * 成功即重置浏览态并切入文件页；新建模式的一次性恢复码写入
 * ui.pendingRecovery，由 App 全局模态展示（页面切换不影响展示）。
 * 失败向上抛 ApiError（调用方负责提示与就地展示）。
 */
export async function openVault(input: OpenVaultInput): Promise<void> {
  const req = {
    kind: input.kind,
    localDir: input.localDir ?? '',
    url: input.url ?? '',
    user: input.user ?? '',
    pass: input.pass ?? '',
    masterPassword: input.masterPassword ?? '',
    recoveryCode: input.recoveryCode ?? '',
    filenameEnc: input.filenameEnc ?? false,
    vaultName: input.vaultName ?? '',
    vaultPath: input.vaultPath ?? '',
    create: input.create ?? false,
  }
  const res = await Vault.Open(req)
  // 新建成功的一次性恢复码：移交全局模态（向导随之卸载也不丢失）
  if (res?.code) ui.pendingRecovery = res.code
  // 切换或新建密库时主动清空明文视频封面缓存，防跨库串台
  clearCoverCache()
  // 锁旧连接时已清浏览态；重置后进入文件页并拉根目录
  resetBrowse()
  ui.page = 'files'
  replaceNavHistory('files', '', [])
  void listDir('')
}

/** 清空待展示恢复码（App 全局恢复码模态关闭时调用）。 */
export function clearRecovery() {
  ui.pendingRecovery = ''
}

/** 锁定密库（NavRail/密库页共用）。 */
export const lockVault = async () => {
  try {
    await Vault.Lock()
  } catch (e) {
    showError('锁库失败：' + unwrap(e).message)
  }
}

/** 新建文件夹（parentRemote 缺省为当前浏览目录，右键“子文件夹”时指定）。 */
export async function newFolder(display: string, parentRemote: string = ui.remote) {
  if (!display) return
  try {
    await Files.NewFolder(parentRemote, display)
    ui.treeVersion++
    showSuccess(`已创建文件夹「${display}」`)
    // 若建在当前浏览目录则刷新视图；建在其它目录时仅提示
    if (parentRemote === ui.remote) void reloadDir()
  } catch (e) {
    showError('新建文件夹失败：' + unwrap(e).message)
  }
}

/** 重命名条目（支持调用方传入弹窗打开时冻结的目标，避免静默刷新改写 ui.sel）。 */
export async function renameSel(newDisplay: string, target?: appstate.FileEntry | null) {
  const e = target ?? ui.sel
  if (!e || !newDisplay || newDisplay === e.display) return
  try {
    await Files.Rename(e.remote, newDisplay)
    if (e.isDir) ui.treeVersion++
    void reloadDir()
  } catch (err) {
    showError('重命名失败：' + unwrap(err).message)
  }
}

/** 删除条目（目录递归）。支持传入弹窗打开时冻结的目标集合，多选时批量删除全部选中项。
 *
 *  **入队执行**：删除与上传/下载共用同一条任务队列，所以删完没有、删到第几项、
 *  失败原因，全都在「传输」页看得见（用户 2026-09-27：「我删东西，不知道删除
 *  好了没有，改改」）。
 *
 *  为什么提交成功就把条目从当前列表里摘掉：接口只保证「已受理」，真正的删除
 *  在后台跑。若原地不动，用户点完「确定」看到文件还好端端在那儿，第一反应是
 *  「没生效」—— 那正是这次要消除的体验。摘除是**乐观**的：真失败时 onFrame
 *  的终态刷新会把条目带回来，同时传输页留着一条失败任务写明原因。
 */
export async function deleteSel(targets?: appstate.FileEntry[]) {
  const list = targets?.length ? targets : opEntries()
  if (!list.length) return
  try {
    const {enqueued} = await Files.Delete(list.map((e) => e.remote))
    if (list.some((e) => e.isDir)) ui.treeVersion++
    // 只摘远端路径命中的那些，不整表清空（后台刷新可能已经换了目录）
    const gone = new Set(list.map((e) => e.remote))
    if (ui.entries) ui.entries = ui.entries.filter((e) => !gone.has(e.remote))
    if (ui.sel && gone.has(ui.sel.remote)) {
      ui.sel = null
      if (previewHistoryId > 0) {
        const id = previewHistoryId
        previewHistoryId = 0
        popOverlayHistory('preview', id)
      }
    }
    ui.multi = ui.multi.filter((m) => !gone.has(m.remote))
    const n = enqueued || list.length
    showInfo(`已开始删除 ${n} 项，可在「传输」页查看进度`)
  } catch (err) {
    showError('删除失败：' + unwrap(err).message)
  }
}

/* ------------------------------------------------------- 全局路径选择器 */

/**
 * 网页版本机「目录 / 文件」选择器的全局单例状态（App.vue 挂载 FolderPicker，
 * 其余页面只调 pickLocalDir / pickLocalFiles）。
 *
 * 为什么做成全局单例：调用点分散在向导 / 设置页（同步目录 + 缓存目录）/ 密库页 /
 * 文件页（导出、上传文件、导入文件夹）多处，其中向导自身就在模态里。全局一份
 * 既省掉多份重复浮层，又天然复用 ModalShell 的模态栈（Esc 只关最上层那个）。
 *
 * 为什么不用主机原生对话框：IFileOpenDialog 以 owner=0 弹出、没有属主窗口，
 * 会跑到浏览器窗口后面 —— 用户看到的是「后台莫名跳出个框」。
 */
export interface LocalPick {
  open: boolean
  /** 'dir' = 选一个目录；'files' = 多选文件（「上传文件」按钮用） */
  mode: 'dir' | 'files'
  title: string
  /** 起始目录；空串 = 从「此电脑」开始 */
  start: string
}

export const localPick = reactive<LocalPick>({open: false, mode: 'dir', title: '', start: ''})

/** 在途请求的兑现函数；null = 当前没有请求。两条通路互斥（同时只开一个选择器）。 */
let pickDirSettle: ((dir: string | null) => void) | null = null
let pickFilesSettle: ((files: string[] | null) => void) | null = null

/**
 * 打开目录选择器并等待用户选择。
 * @param opts.title 选择器标题（说清「在选什么目录」，各处语义各不相同）
 * @param opts.start 起始目录（一般为当前已配置的值）
 * @returns 选中的绝对路径；用户取消返回 null。
 */
export function pickLocalDir(opts: {title: string; start?: string}): Promise<string | null> {
  clearPickSettle()
  localPick.mode = 'dir'
  localPick.title = opts.title
  localPick.start = opts.start ?? ''
  localPick.open = true
  return new Promise<string | null>((resolve) => {
    pickDirSettle = resolve
  })
}

/**
 * 打开文件选择器（可多选、可跨目录累计）并等待用户选择。
 *
 * 用途单一但关键：把**绝对路径**交给后端直读上传，避免整个文件夹先经浏览器
 * 缓存到 C 盘（用户 2026-09-27 的诉求）。
 *
 * @returns 选中的绝对路径数组；用户取消返回 null。
 */
export function pickLocalFiles(opts: {title: string; start?: string}): Promise<string[] | null> {
  clearPickSettle()
  localPick.mode = 'files'
  localPick.title = opts.title
  localPick.start = opts.start ?? ''
  localPick.open = true
  return new Promise<string[] | null>((resolve) => {
    pickFilesSettle = resolve
  })
}

/** 结清一次选择（由 FolderPicker 调用）：两者都不给 = 取消。 */
export function settleLocalPick(payload: {dir?: string; files?: string[]} | null) {
  localPick.open = false
  const dir = pickDirSettle
  const files = pickFilesSettle
  pickDirSettle = null
  pickFilesSettle = null
  if (dir) dir(payload?.dir ?? null)
  if (files) files(payload?.files ?? null)
}

/** 结清在途请求（前一次未结清时先兑现 null，避免 Promise 悬空）。 */
function clearPickSettle() {
  pickDirSettle?.(null)
  pickFilesSettle?.(null)
  pickDirSettle = null
  pickFilesSettle = null
}

/** 最近一次导出位置的记忆键（同一会话内连续导出多半落在同一处）。 */
const LAST_EXPORT_KEY = 'cp-export-dir'

/** 读取上次导出位置；无记录或读取失败（隐私模式）时返回空串。 */
function lastExportDir(): string {
  try {
    return localStorage.getItem(LAST_EXPORT_KEY) ?? ''
  } catch {
    return ''
  }
}

/** 最近一次「上传文件 / 导入文件夹」的选择位置（同一会话内多半连着传同一处）。 */
const LAST_UPLOAD_KEY = 'cp-upload-dir'

/** 上次上传位置；无记录或读取失败（隐私模式）时返回空串 = 从「此电脑」开始。 */
export function lastUploadDir(): string {
  try {
    return localStorage.getItem(LAST_UPLOAD_KEY) ?? ''
  } catch {
    return ''
  }
}

/** 记住上传位置（选择器要的是**目录**，调用方负责传目录）。 */
export function rememberUploadDir(dir: string): void {
  if (!dir) return
  try {
    localStorage.setItem(LAST_UPLOAD_KEY, dir)
  } catch {
    /* 隐私模式下写不了，忽略：只是少一次便利 */
  }
}

/**
 * 从文件绝对路径推出它所在的目录（文件选择器要的起始位置）。
 *
 * 取不到像样目录时返回空串（= 从「此电脑」开始），而不是把半截路径塞进去 ——
 * 后者会让下次打开选择器时先报一次「目录不存在」，看着像程序坏了。
 */
export function dirOfFile(path: string): string {
  const sep = Math.max(path.lastIndexOf('\\'), path.lastIndexOf('/'))
  if (sep <= 0) return ''
  const dir = path.slice(0, sep)
  // 盘符根 `D:` 补上分隔符；UNC 只到服务器名（`\\NAS`）则视为无效
  if (dir.length === 2 && dir[1] === ':') return dir + '\\'
  if (dir.startsWith('\\\\') && dir.indexOf('\\', 2) === -1) return ''
  return dir
}

/** 导出（解密到本地）：单条先选目录再落盘（网页版选择器）；
 *  多选复用浏览器下载（逐条 triggerDownload，与 downloadSel 同路径）。 */
export async function exportSel() {
  const list = opEntries()
  if (!list.length) return
  if (list.length === 1) {
    const e = list[0]
    if (e.isDir) {
      showError('暂不支持导出文件夹，请选择文件')
      return
    }
    // 先选目录：取消即静默返回（与「取消原生框不算错误」的既有语义一致）
    const dir = await pickLocalDir({title: '选择导出位置', start: lastExportDir()})
    if (!dir) return
    try {
      const saved = await Files.Export(e.remote, dir)
      try {
        localStorage.setItem(LAST_EXPORT_KEY, dir)
      } catch {
        /* 记不住不影响本次导出 */
      }
      showSuccess(`已导出到 ${saved || dir}`)
    } catch (err) {
      showError('导出失败：' + unwrap(err).message)
    }
    return
  }
  const files = list.filter((e) => !e.isDir)
  if (!files.length) {
    showError('暂不支持导出文件夹，请选择文件')
    return
  }
  // 多选批量导出统一走流式无压缩 ZIP 下载，避免多弹窗下载被拦截
  const zipName = defaultZipArchiveName()
  try {
    showInfo(`正在准备打包导出 ${files.length} 个文件…`)
    const {url} = await Transfer.DownloadZip(
      files.map((e) => ({remote: e.remote, display: e.display})),
      zipName,
    )
    triggerDownload(url, zipName)
  } catch (err) {
    showError('批量导出失败：' + unwrap(err).message)
  }
}

/** 复制条目明文展示名到剪贴板（右键高级项，兼容 HTTP / WireGuard 环境）。 */
export async function copyEntryName(e: appstate.FileEntry) {
  if (await copyTextCompat(e.display)) {
    showInfo('已复制文件名')
  } else {
    showError('复制失败')
  }
}

/** 复制条目明文展示路径到剪贴板（右键高级项；由面包屑明文链拼接）。 */
export async function copyEntryPath(e: appstate.FileEntry) {
  const dirs = ui.crumbs.map((c) => c.label)
  const plain = [...dirs, e.display].join('/')
  if (await copyTextCompat(plain)) {
    showInfo('已复制路径')
  } else {
    showError('复制失败')
  }
}

/** 播放/预览代理 URL 签发与吊销（Preview 域；服务端 Registry 统一维护多标签/多设备引用计数）。 */
export async function mediaUrl(e: appstate.FileEntry): Promise<string> {
  return await Preview.MediaURL(e.remote, e.display)
}

export async function thumbUrl(remote: string): Promise<string> {
  return await Preview.ThumbURL(remote)
}

export async function revoke(url: string): Promise<void> {
  if (!url) return
  // 代理 URL 为同源相对路径 /s/{token}/{display} 或 /t/{token}：
  // 必须传入 window.location.origin 作为 base，否则 new URL(url) 恒抛 TypeError。
  try {
    const seg = new URL(url, window.location.origin).pathname.split('/')
    const token = seg[2] ?? ''
    if (token) await Preview.Revoke(token)
  } catch {
    /* 吊销失败静默：注册表随锁库 RevokeAll，不阻塞预览 */
  }
}

/** 结束长操作忙碌态：每个 op 入口的 finally 必调（onFrame 兜底同语义，幂等）。 */
export function endOp() {
  ui.opBusy = false
  ui.opText = ''
}

// 供视图取用（显式导出类型更直观）
export type {appstate}

// Quit 绑定在 App 域（NavRail 退出钮用）
export const quitApp = () => void App.Quit()

