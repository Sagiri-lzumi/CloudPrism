<!--
  RoundMenu.vue —— 弹出菜单（qfw RoundMenu 对应物：下拉与右键共用）。
  行为：open 时按 anchor 元素定位（下方优先、越界翻向），点击条目上抛
  index 并关闭；点外部 / Esc / 滚动关闭。Teleport 到 body 顶层。
-->
<script setup lang="ts">
import {computed, nextTick, onBeforeUnmount, ref, watch} from 'vue'
import Icon from './Icon.vue'

const props = withDefaults(
  defineProps<{
    open: boolean
    /** 锚点元素（getBoundingClientRect 定位）；与 position 二选一 */
    anchor: HTMLElement | null
    /** 光标坐标（右键/更多钮菜单用）：提供时优先于 anchor，菜单在鼠标处弹出 */
    position?: {x: number; y: number} | null
    items: {
      /** 条目文案（divider 项忽略） */
      label?: string
      /** 前置图标（可选） */
      icon?: string
      disabled?: boolean
      /** 危险操作条目（文字/图标转语义红） */
      danger?: boolean
      /** 条目分组（渲染分隔线，忽略其它字段） */
      divider?: boolean
    }[]
    /** 上方留白（px） */
    gap?: number
  }>(),
  {anchor: null, position: null, gap: 4},
)

const emit = defineEmits<{
  select: [index: number]
  close: []
}>()

const pos = ref({left: 0, top: 0})
const menu = ref<HTMLElement>()

// 定位是 open + anchor + position 的派生状态，三者任何一个变都要重算：
// 只盯 open 的话，「菜单已打开时在另一处右键/点另一个下拉钮」位置不跟随
// （调用方曾试图用 open=false;open=true 同步连写强制重弹，同一 tick 内的
// 中间值不会触发 watcher，是死代码）。菜单先渲染再量（v-if + nextTick 保证）。
watch(
  () => [props.open, props.position, props.anchor] as const,
  async ([open]) => {
    if (!open) return
    await nextTick()
    const el = menu.value
    if (!el) return
    // 用 offsetWidth/offsetHeight 测量：pop 入场动画带 scale(.96)，
    // getBoundingClientRect 会测到缩放后的偏小值，导致定位偏低/溢出
    const mw = el.offsetWidth
    const mh = el.offsetHeight
    // 锚点基准点：光标坐标（右键/更多）优先，其次锚点元素（下拉）
    let baseX: number
    let baseY: number
    let baseH = 0
    if (props.position) {
      baseX = props.position.x
      baseY = props.position.y
    } else if (props.anchor) {
      const a = props.anchor.getBoundingClientRect()
      baseX = a.left
      baseY = a.top
      baseH = a.height
    } else {
      return // 无锚点不定位
    }
    // 默认基准点下方弹出；空间不足翻到上方（优先按可视视口高度计算，适配手机动态地址栏）
    const vh = window.visualViewport?.height ?? innerHeight
    const vw = window.visualViewport?.width ?? innerWidth
    let top = baseY + baseH + props.gap
    if (top + mh > vh) top = baseY - props.gap - mh
    // 双向钳位：菜单必须完整落在视口内（防底部被裁）
    top = Math.max(4, Math.min(top, vh - mh - 4))
    const left = Math.max(4, Math.min(baseX, vw - mw - 4))
    pos.value = {left, top}
  },
)

function pick(i: number) {
  if (props.items[i].disabled) return
  emit('select', i)
  emit('close')
}

function onDocDown(e: PointerEvent) {
  const target = e.target as Node | null
  if (!target) return
  // 点击菜单内部不关（条目点击走 pick）；下拉锚点模式点击锚点按钮自身交给按钮 click 切换，
  // 避免 capture 阶段先关、随后 click 又重开导致按钮永远收不起菜单
  if (menu.value?.contains(target)) return
  if (!props.position && props.anchor?.contains(target)) return
  emit('close')
}

function onKey(e: KeyboardEvent) {
  if (e.key !== 'Escape') return
  // 阻止继续传播：菜单底下压着模态时（如 FolderPicker/MessageBox 内引入
  // 下拉），一次 Esc 会连同底层模态一起关掉 —— Esc 只该关最上层
  e.stopPropagation()
  e.preventDefault()
  emit('close')
}

