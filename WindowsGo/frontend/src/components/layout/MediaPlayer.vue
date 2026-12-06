<!--
  MediaPlayer.vue —— 令牌化解密流的自绘播放器（预览面板内嵌）。
  明文仅在浏览器与 Go 代理内存中流动，绝不落盘。
  能力：播放/暂停、缓冲进度条、进度拖动、全屏、倍速（0.5x~2x）、键盘快捷键
  （Space/左右/上下/F/M/[/]）、记忆续播、外挂同目录加密字幕（.srt/.vtt）。
-->
<script setup lang="ts">
import {computed, nextTick, onBeforeUnmount, onMounted, ref, watch} from 'vue'
import {fmtDur} from '../../lib/format'
import {hasOpenModal} from '../../lib/modalStack'
import {ui} from '../../lib/store'
import Icon from '../fluent/Icon.vue'

export interface SubtitleSource {
  label: string
  url: string
  isSrt: boolean
}

const props = withDefaults(
  defineProps<{
    /** 代理播放 URL（Preview.MediaURL 签发） */
    url: string
    /** 远端展示名（信息行与锁屏 MediaSession 用） */
    display: string
    /** 媒体类别：audio 走原生 <audio> 后台可播，video 走 <video> */
    kind?: 'video' | 'audio'
    /** 远端路径（密文相对路径），记忆续播 localStorage key；空则不落盘 */
    remote?: string
    /** 同目录匹配到的加密外挂字幕（.vtt / .srt），可为空 */
    subtitle?: SubtitleSource | null
  }>(),
  {kind: 'video'},
)

const emit = defineEmits<{
  download: []
  retry: []
}>()

const isAudio = computed(() => props.kind === 'audio')
const isCoarseTouch =
  typeof window !== 'undefined' &&
  typeof window.matchMedia === 'function' &&
  window.matchMedia('(hover: none) and (pointer: coarse)').matches

const container = ref<HTMLElement | null>(null)
const v = ref<HTMLMediaElement | null>(null)
// 续播 seek 监听器的摘除钩子：切源/卸载时撤销未触发监听，防旧闭包持有废弃元素
let seekCleanup: (() => void) | null = null
// 记录当前媒体元素真实对应的 remote：切源时必须把旧播放进度写回旧 remote，避免串写到新文件
let activeRemote = ''

const playing = ref(false)
const muted = ref(false)
const ready = ref(false)
const failed = ref(false)
const duration = ref(0)
const current = ref(0)
const bufferedEnd = ref(0)
const dragPos = ref<number | null>(null)
const volume = ref(1)
const isFullscreen = ref(false)

/* ----------------------------------------------------- 倍速播放 */

const RATES = [0.5, 0.75, 1, 1.25, 1.5, 2] as const
const RATE_KEY = 'cp.video.rate'
const playbackRate = ref<number>(loadSavedRate())
const rateMenuOpen = ref(false)

function loadSavedRate(): number {
  try {
    const raw = Number(localStorage.getItem(RATE_KEY))
    if (RATES.includes(raw as (typeof RATES)[number])) return raw
  } catch {
    /* ignore */
  }
  return 1
}

function setRate(r: number) {
  playbackRate.value = r
  rateMenuOpen.value = false
  if (v.value) v.value.playbackRate = r
  try {
    localStorage.setItem(RATE_KEY, String(r))
  } catch {
    /* ignore */
  }
  showHud(`倍速 ${r}x`)
}

function stepRate(dir: 1 | -1) {
  const idx = RATES.indexOf(playbackRate.value as (typeof RATES)[number])
  const nextIdx = Math.min(RATES.length - 1, Math.max(0, (idx >= 0 ? idx : 2) + dir))
  setRate(RATES[nextIdx])
}

/* ----------------------------------------------------- 瞬时 HUD 提示 */

const hudText = ref('')
let hudTimer: ReturnType<typeof setTimeout> | null = null

function showHud(text: string) {
  hudText.value = text
  if (hudTimer) clearTimeout(hudTimer)
  hudTimer = setTimeout(() => {
    hudText.value = ''
    hudTimer = null
  }, 1100)
}

/* ----------------------------------------------------- 外挂加密字幕 */

const subBlobUrl = ref('')
const subEnabled = ref(true)
let subGen = 0
let subAbort: AbortController | null = null

/** 把常见 SRT 字幕转为浏览器原生可渲染的 WebVTT 格式。 */
function srtToVtt(srt: string): string {
  const clean = srt.replace(/^\uFEFF/, '').replace(/\r\n?/g, '\n')
  // 将 "00:01:02,345 --> 00:01:05,678" 的逗号毫秒转换为点号
  const body = clean.replace(/(\d{2}:\d{2}:\d{2}),(\d{3})/g, '$1.$2')
  return 'WEBVTT\n\n' + body
}

