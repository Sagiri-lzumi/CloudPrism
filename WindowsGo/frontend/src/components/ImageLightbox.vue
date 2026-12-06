<!--
  ImageLightbox.vue —— 全屏看图浮层（缩放 / 拖拽平移 / 旋转 / 同目录上下张切换）。
  接入 lib/modalStack 全局模态栈：Esc 仅关闭最顶层浮层，不与向导/确认框冲突。
-->
<script setup lang="ts">
import {computed, nextTick, onBeforeUnmount, ref, watch} from 'vue'
import {isTopModal, popModal, pushModal} from '../lib/modalStack'
import {popOverlayHistory, pushOverlayHistory} from '../lib/history'
import Icon from './fluent/Icon.vue'

const props = defineProps<{
  open: boolean
  url: string
  error?: string
  display: string
  index: number
  total: number
  hasPrev: boolean
  hasNext: boolean
}>()

const emit = defineEmits<{
  close: []
  prev: []
  next: []
  download: []
}>()

const modalId = Symbol('lightbox')
const depth = ref(0)
const rootEl = ref<HTMLElement>()
let opener: HTMLElement | null = null
let active = false
let overlayHistoryId = 0
// 与 ModalShell 共用 --z-modal + 栈层级口径，避免硬编码 1500 与 CSS token 脱节
const zIndex = computed(() => `calc(var(--z-modal) + ${depth.value * 10})`)

const scale = ref(1)
const rotate = ref(0)
const tx = ref(0)
const ty = ref(0)
const panning = ref(false)
// 单张图片 <img> 加载或解码失败标记，切图或重新打开时复位
const imgErr = ref(false)
const errText = computed(() => props.error || (imgErr.value ? '图片加载或解码失败' : ''))
let panStartX = 0
let panStartY = 0
let panBaseX = 0
let panBaseY = 0
// M2-9：多指追踪表（双指捏合缩放 + 未放大单指左右滑切图 + 防滑动抬手误关灯箱）
const activePointers = new Map<number, {x: number; y: number}>()
const capturedPointers = new Set<number>()
let pinchStartDist = 0
let pinchStartScale = 1
let pinchStartMidX = 0
let pinchStartMidY = 0
let swipeStartX = 0
let swipeStartY = 0
let swipeActive = false
let suppressBackdropClick = false
// 仅当指针按下位置本身就是暗色画布背景（非图片主体）时，单击才允许关闭灯箱
let pointerDownOnStage = false

function resetTransform() {
  scale.value = 1
  rotate.value = 0
  tx.value = 0
  ty.value = 0
}

function zoomBy(delta: number) {
  const next = Math.min(5, Math.max(0.25, Math.round((scale.value + delta) * 100) / 100))
  scale.value = next
  if (next <= 1) {
    tx.value = 0
    ty.value = 0
  }
}

function toggleDoubleZoom() {
  if (scale.value > 1.05) {
    resetTransform()
  } else {
    scale.value = 2
  }
}

function rotateCW() {
  rotate.value = (rotate.value + 90) % 360
}

function onWheel(e: WheelEvent) {
  e.preventDefault()
  zoomBy(e.deltaY < 0 ? 0.25 : -0.25)
}

function twoPointerMetrics(): {dist: number; midX: number; midY: number} | null {
  if (activePointers.size < 2) return null
  const [a, b] = Array.from(activePointers.values())
  return {
    dist: Math.hypot(b.x - a.x, b.y - a.y),
    midX: (a.x + b.x) / 2,
    midY: (a.y + b.y) / 2,
  }
}

function capturePointer(el: HTMLElement | null, id: number) {
  if (!el || capturedPointers.has(id)) return
  try {
    el.setPointerCapture?.(id)
    capturedPointers.add(id)
  } catch {
    /* 指针已释放时静默忽略 */
  }
}

function releasePointer(el: HTMLElement | null, id: number) {
  if (!capturedPointers.has(id)) return
  capturedPointers.delete(id)
  try {
    el?.releasePointerCapture?.(id)
  } catch {
    /* 已自动释放时静默忽略 */
  }
}

