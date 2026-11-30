<!--
  FilesView.vue —— 文件浏览页（工具栏 + 面包屑 + 网格/列表 + 预览双栏）。
  对照 WindowsPy FilesPage/FileTreeView：当前目录语义由 store 驱动，
  网格卡片缩略图走 /t/ 令牌（GridCard），预览面板在 Splitter 右栏。
  交互：单击选中 → 预览面板即时更新；双击目录进入（明文链压栈）；
  右键目标条弹动作菜单；工具栏模式钮切换 list/grid（qfw 双视图语义）。
-->
<script setup lang="ts">
import {computed, onBeforeUnmount, reactive, ref, watch} from 'vue'
import type {appstate} from '../types/appstate'
import {
  ui,
  multiRemotes,
  selectEntry,
  enterDir,
  reloadDir,
  crumbTo,
  setViewMode,
  downloadSel,
  exportSel,
  newFolder,
  renameSel,
  deleteSel,
  pickUploadFiles,
  pickUploadFolder,
  navigate,
  toggleMulti,
  rangeMulti,
  clearMulti,
  copyEntryName,
  copyEntryPath,
  UPLOAD_RING_MIN,
  type UploadPlaceholder,
} from '../lib/store'
import {fmtSize} from '../lib/format'
import {kindOf, KIND_ICON} from '../lib/media'
import Button from '../components/fluent/Button.vue'
import PrimaryButton from '../components/fluent/PrimaryButton.vue'
import Icon from '../components/fluent/Icon.vue'
import RoundMenu from '../components/fluent/RoundMenu.vue'
import MessageBox from '../components/fluent/MessageBox.vue'
import ProgressBar from '../components/fluent/ProgressBar.vue'
import ProgressRing from '../components/fluent/ProgressRing.vue'
import PageHeader from '../components/layout/PageHeader.vue'
import GridCard from './GridCard.vue'
import PreviewPanel from './PreviewPanel.vue'

/* ------------------------------------------------------------- 派生 */

const connected = computed(() => !!ui.snap?.connected)
const crumbs = computed(() => ui.crumbs)
const entries = computed(() => ui.entries ?? [])

/** 大目录渲染上限：超出部分截断，底部给「显示全部」入口。数千条目一次全建
 *  DOM 会长时间卡帧，且每张网格卡挂载即发缩略图令牌请求，会把后端令牌注册表
 *  顶到 ErrTooManyTokens 连带挤掉正常缩略图。500 以内体验无损；超限一键展开。 */
const RENDER_CAP = 500
const showAll = ref(false)
// 换目录即复位（上限是针对「单个目录」的渲染保护）
watch(
  () => ui.remote,
  () => {
    showAll.value = false
  },
)
const visibleEntries = computed(() =>
  showAll.value ? entries.value : entries.value.slice(0, RENDER_CAP),
)
const hiddenEntries = computed(() => Math.max(0, entries.value.length - RENDER_CAP))
const multiSel = computed(() => ui.multi)
const hasMulti = computed(() => ui.multi.length > 1)

/** 当前目录下的上传占位（乐观条目）。列表里排在真条目之前 —— 用户刚点完上传，
 *  眼睛就在列表顶部找它；等任务终结，onFrame 撤占位 + 刷新，它就换成真条目。 */
const uploadCards = computed(() => ui.uploads.filter((p) => p.dir === ui.remote))

/** 空目录空态：有上传占位时不算空（否则刚点完上传会看到「此目录为空」闪一下） */
const showEmpty = computed(
  () =>
    !ui.loading &&
    !ui.loadError &&
    ui.entries !== null &&
    ui.entries.length === 0 &&
    !uploadCards.value.length,
)

/** 占位 → 合成条目：只为让 GridCard/列表行复用既有排版（remote 恒为空串，
 *  占位卡不取缩略图、不参与选中/多选，见 GridCard 的 upload 分支）。 */
function uploadEntry(p: UploadPlaceholder): appstate.FileEntry {
  return {name: p.name, display: p.name, isDir: false, size: p.size, remote: ''}
}

/** 圆环只给「够大、传得够久」的文件画（阈值见 store 的 UPLOAD_RING_MIN） */
function ringFor(p: UploadPlaceholder): {ratio: number | null; showRing: boolean} {
  return {ratio: p.progress, showRing: p.size >= UPLOAD_RING_MIN}
}


function isSel(e: appstate.FileEntry): boolean {
  return multiRemotes.value.has(e.remote) // O(1)：每条目渲染都查，不能 some
}

function kindOfRow(e: appstate.FileEntry): string {
  return e.isDir ? 'folder' : KIND_ICON[kindOf(e.display)]
}

/* -------------------------------------------------- 点击/多选交互 */

// shift 连选锚点：最近一次「普通单击」的主条目 remote（无则取列表首项）
const shiftAnchor = ref<string | null>(null)

/** 触摸设备判定：无 hover 且指针不精确（手机/平板）。桌面触屏笔记本主指针
 *  仍是鼠标（hover:hover），不会命中，故不影响桌面交互。
 */
const isCoarsePointer = () => window.matchMedia('(hover: none) and (pointer: coarse)').matches

function onItemClick(ev: MouseEvent, e: appstate.FileEntry) {
  // 触摸设备无双击（网格卡的 @dblclick 永不触发）、也无 Ctrl/Shift 修饰键，
  // 目录若是只选中就会拿不到进入入口 → 触摸下目录单击直接进入。
  if (e.isDir && isCoarsePointer()) {
    enterDir(e)
    return
  }
  if (ev.shiftKey) {
    rangeMulti(e, shiftAnchor.value, entries.value)
    return
  }
  if (ev.ctrlKey || ev.metaKey) {
    toggleMulti(e)
    return
  }
  selectEntry(e) // 普通单击：单选（多选集合重置）
  shiftAnchor.value = e.remote
}

/** 网格卡 ctx 事件载荷：GridCard emit 单对象 {ev, entry}，此处拆开后调 openCtx。
 *  改用方法引用（而非 inline `openCtx($event, e)`）绕开 Vue 3 编译器在组件事件上
 *  丢弃闭包变量 `e` 的 bug——否则 GridCard 右键永远拿到 entry=null 弹空白菜单。 */
function onCardCtx(p: {ev: MouseEvent; entry: appstate.FileEntry}) {
  openCtx(p.ev, p.entry)
}

/* ------------------------------------------------- 检查器（预览栏）开关与拖柄 */

// 「可收起检查器」：默认收起，选中条目时自动滑出（让未选中时的列表吃满整宽，
// 不再有一条 900px 宽、只显示空态提示的常驻预览栏）。
// 用户一旦手动收起，就记为关闭偏好，之后不再自动弹出——直到再点开关。
const INSP_KEY = 'cp-inspector'
const INSP_W_KEY = 'cp-insp-w'

