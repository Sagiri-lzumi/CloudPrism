<!--
  PreviewPanel.vue —— 预览面板（对照 WindowsPy preview_panel.py）。
  选中文件后按类别分流：video/audio → 令牌流内嵌播放器；image → 代理
  URL 直显；text → fetch 同源渲染（代理已带 CORS 头）；其余/目录 → 信息
  页 + 下载/解密导出动作。头部固定信息行；底部安全兜底保留「导出到本地
  用系统播放器」路径（URL 吊销与组件卸载时回收 token）。

  ⚠️ 不变量：本组件由 FilesView 以 `v-if` 条件渲染（检查器可收起），因此
  **挂载时 sel 可能已有值** —— 签发 URL 的 watch 必须带 `immediate: true`。
  详见下方 watch 处的注释；去掉它会让「首次选中」永远不出预览。
-->
<script setup lang="ts">
import {computed, onBeforeUnmount, ref, watch} from 'vue'
import {ui, mediaUrl, revoke, downloadSel, exportSel, selectEntry} from '../lib/store'
import {fmtSize} from '../lib/format'
import {kindOf, KIND_ICON} from '../lib/media'
import Icon from '../components/fluent/Icon.vue'
import Button from '../components/fluent/Button.vue'
import PrimaryButton from '../components/fluent/PrimaryButton.vue'
import ProgressBar from '../components/fluent/ProgressBar.vue'
import MediaPlayer, {type SubtitleSource} from '../components/layout/MediaPlayer.vue'
import ImageLightbox from '../components/ImageLightbox.vue'
import {ApiCode, unwrap} from '../lib/api'

const sel = computed(() => ui.sel)

// 类别派生：目录一律 other（信息页）；文件按扩展名
const isDir = computed(() => !!sel.value?.isDir)
const kind = computed(() => (sel.value && !isDir.value ? kindOf(sel.value.display) : 'other'))

/** 当前目录下所有图片条目，供全屏看图 Lightbox 左右切换。 */
const imageEntries = computed(() =>
  (ui.entries ?? []).filter((e) => !e.isDir && kindOf(e.display) === 'image'),
)
const curImageIndex = computed(() => {
  const cur = sel.value
  if (!cur || kind.value !== 'image') return -1
  return imageEntries.value.findIndex((e) => e.remote === cur.remote)
})
const lightboxOpen = ref(false)

// 锁库/断开连接时主动关闭看图灯箱，避免遮罩滞留或陷入无限加载态
watch(
  () => !!ui.snap?.connected,
  (conn) => {
    if (!conn) lightboxOpen.value = false
  },
)

function stepImage(delta: -1 | 1) {
  const idx = curImageIndex.value
  const list = imageEntries.value
  if (idx < 0 || !list.length) return
  const next = list[idx + delta]
  if (next) selectEntry(next)
}

/* ------------------------------------------------ 代理 URL 生命周期 */

/** 当前签发的预览 URL（图片/文本/PDF/媒体共用；签发即记账，更换时吊销） */
const url = ref('')
/** 同目录自动匹配到的外挂字幕源（视频专属；更换时吊销其 /s/ 令牌） */
const subtitle = ref<SubtitleSource | null>(null)
/** 文本预览内容与状态（textLoaded 区分「拉取中」与「0 字节空文件」） */
const text = ref('')
const textLoaded = ref(false)
const textErr = ref('')
/** 加载中（图片/媒体等待代理响应，文本等待正文拉取完成） */
const loading = ref(false)
const loadErr = ref('')

// 代际：快速切换条目时旧 URL 请求/吊销不串台；textAbort 及时中止在途文本下载
let urlGen = 0
let curUrl = ''
let curSubUrl = ''
let textAbort: AbortController | null = null

