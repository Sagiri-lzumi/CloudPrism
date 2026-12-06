<!--
  GridCard.vue —— 网格模式条目卡（操作带 22px + 缩略图面 + 名称）。
  图片条目异步请求加密缩略图（/t/ 令牌）；**视频条目异步抽中心帧当封面**
  （/s/ 令牌 + 离屏 <video>，见 lib/videoCover.ts），两者都在退出视口卸载时
  回收（令牌吊销 / objectURL revoke），防注册表被大量浏览撑满（ErrTooManyTokens）。
  目录与其余文件显示类别占位图标。

  布局约束（历史修复，勿回退）：⋯ 与多选勾选角标落在**顶部操作带**内的空白里，
  不压在缩略图上；多选角标仅批量态（≥2）显示，单选只靠整卡高亮。

  上传占位态（props.upload 有值）：这是一个「正在上传」的乐观条目，服务端还没有
  它 —— 不取缩略图/封面（还没传上去，取也是 404）、不出 ⋯/勾选角标、不响应点击与
  右键（所有动作都还没有对象）。够大的文件在缩略图面正中压一个圆环进度（见 store 的
  UPLOAD_RING_MIN）。

  视觉：缩略图放在一层浅色"承托面"（.thumb）上，尺寸不一的图片有了统一的
  落位边界，网格看起来才整齐；卡片 hover 抬升 2px + 微放大（transform，不参与排版，
  所以网格不会整体抖一下 —— 位移只发生在这一张卡上，邻居不重排）。

  视频封面与图片**刻意走不同的 object-fit**：图片 contain（不能裁掉内容），
  视频帧 cover（帧本身就是满幅画面，contain 会留出难看的黑边）。
-->
<script setup lang="ts">
import {computed, onBeforeUnmount, onMounted, ref, watch} from 'vue'
import type {appstate} from '../types/appstate'
import {thumbUrl, revoke, ui, multiRemotes} from '../lib/store'
import {kindOf, KIND_ICON} from '../lib/media'
import {fmtSize, fmtDur} from '../lib/format'
import {requestVideoCover, type CoverHandle} from '../lib/videoCover'
import Icon from '../components/fluent/Icon.vue'
import ProgressRing from '../components/fluent/ProgressRing.vue'

const props = defineProps<{
  entry: appstate.FileEntry
  /** 有值 = 该卡是「上传中」占位（见文件头注释） */
  upload?: {ratio: number | null; showRing: boolean}
  /** 移动端/批量多选模式（M2-4）：常显勾选圈，点选直接切换选中态 */
  selectMode?: boolean
}>()

const emit = defineEmits<{
  select: [ev: MouseEvent, e: appstate.FileEntry]
  open: [e: appstate.FileEntry]
  /** 上下文菜单：单对象载荷避免 Vue 编译器在组件事件上丢掉闭包变量 */
  ctx: [payload: {ev: MouseEvent; entry: appstate.FileEntry}]
  /** 触屏长按 480ms 进入多选模式 */
  longpress: [e: appstate.FileEntry]
  /** 取消本条上传占位 */
  cancelUpload: []
}>()

const up = computed(() => props.upload ?? null)

// 触屏长按手势（仅 touch 指针触发，滑动超过 10px 立即取消，不干扰正常滚动）
let lpTimer: ReturnType<typeof setTimeout> | null = null
let lpSuppressTimer: ReturnType<typeof setTimeout> | null = null
let lpStartX = 0
let lpStartY = 0
let suppressNextClick = false

function clearLongPress() {
  if (lpTimer) {
    clearTimeout(lpTimer)
    lpTimer = null
  }
}

function clearSuppressClick() {
  suppressNextClick = false
  if (lpSuppressTimer) {
    clearTimeout(lpSuppressTimer)
    lpSuppressTimer = null
  }
}

function armSuppressClick() {
  clearSuppressClick()
  suppressNextClick = true
  // 兜底自动复位：部分移动浏览器长按后因手势取消/菜单中断不会派发后续 click，防吞掉下次轻触
  lpSuppressTimer = setTimeout(() => {
    suppressNextClick = false
    lpSuppressTimer = null
  }, 900)
}