function readLS(key: string): string | null {
  try {
    return localStorage.getItem(key)
  } catch {
    return null
  }
}

function writeLS(key: string, val: string) {
  try {
    localStorage.setItem(key, val)
  } catch {
    /* 隐私模式/配额满时静默忽略 */
  }
}

/** 用户偏好：检查器是否可用（false = 用户显式收起了） */
const inspectorOn = ref(readLS(INSP_KEY) !== '0')
/** 检查器宽度（px），拖动左缘调整。
 *  注意它**不是**最终宽度：CSS 的 minmax(60%, …) 会给它一个 60% 硬下限、
 *  并以「容器宽 −244px」封顶（预览是主区，见 .files-shell.insp 注释）。
 *  缺省 380 只是「没拖过」时的占位值 —— 会被下限顶到 60%。 */
const inspW = ref(Number(readLS(INSP_W_KEY)) || 380)

const viewEl = ref<HTMLElement>()
const dragging = ref(false)

/** 检查器是否真的占位：偏好开启 + 当前有选中条目 */
const showInspector = computed(() => inspectorOn.value && !!ui.sel)

function toggleInspector() {
  inspectorOn.value = !inspectorOn.value
  writeLS(INSP_KEY, inspectorOn.value ? '1' : '0')
}

// 拖柄：拖动调的是「检查器宽度」（列表恒占剩余宽度）
function splitDown(e: PointerEvent) {
  e.preventDefault()
  dragging.value = true
  window.addEventListener('pointermove', splitMove)
  window.addEventListener('pointerup', splitEnd, {once: true})
}

function splitMove(e: PointerEvent) {
  // 兜底：拖动中视图被卸载（锁库/切页）时 window 上的 pointermove 仍会被
  // 派发直到用户松手，此时 viewEl 已空 —— 非空断言会每次 mousemove 抛
  // TypeError（onBeforeUnmount 里已尽量摘除，这里是双保险）
  const el = viewEl.value
  if (!el) return
  const box = el.getBoundingClientRect()
  // 钳制跟 CSS 同一套约束（两侧都写是有原因的，见 .files-shell.insp 注释）：
  //   下限 = 容器宽 60%（预览是重点，用户 2026-09-21 明确要求）
  //   上限 = 容器宽 − 244px（列表保底 240px + 4px 拖柄）
  // CSS 里那份保证缩放窗口后下限仍成立，这份保证拖动时手柄不越界。
  const minW = Math.round(box.width * 0.6)
  const maxW = Math.max(minW, Math.round(box.width - 244))
  inspW.value = Math.min(Math.max(box.right - e.clientX, minW), maxW)
}

function splitEnd() {
  dragging.value = false
  window.removeEventListener('pointermove', splitMove)
  writeLS(INSP_W_KEY, String(inspW.value))
}

// 卸载兜底：拖动途中视图被卸载（锁库/切页）时，pointerup 可能永远不来
// （once 监听挂在 window 上，等的是「下一次松手」而非本组件生命周期），
// 不主动摘掉的话 splitMove 会一直挂在 window 上对每个 mousemove 空跑
onBeforeUnmount(() => {
  window.removeEventListener('pointermove', splitMove)
  window.removeEventListener('pointerup', splitEnd)
})

/* --------------------------------------------------- 顶栏下拉菜单（上传/更多） */

// 与右键菜单共用 RoundMenu 与 CtxItem 结构，但内容不同：
// 这两个是**页面级**动作，与「针对某个条目的动作」分开，避免语义混用。
type BarMenu = 'none' | 'upload' | 'more'

const barMenu = ref<BarMenu>('none')
const barAnchor = ref<HTMLElement | null>(null)

const barItems = computed<CtxItem[]>(() => {
  if (barMenu.value === 'upload') {
    return [
      {id: 'uploadFiles', label: '上传文件…', icon: 'send'},
      {id: 'uploadFolder', label: '上传文件夹…', icon: 'folder-up'},
    ]
  }
  if (barMenu.value === 'more') {
    const fileCount = multiSel.value.filter((x) => !x.isDir).length
    const items: CtxItem[] = [{id: 'refresh', label: '刷新', icon: 'update'}]
    if (ui.isLocal) {
      items.push({divider: true})
      items.push({
        id: 'export',
        label: `导出 (${fileCount})`,
        icon: 'share',
        disabled: fileCount === 0,
      })
    }
    items.push({divider: true})
    items.push({id: 'clearMulti', label: '取消选择', icon: 'cancel', disabled: !multiSel.value.length})
    return items
  }
  return []
})

/** 打开顶栏菜单：用触发按钮自身作锚点（再次点击同一按钮时收起，与 RoundMenu 锚点放行配合）。 */
function openBar(which: Exclude<BarMenu, 'none'>, ev: MouseEvent) {
  if (barMenu.value === which) {
    barMenu.value = 'none'
    return
  }
  barAnchor.value = (ev.currentTarget ?? ev.target) as HTMLElement | null
  // RoundMenu 已盯 open+anchor 变化自动重定位，无需 false→true 连写
  barMenu.value = which
}

function onBarIndex(i: number) {
  const item = barItems.value[i]
  if (!item?.id || item.disabled) return
  const id = item.id
  barMenu.value = 'none'
  // 顶栏操作始终作用于当前目录，显式清空陈旧右键目标 ctxEntry，防止上传到上一次右键的目录/文件
  ctxEntry.value = null
  if (id === 'uploadFiles') {
    void pickUploadFiles(ui.remote)
    return
  }
  if (id === 'uploadFolder') {
    void pickUploadFolder(ui.remote)
    return
  }
  void onCtx(id)
}

/* --------------------------------------------------------- 右键/更多菜单 */

// 菜单 items 是**唯一事实源**：右键、列表行 ⋯、网格卡 ⋯ 三条入口
// 全部经由 openCtx → ctxItems 取同一份内容，保证任意入口弹出的菜单一致。
//
// 分发按 **id** 而非数组下标：早期实现用下标分发，加一项就得同步改两处
// 数字（分隔线还占下标），极易错位。现在 id 是唯一契约，插项不影响既有动作。
// 目标类型优先级：multi=多选批量（目标 ∈ 当前多选集且 >1 项）→
//   blank=无目标（空白区）→ dir=目录 → file=文件