function onPointerDown(e: PointerEvent) {
  // 点击左右切换箭头或错误区下载按钮时交给按钮自身，不进入手势状态机
  if ((e.target as HTMLElement | null)?.closest?.('button')) return
  const stage = e.currentTarget as HTMLElement | null
  if (activePointers.size === 0) {
    pointerDownOnStage = e.target === e.currentTarget
  }
  activePointers.set(e.pointerId, {x: e.clientX, y: e.clientY})

  // 不在单指按下时立刻 setPointerCapture：否则浏览器会把 click/dblclick 重定向到 .lb-stage，
  // 导致单击图片触发 @click.self 误关灯箱且双击 <img> 无法触发 2x 缩放。
  // 仅在真正进入双指捏合或单指滑动超过阈值后再懒捕获指针。
  if (activePointers.size === 2) {
    for (const pid of activePointers.keys()) capturePointer(stage, pid)
    const m = twoPointerMetrics()!
    pinchStartDist = Math.max(10, m.dist)
    pinchStartScale = scale.value
    pinchStartMidX = m.midX
    pinchStartMidY = m.midY
    panBaseX = tx.value
    panBaseY = ty.value
    panning.value = true
    swipeActive = false
    suppressBackdropClick = true
    pointerDownOnStage = false
    return
  }

  if (activePointers.size === 1) {
    suppressBackdropClick = false
    if (scale.value > 1) {
      panning.value = true
      swipeActive = false
      panStartX = e.clientX
      panStartY = e.clientY
      panBaseX = tx.value
      panBaseY = ty.value
    } else {
      panning.value = false
      swipeActive = true
      swipeStartX = e.clientX
      swipeStartY = e.clientY
    }
  }
}

function onPointerMove(e: PointerEvent) {
  if (!activePointers.has(e.pointerId)) return
  activePointers.set(e.pointerId, {x: e.clientX, y: e.clientY})
  const stage = e.currentTarget as HTMLElement | null

  if (activePointers.size >= 2) {
    const m = twoPointerMetrics()
    if (!m) return
    const nextScale = Math.min(5, Math.max(0.5, pinchStartScale * (m.dist / pinchStartDist)))
    scale.value = Math.round(nextScale * 100) / 100
    tx.value = panBaseX + (m.midX - pinchStartMidX)
    ty.value = panBaseY + (m.midY - pinchStartMidY)
    suppressBackdropClick = true
    return
  }

  if (panning.value && scale.value > 1) {
    const dx = e.clientX - panStartX
    const dy = e.clientY - panStartY
    if (Math.hypot(dx, dy) > 4) {
      suppressBackdropClick = true
      capturePointer(stage, e.pointerId)
    }
    tx.value = panBaseX + dx
    ty.value = panBaseY + dy
  } else if (swipeActive) {
    const dx = e.clientX - swipeStartX
    if (Math.abs(dx) > 12) {
      suppressBackdropClick = true
      capturePointer(stage, e.pointerId)
    }
  }
}

function onPointerUp(e: PointerEvent) {
  releasePointer(e.currentTarget as HTMLElement | null, e.pointerId)
  const pt = activePointers.get(e.pointerId)
  activePointers.delete(e.pointerId)

  if (swipeActive && activePointers.size === 0 && pt && scale.value <= 1) {
    const dx = pt.x - swipeStartX
    const dy = pt.y - swipeStartY
    // 横向滑动超过 52px 且横向主导（斜率比 > 1.3）→ 左右切图
    if (Math.abs(dx) > 52 && Math.abs(dx) > Math.abs(dy) * 1.3) {
      suppressBackdropClick = true
      if (dx < 0 && props.hasNext) emit('next')
      else if (dx > 0 && props.hasPrev) emit('prev')
    }
  }

  if (activePointers.size === 1 && scale.value > 1) {
    // 从双指抬起一指回到单指拖移：重新锚定基准避免画面跳动
    const [rem] = Array.from(activePointers.values())
    panStartX = rem.x
    panStartY = rem.y
    panBaseX = tx.value
    panBaseY = ty.value
    panning.value = true
  } else if (activePointers.size === 0) {
    panning.value = false
    swipeActive = false
    if (scale.value < 1) {
      // 捏合小于 1x 抬手回弹 1:1
      scale.value = 1
      tx.value = 0
      ty.value = 0
    }
  }
}

function onStageClick(e: MouseEvent) {
  const fromStage = pointerDownOnStage
  pointerDownOnStage = false
  if (suppressBackdropClick) {
    suppressBackdropClick = false
    return
  }
  if (!fromStage || e.target !== e.currentTarget) return
  emit('close')
}

function onKey(e: KeyboardEvent) {
  if (!props.open || !isTopModal(modalId)) return
  if (e.key === 'Escape') {
    e.preventDefault()
    emit('close')
    return
  }
  // 放行系统/浏览器组合快捷键（如 Ctrl+R 刷新、Ctrl+0/± 页面缩放）
  if (e.ctrlKey || e.metaKey || e.altKey) return
  if (e.key === 'ArrowLeft' && props.hasPrev) {
    e.preventDefault()
    emit('prev')
  } else if (e.key === 'ArrowRight' && props.hasNext) {
    e.preventDefault()
    emit('next')
  } else if (e.key === '+' || e.key === '=') {
    e.preventDefault()
    zoomBy(0.25)
  } else if (e.key === '-') {
    e.preventDefault()
    zoomBy(-0.25)
  } else if (e.key === '0') {
    e.preventDefault()
    resetTransform()
  } else if (e.key === 'r' || e.key === 'R') {
    e.preventDefault()
    rotateCW()
  }
}