function onTouchPointerDown(ev: PointerEvent) {
  if (up.value || ev.pointerType !== 'touch') return
  if ((ev.target as HTMLElement | null)?.closest?.('button')) return
  clearLongPress()
  clearSuppressClick()
  lpStartX = ev.clientX
  lpStartY = ev.clientY
  lpTimer = setTimeout(() => {
    lpTimer = null
    armSuppressClick()
    try {
      navigator.vibrate?.(12)
    } catch {
      /* ignore */
    }
    emit('longpress', props.entry)
  }, 480)
}

function onTouchPointerMove(ev: PointerEvent) {
  if (!lpTimer) return
  if (Math.hypot(ev.clientX - lpStartX, ev.clientY - lpStartY) > 10) {
    clearLongPress()
  }
}

// 占位态下所有条目动作都不可用（还没有远端对象可操作）
function onSelect(ev: MouseEvent) {
  if (up.value) return
  if (suppressNextClick) {
    clearSuppressClick()
    return
  }
  emit('select', ev, props.entry)
}

function onOpen() {
  if (up.value) return
  emit('open', props.entry)
}

function onCtx(ev: MouseEvent) {
  if (up.value) return
  emit('ctx', {ev, entry: props.entry})
}

const isImg = computed(() => !props.entry.isDir && kindOf(props.entry.display) === 'image')
const isVideo = computed(() => !props.entry.isDir && kindOf(props.entry.display) === 'video')
const thumb = ref('')
/** 视频封面：本地 objectURL（由抽帧 Blob 造，非令牌 URL） */
const cover = ref('')
/** 封面时长（秒；0 = 容器没报时长，不画胶囊） */
const coverDur = ref(0)
const fail = ref(false)
const loading = ref(false)
// 图片解码完成后才淡入：缩略图是异步取的，直接挂上去会出现"从空白突然砸出
// 一张图"的跳变；淡入让网格的加载过程看起来是渐次填满的。
const imgLoaded = ref(false)

const cardEl = ref<HTMLElement | null>(null)
let disposed = false
let mediaTriggered = false
let mediaGen = 0
let observer: IntersectionObserver | null = null
/** 抽帧任务句柄：卸载或条目内容变化时 cancel，避免排队中的任务白跑一趟 */
let coverTask: CoverHandle | null = null

/** 释放当前卡片持有的缩略图令牌与视频封面 Blob URL。 */
function releaseMedia() {
  mediaGen++
  coverTask?.cancel()
  coverTask = null
  if (thumb.value) {
    void revoke(thumb.value).catch(() => {})
    thumb.value = ''
  }
  if (cover.value) {
    URL.revokeObjectURL(cover.value)
    cover.value = ''
  }
  coverDur.value = 0
  imgLoaded.value = false
  fail.value = false
  loading.value = false
}

function triggerMediaLoad() {
  if (disposed || mediaTriggered || up.value) return
  mediaTriggered = true
  if (isImg.value) void loadThumb()
  else if (isVideo.value) void loadCover()
}

// 同名文件覆盖上传后 remote 不变但 size 变化（FilesView 的 v-for key 为 remote，组件会复用），
// 此时必须吊销旧令牌/旧封面并重拉，否则卡片永久停留在旧缩略图。
watch(
  () => [props.entry.remote, props.entry.size] as const,
  ([nextRemote, nextSize], [prevRemote, prevSize]) => {
    if (nextRemote === prevRemote && nextSize === prevSize) return
    if (up.value || !mediaTriggered) return
    releaseMedia()
    if (isImg.value) void loadThumb()
    else if (isVideo.value) void loadCover()
  },
)