function applyTrackMode() {
  const el = v.value
  if (!el || !el.textTracks) return
  for (let i = 0; i < el.textTracks.length; i++) {
    el.textTracks[i].mode = subEnabled.value ? 'showing' : 'hidden'
  }
}

function toggleSubtitle() {
  subEnabled.value = !subEnabled.value
  applyTrackMode()
  showHud(subEnabled.value ? '字幕：开启' : '字幕：关闭')
}

watch(
  () => props.subtitle,
  async (sub) => {
    const gen = ++subGen
    subAbort?.abort()
    subAbort = null
    if (subBlobUrl.value) {
      URL.revokeObjectURL(subBlobUrl.value)
      subBlobUrl.value = ''
    }
    if (!sub?.url) return
    const ctrl = new AbortController()
    subAbort = ctrl
    try {
      const resp = await fetch(sub.url, {signal: ctrl.signal})
      if (!resp.ok || gen !== subGen) return
      const raw = await resp.text()
      if (gen !== subGen) return
      const vtt = sub.isSrt ? srtToVtt(raw) : raw.replace(/^\uFEFF/, '')
      subBlobUrl.value = URL.createObjectURL(new Blob([vtt], {type: 'text/vtt;charset=utf-8'}))
      await nextTick()
      if (gen !== subGen) return
      applyTrackMode()
    } catch {
      /* 外挂字幕读取失败或已中止时静默降级，不干扰视频播放 */
    } finally {
      if (subAbort === ctrl) subAbort = null
    }
  },
  {immediate: true},
)

/* ----------------------------------------------------- 中央播放钮显隐 */

// M2-8：触屏无 hover 指针，初始暂停态即展示中央播放钮，避免黑屏无提示
const showCtrl = ref(isCoarseTouch)
const CTRL_HIDE_MS = 2500
let ctrlTimer: ReturnType<typeof setTimeout> | null = null

function pokeCtrl() {
  showCtrl.value = true
  if (ctrlTimer) clearTimeout(ctrlTimer)
  // 粗指针触屏下暂停态保持中央播放钮常显，桌面端定时淡出
  if (!isCoarseTouch) {
    ctrlTimer = setTimeout(() => {
      if (!playing.value) showCtrl.value = false
    }, CTRL_HIDE_MS)
  }
}

function onMediaLeave() {
  if (!isCoarseTouch) showCtrl.value = false
  rateMenuOpen.value = false
  if (ctrlTimer) {
    clearTimeout(ctrlTimer)
    ctrlTimer = null
  }
}

/** 外部点击关闭倍速弹层（触屏无 pointerleave，点任意空白区即收起）。 */
function onDocPointerDown(ev: PointerEvent) {
  if (!rateMenuOpen.value) return
  const target = ev.target as HTMLElement | null
  if (target?.closest?.('.rate-wrap')) return
  rateMenuOpen.value = false
}

/** 同步手机系统锁屏/通知栏媒体控制（MediaSession API，M2-8）。 */
function syncMediaSession() {
  if (typeof navigator === 'undefined' || !('mediaSession' in navigator)) return
  try {
    const ms = navigator.mediaSession
    if (typeof MediaMetadata !== 'undefined') {
      ms.metadata = new MediaMetadata({
        title: props.display || 'CloudPrism 媒体',
        artist: 'CloudPrism',
      })
    }
    ms.playbackState = playing.value ? 'playing' : 'paused'
    ms.setActionHandler('play', () => {
      const el = v.value
      if (el && el.paused) void el.play().catch(() => {})
    })
    ms.setActionHandler('pause', () => {
      v.value?.pause()
    })
    ms.setActionHandler('seekbackward', (d) => seekBy(-(d.seekOffset || 10)))
    ms.setActionHandler('seekforward', (d) => seekBy(d.seekOffset || 10))
    ms.setActionHandler('seekto', (d) => {
      if (typeof d.seekTime === 'number' && v.value) {
        v.value.currentTime = d.seekTime
        current.value = d.seekTime
      }
    })
  } catch {
    /* 部分受限 WebView 不支持全部 action handler 时静默 */
  }
}

function clearMediaSession() {
  if (typeof navigator === 'undefined' || !('mediaSession' in navigator)) return
  try {
    const ms = navigator.mediaSession
    ms.playbackState = 'none'
    for (const act of ['play', 'pause', 'seekbackward', 'seekforward', 'seekto'] as const) {
      ms.setActionHandler(act, null)
    }
  } catch {
    /* ignore */
  }
}