watch(
  () => [props.url, props.display] as const,
  () => {
    imgErr.value = false
    resetTransform()
  },
)

function enter() {
  if (active) return
  active = true
  imgErr.value = false
  panning.value = false
  activePointers.clear()
  capturedPointers.clear()
  swipeActive = false
  pointerDownOnStage = false
  resetTransform()
  opener = (document.activeElement as HTMLElement | null) ?? null
  depth.value = pushModal(modalId, () => emit('close'))
  overlayHistoryId = pushOverlayHistory('modal')
  window.addEventListener('keydown', onKey)
  void nextTick(() => {
    if (active) rootEl.value?.focus()
  })
}

function leave() {
  if (!active) return
  active = false
  activePointers.clear()
  capturedPointers.clear()
  panning.value = false
  swipeActive = false
  pointerDownOnStage = false
  window.removeEventListener('keydown', onKey)
  popModal(modalId)
  if (overlayHistoryId > 0) {
    const hid = overlayHistoryId
    overlayHistoryId = 0
    popOverlayHistory('modal', hid)
  }
  // depth 故意不复位：离场淡出期间保持原层级，与 ModalShell 一致
  if (opener && document.contains(opener)) opener.focus()
  opener = null
}

watch(() => props.open, (open) => (open ? enter() : leave()), {immediate: true})
onBeforeUnmount(leave)

const imgStyle = computed(() => ({
  transform: `translate(${tx.value}px, ${ty.value}px) scale(${scale.value}) rotate(${rotate.value}deg)`,
}))
</script>

<template>
  <Teleport to="body">
    <Transition name="fade">
      <div
        v-if="open"
        ref="rootEl"
        class="cp-lb"
        :style="{zIndex}"
        role="dialog"
        aria-modal="true"
        :aria-label="display"
        tabindex="-1"
      >
        <!-- 顶部悬浮工具栏 -->
        <header class="lb-head">
          <div class="lb-title">
            <span class="lb-name" :title="display">{{ display }}</span>
            <span v-if="total > 1" class="lb-idx">{{ index + 1 }} / {{ total }}</span>
          </div>
          <div class="lb-tools">
            <button type="button" class="lb-btn lb-zoom-ctl" title="缩小 (-)" @click="zoomBy(-0.25)">
              <Icon name="zoom_out" :size="16" />
            </button>
            <button type="button" class="lb-btn lb-pct lb-zoom-ctl" title="复位 1:1 (0)" @click="resetTransform">
              {{ Math.round(scale * 100) }}%
            </button>
            <button type="button" class="lb-btn lb-zoom-ctl" title="放大 (+)" @click="zoomBy(0.25)">
              <Icon name="zoom_in" :size="16" />
            </button>
            <button type="button" class="lb-btn" title="顺时针旋转 90° (R)" @click="rotateCW">
              <Icon name="rotate" :size="16" />
            </button>
            <button type="button" class="lb-btn" title="下载原图" @click="emit('download')">
              <Icon name="download" :size="16" />
            </button>
            <button type="button" class="lb-btn" title="关闭 (Esc)" @click="emit('close')">
              <Icon name="close" :size="18" />
            </button>
          </div>
        </header>

        <!-- 画布区：滚轮缩放、缩放后拖拽平移、双击切换 2x、点空白关闭 -->
        <div
          class="lb-stage"
          :class="{zoomed: scale > 1, panning}"
          @wheel="onWheel"
          @pointerdown="onPointerDown"
          @pointermove="onPointerMove"
          @pointerup="onPointerUp"
          @pointercancel="onPointerUp"
          @click.self="onStageClick"
        >
          <div v-if="errText" class="lb-err" role="alert">
            <Icon name="cancel" :size="28" />
            <p class="lb-err-msg">{{ errText }}</p>
            <button type="button" class="lb-err-btn" @click.stop="emit('download')">
              <Icon name="download" :size="14" />
              下载原图
            </button>
          </div>
          <img
            v-else-if="url"
            class="lb-img"
            :src="url"
            :alt="display"
            :style="imgStyle"
            draggable="false"
            @dblclick="toggleDoubleZoom"
            @error="imgErr = true"
          />
          <div v-else class="lb-loading" aria-label="加载图片中">
            <Icon name="sync" :size="28" />
          </div>

          <button
            v-if="hasPrev"
            type="button"
            class="lb-nav prev"
            title="上一张 (←)"
            @click.stop="emit('prev')"
          >
            <Icon name="left_arrow" :size="22" />
          </button>
          <button
            v-if="hasNext"
            type="button"
            class="lb-nav next"
            title="下一张 (→)"
            @click.stop="emit('next')"
          >
            <Icon name="right_arrow" :size="22" />
          </button>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
