<!--
  ImageLightbox.vue —— 全屏看图浮层（缩放 / 拖拽平移 / 旋转 / 同目录上下张切换）。
  接入 lib/modalStack 全局模态栈：Esc 仅关闭最顶层浮层，不与向导/确认框冲突。
-->
<script setup lang="ts">
import {computed, nextTick, onBeforeUnmount, ref, watch} from 'vue'
import {isTopModal, popModal, pushModal} from '../lib/modalStack'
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

function onPointerDown(e: PointerEvent) {
  if (scale.value <= 1) return
  panning.value = true
  panStartX = e.clientX
  panStartY = e.clientY
  panBaseX = tx.value
  panBaseY = ty.value
  ;(e.currentTarget as HTMLElement)?.setPointerCapture?.(e.pointerId)
}

function onPointerMove(e: PointerEvent) {
  if (!panning.value) return
  tx.value = panBaseX + (e.clientX - panStartX)
  ty.value = panBaseY + (e.clientY - panStartY)
}

function onPointerUp() {
  panning.value = false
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

watch(
  () => props.open,
  (open) => {
    if (open) {
      imgErr.value = false
      panning.value = false
      resetTransform()
      opener = (document.activeElement as HTMLElement | null) ?? null
      depth.value = pushModal(modalId)
      window.addEventListener('keydown', onKey)
      void nextTick(() => {
        if (props.open) rootEl.value?.focus()
      })
    } else {
      panning.value = false
      window.removeEventListener('keydown', onKey)
      popModal(modalId)
      // depth 故意不复位：离场淡出期间保持原层级，与 ModalShell 一致
      if (opener && document.contains(opener)) opener.focus()
      opener = null
    }
  },
  {immediate: true},
)

onBeforeUnmount(() => {
  window.removeEventListener('keydown', onKey)
  popModal(modalId)
  if (opener && document.contains(opener)) opener.focus()
  opener = null
})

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
            <button type="button" class="lb-btn" title="缩小 (-)" @click="zoomBy(-0.25)">
              <Icon name="zoom_out" :size="16" />
            </button>
            <button type="button" class="lb-btn lb-pct" title="复位 1:1 (0)" @click="resetTransform">
              {{ Math.round(scale * 100) }}%
            </button>
            <button type="button" class="lb-btn" title="放大 (+)" @click="zoomBy(0.25)">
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
          @click.self="emit('close')"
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
  height: 48px;
  padding: 0 16px;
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
  padding: 20px;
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
    padding: 0 8px;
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