watch(playing, (p) => {
  if (p) {
    showCtrl.value = false
    if (ctrlTimer) {
      clearTimeout(ctrlTimer)
      ctrlTimer = null
    }
    startPosLoop()
  } else {
    if (isCoarseTouch) showCtrl.value = true
    stopPosLoop()
    const el = v.value
    if (el && dragPos.value == null) current.value = el.currentTime
  }
  syncMediaSession()
})

let rafId = 0
function tickPos() {
  rafId = 0
  const el = v.value
  if (el && dragPos.value == null) current.value = el.currentTime
  if (playing.value) rafId = requestAnimationFrame(tickPos)
}
function startPosLoop() {
  if (!rafId) rafId = requestAnimationFrame(tickPos)
}
function stopPosLoop() {
  if (rafId) {
    cancelAnimationFrame(rafId)
    rafId = 0
  }
}

const shownPos = computed(() => dragPos.value ?? current.value)
const playedPct = computed(() => (duration.value > 0 ? Math.min(100, (shownPos.value / duration.value) * 100) : 0))
const bufferedPct = computed(() => (duration.value > 0 ? Math.min(100, (bufferedEnd.value / duration.value) * 100) : 0))

function updateBuffered() {
  const el = v.value
  if (!el || !el.buffered || el.buffered.length === 0) {
    bufferedEnd.value = 0
    return
  }
  const now = el.currentTime
  let end = 0
  for (let i = 0; i < el.buffered.length; i++) {
    const s = el.buffered.start(i)
    const e = el.buffered.end(i)
    if (now >= s - 1 && now <= e + 1) {
      end = Math.max(end, e)
    } else if (e > end && i === el.buffered.length - 1 && end === 0) {
      end = e
    }
  }
  bufferedEnd.value = end
}

/* ----------------------------------------------- 记忆续播（localStorage） */

const RESUME_PREFIX = 'cp.video.resume.'
/** 续播记录条数上限（按写入时间淘汰最旧条目，防长期使用塞满 localStorage） */
const RESUME_MAX = 50
/** 仅播放到 ≥2s 才落盘（避免初始化阶段覆盖） */
const RESUME_MIN = 2
/** 进度写盘节流 5s */
const RESUME_FLUSH_MS = 5000

interface ResumePoint {
  sec: number
  dur: number
}

/** 按当前密库作用域隔离续播键，防止不同密库同相对路径（如 movie.mp4）串用进度。 */
function resumeKey(remote: string): string {
  const scope = [ui.snap?.backendId ?? '', ui.snap?.vaultPath ?? ''].join('|')
  return `${RESUME_PREFIX}${scope}::${remote}`
}

/** 写入前裁剪超限的旧续播条目（按第三段时间戳升序淘汰最旧记录）。 */
function pruneResumeStore(keepKey: string) {
  const entries: Array<{key: string; ts: number}> = []
  for (let i = 0; i < localStorage.length; i++) {
    const k = localStorage.key(i)
    if (!k || !k.startsWith(RESUME_PREFIX) || k === keepKey) continue
    const raw = localStorage.getItem(k) ?? ''
    const ts = Number(raw.split('|')[2] ?? 0)
    entries.push({key: k, ts: Number.isFinite(ts) ? ts : 0})
  }
  if (entries.length < RESUME_MAX) return
  entries.sort((a, b) => a.ts - b.ts)
  const drop = entries.length - (RESUME_MAX - 1)
  for (let i = 0; i < drop; i++) {
    localStorage.removeItem(entries[i].key)
  }
}

function loadResume(remote: string): ResumePoint | null {
  if (!remote) return null
  try {
    const raw = localStorage.getItem(resumeKey(remote))
    if (!raw) return null
    const [s, d] = raw.split('|')
    const sec = Number(s)
    const dur = Number(d ?? 0)
    if (!Number.isFinite(sec) || sec < RESUME_MIN) return null
    return {sec, dur: Number.isFinite(dur) && dur > 0 ? dur : 0}
  } catch {
    return null
  }
}

function saveResume(remote: string, sec: number, dur: number) {
  // 严格校验就绪态与数值有效性：未就绪、解码失败、小于阈值或接近结尾时绝不写入，
  // 防止快切/未加载完成把原有续播进度覆盖成 "0|NaN"。
  if (!remote || !ready.value || failed.value) return
  if (!Number.isFinite(sec) || !Number.isFinite(dur) || dur <= 0) return
  if (sec < RESUME_MIN || sec >= dur - 1) return
  try {
    const key = resumeKey(remote)
    pruneResumeStore(key)
    localStorage.setItem(key, `${sec}|${dur}|${Date.now()}`)
  } catch {
    /* 隐私模式/已满：忽略 */
  }
}