/** 在当前目录中寻找与视频同名的外挂加密字幕（.vtt 优先于 .srt，兼容 .zh/.chs 语言后缀）。 */
function findCompanionSubtitle(videoDisplay: string) {
  const dot = videoDisplay.lastIndexOf('.')
  if (dot <= 0) return null
  const stem = videoDisplay.slice(0, dot).toLowerCase()
  const list = ui.entries ?? []
  const candidates = list.filter((x) => {
    if (x.isDir) return false
    const low = x.display.toLowerCase()
    if (!low.endsWith('.vtt') && !low.endsWith('.srt')) return false
    const subStem = low.slice(0, low.lastIndexOf('.'))
    return subStem === stem || subStem.startsWith(stem + '.')
  })
  if (!candidates.length) return null
  candidates.sort((a, b) => {
    const aVtt = a.display.toLowerCase().endsWith('.vtt') ? 0 : 1
    const bVtt = b.display.toLowerCase().endsWith('.vtt') ? 0 : 1
    return aVtt - bVtt
  })
  return candidates[0]
}

watch(sel, async (e) => {
  const gen = ++urlGen
  textAbort?.abort()
  textAbort = null
  url.value = ''
  text.value = ''
  textLoaded.value = false
  textErr.value = ''
  loadErr.value = ''
  subtitle.value = null
  if (kind.value !== 'image') lightboxOpen.value = false
  loading.value = true
  // 回收上一枚媒体令牌与字幕令牌
  if (curUrl) void revoke(curUrl).catch(() => {})
  curUrl = ''
  if (curSubUrl) void revoke(curSubUrl).catch(() => {})
  curSubUrl = ''
  // 非预览类文件（如压缩包/exe 等）不需要签发流式代理令牌，避免白拉远端文件头
  if (!e || isDir.value || kind.value === 'other') {
    loading.value = false
    return
  }
  try {
    const u = await mediaUrl(e)
    if (gen !== urlGen) {
      void revoke(u).catch(() => {})
      return
    }
    url.value = u
    curUrl = u
    if (kind.value === 'text') {
      await loadText(u, gen)
      if (gen === urlGen) loading.value = false
    } else {
      if (kind.value === 'video') void loadCompanionSub(e.display, gen)
      loading.value = false
    }
  } catch (err) {
    const apiErr = unwrap(err)
    if (gen !== urlGen) return
    loading.value = false
    loadErr.value = apiErr.code === ApiCode.Locked ? '' : apiErr.message
  }
}, {immediate: true})

/** 异步为视频签发同目录外挂加密字幕的 /s/ 令牌（失败静默降级）。 */
async function loadCompanionSub(videoDisplay: string, gen: number) {
  const subEntry = findCompanionSubtitle(videoDisplay)
  if (!subEntry) return
  try {
    const su = await mediaUrl(subEntry)
    if (gen !== urlGen) {
      void revoke(su).catch(() => {})
      return
    }
    curSubUrl = su
    subtitle.value = {
      label: subEntry.display,
      url: su,
      isSrt: subEntry.display.toLowerCase().endsWith('.srt'),
    }
  } catch {
    /* 字幕加载失败不打断视频播放 */
  }
}

/** 文本预览拉取上限：2MiB 够预览任何常规文本；PDF 有 PDF_INLINE_MAX，
 *  文本此前没有 —— resp.text() 会把 500MB 日志整个拉进内存。 */
const TEXT_FETCH_MAX = 2 * 1024 * 1024

/** 文本预览：走代理 URL fetch（Go 侧已带 Access-Control-Allow-Origin）。
 *  流式读取、封顶即停，并绑定 AbortController 在切文件或卸载时立即断开连接。 */
async function loadText(u: string, gen: number) {
  const ctrl = new AbortController()
  textAbort = ctrl
  try {
    const resp = await fetch(u, {signal: ctrl.signal})
    if (gen !== urlGen) return
    if (!resp.ok) {
      textErr.value = `读取失败（HTTP ${resp.status}）`
      return
    }
    const reader = resp.body?.getReader()
    if (!reader) {
      // 无流式 API 的极端环境：退回全量读（行为同旧实现）
      const raw = await resp.text()
      if (gen !== urlGen) return
      text.value = raw
      textLoaded.value = true
      return
    }
    const chunks: Uint8Array[] = []
    let got = 0
    let capped = false
    for (;;) {
      const {done, value} = await reader.read()
      if (done) break
      chunks.push(value)
      got += value.byteLength
      if (gen !== urlGen) {
        void reader.cancel()
        return
      }
      if (got >= TEXT_FETCH_MAX) {
        capped = true
        void reader.cancel()
        break
      }
    }
    const buf = new Uint8Array(got)
    let off = 0
    for (const c of chunks) {
      buf.set(c, off)
      off += c.byteLength
    }
    if (gen !== urlGen) return
    text.value = new TextDecoder().decode(buf)
    // 触顶要显式标注：否则用户会把「前半份文件」当成完整内容
    if (capped) text.value += `\n\n……（文件过大，仅拉取前 ${Math.floor(TEXT_FETCH_MAX / 1024 / 1024)}MiB 预览；完整内容请下载）……`
    textLoaded.value = true
  } catch {
    if (ctrl.signal.aborted || gen !== urlGen) return
    textErr.value = '文本拉取失败（网络或解码错误）'
  } finally {
    if (textAbort === ctrl) textAbort = null
  }
}