onMounted(() => {
  if (up.value || (!isImg.value && !isVideo.value)) return
  // 使用 IntersectionObserver 按视口懒加载（提前 240px 预载）：大目录下避免一次
  // 涌入上百个缩略图/视频封面请求打满带宽或令牌上限。
  if (typeof IntersectionObserver !== 'undefined' && cardEl.value) {
    observer = new IntersectionObserver(
      (entries) => {
        if (entries.some((e) => e.isIntersecting)) {
          observer?.disconnect()
          observer = null
          triggerMediaLoad()
        }
      },
      {rootMargin: '240px 0px'},
    )
    observer.observe(cardEl.value)
  } else {
    triggerMediaLoad()
  }
})

async function loadThumb() {
  const gen = mediaGen
  loading.value = true
  try {
    const u = await thumbUrl(props.entry.remote)
    if (disposed || gen !== mediaGen) {
      void revoke(u).catch(() => {}) // 卸载或已刷新后才返回的令牌直接吊销
      return
    }
    thumb.value = u
  } catch {
    if (!disposed && gen === mediaGen) fail.value = true
  } finally {
    if (!disposed && gen === mediaGen) loading.value = false
  }
}

/**
 * 视频封面：抽中心帧（细节与降级策略见 lib/videoCover.ts）。
 * 失败**不置 fail**：没有封面是正常结局（容器不支持等），卡片安静地显示类别
 * 图标即可 —— 显示成错误态会把「浏览器解不了这个容器」误报成「文件坏了」。
 */
async function loadCover() {
  const gen = mediaGen
  loading.value = true
  const task = requestVideoCover(props.entry)
  coverTask = task
  try {
    const out = await task.promise
    if (disposed || gen !== mediaGen) return
    cover.value = URL.createObjectURL(out.blob)
    coverDur.value = out.duration
  } catch {
    /* 见上方注释：保持类别图标 */
  } finally {
    if (!disposed && gen === mediaGen) loading.value = false
  }
}

function onThumbErr() {
  // 缩略图解码失败：吊销令牌并清空 URL，让错误图标分支接管 —— 此前只置
  // fail，但 img 分支条件（thumb 非空）仍成立，红色错误图标永远走不到
  if (thumb.value) void revoke(thumb.value).catch(() => {})
  thumb.value = ''
  fail.value = true
}

onBeforeUnmount(() => {
  disposed = true
  clearLongPress()
  clearSuppressClick()
  observer?.disconnect()
  observer = null
  releaseMedia()
})

// 图标位内容：目录=folder；图片=缩略图/加载中/占位；其它=类别图标
const placeholderIcon = computed(() =>
  props.entry.isDir ? 'folder' : KIND_ICON[kindOf(props.entry.display)],
)

// 是否处于选择集（多选成员或当前单选，决定整卡高亮）
function isSel(e: appstate.FileEntry): boolean {
  return multiRemotes.value.has(e.remote) // O(1)：每张卡渲染都查，不能 some
}

// 多选批量态（≥2 项）：此时勾选角标才出现；单选仅靠 .gc.sel 整卡高亮
//（v17：去掉单选常驻左上角蓝点的观感问题）
const multiMode = computed(() => ui.multi.length > 1)

/* ---- 元信息与类型徽标 ----
   网格卡过去只有文件名，扫一眼得不到任何决策信息（多大？什么类型？）。
   徽标取扩展名大写（≤5 字符，更长一律归「文件」防撑破胶囊）；
   元信息行：文件显示大小、目录显示「文件夹」。 */
const extLabel = computed(() => {
  if (props.entry.isDir) return ''
  const n = props.entry.display
  const i = n.lastIndexOf('.')
  if (i <= 0 || i === n.length - 1) return ''
  const ext = n.slice(i + 1).toUpperCase()
  return ext.length <= 5 ? ext : '文件'
})

const metaLabel = computed(() => (props.entry.isDir ? '文件夹' : fmtSize(props.entry.size)))

// 视频封面解码失败时先释放 Blob URL 再清空，防止内存泄漏
function onCoverErr() {
  if (cover.value.startsWith('blob:')) {
    try {
      URL.revokeObjectURL(cover.value)
    } catch {
      /* 忽略已释放的 URL */
    }
  }
  cover.value = ''
}
</script>