function clearResume(remote: string) {
  if (!remote) return
  try {
    localStorage.removeItem(resumeKey(remote))
  } catch {
    /* ignore */
  }
}

let resumeTimer: ReturnType<typeof setTimeout> | null = null
function flushResume(targetRemote: string = activeRemote) {
  if (resumeTimer) {
    clearTimeout(resumeTimer)
    resumeTimer = null
  }
  const el = v.value
  if (!el || !targetRemote) return
  saveResume(targetRemote, el.currentTime, el.duration)
}
function scheduleSave() {
  if (resumeTimer) return
  resumeTimer = setTimeout(() => {
    resumeTimer = null
    const el = v.value
    if (!el || !activeRemote) return
    if (playing.value) saveResume(activeRemote, el.currentTime, el.duration)
  }, RESUME_FLUSH_MS)
}

/* -------------------------------------------------- 控件与全屏 */

function togglePlay() {
  const el = v.value
  if (!el || failed.value) return
  if (el.paused) void el.play().catch(() => {})
  else el.pause()
}

function seekCommit() {
  if (dragPos.value == null || !v.value) return
  const t = dragPos.value
  v.value.currentTime = t
  current.value = t
  dragPos.value = null
  flushResume()
}

function seekBy(delta: number) {
  const el = v.value
  if (!el || !ready.value || !Number.isFinite(el.duration) || el.duration <= 0) return
  const target = Math.min(el.duration, Math.max(0, el.currentTime + delta))
  el.currentTime = target
  current.value = target
  flushResume()
  showHud(delta > 0 ? `快进 ${delta} 秒` : `快退 ${Math.abs(delta)} 秒`)
}

function toggleMute() {
  if (!v.value) return
  muted.value = !muted.value
  v.value.muted = muted.value
  showHud(muted.value ? '已静音' : `音量 ${Math.round(volume.value * 100)}%`)
}

function adjustVolume(delta: number) {
  const el = v.value
  if (!el) return
  const next = Math.min(1, Math.max(0, Math.round((volume.value + delta) * 20) / 20))
  volume.value = next
  el.volume = next
  muted.value = next === 0
  el.muted = muted.value
  showHud(muted.value ? '已静音' : `音量 ${Math.round(next * 100)}%`)
}

function onVol(e: Event) {
  const el = v.value
  if (!el) return
  volume.value = Number((e.target as HTMLInputElement).value)
  el.volume = volume.value
  muted.value = volume.value === 0
  el.muted = muted.value
}

async function toggleFullscreen() {
  if (isAudio.value) return
  const host = container.value
  const el = v.value as (HTMLVideoElement & {webkitEnterFullscreen?: () => void}) | null
  if (!host) return
  try {
    if (document.fullscreenElement) {
      await document.exitFullscreen()
    } else if (host.requestFullscreen) {
      await host.requestFullscreen()
    } else if (el?.webkitEnterFullscreen) {
      el.webkitEnterFullscreen()
    }
  } catch {
    /* 浏览器策略拒绝全屏时静默 */
  }
}

function onFullscreenChange() {
  isFullscreen.value = document.fullscreenElement === container.value
}

function onWebkitFsBegin() {
  isFullscreen.value = true
}

function onWebkitFsEnd() {
  isFullscreen.value = false
}

function retryLoad() {
  failed.value = false
  ready.value = false
  emit('retry')
  const el = v.value
  if (el && props.url) {
    el.load()
  }
}

// 键盘快捷键：仅在无输入/交互控件聚焦且无弹窗/灯箱遮挡时响应
function onKeyDown(e: KeyboardEvent) {
  if (failed.value || !v.value) return
  if (e.ctrlKey || e.metaKey || e.altKey) return
  const target = e.target as HTMLElement | null
  const tag = target?.tagName
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || tag === 'BUTTON' || tag === 'A') return
  if (target?.isContentEditable || target?.closest?.('[role="button"], [role="menuitem"], [role="switch"]')) return
  // 任一模态或全屏看图灯箱打开时让出键盘，避免空格/方向键误控底层播放器
  if (hasOpenModal()) return

  switch (e.code) {
    case 'Space':
      e.preventDefault()
      togglePlay()
      break
    case 'ArrowLeft':
      e.preventDefault()
      seekBy(-5)
      break
    case 'ArrowRight':
      e.preventDefault()
      seekBy(5)
      break
    case 'ArrowUp':
      e.preventDefault()
      adjustVolume(0.1)
      break
    case 'ArrowDown':
      e.preventDefault()
      adjustVolume(-0.1)
      break
    case 'KeyF':
      e.preventDefault()
      void toggleFullscreen()
      break
    case 'KeyM':
      e.preventDefault()
      toggleMute()
      break
    case 'BracketLeft':
      e.preventDefault()
      stepRate(-1)
      break
    case 'BracketRight':
      e.preventDefault()
      stepRate(1)
      break
  }
}

