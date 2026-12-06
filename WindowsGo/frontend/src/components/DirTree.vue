<!--
  DirTree.vue —— 目录树抽屉（E 方案双栏抽屉的左栏）。
  懒加载：展开节点时才调 Files.List 拉子目录，缓存已加载目录避免重复请求。
  根节点=「我的密库」。点节点选中并跳转文件区；点箭头展开/收拢（不跳转）。
  渲染：把树拍平为 visible 列表（仅展开的节点子孙），用 depth 缩进。
-->
<script setup lang="ts">
import {computed, ref, watch} from 'vue'
import type {appstate} from '../types/appstate'
import {ui, listDir} from '../lib/store'
import {pushNavHistory} from '../lib/history'
import {Files, unwrap} from '../lib/api'
import {showError} from '../lib/toast'
import Icon from '../components/fluent/Icon.vue'

const naturalCollator = new Intl.Collator('zh-CN', {numeric: true, sensitivity: 'base'})

interface TreeNode {
  remote: string
  label: string
  children: TreeNode[] | null
  expanded: boolean
  loading: boolean
}

const root = ref<TreeNode>({
  remote: '',
  label: '我的密库',
  children: null,
  expanded: true,
  loading: false,
})

const current = computed(() => ui.remote)

/** 把列目录结果里的子文件夹转为树节点（自然排序）。 */
function entriesToDirNodes(entries: appstate.FileEntry[]): TreeNode[] {
  return (entries ?? [])
    .filter((e) => e.isDir)
    .sort((a, b) => naturalCollator.compare(a.display, b.display))
    .map((e) => ({
      remote: e.remote,
      label: e.display,
      children: null,
      expanded: false,
      loading: false,
    }))
}

/** 拍平树为可见列表（仅展开节点的子孙），记录 depth 供缩进 */
const visible = computed(() => {
  const out: Array<{node: TreeNode; depth: number}> = []
  const walk = (node: TreeNode, depth: number) => {
    out.push({node, depth})
    if (node.expanded && node.children) {
      for (const c of node.children) walk(c, depth + 1)
    }
  }
  walk(root.value, 0)
  return out
})

// 树刷新/切库代际号：防止切库或锁库期间旧目录请求迟到回写到新密库目录树
let treeGen = 0

async function loadChildren(node: TreeNode, force = false) {
  if (!force && node.children !== null) return
  if (node.loading) return
  const gen = treeGen
  node.loading = true
  try {
    const entries = await Files.List(node.remote)
    if (gen !== treeGen) return
    node.children = entriesToDirNodes(entries ?? [])
  } catch (e) {
    if (gen !== treeGen) return
    showError('加载目录失败：' + unwrap(e).message)
    node.children = []
  } finally {
    // 仅在代际未过期时复位 loading，防止旧请求晚归覆盖新一次加载的忙碌态
    if (gen === treeGen) node.loading = false
  }
}

/** 收集当前所有已展开的子节点路径，供 treeVersion 刷新后同步重拉子树（M3-3）。 */
function collectExpanded(node: TreeNode, out: Set<string>) {
  if (!node.children) return
  for (const c of node.children) {
    if (c.expanded) {
      out.add(c.remote)
      collectExpanded(c, out)
    }
  }
}

/** 递归恢复已展开子树并静默刷新其子目录列表（受 treeGen 代际保护）。 */
async function restoreExpanded(node: TreeNode, expanded: Set<string>, gen: number) {
  if (!node.children || gen !== treeGen) return
  for (const c of node.children) {
    if (!expanded.has(c.remote)) continue
    c.expanded = true
    await loadChildren(c, true)
    if (gen !== treeGen) return
    await restoreExpanded(c, expanded, gen)
  }
}

/** 根据已展开路径同步刷新根节点及已展开子树（避免多设备增删/改名后树停留在旧缓存）。 */
function resetTreeAndReload() {
  const expanded = new Set<string>()
  collectExpanded(root.value, expanded)
  const gen = ++treeGen
  root.value.loading = false
  root.value.children = null
  root.value.expanded = true
  if (!ui.snap?.connected) return
  // 若文件页已经把根目录列表加载好了，直接复用，避免挂载时重复发一次 Files.List('')
  if (ui.remote === '' && ui.entries !== null) {
    root.value.children = entriesToDirNodes(ui.entries)
    if (expanded.size > 0) void restoreExpanded(root.value, expanded, gen)
    return
  }
  void loadChildren(root.value, true).then(() => {
    if (expanded.size > 0) void restoreExpanded(root.value, expanded, gen)
  })
}

// 监听目录结构变更代际与密库切换：树节点自动刷新，不再陈旧冻结
watch(
  () => [
    ui.treeVersion,
    ui.snap?.backendId ?? '',
    ui.snap?.vaultPath ?? '',
    ui.snap?.vaultName ?? '',
    !!ui.snap?.connected,
  ],
  () => {
    resetTreeAndReload()
  },
)

// 文件页加载完根目录时同步回填目录树（既省一次请求，又让新建/删除后立刻反映）
watch(
  () => [ui.remote, ui.entries] as const,
  ([remote, entries]) => {
    if (remote === '' && entries !== null) {
      // 保留已展开子树的展开状态（按 remote 复用既有子节点引用）
      const prevMap = new Map((root.value.children ?? []).map((c) => [c.remote, c]))
      const next = entriesToDirNodes(entries).map((n) => {
        const old = prevMap.get(n.remote)
        return old ? {...old, label: n.label} : n
      })
      root.value.children = next
    }
  },
  {immediate: true},
)