/** 菜单动作全集。新增动作只需在此加一项 + 在 onCtx 加一个 case。 */
type CtxAction =
  | 'open'
  | 'preview'
  | 'newFolder'
  | 'newSubFolder'
  | 'uploadFiles'
  | 'uploadFolder'
  | 'download'
  | 'export'
  | 'copyName'
  | 'copyPath'
  | 'rename'
  | 'delete'
  | 'refresh'
  | 'clearMulti'

interface CtxItem {
  /** 动作标识；纯分隔线无 id */
  id?: CtxAction
  label?: string
  icon?: string
  divider?: boolean
  danger?: boolean
  disabled?: boolean
}

const ctxOpen = ref(false)
const ctxAnchor = ref<HTMLElement | null>(null)
const ctxPos = ref<{x: number; y: number} | null>(null)
const ctxEntry = ref<appstate.FileEntry | null>(null)

// 切换目录时关闭并清空右键上下文目标，防止陈旧条目跨目录残留
watch(
  () => ui.remote,
  () => {
    ctxOpen.value = false
    ctxEntry.value = null
  },
)

// 右键目标是当前多选集合成员且多选>1 → 批量菜单
const ctxMulti = computed(
  () =>
    !!ctxEntry.value &&
    hasMulti.value &&
    ui.multi.some((x) => x.remote === ctxEntry.value!.remote),
)

/** 构建目标上下文菜单项（分隔线不参与分发，动作靠 id 匹配）。 */
function buildCtxItems(): CtxItem[] {
  const e = ctxEntry.value
  if (ctxMulti.value && e) {
    // 多选批量菜单：精简版（动词领先 + 数量括号）；含文件夹时禁用下载，无文件时禁用导出
    const n = ui.multi.length
    const hasDir = ui.multi.some((x) => x.isDir)
    const fileCount = ui.multi.filter((x) => !x.isDir).length
    const items: CtxItem[] = [{id: 'download', label: `下载 (${n})`, icon: 'download', disabled: hasDir}]
    if (ui.isLocal) items.push({id: 'export', label: `导出 (${fileCount})`, icon: 'share', disabled: fileCount === 0})
    items.push(
      {divider: true},
      {id: 'delete', label: `删除 (${n})`, icon: 'delete', danger: true},
      {id: 'clearMulti', label: '取消选择', icon: 'cancel'},
    )
    return items
  }
  if (!e)
    return [
      {id: 'newFolder', label: '新建文件夹', icon: 'folder_add'},
      {id: 'uploadFiles', label: '上传文件…', icon: 'send'},
      {id: 'uploadFolder', label: '上传文件夹…', icon: 'folder-up'},
      {divider: true},
      {id: 'refresh', label: '刷新', icon: 'update'},
    ]
  if (e.isDir)
    return [
      {id: 'open', label: '打开', icon: 'folder'},
      {id: 'newSubFolder', label: '新建子文件夹', icon: 'folder_add'},
      {id: 'uploadFiles', label: '上传文件', icon: 'send'},
      {id: 'uploadFolder', label: '上传文件夹', icon: 'folder-up'},
      {divider: true},
      {id: 'copyPath', label: '复制路径', icon: 'copy'},
      {divider: true},
      {id: 'rename', label: '重命名', icon: 'edit'},
      {id: 'delete', label: '删除', icon: 'delete', danger: true},
    ]
  const fileItems: CtxItem[] = [
    {id: 'preview', label: '打开预览', icon: 'photo'},
    {id: 'download', label: '下载', icon: 'download'},
  ]
  if (ui.isLocal) fileItems.push({id: 'export', label: '导出', icon: 'share'})
  fileItems.push(
    {divider: true},
    {id: 'copyName', label: '复制名称', icon: 'copy'},
    {id: 'copyPath', label: '复制路径', icon: 'copy'},
    {divider: true},
    {id: 'rename', label: '重命名', icon: 'edit'},
    {id: 'delete', label: '删除', icon: 'delete', danger: true},
  )
  return fileItems
}

// 响应式取用单一事实源；任何入口改动 ctxEntry 都会经此重算菜单内容
const ctxItems = computed<CtxItem[]>(() => buildCtxItems())

/** RoundMenu 以数组下标回调（其 items 契约不含 id，且被 ComboBoxCard 共用），
 *  这里做一次下标→动作 id 的适配；分隔线不会被点中，故取不到 id 时静默忽略。 */
function onCtxIndex(i: number) {
  const item = ctxItems.value[i]
  if (!item?.id || item.disabled) return
  void onCtx(item.id)
}

function openCtx(ev: MouseEvent, entry?: appstate.FileEntry | null) {
  // 所有入口都显式内联传参：GridCard @ctx="openCtx($event, e)"、列表行
  // @contextmenu/@click ⋯、空白区 openCtx($event, undefined)，不依赖
  // 组件 emit 的传参语义，杜绝「目标丢失弹空白菜单」类问题。
  const ent: appstate.FileEntry | null = entry ?? null
  // 先判定：目标已是当前多选集合成员且 >1 项 → 保留多选并弹批量菜单；
  // 否则把该目标收敛为单选（selectEntry 会重置 multi 为单元素）。
  const inMulti = !!ent && ui.multi.length > 1 && ui.multi.some((x) => x.remote === ent!.remote)
  if (ent && !inMulti) selectEntry(ent)
  ctxEntry.value = ent
  // 菜单跟随光标弹出：记录鼠标坐标（RoundMenu position 优先于元素锚点）
  ctxPos.value = {x: ev.clientX, y: ev.clientY}
  const el = (ev.currentTarget ?? ev.target) as HTMLElement | null
  ctxAnchor.value = el
  // RoundMenu 盯 open+position 变化：已打开状态下在新位置右键会平滑重定位，
  // 无需 false→true 连写（同步连写不触发 watcher，是死代码）
  ctxOpen.value = true
}

// 菜单动作分发：按 id 匹配（分隔线无 id，不参与分发）
async function onCtx(action: CtxAction) {
  const e = ctxEntry.value
  switch (action) {
    case 'open':
      if (e) enterDir(e)
      return
    case 'preview':
      if (e) {
        selectEntry(e) // 已在集合/主条目，预览即打开
        // 若用户先前收起了预览检查器，显式点右键「打开预览」应同步展开
        if (!inspectorOn.value) {
          inspectorOn.value = true
          writeLS(INSP_KEY, '1')
        }
      }
      return
    case 'newFolder':
      openMsg('newFolder')
      return
    case 'newSubFolder':
      openMsg('newSubFolder')
      return
    case 'uploadFiles':
      await pickUploadFiles(e?.isDir ? e.remote : ui.remote)
      return
    case 'uploadFolder':
      await pickUploadFolder(e?.isDir ? e.remote : ui.remote)
      return
    case 'download':
      void downloadSel()
      return
    case 'export':
      void exportSel()
      return
    case 'copyName':
      if (e) copyEntryName(e)
      return
    case 'copyPath':
      if (e) copyEntryPath(e)
      return
    case 'rename':
      openMsg('rename')
      return
    case 'delete':
      openMsg('delete')
      return
    case 'refresh':
      reloadDir()
      return
    case 'clearMulti':
      clearMulti()
      return
  }
}