// 续播 seek 门闩与切源代际：防止 el.load() 初始 currentTime=0 覆盖记忆进度，
// 同时防快切视频 A→B→C 时旧 nextTick 异步续体误操作新视频。
let resumeSeekPending = false
let srcGen = 0

function onMetaReady(e: Event) {
  const el = e.target as HTMLMediaElement
  if (Number.isFinite(el.duration) && el.duration > 0) duration.value = el.duration
  el.playbackRate = playbackRate.value
  ready.value = true
  updateBuffered()
  applyTrackMode()
  syncMediaSession()
}

function onTimeUpdate() {
  if (dragPos.value != null) return
  if (resumeSeekPending) return
  const el = v.value
  if (!el) return
  current.value = el.currentTime
  updateBuffered()
  // 接近末尾（剩 1s 内）→ 清除记忆，下次进入从 0 开始
  if (el.duration > 0 && el.currentTime >= el.duration - 1 && activeRemote) {
    clearResume(activeRemote)
    return
  }
  scheduleSave()
}

function onPause() {
  playing.value = false
  flushResume()
}

function onEnded() {
  playing.value = false
  if (activeRemote) clearResume(activeRemote)
}

function onError() {
  failed.value = true
  resumeSeekPending = false
}

/* ----------------------------------------------- 切源：预载 + 记忆续播 seek */

watch(
  () => props.url,
  async (url) => {
    const gen = ++srcGen
    // 切源前先用旧 activeRemote 保存旧源记忆，再切换到新 remote 并复位 seek 门闩
    flushResume(activeRemote)
    activeRemote = props.remote ?? ''
    resumeSeekPending = false
    seekCleanup?.()
    seekCleanup = null
    playing.value = false
    failed.value = false
    ready.value = false
    duration.value = 0
    bufferedEnd.value = 0
    dragPos.value = null
    rateMenuOpen.value = false
    if (!url) {
      current.value = 0
      return
    }
    const last = loadResume(activeRemote)
    current.value = last?.sec ?? 0
    if (last?.dur) duration.value = last.dur
    await nextTick()
    if (gen !== srcGen) return // 期间已再次切源，放弃本次陈旧续体
    const el = v.value
    if (!el) return
    // Vue 更新 :src 已触发浏览器加载，避免无条件 el.load() 重复发起首段 Range 请求
    if (el.networkState === HTMLMediaElement.NETWORK_EMPTY) el.load()
    el.playbackRate = playbackRate.value
    if (last != null) {
      resumeSeekPending = true
      const doSeek = () => {
        if (gen !== srcGen) return
        if (el.duration > 0) {
          el.currentTime = Math.min(last.sec, Math.max(0, el.duration - 0.5))
          current.value = el.currentTime
        }
        resumeSeekPending = false
      }
      if (el.readyState >= 1 && el.duration > 0) {
        doSeek()
      } else {
        el.addEventListener('loadedmetadata', doSeek, {once: true})
        seekCleanup = () => el.removeEventListener('loadedmetadata', doSeek)
      }
    }
  },
  {immediate: true},
)

onMounted(() => {
  document.addEventListener('fullscreenchange', onFullscreenChange)
  window.addEventListener('keydown', onKeyDown)
  window.addEventListener('pointerdown', onDocPointerDown, true)
})

onBeforeUnmount(() => {
  // 递增代际并中止在途字幕拉取，杜绝组件卸载后异步回写泄露 Blob URL
  ++srcGen
  ++subGen
  subAbort?.abort()
  subAbort = null
  document.removeEventListener('fullscreenchange', onFullscreenChange)
  window.removeEventListener('keydown', onKeyDown)
  window.removeEventListener('pointerdown', onDocPointerDown, true)
  clearMediaSession()
  flushResume(activeRemote)
  seekCleanup?.()
  seekCleanup = null
  stopPosLoop()
  // 卸载时显式清空 src 并触发 load()，立即释放底层 HTTP 流连接
  const el = v.value
  if (el) {
    el.pause()
    el.removeAttribute('src')
    el.load()
  }
  if (subBlobUrl.value) {
    URL.revokeObjectURL(subBlobUrl.value)
    subBlobUrl.value = ''
  }
  if (ctrlTimer) {
    clearTimeout(ctrlTimer)
    ctrlTimer = null
  }
  if (hudTimer) {
    clearTimeout(hudTimer)
    hudTimer = null
  }
})
</script>