function onImgErr() {
  if (url.value) loadErr.value = '图片解码失败'
}

/* ------------------------------------------------------------------ PDF */

/**
 * M2-10：判断当前环境是否适合内嵌 iframe 渲染 PDF。
 * 手机端（Android Chrome / 微信 WebView / iOS Safari）普遍不支持 iframe 内嵌 PDF 多页滚动，
 * 强塞 iframe 只会呈现空白或下载拦截；此时直接展示干净卡片并提供「在新标签页打开」主操作。
 */
const inlinePdfSupported = computed(() => {
  if (typeof navigator === 'undefined') return true
  if (navigator.pdfViewerEnabled === false) return false
  if (typeof window !== 'undefined' && window.matchMedia) {
    if (window.matchMedia('(hover: none) and (pointer: coarse)').matches) return false
  }
  return true
})

/** 媒体播放失败后原地重新签发预览令牌重试（M2-8）。 */
async function retryPreview() {
  const e = sel.value
  if (!e || isDir.value) return
  const gen = ++urlGen
  textAbort?.abort()
  textAbort = null
  loadErr.value = ''
  text.value = ''
  textLoaded.value = false
  textErr.value = ''
  loading.value = true
  if (curUrl) void revoke(curUrl).catch(() => {})
  curUrl = ''
  url.value = ''
  try {
    const u = await mediaUrl(e)
    if (gen !== urlGen) {
      void revoke(u).catch(() => {})
      return
    }
    url.value = u
    curUrl = u
    if (kind.value === 'text') await loadText(u, gen)
  } catch (err) {
    if (gen !== urlGen) return
    loadErr.value = unwrap(err).message
  } finally {
    if (gen === urlGen) loading.value = false
  }
}

/**
 * PDF「新窗口打开」：为新标签额外获取一次服务端流令牌引用计数（锁库时由 RevokeAll 统一回收），
 * 防止原标签切换选中其他文件时把新窗口正在阅读的 PDF 令牌提前吊销导致 404。
 */
async function openPdfTab() {
  const e = sel.value
  if (!e || !url.value) return
  // 在用户点击同步栈内先打开空白标签并切断 opener，避免 await 之后调用 window.open 被浏览器弹窗策略拦截
  const w = window.open('', '_blank')
  if (w) w.opener = null
  const fallback = url.value
  try {
    const tabUrl = await mediaUrl(e).catch(() => fallback)
    if (!tabUrl) {
      w?.close()
      return
    }
    if (w && !w.closed) w.location.replace(tabUrl)
    else window.open(tabUrl, '_blank', 'noopener')
  } catch {
    w?.close()
  }
}

// 超大文本只保留首尾各若干行，避免长文档拖垮渲染
const TEXT_LIMIT = 400_000
const textShown = computed(() => {
  if (text.value.length <= TEXT_LIMIT) return text.value
  return (
    text.value.slice(0, TEXT_LIMIT) +
    `\n\n……（内容过长，已截断显示前 ${Math.floor(TEXT_LIMIT / 1000)}K 字符）……`
  )
})

onBeforeUnmount(() => {
  urlGen++ // 阻止在途请求回写
  textAbort?.abort()
  textAbort = null
  if (curUrl) void revoke(curUrl).catch(() => {})
  curUrl = ''
  if (curSubUrl) void revoke(curSubUrl).catch(() => {})
  curSubUrl = ''
})