/* ---------------------------------------- 上传（直读本机路径，不经浏览器） */

// 两个按钮都走 store 的统一入口：选**绝对路径**交给后端直读，内容不经过
// 浏览器、不在 C 盘留暂存副本（用户 2026-09-27 的诉求）。
//
// 拖放仍是浏览器通路（浏览器只给 File 对象，拿不到绝对路径），由 App.vue 的
// 全窗口拖放调用 store 的 onDropFiles，与本视图无关。

/* ------------------------------------------------- 模态对话框队列 */

type DlgKind = 'newFolder' | 'newSubFolder' | 'rename' | 'delete'

const dlg = reactive({
  open: false,
  kind: '' as DlgKind | '',
  title: '',
  content: '',
  inputLabel: '',
  initial: '',
  danger: false,
  // 弹窗打开时冻结目标，防 5s 静默刷新改变 ui.sel / ui.multi 导致误改名或误删其他条目
  subParent: '',
  renameTarget: null as appstate.FileEntry | null,
  deleteTargets: [] as appstate.FileEntry[],
})

function openMsg(kind: DlgKind) {
  const e = ui.sel
  const targets = ui.multi.length > 1 ? [...ui.multi] : e ? [e] : []
  const n = targets.length
  dlg.kind = kind
  dlg.danger = false
  dlg.subParent = ''
  dlg.renameTarget = null
  dlg.deleteTargets = []
  if (kind === 'newFolder') {
    dlg.title = '新建文件夹'
    dlg.inputLabel = '文件夹名称'
    dlg.initial = ''
    dlg.content = ''
  } else if (kind === 'newSubFolder') {
    if (!e?.isDir) return
    dlg.subParent = e.remote
    dlg.title = '新建子文件夹'
    dlg.inputLabel = '文件夹名称'
    dlg.initial = ''
    dlg.content = `将创建在「${e.display}」内`
  } else if (kind === 'rename') {
    if (!e) return
    dlg.renameTarget = e
    dlg.title = '重命名'
    dlg.inputLabel = '新名称'
    dlg.initial = e.display
    dlg.content = ''
  } else {
    if (!n) return
    const sole = targets[0]
    dlg.deleteTargets = targets
    dlg.title = n > 1 ? `删除所选 ${n} 项？` : '删除确认'
    dlg.inputLabel = ''
    dlg.initial = ''
    dlg.danger = true
    dlg.content =
      n > 1
        ? `将删除所选 ${n} 项（含目录则递归其全部内容），此操作不可撤销。`
        : sole.isDir
          ? `将删除文件夹「${sole.display}」及其全部内容，此操作不可撤销。`
          : `将删除文件「${sole.display}」，此操作不可撤销。`
  }
  dlg.open = true
}

function onDlgConfirm(payload: string | boolean) {
  const value = String(payload)
  if (dlg.kind === 'newFolder') void newFolder(value)
  else if (dlg.kind === 'newSubFolder') {
    if (dlg.subParent) void newFolder(value, dlg.subParent)
  } else if (dlg.kind === 'rename') {
    if (dlg.renameTarget) void renameSel(value, dlg.renameTarget)
  } else if (dlg.kind === 'delete') {
    if (dlg.deleteTargets.length) void deleteSel(dlg.deleteTargets)
  }
}

/** 对话框确认事件（模板绑定：先关框再执行，防双弹） */
function confirmDlg(payload: string | boolean) {
  dlg.open = false
  onDlgConfirm(payload)
}
</script>