async function toggle(node: TreeNode) {
  node.expanded = !node.expanded
  if (node.expanded && node.children === null) {
    await loadChildren(node)
  }
}

async function open(node: TreeNode) {
  if (node.remote === current.value) return
  // listDir 走顶部静态导入：store 在本文件已静态引入，此处再 await import 既拆不出
  // 独立 chunk（vite 会告警 "dynamic import will not move module into another
  // chunk"），又会把该告警写到 stderr 上，导致 release.ps1 的 npm run build 被
  // PowerShell 判成 NativeCommandError 而中断打包。
  // 先列目录成功再改面包屑：反过来（先改 crumbs 再 await）时若 listDir 失败，
  // 面包屑指向新目录而文件区还是旧目录，两者错位（listDir 内部捕获异常返回
  // null，代际过期也返回 null —— 那意味着更新的 listDir 已接管，同样不该写）
  // 先在 listDir 之前快照面包屑链：若拉取期间 treeVersion/resetTreeAndReload() 重建子树，
  // 结束后树节点尚未恢复时仍可回退到该快照，避免面包屑退化成根目录。
  const gen = treeGen
  const fallbackCrumbs = buildCrumbs(root.value, node.remote)
  const res = await listDir(node.remote)
  if (res === null) return
  const freshCrumbs = gen === treeGen ? buildCrumbs(root.value, node.remote) : []
  ui.crumbs = freshCrumbs.length > 0 || node.remote === '' ? freshCrumbs : fallbackCrumbs
  pushNavHistory('files', node.remote, ui.crumbs)
}

function buildCrumbs(node: TreeNode, target: string): Array<{label: string; remote: string}> {
  const chain: Array<{label: string; remote: string}> = []
  findPath(node, target, chain)
  // findPath 在递归回退（unwind）时压栈，chain 是「目标 → … → 根」逆序，
  // 翻回来才是面包屑的正序。根节点（我的密库）天然不入链，无需 slice。
  return chain.reverse()
}

function findPath(node: TreeNode, target: string, acc: Array<{label: string; remote: string}>): boolean {
  // 命中时**不** push 自身 —— 每个节点由它的父层在 unwind 时统一 push，
  // 否则目标会被 push 两次（自身命中一次 + 父层回退一次）
  if (node.remote === target) return true
  if (node.children) {
    for (const child of node.children) {
      if (findPath(child, target, acc)) {
        acc.push({label: child.label, remote: child.remote})
        return true
      }
    }
  }
  return false
}

// 根节点首次加载：若根目录尚未被文件页填充且不在加载中，再主动拉一次（避免重复请求）
if (root.value.children === null && ui.snap?.connected && !(ui.remote === '' && ui.loading)) {
  void loadChildren(root.value)
}
</script>

<template>
  <div class="dt">
    <div
      v-for="item in visible"
      :key="item.node.remote || '__root__'"
      class="dt-row"
      :class="{on: item.node.remote === current, loading: item.node.loading}"
      :style="{paddingLeft: item.depth * 16 + 12 + 'px'}"
      @click="open(item.node)"
    >
      <!-- 展开箭头：有子目录或未加载才显示 -->
      <button
        v-if="item.node.children === null || (item.node.children && item.node.children.length > 0)"
        type="button"
        class="dt-arrow"
        @click.stop="toggle(item.node)"
      >
        <Icon :name="item.node.expanded ? 'chevron_down_med' : 'chevron_right_med'" :size="13" />
      </button>
      <span v-else class="dt-arrow-placeholder" />
      <Icon :name="item.node.remote === '' ? 'cloud' : 'folder'" :size="17" class="dt-ic" />
      <span class="dt-label">{{ item.node.label }}</span>
    </div>
  </div>
</template>

<style scoped>
.dt {
  /* 宿主是外壳侧栏的「目录」分区：底色/边框由侧栏统一提供，
     本组件只负责可滚动的树本身（v1.3 前它是文件页里独立的一栏，
     自带 surface 底与右分隔线） */
  flex: 1;
  min-height: 0;
  padding: 0 0 8px;
  overflow-y: auto;
  background: transparent;
}

.dt-row {
  display: flex;
  align-items: center;
  gap: 7px;
  height: 34px;
  padding: 0 10px 0 0;
  border-radius: var(--radius-ctrl);
  cursor: default;
  transition: background var(--dur-fast) var(--ease);
}

.dt-row:hover {
  background: var(--surface-hover);
}

.dt-row.on {
  background: var(--accent-soft);
}

.dt-arrow {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 18px;
  height: 18px;
  color: var(--text2);
  background: transparent;
  border: none;
  border-radius: 2px;
  cursor: pointer;
}

.dt-arrow:hover {
  color: var(--text);
}

.dt-arrow-placeholder {
  flex: none;
  width: 18px;
  height: 18px;
}

.dt-ic {
  flex: none;
  color: var(--text2);
}

.dt-row.on .dt-ic {
  color: var(--accent);
}

.dt-label {
  flex: 1;
  min-width: 0;
  /* 与外壳侧栏导航项同字号：树与导航在同一栏里，字号不一致会显得是两套控件 */
  font-size: 0.929rem;
  color: var(--text);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.dt-row.on .dt-label {
  color: var(--accent);
  font-weight: 600;
}
</style>