<template>
  <!-- 右键必须 .stop：FilesView 的条目区 .zone 也挂了 contextmenu（空白区弹菜单），
       它在 DOM 上是本卡的祖先。只 .prevent 不 .stop 时事件会继续冒泡到 .zone，
       那里无条件 openCtx(ev, undefined) 把 ctxEntry 覆盖成 null ⇒ 右键条目最终弹的
       是「空白区菜单」，条目动作菜单等于失效（实测：右键卡片与右键列表行都只弹
       「新建文件夹/上传文件…/上传文件夹…/刷新」）。⋯ 按钮的 @click.stop 同理。 -->
  <figure
    ref="cardEl"
    class="gc"
    :class="{sel: isSel(entry), up: !!up}"
    @click="onSelect"
    @dblclick="onOpen"
    @pointerdown="onTouchPointerDown"
    @pointermove="onTouchPointerMove"
    @pointerup="clearLongPress"
    @pointercancel="clearLongPress"
    @contextmenu.prevent.stop="onCtx"
  >
    <!-- 顶部操作带 22px：⋯ 在此，不压缩略图；多选模式或批量态（≥2）显示勾选角标；
         上传占位态在右上角提供取消钮。 -->
    <div class="gc-head">
      <span
        v-if="!up && (selectMode || (isSel(entry) && multiMode))"
        class="gc-check"
        :class="{empty: !isSel(entry)}"
        aria-hidden="true"
      >
        <Icon v-if="isSel(entry)" name="check" :size="11" class="gc-check-ic" />
      </span>
      <button
        v-if="up"
        type="button"
        class="gc-more up-cancel"
        title="取消上传"
        @click.stop="emit('cancelUpload')"
      >
        <Icon name="cancel" :size="12" />
      </button>
      <button
        v-else
        type="button"
        class="gc-more"
        title="更多操作（与右键菜单一致）"
        @click.stop="onCtx"
      >
        <Icon name="more" :size="14" />
      </button>
    </div>
    <!-- 缩略图承托面：统一落位边界，图片按 contain 内嵌不裁切 -->
    <div class="thumb">
      <template v-if="entry.isDir">
        <Icon name="folder" :size="52" class="ic dir" />
      </template>
      <img
        v-else-if="!up && thumb"
        :src="thumb"
        class="img"
        :class="{in: imgLoaded}"
        alt=""
        draggable="false"
        @load="imgLoaded = true"
        @error="onThumbErr"
      />
      <!-- 视频封面（抽中心帧）：与图片同用 .img，但 object-fit 换 cover。
           解码失败就当没有封面（清空 src 落到下面的占位图标分支），
           不要走 fail —— 那会显示成红色错误图标，把「容器不支持」说成「文件坏了」。 -->
      <img
        v-else-if="!up && cover"
        :src="cover"
        class="img cover in"
        alt=""
        draggable="false"
        @error="onCoverErr"
      />
      <Icon v-else-if="!up && loading" name="sync" :size="28" class="ic spin" />
      <Icon v-else :name="placeholderIcon" :size="44" class="ic" :class="{err: fail}" />

      <!-- 视频标识：封面只是抽出来的一帧静止画面，没有播放角标与时长胶囊，
           用户分不清「这是视频」还是「这是一张图」。
           两者都是**绝对定位** —— 条件渲染的元素绝不能裸参与 .thumb 的 flex 排版，
           否则它们一出现就把中间的 img 挤偏（见 .up-ring 同一处理，本项目踩过多次）。 -->
      <template v-if="!up && cover">
        <span class="play" aria-hidden="true"><Icon name="play" :size="15" /></span>
        <span v-if="coverDur > 0" class="dur">{{ fmtDur(coverDur) }}</span>
      </template>

      <!-- 类型徽标：缩略图面右上角（绝对定位，不参与 flex 排版，
           与视频时长胶囊右下错开）。恒白字 + 恒黑罩：要压在任意画面上可读，
           故与播放角标同取 --scrim-media，不随主题变化。 -->
      <span v-if="!up && extLabel" class="ext" aria-hidden="true">{{ extLabel }}</span>

      <!-- 上传进度圆环：只给够大的文件画（小文件瞬间完成，画了反而闪） -->
      <ProgressRing
        v-if="up && up.showRing"
        class="up-ring"
        :ratio="up.ratio"
        :size="52"
      />
    </div>
    <figcaption class="cap">
      <span class="name" :title="entry.display">{{ entry.display }}</span>
      <!-- 上传占位态不显示大小（服务端还没有它），给「上传中…」状态文案 -->
      <span class="meta">{{ up ? '上传中…' : metaLabel }}</span>
    </figcaption>
  </figure>