/* ------------------------------------------------------- 展示派生 */

// 面板头部标题：展示名（目录/文件一致）
const title = computed(() => sel.value?.display ?? '')
const metaKind = computed(() => (isDir.value ? '目录' : {video: '视频', audio: '音频', image: '图片', text: '文本', pdf: 'PDF', other: '文件'}[kind.value]))
const meta = computed(() => {
  const e = sel.value
  if (!e) return ''
  const size = isDir.value ? '' : fmtSize(e.size)
  // 文件名加密开启时，e.remote 是密文路径，不应直接裸露在信息栏里
  const pathPart = ui.snap?.filenameEnc ? '' : e.remote
  return [metaKind.value, size, pathPart].filter(Boolean).join(' · ')
})

// 图片可预览类别专用图标（信息页大头像）
const bigIcon = computed(() => (isDir.value ? 'folder' : KIND_ICON[kind.value]))

// 该类别本应能内嵌预览。用于区分末尾兜底分支的两种语义：
// 「这个类型不支持」是能力事实，「本该能预览却没拿到 URL」是故障 —— 两者
// 文案绝不能混用，后者若沿用前者的措辞，会把 bug 伪装成设计取舍。
const previewable = computed(() => ['video', 'audio', 'image', 'text', 'pdf'].includes(kind.value))

const leadText = computed(() => {
  if (isDir.value) return '这是一个文件夹'
  return previewable.value ? '预览未能加载' : '此类型不支持内嵌预览'
})
</script>