<template>
  <div
    ref="container"
    class="cp-media"
    :class="{failed, fs: isFullscreen}"
    @pointermove="pokeCtrl"
    @pointerleave="onMediaLeave"
  >
    <div class="stage">
      <!-- 音频专用分支（M2-8）：用原生 <audio> 保持手机锁屏/后台播放能力，避免 <video> 切后台被强停 -->
      <template v-if="isAudio">
        <audio
          ref="v"
          :src="url"
          preload="metadata"
          @loadedmetadata="onMetaReady"
          @durationchange="onMetaReady"
          @progress="updateBuffered"
          @timeupdate="onTimeUpdate"
          @play="playing = true"
          @pause="onPause"
          @ended="onEnded"
          @error="onError"
        />
        <div class="audio-stage" @click="togglePlay">
          <span class="audio-disc" :class="{playing}">
            <Icon name="headphone" :size="44" />
          </span>
          <p class="audio-title" :title="display">{{ display }}</p>
          <p class="audio-sub">{{ playing ? '正在播放 · 支持锁屏/后台续播' : '点击播放音频' }}</p>
        </div>
      </template>

      <video
        v-else
        ref="v"
        class="surface"
        :src="url"
        preload="metadata"
        playsinline
        webkit-playsinline="true"
        @loadedmetadata="onMetaReady"
        @durationchange="onMetaReady"
        @progress="updateBuffered"
        @timeupdate="onTimeUpdate"
        @play="playing = true"
        @pause="onPause"
        @ended="onEnded"
        @error="onError"
        @webkitbeginfullscreen="onWebkitFsBegin"
        @webkitendfullscreen="onWebkitFsEnd"
        @click="togglePlay"
        @dblclick="toggleFullscreen"
      >
        <track
          v-if="subBlobUrl"
          kind="subtitles"
          :label="subtitle?.label || '字幕'"
          :src="subBlobUrl"
          default
        />
      </video>

      <!-- 快捷键 / 倍速瞬时 HUD 胶囊 -->
      <Transition name="fade">
        <span v-if="hudText" class="hud">{{ hudText }}</span>
      </Transition>

      <!-- 中央播放钮（音频分支已有中央点击区，仅视频显示） -->
      <Transition name="fade">
        <button
          v-if="!isAudio && showCtrl && !playing && !failed"
          type="button"
          class="big-play"
          :title="ready ? '播放 (Space)' : '加载中…'"
          :disabled="!ready"
          @click="togglePlay"
        >
          <Icon :name="ready ? 'play' : 'sync'" :size="30" :class="{spin: !ready}" />
        </button>
      </Transition>
    </div>

    <!-- 解码失败：提供原地重试与下载兜底，避免黑屏死局（M2-8） -->
    <div v-if="failed" class="err" role="alert">
      <p class="err-msg">无法解码此媒体（或后端流式响应异常）。</p>
      <p class="err-sub">请重试加载，或下载后使用本机播放器打开。</p>
      <div class="err-acts">
        <button type="button" class="err-btn" @click="retryLoad">
          <Icon name="update" :size="14" />
          重试
        </button>
        <button type="button" class="err-btn" @click="emit('download')">
          <Icon name="download" :size="14" />
          下载文件
        </button>
      </div>
    </div>

    <!-- 底条控制 -->
    <div v-if="!failed" class="bar">
      <button type="button" class="ctl" title="播放/暂停 (Space)" @click="togglePlay">
        <Icon :name="playing ? 'pause' : 'play'" :size="16" />
      </button>
      <span class="time">{{ fmtDur(shownPos) }}</span>

      <!-- 带缓冲与已播双层轨道的进度条 -->
      <div class="seek-box">
        <div class="seek-track" aria-hidden="true">
          <span class="seek-buf" :style="{width: bufferedPct + '%'}" />
          <span class="seek-fill" :style="{width: playedPct + '%'}" />
        </div>
        <input
          class="seek"
          type="range"
          min="0"
          :max="duration || 0"
          step="0.5"
          :value="shownPos"
          title="播放进度（←/→ 快退/快进 5 秒）"
          :disabled="!ready || !duration"
          @input="dragPos = Number(($event.target as HTMLInputElement).value)"
          @change="seekCommit"
        />
      </div>

      <span class="time dim">{{ fmtDur(duration) }}</span>

      <!-- 外挂字幕开关（仅同目录检测到 .srt/.vtt 时显示） -->
      <button
        v-if="subBlobUrl"
        type="button"
        class="ctl txt-ctl"
        :class="{on: subEnabled}"
        :title="`字幕：${subtitle?.label || ''}（点击开关）`"
        @click="toggleSubtitle"
      >
        字幕
      </button>

      <!-- 倍速选择 -->
      <div class="rate-wrap">
        <button
          type="button"
          class="ctl txt-ctl"
          :class="{on: playbackRate !== 1}"
          title="播放倍速（[ / ] 切换）"
          @click.stop="rateMenuOpen = !rateMenuOpen"
        >
          {{ playbackRate }}x
        </button>
        <div v-if="rateMenuOpen" class="rate-pop" @click.stop>
          <button
            v-for="r in RATES"
            :key="r"
            type="button"
            class="rate-opt"
            :class="{on: playbackRate === r}"
            @click="setRate(r)"
          >
            {{ r }}x
          </button>
        </div>
      </div>

      <button
        type="button"
        class="ctl"
        :title="muted ? '取消静音 (M)' : '静音 (M)'"
        @click="toggleMute"
      >
        <Icon :name="muted || volume === 0 ? 'mute' : 'volume'" :size="16" />
      </button>
      <input
        class="vol"
        type="range"
        min="0"
        max="1"
        step="0.05"
        :value="volume"
        title="音量（↑/↓ 调节）"
        @input="onVol"
      />
      <button
        v-if="!isAudio"
        type="button"
        class="ctl"
        :title="isFullscreen ? '退出全屏 (F)' : '全屏播放 (F)'"
        @click="toggleFullscreen"
      >
        <Icon :name="isFullscreen ? 'minimize' : 'full_screen'" :size="15" />
      </button>
    </div>
  </div>