</template>

<style scoped>
.gc {
  position: relative;
  display: flex;
  flex-direction: column;
  align-items: stretch; /* 操作带/缩略图面/名称撑满宽度 */
  gap: 2px;
  /* 宽度由父级网格列决定（.grid 的 auto-fill 列宽）：卡片是网格的直接子项，
     用 100% 填满列，避免出现"列 148 / 卡 110"这种各写各的错配 */
  width: 100%;
  padding: 0;
  margin: 0;
  /* v1.01：半透玻璃卡面（--glass-card，无 backdrop-filter —— 逐卡模糊的滚动
     代价不可接受，环境光透过微微上色即是玻璃片观感）；描边随主题走
     stroke-card（浅色透明靠明度差、深色极淡白兜底）。 */
  border: 1px solid var(--stroke-card);
  background: var(--glass-card);
  /* 玻璃厚度：上沿一条 --glass-edge 内嵌高光发丝线，光从上方来的暗示 */
  box-shadow: inset 0 1px 0 var(--glass-edge);
  border-radius: var(--radius-card);
  cursor: default;
  user-select: none;
  overflow: hidden; /* 圆角裁剪内部面 */
  /* 入场：v-for 换键（换目录/上传新增）重建即触发。动画挂在常驻类自身 ——
     不挂 *-enter-active：本类已带 130ms 的基础 transition，Vue 的过渡时长
     判定会把 enter 类上更长的动画在 130ms 处截断（ModalShell.vue 顶部注释
     实测过的失效路径）。10Hz 帧只整组替换同键数组 ⇒ patch 不重建 ⇒ 不重播。 */
  animation: card-in var(--dur-spring) var(--ease-spring);
  /* 错峰淡入（--i 由 FilesView 的 v-for 注入）：delay 全部由 --dur 运算，
     reduced-motion 把 token 压到 1ms 时错峰归零。 */
  animation-delay: min(calc(var(--i, 0) * var(--dur) * .1), calc(var(--dur) * .8));
  transition: background var(--dur-fast) var(--ease), border-color var(--dur-fast) var(--ease),
    box-shadow var(--dur-fast) var(--ease), transform var(--dur-fast) var(--ease-spring);
}

@keyframes card-in {
  from { opacity: 0; transform: translateY(10px) scale(.96); }
  to { opacity: 1; transform: none; }
}

/* hover：抬 3px + 微放大 + 浮起阴影，过冲曲线让它"弹"起来一下。
   位移/缩放全在 transform 上，不参与排版 —— 所以「网格整体抖一下」并不会发生，
   动的是这一张卡自己（早前版本曾因为担心抖动而完全不做位移，那是把
   「transform 不重排」和「改变尺寸」混为一谈了）。
   z-index 抬到 --z-raise：否则抬升后会被后序兄弟盖住半张。
   v1.01 幅度加深一档（-2px/1.012 → -3px/1.015，hover 底色混在玻璃卡面上）。 */
.gc:hover:not(.up) {
  background: color-mix(in srgb, var(--text) 6%, var(--glass-card));
  box-shadow: var(--shadow-card), inset 0 1px 0 var(--glass-edge);
  transform: translateY(-3px) scale(1.015);
  z-index: var(--z-raise);
}

/* 按压：收回去一点点，给"点到了"的触感 */
.gc:active:not(.up) {
  transform: translateY(0) scale(.985);
}