<template>
  <!-- 拖放不再由本页接管：App.vue 上有全窗口热区（任意页面都可拖入上传），
       此处只负责渲染。重复绑定会导致同一次 drop 触发两次上传。 -->
  <div ref="viewEl" class="files-view">
    <!-- 未连接：引导回密库页（锁库事件后兜底） -->
    <div v-if="!connected" class="empty-state">
      <span class="plate"><Icon name="folder" :size="32" /></span>
      <p class="lead">尚未连接密库</p>
      <p class="sub">连接后即可浏览文件。锁库或断开后浏览状态会重置。</p>
      <Button icon="certificate" @click="navigate('vaults')">前往连接</Button>
    </div>

    <template v-else>
      <!-- 统一页头（56px）：左区「我在哪」（面包屑；选中时换成批量摘要），
           右区「能做什么」。此前这里是 9 个无文字图标钮一字排开、动作全靠
           记忆，现收敛为 2 个带文字主操作 + 1 个分段控件 + 2 个次级图标钮；
           下载/导出/删除只在**有选中**时出现，不再常驻占位。 -->
      <PageHeader>
        <nav v-if="!multiSel.length" class="crumbs" aria-label="路径">
          <button
            type="button"
            class="crumb root"
            :class="{on: !crumbs.length}"
            title="密库根目录"
            @click="crumbTo(-1)"
          >
            <Icon name="home" :size="13" />
          </button>
          <template v-for="(c, i) in crumbs" :key="c.remote">
            <Icon name="chevron_right_med" :size="12" class="arrow" />
            <button
              type="button"
              class="crumb"
              :class="{on: i === crumbs.length - 1}"
              :title="c.label"
              @click="crumbTo(i)"
            >
              {{ c.label }}
            </button>
          </template>
        </nav>

        <!-- 选中态：左区让位给批量摘要（Finder 语义——工具栏整体进入批量模式），
             「我在哪」由侧栏目录树的选中项继续承担，信息不丢失 -->
        <div v-else class="sel-summary">
          <span class="sel-count">已选 {{ multiSel.length }} 项</span>
          <button type="button" class="sel-clear" title="取消选择" @click="clearMulti">
            <Icon name="cancel" :size="12" />
          </button>
        </div>

        <template #actions>
          <!-- 常态：两个主操作 -->
          <template v-if="!multiSel.length">
            <PrimaryButton
              icon="send"
              title="上传文件或文件夹到当前目录"
              @click="openBar('upload', $event)"
            >
              上传<Icon name="care_down_solid" :size="9" class="caret" />
            </PrimaryButton>
            <Button icon="folder_add" @click="openMsg('newFolder')">新建文件夹</Button>
          </template>

          <!-- 选中态：动作随选择出现（单选与多选共用同一处，不再让单选只能右键） -->
          <template v-else>
            <Button
              icon="download"
              :disabled="!connected || multiSel.some((x) => x.isDir)"
              :title="multiSel.some((x) => x.isDir) ? '暂不支持下载文件夹，请仅选择文件' : '下载选中文件'"
              @click="downloadSel"
            >
              下载
            </Button>
            <Button
              v-if="ui.isLocal"
              icon="share"
              :disabled="!connected || !multiSel.some((x) => !x.isDir)"
              :title="!multiSel.some((x) => !x.isDir) ? '暂不支持导出文件夹' : '解密导出到本地'"
              @click="exportSel"
            >
              导出
            </Button>
            <Button icon="delete" danger @click="openMsg('delete')">删除</Button>
          </template>

          <span class="sep" />

          <!-- 视图模式分段控件（macOS segmented control）：灰底容器 +
               白色选中浮块滑动过渡 -->
          <div
            class="seg"
            :class="{'at-grid': ui.viewMode === 'grid'}"
            role="group"
            aria-label="视图模式"
          >
            <span class="seg-thumb" aria-hidden="true"></span>
            <button
              type="button"
              class="seg-btn"
              :class="{on: ui.viewMode === 'list'}"
              :aria-pressed="ui.viewMode === 'list'"
              title="列表视图"
              @click="setViewMode('list')"
            >
              <Icon name="list" :size="16" />
            </button>
            <button
              type="button"
              class="seg-btn"
              :class="{on: ui.viewMode === 'grid'}"
              :aria-pressed="ui.viewMode === 'grid'"
              title="网格视图"
              @click="setViewMode('grid')"
            >
              <Icon name="tiles" :size="16" />
            </button>
          </div>

          <Button
            iconOnly
            :icon="inspectorOn ? 'hide' : 'view'"
            :title="inspectorOn ? '收起预览检查器' : '展开预览检查器（选中文件时自动展开）'"
            @click="toggleInspector"
          />
          <Button iconOnly icon="more" title="更多操作" @click="openBar('more', $event)" />
        </template>
      </PageHeader>

      <!-- 双栏：文件列表 | 预览检查器（目录树已并入外壳侧栏，见 App.vue）。
           展开时**预览是主区**：至少占横向 60%（用户 2026-09-21 明确要求），
           列表让位到 40% 以内；检查器收起时列表吃满整宽——此前它常驻占约
           900px 却只显示空态提示。
           preview-open 供 ≤640px 下把检查器切成全屏浮层（清空选择或进目录时
           listDir 清 ui.sel 会自动收起）。 -->
      <div
        class="files-shell"
        :class="{insp: showInspector, 'preview-open': showInspector}"
        :style="{'--insp-w': inspW + 'px'}"
      >
        <!-- 左栏：文件列表（面包屑已在页头，列表独占纵向空间） -->
        <section class="browse">

          <!-- 条目区：右键空白=上下文菜单；加载/错误/空态分流 -->
          <div
            class="zone"
            @click.self="clearMulti"
            @contextmenu.prevent="openCtx($event, undefined)"
          >
            <!-- 加载 -->
            <div v-if="ui.loading && !ui.entries" class="center">
              <div class="loading-bar"><ProgressBar indeterminate /></div>
              <span class="hint">读取目录中…</span>
            </div>

            <!-- 错误 -->
            <div v-else-if="ui.loadError" class="center">
              <Icon name="cancel" :size="32" class="err-ic" />
              <p class="err-msg">{{ ui.loadError }}</p>
              <Button icon="update" @click="reloadDir">重试</Button>
            </div>

            <!-- 空目录：复用全局空态骨架（layout.css 的 .empty-state + .plate），
                 与「未连接」「无任务」等空态同一套视觉语言 -->
            <div v-else-if="showEmpty" class="empty-state empty-dir">
              <span class="plate"><Icon name="folder" :size="32" /></span>
              <p class="lead">此目录为空</p>
              <p class="sub">点上方「上传」或直接拖入文件以开始</p>
            </div>

            <!-- 网格/列表：v1.01 起容器间淡切（out-in）。条目自身的入场动画挂在
                 GridCard / .row 的常驻类上（v-for 换键重建即触发，与过渡类寿命
                 无关 —— 挂 *-enter-active 会被 Vue 按根元素过渡时长截断）；
                 --i 是错峰 delay 的序号变量。 -->
            <Transition v-else name="swap" mode="out-in">
              <!-- 网格：上传占位在前（用户刚点完上传，眼睛就在列表顶部找它） -->
              <div v-if="ui.viewMode === 'grid'" key="grid" class="grid">
                <GridCard
                  v-for="(p, pi) in uploadCards"
                  :key="'up-' + p.key"
                  :entry="uploadEntry(p)"
                  :upload="ringFor(p)"
                  :style="{'--i': pi}"
                />
                <GridCard
                  v-for="(e, i) in visibleEntries"
                  :key="e.remote"
                  :entry="e"
                  :style="{'--i': i}"
                  @select="onItemClick"
                  @open="enterDir"
                  @ctx="onCardCtx"
                />
                <div v-if="hiddenEntries && !showAll" class="cap-note">
                  <Button @click="showAll = true">还有 {{ hiddenEntries }} 项，显示全部</Button>
                </div>
              </div>

              <!-- 列表：行式（目录行尾提供直达钮） -->
              <div v-else key="list" class="list">
                <!-- 上传占位行：不可点、无⋯（还没有远端对象可操作），
                     只在大文件上显示圆环（阈值同网格）。 -->
                <div
                  v-for="(p, pi) in uploadCards"
                  :key="'up-' + p.key"
                  class="row up"
                  :title="p.name"
                  :style="{'--i': pi}"
                >
                <Icon :name="KIND_ICON[kindOf(p.name)]" :size="18" class="row-ic" />
                <span class="row-name">{{ p.name }}</span>
                <span class="row-size">{{ fmtSize(p.size) }}</span>
                <span class="row-tail">
                  <ProgressRing
                    v-if="p.size >= UPLOAD_RING_MIN"
                    :ratio="p.progress"
                    :size="22"
                  />
                </span>
              </div>
              <!-- 行右键要 .stop：祖先 .zone 也挂 contextmenu（空白区菜单），
                   不阻止冒泡会被它覆盖成空白菜单（详见 GridCard.vue 顶部注释）。 -->
              <div
                v-for="(e, i) in visibleEntries"
                :key="e.remote"
                class="row"
                :class="{sel: isSel(e)}"
                :style="{'--i': i}"
                @click="onItemClick($event, e)"
                @dblclick="e.isDir && enterDir(e)"
                @contextmenu.prevent.stop="openCtx($event, e)"
              >
                <!-- 行首勾选：仅多选批量态（≥2 项）显示，单选只靠 .row.sel 高亮。
                     槽位在多选态下对**每行**恒占 16px，勾选与否不改变列宽 ——
                     详见 .row-check-slot 的样式注释。 -->
                <span v-if="hasMulti" class="row-check-slot">
                  <Icon v-if="isSel(e)" name="check" :size="16" class="row-check" />
                </span>
                <Icon :name="kindOfRow(e)" :size="18" class="row-ic" :class="{dir: e.isDir}" />
                <span class="row-name" :title="e.display">{{ e.display }}</span>
                <span class="row-size">{{ e.isDir ? '文件夹' : fmtSize(e.size) }}</span>
                <!-- 行尾动作槽：定宽，与行类型无关（详见 .row-acts 的样式注释）。
                     恒在的 ⋯ 钉在最右端，目录专属的「进入目录」插在它左侧 ——
                     这样增删一个按钮既不推走「大小」列，也不让 ⋯ 左右跳。 -->
                <span class="row-acts">
                  <button
                    v-if="e.isDir"
                    type="button"
                    class="open"
                    title="进入目录"
                    @click.stop="enterDir(e)"
                  >
                    <Icon name="chevron_right_med" :size="16" />
                  </button>
                  <button
                    type="button"
                    class="more"
                    title="更多操作（删除、重命名、下载…）"
                    @click.stop="openCtx($event, e)"
                  >
                    <Icon name="more" :size="16" />
                  </button>
                </span>
              </div>
              <div v-if="hiddenEntries && !showAll" class="cap-note">
                <Button @click="showAll = true">还有 {{ hiddenEntries }} 项，显示全部</Button>
              </div>
              </div>
            </Transition>
          </div>
        </section>

        <!-- 拖柄：仅在检查器占位时存在（列表恒占剩余宽度） -->
        <div
          v-if="showInspector"
          class="split-handle files-split"
          :class="{dragging}"
          role="separator"
          aria-orientation="vertical"
          @pointerdown="splitDown"
        ></div>
        <div v-if="dragging" class="split-mask"></div>

        <!-- 右栏：预览检查器（可收起，选中条目时自动滑出） -->
        <PreviewPanel v-if="showInspector" class="preview" />
      </div>
    </template>

    <!-- 右键上下文菜单（跟随光标弹出） -->
    <RoundMenu
      :open="ctxOpen"
      :position="ctxPos"
      :anchor="ctxAnchor"
      :items="ctxItems"
      @select="onCtxIndex"
      @close="ctxOpen = false; ctxEntry = null"
    />

    <!-- 页头下拉菜单（上传 / 更多）：锚在触发按钮上，条目走同一套分发 -->
    <RoundMenu
      :open="barMenu !== 'none'"
      :anchor="barAnchor"
      :items="barItems"
      @select="onBarIndex"
      @close="barMenu = 'none'"
    />

    <!-- 新建/重命名/删除 模态 -->
    <MessageBox
      :open="dlg.open"
      :title="dlg.title"
      :content="dlg.content"
      :input-label="dlg.inputLabel"
      :initial="dlg.initial"
      :danger="dlg.danger"
      :confirm-text="dlg.danger ? '删除' : '确定'"
      @confirm="confirmDlg"
      @cancel="dlg.open = false"
    />
  </div>