</template>

<style scoped>
.cp-media {
  position: relative;
  display: flex;
  flex-direction: column;
  height: 100%;
  background: #000;
}

.stage {
  position: relative;
  display: flex;
  flex: 1;
  min-height: 0;
}

.surface {
  flex: 1;
  min-height: 0;
  width: 100%;
  outline: none;
}

.hud {
  position: absolute;
  top: 18px;
  left: 50%;
  transform: translateX(-50%);
  padding: 5px 12px;
  font-size: 0.857rem;
  font-weight: 600;
  color: #fff;
  background: var(--scrim-media);
  border-radius: var(--radius-round);
  pointer-events: none;
}

.big-play {
  position: absolute;
  top: 50%;
  left: 50%;
  transform: translate(-50%, -50%);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 68px;
  height: 68px;
  color: #fff;
  background: var(--scrim-media);
  border: none;
  border-radius: var(--radius-round);
  backdrop-filter: blur(4px);
}

.big-play:disabled {
  opacity: 0.6;
}

.spin {
  animation: cpspin 1.2s linear infinite;
}

@keyframes cpspin {
  to {
    transform: rotate(360deg);
  }
}

.bar {
  position: relative;
  display: flex;
  align-items: center;
  gap: 8px;
  height: 42px;
  padding: 0 12px;
  background: var(--scrim-media);
  backdrop-filter: blur(var(--glass-blur)) saturate(var(--glass-sat));
  border-top: 1px solid rgba(255, 255, 255, 0.12);
  user-select: none;
}

.ctl {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  min-width: 28px;
  height: 28px;
  padding: 0 4px;
  color: rgba(255, 255, 255, 0.92);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl);
  cursor: pointer;
}

.ctl:hover {
  background: rgba(255, 255, 255, 0.16);
}

.txt-ctl {
  font-size: 0.786rem;
  font-weight: 600;
  padding: 0 6px;
  font-variant-numeric: tabular-nums;
}

.txt-ctl.on {
  color: var(--accent);
  background: rgba(255, 255, 255, 0.14);
}

.rate-wrap {
  position: relative;
  flex: none;
}

.rate-pop {
  position: absolute;
  right: 0;
  bottom: 36px;
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding: 4px;
  min-width: 64px;
  background: rgba(20, 20, 24, 0.94);
  border: 1px solid rgba(255, 255, 255, 0.16);
  border-radius: var(--radius-ctrl);
  z-index: var(--z-raise);
}