/* 选中态：accent-soft 底 + accent 描边 + 一圈极淡外环（三重强化，
   在浅色与深色下都能一眼分辨） */
.gc.sel {
  background: var(--accent-soft);
  border-color: var(--accent);
  box-shadow: 0 0 0 3px var(--accent-softer), inset 0 1px 0 var(--glass-edge);
}

/* 上传占位（乐观条目）：不可交互，视觉上比真条目轻一档 —— 它在等真实条目
   把它替换掉，抢眼反而会让人以为已经传完。 */
.gc.up {
  cursor: default;
}

.gc.up .name {
  opacity: 0.65;
}

.gc.up .thumb {
  background: color-mix(in srgb, var(--text) 3%, transparent);
}

/* 圆环压在缩略图面正中：绝对定位 + inset:0 + margin:auto，
   与同层的占位图标解耦（否则两者会并排排开）。 */
.up-ring {
  position: absolute;
  inset: 0;
  margin: auto;
}

/* 顶部操作带 22px：徽章/⋯ 落在里面，不压在缩略图上 */
.gc-head {
  position: relative;
  flex: none;
  height: 22px;
}

/* 选中勾选角标（仅多选批量态显示，见 multiMode）：绝对定位在 header 左上，
   圆形 accent 底 + 白对勾 + surface 描边圈；单选不显示，靠 .gc.sel 高亮 */
.gc-check {
  position: absolute;
  top: 3px;
  left: 6px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 16px;
  height: 16px;
  background: var(--accent);
  border-radius: 50%;
  z-index: var(--z-raise);
  box-shadow: 0 0 0 1.5px var(--surface), 0 1px 2px rgba(0, 0, 0, 0.2);
}

.gc-check-ic {
  color: var(--text-on-accent);
}

.gc-check.empty {
  background: color-mix(in srgb, var(--surface) 85%, transparent);
  border: 1.5px solid var(--stroke);
  box-shadow: none;
}

.gc-more.up-cancel {
  opacity: 0.85;
}

/* 更多按钮：header 右上角；hover/选中时显半透 surface 底 */
.gc-more {
  position: absolute;
  top: 3px;
  right: 6px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 18px;
  height: 18px;
  color: var(--text2);
  background: transparent;
  border: none;
  border-radius: 50%;
  opacity: 0;
  transition: opacity var(--dur-fast) var(--ease), color var(--dur-fast) var(--ease),
    background var(--dur-fast) var(--ease);
}

.gc:hover .gc-more,
.gc.sel .gc-more,
.gc-more:focus-visible {
  opacity: 1;
}

.gc-more:hover {
  color: var(--accent);
  background: color-mix(in srgb, var(--surface) 85%, transparent);
}

/* 缩略图承托面：一层比卡片略深的浅色面，给所有条目一个统一的"落位框"；
   宽高比不一的图片按 contain 内嵌，不会被裁掉，也不会把网格撑得参差。
   盒子取 4:3 而非正方形：照片与截图以 3:2 / 4:3 为主，方形盒会让它们上下各留
   一大块空，缩略图看起来"很小、很飘"；4:3 把留白压到最小，同时仍能容纳竖图。 */
.thumb {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  aspect-ratio: 4 / 3;
  margin: 0 6px 3px; /* 左右内缩 6px：承托面比卡片窄一圈，形成层次 */
  overflow: hidden;
  /* 内层面圆角略小于外卡（--radius-card = 12），嵌套才自然 */
  border-radius: 10px;
  background: color-mix(in srgb, var(--text) 4%, transparent);
}

/* 类别图标（裸 Icon，随 text2/accent/err 着色）；
   overflow visible + border-box 固定尺寸，防浏览器渲染下被裁切 */
.ic {
  color: var(--text2);
  overflow: visible;
  box-sizing: border-box;
}

.ic.dir {
  color: var(--accent);
}

.ic.err {
  color: var(--err);
}

.img {
  width: 100%;
  height: 100%;
  border-radius: 8px;
  object-fit: contain;
  opacity: 0;
  transition: opacity var(--dur) var(--ease);
}