</template>

<style scoped>
.files-view {
  display: flex;
  flex-direction: column;
  height: 100%;
  /* 浮层页头的定位上下文（PageHeader 绝对定位在本视图顶缘） */
  position: relative;
}

/* 大目录截断提示（渲染上限保护，见 script 的 RENDER_CAP 注释） */
.cap-note {
  display: flex;
  justify-content: center;
  padding: 12px 0 4px;
}

/* 文件列表 + （可选）拖柄 + 预览检查器。
   检查器收起时只有一列——列表吃满整宽，这是「可收起检查器」的核心收益：
   此前预览栏常驻 1fr（实测 904px）却只显示一句空态提示。
   .insp 由 showInspector 驱动（模板上绑定），列轨道随之切换。 */
.files-shell {
  flex: 1;
  min-height: 0;
  min-width: 0;
  display: grid;
  grid-template-columns: 1fr;
}

/* 展开态：预览是**主区**，列表让位。
   用户明确要求（2026-09-21）：文件/视频预览至少占横向 60%。所以轨道分配反过来
   —— 列表拿 1fr 的**余量**（上限 40%），预览拿其余全部，并带 60% 硬下限：
     · `minmax(60%, …)` 保证下限：即使 localStorage 里存着旧版钳制的 380px
       （旧实现的 300~640 区间已在 60% 之下），轨道也不会窄于 60%；
     · 上限 min(--insp-w, 容器宽−244px)：244 = 列表保底 240px + 4px 拖柄，
       避免把列表挤成不可浏览。minmax 的 max < min 时按 min 处理，窄窗下仍保 60%。
   · 60% 的下限刻意放在 CSS 而不是只写进 JS：窗口缩放（不触发拖动）时 JS 不会
     重算，只有 CSS 能持续保证「任何时刻都 ≥60%」；JS 那份负责让拖动跟手不越界。 */
.files-shell.insp {
  grid-template-columns:
    minmax(0, 1fr) 4px
    minmax(60%, min(var(--insp-w, 900px), calc(100% - 244px)));
}

/* 页头里的「已选 N 项」摘要：替代原面包屑的位置，右侧带取消钮 */
.sel-summary {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  min-width: 0;
}

.sel-count {
  font-size: 0.929rem;
  font-weight: 600;
  color: var(--accent);
  white-space: nowrap;
}

.sel-clear {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 22px;
  height: 22px;
  color: var(--text2);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl);
  transition: background var(--dur-fast) var(--ease), color var(--dur-fast) var(--ease);
}

.sel-clear:hover {
  background: color-mix(in srgb, var(--text) 8%, transparent);
  color: var(--text);
}

/* 「上传」主按钮尾部的下拉指示：告诉用户点它出菜单而不是直接上传 */
.caret {
  margin-left: 3px;
  opacity: 0.85;
}

/* 行多选勾选（描边勾选框，随 accent 着色） */
/* 多选勾选槽：多选态下为每一行恒留 16px。
   此前 .row-check 只在「被选中」的行渲染，勾一行就把该行的图标/名称/大小
   三列整体推右 28px（16 + margin-right 2 + flex gap 10）⇒ 同一列表里勾选行
   与未勾选行的列左缘对不齐（实测 .row-ic 左缘 244 vs 216，来回跳）。
   改成恒占槽后：进/出多选态时整列平移一次，行间始终对齐。
   槽只在多选态出现 —— 单选态不占位，列表不会平白右移。 */