.rate-opt {
  padding: 4px 8px;
  font-size: 0.786rem;
  color: rgba(255, 255, 255, 0.88);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl);
  cursor: pointer;
  text-align: center;
  font-variant-numeric: tabular-nums;
}

.rate-opt:hover {
  background: rgba(255, 255, 255, 0.14);
}

.rate-opt.on {
  color: var(--accent);
  font-weight: 600;
}

.time {
  flex: none;
  min-width: 42px;
  font-size: 0.786rem;
  color: rgba(255, 255, 255, 0.85);
  font-variant-numeric: tabular-nums;
}

.time.dim {
  color: rgba(255, 255, 255, 0.55);
}

/* 进度条外框：底层显示总轨、缓冲段与已播段，顶层透明 range 负责拖动 */
.seek-box {
  position: relative;
  flex: 1;
  min-width: 0;
  height: 18px;
  display: flex;
  align-items: center;
}

.seek-track {
  position: absolute;
  left: 0;
  right: 0;
  height: 4px;
  border-radius: var(--radius-round);
  background: rgba(255, 255, 255, 0.24);
  overflow: hidden;
  pointer-events: none;
}

.seek-buf {
  position: absolute;
  top: 0;
  bottom: 0;
  left: 0;
  background: rgba(255, 255, 255, 0.45);
}

.seek-fill {
  position: absolute;
  top: 0;
  bottom: 0;
  left: 0;
  background: var(--accent);
}

.seek {
  position: relative;
  width: 100%;
  appearance: none;
  height: 18px;
  background: transparent;
  outline: none;
  margin: 0;
  cursor: pointer;
}

.vol {
  appearance: none;
  width: 68px;
  height: 4px;
  border-radius: var(--radius-round);
  background: rgba(255, 255, 255, 0.3);
  outline: none;
}

.seek::-webkit-slider-thumb,
.vol::-webkit-slider-thumb {
  appearance: none;
  width: 14px;
  height: 14px;
  border-radius: 50%;
  background: var(--accent);
  border: none;
  box-shadow: 0 0 0 2px rgba(255, 255, 255, 0.85);
}

.seek:disabled {
  opacity: 0.4;
}

.err {
  position: absolute;
  inset: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 6px;
  padding: 24px;
  text-align: center;
  background: #000;
}

.err-msg {
  margin: 0;
  color: color-mix(in srgb, var(--err) 70%, #fff);
  font-weight: 600;
}

.err-sub {
  margin: 0 0 10px;
  color: color-mix(in srgb, var(--text2) 40%, #fff);
  font-size: 0.857rem;
}

.err-acts {
  display: flex;
  align-items: center;
  gap: 10px;
}

.err-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 34px;
  padding: 0 14px;
  font-family: inherit;
  font-size: 0.857rem;
  color: #fff;
  background: rgba(255, 255, 255, 0.16);
  border: 1px solid rgba(255, 255, 255, 0.24);
  border-radius: var(--radius-ctrl);
  cursor: pointer;
}

.err-btn:hover {
  background: rgba(255, 255, 255, 0.26);
}

.audio-stage {
  flex: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 12px;
  padding: 24px;
  cursor: pointer;
  text-align: center;
}

.audio-disc {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 92px;
  height: 92px;
  border-radius: 50%;
  color: #fff;
  background: color-mix(in srgb, var(--accent) 26%, rgba(255, 255, 255, 0.08));
  border: 1px solid rgba(255, 255, 255, 0.18);
  transition: transform var(--dur) var(--ease);
}

.audio-disc.playing {
  box-shadow: 0 0 0 8px color-mix(in srgb, var(--accent) 22%, transparent);
}

.audio-title {
  margin: 0;
  max-width: min(360px, 100%);
  font-size: 1rem;
  font-weight: 600;
  color: rgba(255, 255, 255, 0.94);
  overflow-wrap: anywhere;
}

.audio-sub {
  margin: 0;
  font-size: 0.82rem;
  color: rgba(255, 255, 255, 0.62);
}

.cp-media:not(.failed) .err {
  display: none;
}

@media (max-width: 640px) {
  .vol {
    display: none;
  }

  .bar {
    gap: 5px;
    height: auto;
    min-height: 48px;
    padding: 4px 8px calc(4px + env(safe-area-inset-bottom, 0px));
  }

  .ctl {
    min-width: 36px;
    height: 36px;
  }

  .seek-box {
    height: 32px;
  }

  .seek {
    height: 32px;
  }

  .seek::-webkit-slider-thumb {
    width: 18px;
    height: 18px;
  }
}
</style>