/* 解码完成 → 淡入（由 @load 打标） */
.img.in {
  opacity: 1;
}

/* 视频封面：帧画面按 cover 铺满承托面（图片那份是 contain，方向相反，别混）。
   理由：帧本身就是 3:2/16:9 的满幅画面，contain 会在 4:3 的承托面里留出黑边，
   看起来像"图很小、周围一圈空"。 */
.img.cover {
  object-fit: cover;
}

/* 播放角标：绝对定位 + inset:0 + margin:auto 居中（与 .up-ring 同一套写法）。
   **不要**靠 flex 对齐来居中绝对定位子元素 —— 那依赖静态位置，行为不稳定。 */
.play {
  position: absolute;
  inset: 0;
  margin: auto;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 30px;
  height: 30px;
  /* 恒白图标 + 恒黑罩：压在任意一帧画面上都必须可读，故刻意不随主题变化
     （与 MediaPlayer 的控件底同源，见 theme.css 的 --scrim-media 注释） */
  color: #fff;
  background: var(--scrim-media);
  border-radius: 50%;
  box-shadow: 0 1px 3px rgba(0, 0, 0, .3);
  pointer-events: none;
}

/* 时长胶囊：右下角，与播放角标同一套恒定配色 */
.dur {
  position: absolute;
  right: 5px;
  bottom: 5px;
  padding: 1px 5px;
  font-size: 0.714rem;
  line-height: 1.3;
  color: #fff;
  background: var(--scrim-media);
  border-radius: var(--radius-round);
  font-variant-numeric: tabular-nums;
  pointer-events: none;
}

.spin {
  animation: gcspin 1.2s linear infinite;
}

@keyframes gcspin {
  to {
    transform: rotate(360deg);
  }
}

/* 说明区：名称（两行截断）+ 元信息行；底距让卡片呼吸 */
.cap {
  width: 100%;
  padding: 2px 6px 8px;
  text-align: center;
}

.name {
  max-height: 2.7em; /* 两行截断 */
  font-size: 0.786rem;
  line-height: 1.35;
  color: var(--text);
  overflow: hidden;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow-wrap: anywhere;
}

/* 元信息行：大小 / 「文件夹」。比名称再低一档，tabular-nums 让大小数字对齐 */
.meta {
  display: block;
  margin-top: 2px;
  font-size: 0.679rem;
  line-height: 1.3;
  color: var(--text2);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

/* 类型徽标：缩略图面右上角胶囊（绝对定位 + 恒黑罩，同 .dur 一套配色） */
.ext {
  position: absolute;
  top: 5px;
  right: 5px;
  padding: 1px 5px;
  font-size: 0.643rem;
  font-weight: 700;
  letter-spacing: 0.04em;
  line-height: 1.4;
  color: #fff;
  background: var(--scrim-media);
  border-radius: 5px;
  pointer-events: none;
}

.gc.sel .name {
  color: var(--accent);
  font-weight: 600;
}

/* ---- 触摸设备：hover 缺失下的可见性与命中区 ----
   .gc-more 原为 hover/sel 才显形，触摸下会永久隐形（手机上拿不到改名/删除
   入口）→ 常显；18px 命中区远小于手指，放大到 28px。 */
@media (hover: none) and (pointer: coarse) {
  .gc-head {
    height: 32px;
  }

  .gc-check {
    top: 8px;
  }

  .gc-more {
    top: 2px;
    opacity: 1;
    width: 28px;
    height: 28px;
  }
}

/* ---- 手机：列宽由 .grid 放大，缩略图面同步加高更好认图 ---- */
@media (max-width: 640px) {
  .gc-head {
    height: 32px;
  }

  .gc-check {
    top: 8px;
  }

  .gc-more {
    top: 2px;
    width: 28px;
    height: 28px;
  }

  .thumb {
    height: 124px;
    border-radius: var(--radius-card);
  }

  .img {
    max-width: 100%;
    max-height: 124px;
  }
}

</style>