<template>
  <aside class="cp-preview">
    <!-- 欢迎态（无选中）：与「未连接」「无任务」「空目录」统一走全局
         .empty-state + .plate 空态规范（layout.css） -->
    <div v-if="!sel" class="empty-state">
      <span class="plate"><Icon name="photo" :size="32" /></span>
      <p class="lead">选择文件以预览</p>
      <p class="sub">单击左侧文件即可查看；媒体文件在此内嵌播放</p>
    </div>

    <template v-else>
      <!-- 固定信息头：图标 + 名称 + 元信息。
           手机端多一个「返回列表」钮（≤640px 才显示）：此时预览是全屏浮层，
           需要显式退出入口，否则只能靠进目录/锁库等副作用才能收回列表。 -->
      <header class="head">
        <button
          type="button"
          class="head-back"
          title="返回列表"
          aria-label="返回列表"
          @click="selectEntry(null)"
        >
          <Icon name="close" :size="18" />
        </button>
        <span class="head-icon"><Icon :name="bigIcon" :size="20" /></span>
        <div class="head-text">
          <h2 class="name" :title="title">{{ title }}</h2>
          <p class="meta" :title="meta">{{ meta }}</p>
        </div>
        <button
          v-if="url && kind === 'image'"
          type="button"
          class="head-act"
          title="全屏看图（缩放 / 左右切换）"
          @click="lightboxOpen = true"
        >
          <Icon name="full_screen" :size="16" />
        </button>
      </header>

      <!-- 正文分流 -->
      <div class="body">
        <!-- 加载骨架 -->
        <div v-if="loading && !url" class="center">
          <div class="ring"><ProgressBar indeterminate /></div>
        </div>

        <!-- 签发/解码失败：显式报错 + 下载兜底 -->
        <div v-else-if="loadErr" class="center err-line">
          <p>{{ loadErr }}</p>
          <Button icon="download" @click="downloadSel">下载</Button>
        </div>

        <!-- 视频 / 音频：令牌流内嵌播放器（remote 用于记忆续播，subtitle 为自动匹配的加密字幕） -->
        <MediaPlayer
          v-else-if="url && (kind === 'video' || kind === 'audio')"
          :url="url"
          :display="sel.display"
          :kind="kind === 'audio' ? 'audio' : 'video'"
          :remote="sel.remote"
          :subtitle="subtitle"
          @download="downloadSel"
          @retry="retryPreview"
        />

        <!-- 图片：代理 URL 直显；单击/双击可进入全屏 Lightbox 缩放与同目录切换 -->
        <div v-else-if="url && kind === 'image'" class="center img-stage">
          <img
            class="img clickable"
            :src="url"
            alt=""
            title="点击全屏看图"
            @click="lightboxOpen = true"
            @error="onImgErr"
          />
        </div>

        <!-- 文本：fetch 后纯文本渲染（区分拉取中与 0 字节空文件） -->
        <div v-else-if="kind === 'text'" class="txt-wrap">
          <div v-if="loading && !textLoaded && !textErr" class="center">
            <div class="ring"><ProgressBar indeterminate /></div>
          </div>
          <div v-else-if="textErr" class="center err-line">
            <p>{{ textErr }}</p>
          </div>
          <div v-else-if="textLoaded && !text" class="center">
            <p class="sub2">空文本文件（0 字节）</p>
          </div>
          <pre v-else-if="textLoaded" class="txt">{{ textShown }}</pre>
          <div v-else-if="!url && !loading" class="center"><p>无法读取文本</p></div>
        </div>

        <!-- PDF：桌面端支持内嵌 iframe；移动端/无内置阅读器环境走干净卡片，避免空白黑洞（M2-10） -->
        <div v-else-if="url && kind === 'pdf'" class="pdf-wrap">
          <template v-if="inlinePdfSupported">
            <iframe class="pdf" :src="url" :title="`PDF 预览：${sel.display}`" />
            <div class="pdf-foot">
              <Button icon="view" @click="openPdfTab">新窗口打开</Button>
              <Button icon="download" @click="downloadSel">下载</Button>
            </div>
          </template>
          <div v-else class="center">
            <Icon name="document" :size="56" class="dim" />
            <p class="lead2">PDF 文档</p>
            <p class="sub2">移动浏览器推荐使用系统阅读器在新标签页全屏翻阅或直接下载。</p>
            <div class="actions">
              <PrimaryButton icon="view" @click="openPdfTab">在新标签页打开</PrimaryButton>
              <Button icon="download" @click="downloadSel">下载</Button>
            </div>
          </div>
        </div>

        <!-- 目录 / 不支持内嵌预览 / 载荷缺失（三种语义由 leadText 分流） -->
        <div v-else class="center">
          <Icon :name="bigIcon" :size="56" class="dim" />
          <p class="lead2">{{ leadText }}</p>
          <p class="sub2" v-if="!isDir">
            {{ ui.isLocal ? '可直接下载，或解密导出后用本地应用打开。' : '可直接下载到当前设备查看。' }}
          </p>
          <div v-if="!isDir" class="actions">
            <Button icon="download" @click="downloadSel">下载</Button>
            <Button v-if="ui.isLocal" icon="share" @click="exportSel">解密导出</Button>
          </div>
        </div>
      </div>

      <!-- 全屏看图 Lightbox（切图拉取新 URL 期间保持开启，传入 loadErr 避免失败时无限旋转） -->
      <ImageLightbox
        :open="lightboxOpen && kind === 'image'"
        :url="url"
        :error="loadErr"
        :display="title"
        :index="curImageIndex"
        :total="imageEntries.length"
        :has-prev="curImageIndex > 0"
        :has-next="curImageIndex >= 0 && curImageIndex < imageEntries.length - 1"
        @close="lightboxOpen = false"
        @prev="stepImage(-1)"
        @next="stepImage(1)"
        @download="downloadSel"
      />
    </template>
  </aside>
</template>

<style scoped>
.cp-preview {
  display: flex;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
  /* 检查器是「面板」而不是「页面」：用 --surface 与列表的 --bg-page 拉开一层，
     左侧补一条分隔线界定边界（此前它是常驻右栏，与列表同底、无边界感，
     整窗看起来就是"一大片空"）。
     桌面态刻意**不用**玻璃：它在这里是网格的第二列，背后是静态窗口底色 ——
     毛玻璃在纯静态底上既看不出效果、又要为大面积区域付逐帧模糊的开销。
     玻璃只加在 ≤640px 的浮层态（见文件末尾），那里它才真的压在内容之上。 */
  background: var(--surface);
  border-left: 1px solid var(--divider);
}

/* 欢迎态样式已改为复用全局 .empty-state / .plate（layout.css），
   本页不再自己实现一套（原先 .welcome 与全局空态是两份平行实现，
   图标 44px vs 72px 圆盘、文字层级也不一致）。 */