.row-check-slot {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 16px;
  height: 16px;
}

.row-check {
  flex: none;
  color: var(--accent);
}

/* ---------------- 视图模式分段控件（macOS segmented control） ----------------
   灰底胶囊容器 + 选中浮块（--surface 白浮块）滑动；浮块用 transform 位移
   而非 left，脱离布局流才能有滑动过渡动画。 */
.seg {
  position: relative;
  display: inline-flex;
  gap: 2px;
  height: 32px;
  padding: 2px;
  background: color-mix(in srgb, var(--text) 6%, transparent);
  border-radius: calc(var(--radius-ctrl) + 2px);
}

.seg-thumb {
  position: absolute;
  top: 2px;
  left: 2px;
  width: 28px;
  height: 28px;
  background: var(--surface);
  border-radius: var(--radius-ctrl);
  box-shadow: var(--shadow-1);
  transition: transform var(--dur-fast) var(--ease);
}

/* 浮块滑到第二格：28px 按钮宽 + 2px gap */
.seg.at-grid .seg-thumb {
  transform: translateX(30px);
}

.seg-btn {
  position: relative; /* 压在浮块之上可点 */
  z-index: var(--z-raise);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 28px;
  height: 28px;
  padding: 0;
  color: var(--text2);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl);
  transition: color var(--dur-fast) var(--ease);
}

.seg-btn.on {
  color: var(--text);
}

/* ---------------- 浏览区（左栏：文件列表） ---------------- */
.browse {
  grid-column: 1;
  display: flex;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
  /* v1.01 起不刷底色：环境光从窗口底（.app-shell 的 --aurora-*）透进内容区，
     滚到页头底下的内容连同环境光一起被玻璃磨掉 —— 没有这层透明，
     「内容从玻璃下滚过」只能磨到纯色，等于白做。 */
}

/* 拖柄（文件列表/预览）：column 2 */
.files-split {
  grid-column: 2;
}

/* 预览检查器（右栏）：column 3。
   PreviewPanel 是子组件，根元素 .cp-preview 的 scope hash 属于 PreviewPanel，
   本组件 scoped 的 .preview 匹配不到 → 必须用 :deep 穿透，否则
   grid-column 不生效、检查器会落到隐式轨道上把栅格撑宽。 */
:deep(.preview) {
  grid-column: 3;
  min-height: 0;
  min-width: 0;
  /* 检查器是面板列：整体从 y=0 起、自身 padding-top 让位 —— 它自己的信息头
     落在浮层页头正下方，与既有视觉一致；≤640px 全屏浮层态（inset:0）同享
     这一条（浮层 z 620 < 页头 700，页头保持可点，「进去出不来」守卫不破）。 */
  padding-top: var(--page-head-h);
  /* v-if 挂载是瞬时的，给一个淡入避免"啪"一下出现。
     不做宽度/位移过渡：grid 列宽过渡在本机会抖，横向位移还可能引出滚动条。 */
  animation: insp-in var(--dur) var(--ease);
}

@keyframes insp-in {
  from { opacity: 0; }
  to { opacity: 1; }
}

/* 面包屑：根图标 + 明文段（后端 remote 是密文，不可直接展示）。
   现在它住在 56px 页头里，所以不再自带高度与底边分隔线——
   页头已经是那条分隔线，再加一条会出现「双横线」。 */
.crumbs {
  display: flex;
  align-items: center;
  gap: 2px;
  min-width: 0;
  overflow-x: auto;
  scrollbar-width: none;
}

.crumbs::-webkit-scrollbar {
  display: none;
}

.crumb {
  display: inline-flex;
  align-items: center;
  flex: none;
  height: 26px;
  max-width: 180px;
  padding: 0 8px;
  font-family: inherit;
  /* 比正文小一档：面包屑是导航控件而非内容，不该和文件名抢注意力 */
  font-size: 0.857rem;
  color: var(--text2);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.crumb:hover {
  background: color-mix(in srgb, var(--text) 8%, transparent);
}

.crumb.on {
  color: var(--accent);
  font-weight: 600;
}

.arrow {
  flex: none;
  color: var(--text2);
  opacity: 0.6;
}

/* ---------------- 条目区 ---------------- */
.zone {
  flex: 1;
  min-height: 0;
  overflow: auto;
  /* 滚动区从 y=0 起（页头是浮层，不再占流）：首屏内容以 padding-top 让到页头
     之下，滚动后内容从 56px 玻璃页头底下穿过 —— scroll-under 的全部机关只在
     「让位 padding 写在滚动容器**内部**」这一条上（写在容器外只会把滚动区
     整体推到页头之下，永远滚不进去）。
     左右 14px 与页头内边距对齐，内容左缘和面包屑/标题在同一条竖线上。 */
  padding: calc(var(--page-head-h) + 12px) 14px 12px;
}

.center {
  height: 100%;
  min-height: 180px;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 8px;
  text-align: center;
}

.loading-bar {
  width: 180px;
}

.hint {
  font-size: 0.857rem;
  color: var(--text2);
}

.err-ic {
  color: var(--err);
}

.err-msg {
  margin: 0;
  font-size: 0.857rem;
  color: var(--err);
  max-width: 420px;
  overflow-wrap: anywhere;
}

/* 空目录态用全局 .empty-state（无 min-height，会在矮列表栏里被压扁），
   这里只补一个最小高度保证「圆盘 + 两行字」始终完整可见 */
.empty-dir {
  min-height: 180px;
}

/* 网格：固定列宽自动换行。列宽是缩略图承托面的唯一宽度来源
   （GridCard 用 width:100% 填满列，不另写尺寸）。
   136px：列表占满整宽后 118px 会排出十几列、卡片小到认不出内容。 */
.grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, 136px);
  justify-content: start;
  gap: 12px;
}

/* 手机：列宽放大到 168px（136px 在手机上过小，缩略图难辨认） */
@media (max-width: 640px) {
  .grid {
    grid-template-columns: repeat(auto-fill, 168px);
    gap: 10px;
  }
}

/* 列表：行式条目 */
.list {
  display: flex;
  flex-direction: column;
  gap: 1px;
}

