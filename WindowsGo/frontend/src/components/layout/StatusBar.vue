<!--
  StatusBar.vue —— 底部状态条（极简）。
  连接详情（密库名/后端/时长）不在此实时展示——那属于「密库」页信息卡；
  这里只保留：最简连接态点 + 文案（未连接/已连接），以及瞬时辅助
  （连接中的阶段文案、完整性统计、可续传提醒，均为事件驱动非走秒）。
-->
<script setup lang="ts">
import {computed} from 'vue'
import {ui, navigate} from '../../lib/store'
import {fmtSize} from '../../lib/format'
import Icon from '../fluent/Icon.vue'

const snap = computed(() => ui.snap)

// 空间统计摘要：statsTotal 语义为字节数、statsFiles 为文件数（修正此前把字节当项数的错配）
const statsLabel = computed(() => {
  const s = snap.value
  if (!s?.connected) return ''
  if (s.statsFailed) return '空间统计部分失败'
  if (s.statsDone && s.statsFiles > 0) {
    return `${s.statsFiles} 个文件 · ${fmtSize(s.statsTotal)}`
  }
  return ''
})

const connected = computed(() => !!snap.value?.connected)
// 连接中：后端阶段文案经忙碌态直通（快照未连接时优先展示）
const connecting = computed(() => ui.opBusy && !connected.value)
// SSE 断线重连态：网络抖动/息屏切回时以既有琥珀色呼吸点提示，不改变视觉语言
const reconnecting = computed(() => !ui.sseOnline)
</script>

<template>
  <footer class="cp-status">
    <span class="state" :class="reconnecting ? 'busy' : connecting ? 'busy' : connected ? 'on' : 'off'">
      <span class="dot" />
      <span v-if="reconnecting" class="state-text">重连中…</span>
      <span v-else-if="connecting" class="state-text">{{ ui.opText || '正在连接…' }}</span>
      <span v-else-if="connected" class="state-text">已连接</span>
      <span v-else class="state-text">未连接</span>
    </span>

    <span v-if="!ui.isLocal" class="aux remote-tag" title="当前通过远端网络（WireGuard/局域网）访问">
      <Icon name="globe" :size="12" />
      远程访问
    </span>

    <span class="spacer" />

    <span v-if="statsLabel" class="aux stat" :class="snap?.statsFailed ? 'bad' : ''">
      <Icon name="history" :size="12" />
      {{ statsLabel }}
    </span>

    <button
      v-if="snap?.resumeCount && snap.resumeCount > 0"
      type="button"
      class="aux resume"
      title="上次有任务未完成，点击查看"
      @click="navigate('transfers')"
    >
      <Icon name="cloud" :size="12" />
      {{ snap.resumeCount }} 个任务可续传
    </button>

    <!-- 快捷键提示：全局快捷键已存在（Ctrl+U/L/D）但界面上从未出现，
         可发现性为零；底栏右侧用最低调的一档文字显性化。窄窗隐藏。 -->
    <span v-if="connected" class="aux hint" aria-hidden="true">
      Ctrl+U 上传 · Ctrl+L 锁定
    </span>
  </footer>
</template>

<style scoped>
.cp-status {
  display: flex;
  align-items: center;
  gap: 14px;
  height: 30px; /* 低调细条：连接详情已移入密库页，不再占用底部视觉 */
  padding: 0 12px;
  font-size: 0.786rem;
  color: var(--text2);
  /* 底栏外框（半透毛玻璃底 + 顶边）由外壳 .app-foot 统一提供，
     免得传输条出现时整窗多出一层叠边 */
  background: transparent;
  user-select: none;
}

/* 连接态：小圆点 + 简短文字（无密库名/后端/时长等实时详情）。
   v1.01：状态切换（on/busy/off）加过渡 —— 圆点变色/光晕从瞬跳变成渐变，
   与 busy 的呼吸动画共存（transition 管换挡、animation 管呼吸）。 */
.state {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  white-space: nowrap;
  transition: color var(--dur) var(--ease);
}

.state .dot {
  flex: none;
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: var(--text2);
  opacity: 0.5;
  transition: background-color var(--dur) var(--ease),
    opacity var(--dur) var(--ease), box-shadow var(--dur) var(--ease);
}

.state.on {
  color: var(--ok);
}

.state.on .dot {
  background: var(--ok);
  opacity: 1;
  box-shadow: 0 0 0 3px color-mix(in srgb, var(--ok) 18%, transparent);
}

.state.busy .dot {
  background: var(--warn);
  opacity: 1;
  box-shadow: 0 0 0 3px color-mix(in srgb, var(--warn) 18%, transparent);
  animation: status-pulse 1.4s var(--ease) infinite;
}

.state.off .dot {
  background: var(--warn);
  opacity: 0.9;
}

.state-text {
  color: var(--text2);
}

.state.on .state-text {
  color: var(--ok);
}

@keyframes status-pulse {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.4; }
}

.spacer {
  flex: 1;
}

/* 右侧瞬时辅助信息 */
.aux {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  white-space: nowrap;
  color: var(--text2);
}

.aux.stat.bad {
  color: var(--err);
}

.aux.resume {
  height: 22px;
  padding: 0 8px;
  font-family: inherit;
  font-size: inherit;
  color: var(--warn);
  background: transparent;
  border: none;
  border-radius: var(--radius-ctrl);
  cursor: pointer;
  transition: background var(--dur-fast) var(--ease);
}

.aux.resume:hover {
  background: color-mix(in srgb, var(--warn) 12%, transparent);
}

/* 快捷键提示：比瞬时辅助再低一档（muted），不抢状态与提醒的注意力 */
.aux.hint {
  color: var(--muted);
}

@media (max-width: 900px) {
  .aux.hint {
    display: none;
  }
}

@media (max-width: 640px) {
  .cp-status {
    gap: 8px;
    padding: 0 10px;
  }

  .aux.stat {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .aux.remote-tag {
    display: none;
  }
}
</style>
