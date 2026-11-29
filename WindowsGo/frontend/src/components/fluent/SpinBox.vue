<!--
  SpinBox.vue —— 数值步进器（qfw SpinBox 对应物，含单位后缀）。
  视觉：LineEdit 同款 32px 容器，右侧上下步进钮叠排；
  clamp 到 [min,max]；滚轮在容器上悬停时可步进。
-->
<script setup lang="ts">
import {ref, watch} from 'vue'

const props = withDefaults(
  defineProps<{
    modelValue?: number
    min?: number
    max?: number
    step?: number
    /** 单位后缀（如 " MB"），只读展示 */
    suffix?: string
    disabled?: boolean
    /** 空输入框宽度（px），默认 64 容纳 3 位整数 */
    width?: number
  }>(),
  {modelValue: 0, min: 0, max: 100, step: 1, suffix: '', disabled: false, width: 64},
)

const emit = defineEmits<{
  'update:modelValue': [v: number]
  /** 值稳定后（步进/失焦/回车）通知，用于立即落盘 */
  change: [v: number]
}>()

const dirty = ref(String(props.modelValue))
const focused = ref(false)

// 外部（父级重置/配置重载）改值时同步进输入框；正在输入时不抢，
// 失焦 normalize 会自行收敛
watch(
  () => props.modelValue,
  (v) => {
    if (!focused.value) dirty.value = String(v)
  },
)

// clamp 后上抛；返回值供 change 用
function commit(raw: number): number {
  const v = Math.min(props.max, Math.max(props.min, raw))
  dirty.value = String(v)
  // 值没变就不发事件：change 的语义是「值稳定且变了」，调用方按它落盘，
  // 同值重发等于写两遍（此前的 @change+@blur 双触发同病）
  if (v === props.modelValue) return v
  emit('update:modelValue', v)
  emit('change', v)
  return v
}

function stepBy(delta: number) {
  if (props.disabled) return
  commit((props.modelValue ?? 0) + delta * props.step)
}

function onInput(e: Event) {
  dirty.value = (e.target as HTMLInputElement).value
}

// 失焦/回车时把文本按数值解析（空串或非整数回退到 modelValue，防止空串误变成 0/min）
function normalize() {
  const raw = dirty.value.trim()
  if (!raw) {
    dirty.value = String(props.modelValue)
    return
  }
  const n = Number(raw)
  commit(Number.isInteger(n) ? n : props.modelValue)
}

function onBlur() {
  focused.value = false
  normalize()
}

function onWheel(e: WheelEvent) {
  if (props.disabled) return
  e.preventDefault() // 防页面滚动（设置页滚动容器）
  stepBy(e.deltaY < 0 ? 1 : -1)
}

defineExpose({commit})
</script>

<template>
  <div class="cp-spinbox" :class="{disabled}" :style="{width: width + 'px'}" @wheel="onWheel">
    <input
      class="field"
      :value="dirty"
      :disabled="disabled"
      inputmode="numeric"
      @input="onInput"
      @keydown.enter.prevent="normalize"
      @focus="focused = true"
      @blur="onBlur"
    />
    <span v-if="suffix" class="suffix">{{ suffix }}</span>
    <span class="steppers">
      <button type="button" tabindex="-1" :disabled="disabled" @click="stepBy(1)">
        <svg class="step-ic" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round">
          <path d="m18 15-6-6-6 6" />
        </svg>
      </button>
      <button type="button" tabindex="-1" :disabled="disabled" @click="stepBy(-1)">
        <svg class="step-ic" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round">
          <path d="m6 9 6 6 6-6" />
        </svg>
      </button>
    </span>
  </div>
</template>

<style scoped>
.cp-spinbox {
  position: relative;
  display: inline-flex;
  align-items: center;
  height: 32px;
  background: var(--surface);
  border: 1px solid var(--stroke);
  border-radius: var(--radius-ctrl);
  transition: border-color var(--dur-fast) var(--ease);
}

.cp-spinbox:focus-within {
  border-color: var(--accent);
}

.field {
  flex: 1;
  min-width: 0;
  height: 100%;
  padding: 0 8px 0 10px;
  font-family: inherit;
  font-size: 0.857rem;
  color: var(--text);
  background: transparent;
  border: none;
  outline: none;
}

.cp-spinbox.disabled {
  opacity: 0.4;
}

.suffix {
  flex: none;
  padding-right: 2px;
  font-size: 0.857rem;
  color: var(--text2);
}

.steppers {
  display: flex;
  flex-direction: column;
  flex: none;
  width: 18px;
  height: 100%;
  border-left: 1px solid var(--stroke);
}

.steppers button {
  display: flex;
  flex: 1;
  align-items: center;
  justify-content: center;
  padding: 0;
  color: var(--text2);
  background: transparent;
  border: none;
}

.steppers button:hover:not(:disabled) {
  color: var(--text);
  background: color-mix(in srgb, var(--text) 8%, transparent);
}

.steppers button:disabled {
  opacity: 0.4;
}

/* 步进图标：内联 svg 撑满 button，flex center 已保证居中（绕开 Icon 组件） */
.step-ic {
  width: 10px;
  height: 10px;
  overflow: visible;
}
</style>