.cp-lb {
  position: fixed;
  inset: 0;
  display: flex;
  flex-direction: column;
  outline: none;
  background: rgba(0, 0, 0, 0.92);
  color: #fff;
  user-select: none;
}

.lb-head {
  flex: none;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  min-height: calc(48px + env(safe-area-inset-top, 0px));
  padding: env(safe-area-inset-top, 0px) calc(16px + env(safe-area-inset-right, 0px)) 0
    calc(16px + env(safe-area-inset-left, 0px));
  background: var(--scrim-media);
  backdrop-filter: blur(var(--glass-blur)) saturate(var(--glass-sat));
  border-bottom: 1px solid rgba(255, 255, 255, 0.12);
}

.lb-title {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}

.lb-name {
  font-size: 0.929rem;
  font-weight: 600;
  color: rgba(255, 255, 255, 0.94);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.lb-idx {
  flex: none;
  padding: 2px 8px;
  font-size: 0.786rem;
  color: rgba(255, 255, 255, 0.78);
  background: rgba(255, 255, 255, 0.12);
  border-radius: var(--radius-round);
  font-variant-numeric: tabular-nums;
}

.lb-tools {
  flex: none;
  display: flex;
  align-items: center;
  gap: 4px;
}

.lb-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 32px;
  height: 32px;
  padding: 0 6px;
  color: rgba(255, 255, 255, 0.92);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl);
  cursor: pointer;
  transition: background var(--dur-fast) var(--ease);
}

.lb-btn:hover {
  background: rgba(255, 255, 255, 0.16);
}

.lb-pct {
  min-width: 48px;
  font-size: 0.786rem;
  font-variant-numeric: tabular-nums;
}

.lb-stage {
  position: relative;
  flex: 1;
  min-height: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
  touch-action: none; /* M2-9：交由本组件处理双指捏合缩放与单指左右滑切图 */
  padding: 20px calc(20px + env(safe-area-inset-right, 0px))
    calc(20px + env(safe-area-inset-bottom, 0px)) calc(20px + env(safe-area-inset-left, 0px));
}

.lb-stage.zoomed {
  cursor: grab;
}

.lb-stage.panning {
  cursor: grabbing;
}

.lb-img {
  max-width: 100%;
  max-height: 100%;
  object-fit: contain;
  transition: transform 0.12s var(--ease);
}

.lb-stage.panning .lb-img {
  transition: none;
}

.lb-nav {
  position: absolute;
  top: 50%;
  transform: translateY(-50%);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 44px;
  height: 44px;
  color: #fff;
  background: var(--scrim-media);
  border: 1px solid rgba(255, 255, 255, 0.18);
  border-radius: var(--radius-round);
  cursor: pointer;
  transition: background var(--dur-fast) var(--ease), transform var(--dur-fast) var(--ease);
}

.lb-nav:hover {
  background: rgba(255, 255, 255, 0.24);
  transform: translateY(-50%) scale(1.06);
}

.lb-nav.prev {
  left: 18px;
}

.lb-nav.next {
  right: 18px;
}

.lb-loading {
  color: rgba(255, 255, 255, 0.78);
  animation: lb-spin 1s linear infinite;
}

.lb-err {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
  max-width: 360px;
  padding: 20px 24px;
  color: rgba(255, 255, 255, 0.88);
  text-align: center;
}

.lb-err-msg {
  margin: 0;
  font-size: 0.929rem;
  line-height: 1.5;
  overflow-wrap: anywhere;
}

.lb-err-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 32px;
  padding: 0 12px;
  color: #fff;
  background: rgba(255, 255, 255, 0.16);
  border: 1px solid rgba(255, 255, 255, 0.24);
  border-radius: var(--radius-ctrl);
  cursor: pointer;
}

.lb-err-btn:hover {
  background: rgba(255, 255, 255, 0.26);
}

@keyframes lb-spin {
  to {
    transform: rotate(360deg);
  }
}

@media (max-width: 640px) {
  .lb-head {
    padding: env(safe-area-inset-top, 0px) calc(8px + env(safe-area-inset-right, 0px)) 0
      calc(10px + env(safe-area-inset-left, 0px));
  }

  /* M2-9：手机 375px 宽度下已支持双指捏合与双击缩放，收起 +/-/100% 释放文件名可读空间 */
  .lb-zoom-ctl {
    display: none;
  }

  .lb-btn {
    min-width: 40px;
    height: 40px;
  }

  .lb-nav {
    width: 38px;
    height: 38px;
  }

  .lb-nav.prev {
    left: 8px;
  }

  .lb-nav.next {
    right: 8px;
  }
}
</style>