.row {
  display: flex;
  align-items: center;
  gap: 10px;
  height: 36px;
  padding: 0 10px;
  border-radius: var(--radius-ctrl);
  user-select: none;
  /* v1.01：网格卡早有 hover/按压反馈，行此前是瞬跳 —— 补齐同一套语言
     （背景淡入 + 按压缩放）。transform 不参与排版，定宽槽不受影响。 */
  transition: background var(--dur-fast) var(--ease), color var(--dur-fast) var(--ease),
    transform var(--dur-fast) var(--ease-spring);
  /* 入场：v-for 换键（换目录/上传新增）重建即触发 —— 动画挂在元素自身常驻类
     （ModalShell 教训：不挂 *-enter-active，免得被 Vue 的过渡时长判定截断）。
     10Hz 帧只整组替换同键数组 ⇒ patch 不重建 ⇒ 不会反复重播。 */
  animation: row-in var(--dur) var(--ease-emphasized);
  /* 错峰淡入：delay 全部由 --dur 参与运算，reduced-motion 把 token 压到 1ms
     时错峰随之归零（不允许出现不经 token 的时长/延迟）。 */
  animation-delay: min(calc(var(--i, 0) * var(--dur) * .1), calc(var(--dur) * .8));
}

.row:active {
  transform: scale(.99);
}

@keyframes row-in {
  from { opacity: 0; transform: translateY(8px); }
  to { opacity: 1; transform: none; }
}

.row:hover {
  background: color-mix(in srgb, var(--text) 5%, transparent);
}

.row.sel {
  background: var(--accent-soft);
}

/* 行类型图标（裸 Icon，随 accent/text2 着色）；
   overflow visible + border-box 固定尺寸，防浏览器渲染下被裁切 */
.row-ic {
  flex: none;
  color: var(--text2);
  overflow: visible;
  box-sizing: border-box;
}

.row-ic.dir {
  color: var(--accent);
}

.row-name {
  flex: 1;
  min-width: 0;
  font-size: 0.857rem;
  color: var(--text);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.row-size {
  flex: none;
  min-width: 56px;
  font-size: 0.786rem;
  color: var(--text2);
  text-align: right;
}

/* 上传占位行：不可交互，名字压暗一档（它只是在等真条目替换自己）。
   .row-tail 恒占与 .row-acts 同宽（58px）—— 占位行没有 ⋯/进入 钮，若只按
   内容宽参与排版，「大小」列就会比真条目行右移一截，同一列表里数字列左右
   跳，看起来正是"错位"。（同类问题还有目录行多一个「进入目录」钮，已由
   定宽 .row-acts 一并解决。） */
.row.up {
  cursor: default;
}

.row.up:hover {
  background: transparent;
}

.row.up .row-name {
  opacity: 0.65;
}

.row-tail {
  display: inline-flex;
  align-items: center;
  justify-content: flex-end;
  flex: none;
  width: 58px;
  height: 24px;
}

/* 行尾动作槽：定宽 = 两个 24px 钮 + 一个 10px 间距，与行类型无关。
   此前 ⋯ 与「进入目录」是 .row 的直接子元素，而「进入目录」只在目录行渲染
   ⇒ 目录行凭空多出 24px 钮 + 10px flex gap = 34px，把「大小」列整体推左。
   实测同一列表内目录行 size 右缘 1506、文件行 1540，两列数字对不齐。
   改成定宽槽后两侧恒为同一位置。
   ⋯ 置于 DOM 末位并配 justify-content: flex-end ⇒ 钉死在右端；目录专属钮
   插在它左侧，出现/消失只占用左端空位。 */
.row-acts {
  display: inline-flex;
  align-items: center;
  justify-content: flex-end;
  gap: 10px;
  flex: none;
  width: calc(24px * 2 + 10px);
}

.open {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 24px;
  height: 24px;
  color: var(--text2);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl);
  /* v1.01：与 .more 同款过渡 + 按压反馈（此前「进入目录」钮状态瞬跳） */
  transition: background var(--dur-fast) var(--ease), color var(--dur-fast) var(--ease),
    transform var(--dur-fast) var(--ease-spring);
}

.open:hover {
  background: color-mix(in srgb, var(--text) 8%, transparent);
  color: var(--accent);
}

.open:active {
  transform: scale(.9);
}

/* 更多菜单（hover 才显式可见，右键始终可用） */
.more {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 24px;
  height: 24px;
  color: var(--text2);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl);
  opacity: 0;
  transition: opacity var(--dur-fast) var(--ease), background var(--dur-fast) var(--ease), color var(--dur-fast) var(--ease);
}

.row:hover .more,
.row.sel .more,
.more:focus-visible {
  opacity: 1;
}

.more:hover {
  background: color-mix(in srgb, var(--text) 8%, transparent);
  color: var(--accent);
}

/* ============================================================ 响应式
 * 桌面：双栏（列表 + 可收起检查器），没有中间断点——目录树已移入外壳侧栏，
 *   侧栏自身的折叠（56px）承担了窄窗下的宽度收缩，本页不再需要三栏→两栏切换。
 * ≤640px：检查器改全屏浮层，选中才浮出；列表独占单栏。
 * 触摸设备：补 hover 缺失导致的入口不可见问题。
 * ============================================================ */

@media (max-width: 640px) {
  .files-shell,
  /* .insp 的选择器权重高于裸类，必须显式重置，否则手机上会残留三列轨道 */
  .files-shell.insp {
    position: relative; /* 浮层的定位上下文 */
    grid-template-columns: 1fr;
  }

  .browse {
    grid-column: 1;
  }

  /* 单栏下拖柄无意义 */
  .files-split {
    display: none;
  }

  /* 检查器默认不占位；选中后浮出覆盖列表区。
     只盖 .files-shell 而非整页，页头仍可见可点，避免"进去出不来"。 */
  :deep(.preview) {
    display: none;
  }

  .files-shell.preview-open :deep(.preview) {
    display: flex;
    position: absolute;
    inset: 0;
    z-index: var(--z-sheet);
    /* 底色不在这里给：浮层态的底色与毛玻璃由 PreviewPanel 自己管
       （`.cp-preview` 的 ≤640px 分支）。此处若也写一份 background，
       scoped 特异性更高、会静默压掉那一份，玻璃就永远不生效 —— 而
       "两处各写一遍、其中一处永远赢" 正是本仓库反复踩到的那类事故。 */
  }

  /* 触摸目标放大：行 36→48px，行尾钮 24→40px */
  .row {
    height: 48px;
  }

  .open,
  .more {
    width: 40px;
    height: 40px;
  }

  .row-size {
    min-width: 44px;
  }

  /* 面包屑放大，便于手指点按逐级回退 */
  .crumb {
    height: 32px;
    max-width: 130px;
  }
}

/* 触摸设备（无 hover）：行尾「更多」钮原为 hover 才显形，触摸下会永久隐形，
   导致手机上没有改名/删除入口 → 常显。粗指针判定同时排除触屏笔记本。 */
@media (hover: none) and (pointer: coarse) {
  .more {
    opacity: 1;
  }
}

</style>