/* ---- 信息头 ---- */
.head {
  display: flex;
  align-items: center;
  gap: 10px;
  min-height: 56px;
  padding: 8px 16px;
  border-bottom: 1px solid var(--divider);
}

.head-icon {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 36px;
  height: 36px;
  color: var(--accent);
  background: var(--accent-soft);
  border-radius: var(--radius-ctrl);
}

.head-text {
  flex: 1;
  min-width: 0;
}

.head-act {
  flex: none;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 32px;
  color: var(--text2);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl);
  cursor: pointer;
}

.head-act:hover {
  background: color-mix(in srgb, var(--text) 8%, transparent);
  color: var(--accent);
}

.name {
  margin: 0;
  font-size: 0.929rem; /* 13px */
  font-weight: 600;
  color: var(--heading);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.meta {
  margin: 2px 0 0;
  font-size: 0.786rem;
  color: var(--text2);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

/* ---- 正文区 ---- */
.body {
  position: relative;
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
}

.center {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 8px;
  padding: 16px;
  overflow: auto;
}

.center .ring {
  width: 160px;
}

.img {
  max-width: 100%;
  max-height: 100%;
  object-fit: contain;
  user-select: none;
}

.img.clickable {
  cursor: zoom-in;
}

.dim {
  color: var(--text2);
}

.lead2 {
  margin: 4px 0 0;
  font-size: 1rem;
  font-weight: 600;
  color: var(--heading);
}

.sub2 {
  margin: 0;
  font-size: 0.857rem;
  color: var(--text2);
}

.actions {
  display: flex;
  gap: 8px;
  margin-top: 8px;
}

/* 错误行（红字 + 操作） */
.err-line {
  color: var(--err);
  font-size: 0.857rem;
}

.err-line p {
  margin: 0 0 6px;
  overflow-wrap: anywhere;
  text-align: center;
}

/* 文本预览区：等宽滚动 */
.txt-wrap {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  overflow: auto;
  background: var(--surface);
}

.txt {
  flex: 1;
  margin: 0;
  padding: 14px 16px;
  font-family: Consolas, "Cascadia Mono", "Courier New", monospace;
  font-size: 0.857rem;
  line-height: 1.6;
  color: var(--text);
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}

/* ---- PDF 内嵌阅读器 ----
   正文区是 flex:1 + min-height:0 的列容器，iframe 必须显式吃掉剩余高度：
   iframe 的默认高度是 150px 内联盒，不写 flex 就会被压成一条缝。
   浏览器内建 UI（工具条/页面底）由阅读器自己画，配色跟随系统而非本应用主题，属预期。 */
.pdf-wrap {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
}

.pdf {
  flex: 1;
  min-height: 0;
  width: 100%;
  border: none;
  background: var(--surface-2);
}

.pdf-foot {
  flex: none;
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 8px;
  padding: 8px 12px calc(8px + env(safe-area-inset-bottom, 0px));
  border-top: 1px solid var(--divider);
}

/* ---- 手机端「返回列表」钮 ----
   桌面预览是常驻右栏，没有"退出"概念，故此钮默认不渲染；仅 ≤640px
   （预览被 FilesView 切成全屏浮层）时显形，作为收起浮层的显式入口。 */
.head-back {
  display: none;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 40px;
  height: 40px;
  margin-right: 2px;
  color: var(--text2);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl);
}

.head-back:hover {
  background: color-mix(in srgb, var(--text) 8%, transparent);
  color: var(--accent);
}

@media (max-width: 640px) {
  .head-back {
    display: inline-flex;
  }

  /* 浮层下信息头压扁一点，给正文留高度 */
  .head {
    min-height: 52px;
    padding: 6px 10px;
  }

  /* ≤640px 时本面板被 FilesView 切成全屏浮层（position:absolute; inset:0），
     这时它压在文件列表之上 —— 玻璃在这里才真的有东西可糊。
     底色与模糊都写在本组件里（FilesView 那份已交出 background，避免两处各写一遍）。 */
  .cp-preview {
    background: var(--glass-view);
    backdrop-filter: blur(var(--glass-blur)) saturate(var(--glass-sat));
  }
}

</style>