watch(
  () => props.open,
  (open) => {
    if (open) {
      window.addEventListener('pointerdown', onDocDown, true)
      window.addEventListener('keydown', onKey, true)
      window.addEventListener('blur', onDocBlur)
      // 滚动/缩放时收起：菜单为 fixed 定位，外部容器滚动后继续悬浮会脱离锚点
      window.addEventListener('scroll', onDocScroll, true)
      window.addEventListener('resize', onDocResize)
    } else {
      window.removeEventListener('pointerdown', onDocDown, true)
      window.removeEventListener('keydown', onKey, true)
      window.removeEventListener('blur', onDocBlur)
      window.removeEventListener('scroll', onDocScroll, true)
      window.removeEventListener('resize', onDocResize)
    }
  },
)

function onDocBlur() {
  emit('close') // 窗口失焦（如切系统任务）即收起菜单
}

// 外部滚动时收起（菜单内容自身内部滚动除外，避免长菜单一滚就关）
function onDocScroll(e: Event) {
  if (e.target instanceof Node && menu.value?.contains(e.target)) return
  emit('close')
}

function onDocResize() {
  emit('close')
}

onBeforeUnmount(() => {
  window.removeEventListener('pointerdown', onDocDown, true)
  window.removeEventListener('keydown', onKey, true)
  window.removeEventListener('blur', onDocBlur)
  window.removeEventListener('scroll', onDocScroll, true)
  window.removeEventListener('resize', onDocResize)
})

const menuStyle = computed(() => ({left: pos.value.left + 'px', top: pos.value.top + 'px'}))
</script>

<template>
  <Teleport to="body">
    <Transition name="pop">
      <div
        v-if="open"
        ref="menu"
        class="cp-menu"
        :style="menuStyle"
        role="menu"
        @click.stop
        @contextmenu.prevent
      >
        <template v-for="(item, i) in items" :key="i">
          <div v-if="item.divider" class="sep"></div>
          <button
            v-else
            type="button"
            class="item"
            :class="{danger: item.danger, disabled: item.disabled}"
            role="menuitem"
            :disabled="item.disabled"
            @click="pick(i)"
          >
            <Icon v-if="item.icon" :name="item.icon" :size="16" class="item-icon" />
            <span class="item-label">{{ item.label }}</span>
          </button>
        </template>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
.cp-menu {
  position: fixed;
  z-index: var(--z-menu);
  min-width: 140px;
  max-height: min(320px, calc(100dvh - 24px - env(safe-area-inset-bottom, 0px)));
  overflow-y: auto;
  overscroll-behavior: contain;
  padding: 4px;
  /* view 档玻璃：菜单压在文件网格/列表之上，毛玻璃在这里最直观。
     菜单是 Teleport 到 body 的，backdrop-filter 建的 containing block 不会劫持定位。
     inset 高光发丝线补在阴影之前：浅色主题下 --stroke-card 是透明的，
     没有这条线，玻璃菜单的顶边就"缺一口气"。 */
  background: var(--glass-view);
  backdrop-filter: blur(var(--glass-blur)) saturate(var(--glass-sat));
  border: 1px solid var(--stroke-card);
  border-radius: var(--radius-card); /* 与卡片/弹层圆角口径一致 */
  box-shadow: var(--shadow-pop), inset 0 1px 0 var(--glass-edge);
}

.item {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  height: 32px;
  padding: 0 10px;
  font-family: inherit;
  font-size: 0.857rem;
  color: var(--text);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl); /* 与菜单容器/控件的圆角口径一致（原为一次性 4px） */
  text-align: left;
  transition: background var(--dur-fast) var(--ease), transform var(--dur-fast) var(--ease-spring);
}

.item:hover:not(:disabled) {
  background: color-mix(in srgb, var(--text) 8%, transparent);
}

/* 按压：只缩不缩进 —— 条目撑满菜单内宽，任何横向位移都会被菜单的
   overflow/圆角边界切掉一角。 */
.item:active:not(:disabled) {
  background: color-mix(in srgb, var(--text) 12%, transparent);
  transform: scale(.985);
}

.item.danger {
  color: var(--err);
}

.item.disabled {
  opacity: 0.4;
}

.item-icon {
  color: var(--text); /* v15 加深：text2→text，菜单图标对比度更高 */
}

.item.danger .item-icon {
  color: var(--err);
}

.sep {
  height: 1px;
  margin: 4px 8px;
  background: var(--divider);
}

.item-label {
  flex: 1;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

/* M2-13：触屏设备增大菜单项点按高度，降低误触率 */
@media (hover: none) and (pointer: coarse) {
  .item {
    height: 42px;
    padding: 0 12px;
    font-size: 0.929rem;
  }
}
</style>
