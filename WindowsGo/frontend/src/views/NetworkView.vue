<!--
  NetworkView.vue —— 独立「网络管理」页面。

  能力：
   1. 本机 127.0.0.1 常驻卡（始终可访问，不可禁用，彻底杜绝自锁）；
   2. 逐网卡白名单管理：每张网卡可独立开关「允许访问」与设置独立监听端口
      （例如 WireGuard 网卡开启并绑定 80 端口，Wi-Fi 192.168.x.x 与有线内网保持关闭）；
   3. 动态刷新与热重载：页面自动每 5 秒同步网卡上下线与 IP 变化，修改开关/端口立即热生效，无需重启；
   4. 访问令牌查看、一键复制带令牌链接与热重置（旧设备即时失效）。
-->
<script setup lang="ts">
import {computed, onBeforeUnmount, onMounted, reactive, ref} from 'vue'
import {Network, unwrap, type NetworkSnapshot, type NicRule, type NicState} from '../lib/api'
import {copyTextCompat} from '../lib/clipboard'
import {buildQrSvg} from '../lib/qrcode'
import {ui} from '../lib/store'
import {showError, showInfo, showSuccess, showWarning} from '../lib/toast'
import PageHeader from '../components/layout/PageHeader.vue'
import ModalShell from '../components/layout/ModalShell.vue'
import Button from '../components/fluent/Button.vue'
import PrimaryButton from '../components/fluent/PrimaryButton.vue'
import Switch from '../components/fluent/Switch.vue'
import Icon from '../components/fluent/Icon.vue'

const snap = ref<NetworkSnapshot>({
  localUrl: '',
  localPort: 0,
  configuredPort: 0,
  portShifted: false,
  token: '',
  activeCount: 0,
  allowedHosts: [],
  extraHosts: [],
  mdnsHost: '',
  // 默认 fail-closed：避免在状态返回前误允许远端编辑
  isLocal: false,
  interfaces: [],
})

const loading = ref(false)
const busy = ref(false)
const showToken = ref(false)
const lastSyncText = ref('')
const loadErr = ref('')
// 每张网卡端口输入框的草稿值（输入期间不因 5 秒自动刷新而覆盖用户光标）
const portDrafts = reactive<Record<string, string>>({})
const dirtyPorts = reactive<Record<string, boolean>>({})

// M1-6：手机扫码弹窗状态（本地离线 SVG 生成，不外传含令牌 URL）
const qrOpen = ref(false)
const qrTitle = ref('')
const qrUrl = ref('')
const qrBase = ref('')
const qrSvg = computed(() => (qrUrl.value ? buildQrSvg(qrUrl.value) : null))

function openQr(iface: string, directUrl: string, baseUrl: string) {
  qrTitle.value = iface ? `手机扫码打开 · ${iface}` : '手机扫码打开'
  qrUrl.value = directUrl
  qrBase.value = baseUrl
  qrOpen.value = true
}

// M1-7：自定义额外放行域名 / NAT 端口映射草稿（多行或逗号分隔）
const extraHostsDraft = ref('')
const extraHostsDirty = ref(false)

async function onSaveExtraHosts() {
  if (!canEdit.value || busy.value) return
  const hosts = extraHostsDraft.value
    .split(/[\r\n,，]+/)
    .map((s) => s.trim())
    .filter(Boolean)
  busy.value = true
  ++snapSeq
  try {
    const raw = await Network.SetExtraHosts(hosts)
    extraHostsDirty.value = false
    ++snapSeq
    applySnapshot(raw)
    showSuccess(hosts.length ? `已保存 ${hosts.length} 条自定义放行域名` : '已清空自定义放行域名')
  } catch (e) {
    showError('保存放行域名失败：' + unwrap(e).message)
  } finally {
    busy.value = false
  }
}

let refreshTimer: ReturnType<typeof setInterval> | null = null
const AUTO_REFRESH_MS = 5000
// 快照请求序号：防止 5 秒自动轮询的慢响应覆写刚刚提交成功的开关/端口变更
let snapSeq = 0

const canEdit = computed(() => snap.value.isLocal && ui.isLocal)

const headerSub = computed(() =>
  snap.value.activeCount > 0 ? `活跃监听 ${snap.value.activeCount} 项` : '仅本机访问',
)

const maskedToken = computed(() => {
  const t = snap.value.token
  if (!t) {
    return canEdit.value ? '（尚未启用远端网卡）' : '（远端已隐藏，请在本机查看）'
  }
  if (showToken.value || t.length <= 8) return t
  return `${t.slice(0, 4)}••••••••••••${t.slice(-4)}`
})

/** 防御性归一化快照：确保全部切片字段均为数组，杜绝 null 引发模板渲染崩溃。 */
function normalizeSnapshot(raw?: Partial<NetworkSnapshot> | null): NetworkSnapshot {
  const src = raw ?? {}
  const list = Array.isArray(src.interfaces) ? src.interfaces : []
  return {
    localUrl: typeof src.localUrl === 'string' ? src.localUrl : '',
    localPort: typeof src.localPort === 'number' && src.localPort > 0 ? src.localPort : 0,
    configuredPort: typeof src.configuredPort === 'number' ? src.configuredPort : 0,
    portShifted: !!src.portShifted,
    token: typeof src.token === 'string' ? src.token : '',
    activeCount: typeof src.activeCount === 'number' ? src.activeCount : 0,
    allowedHosts: Array.isArray(src.allowedHosts) ? src.allowedHosts : [],
    extraHosts: Array.isArray(src.extraHosts) ? src.extraHosts : [],
    mdnsHost: typeof src.mdnsHost === 'string' ? src.mdnsHost : '',
    isLocal: src.isLocal === true,
    interfaces: list.map((nic) => ({
      iface: nic?.iface ?? '',
      kind: nic?.kind === 'vpn' || nic?.kind === 'lan' || nic?.kind === 'virtual' ? nic.kind : 'lan',
      online: !!nic?.online,
      ips: Array.isArray(nic?.ips) ? nic.ips : [],
      enabled: !!nic?.enabled,
      port: typeof nic?.port === 'number' ? nic.port : 0,
      activePort: typeof nic?.activePort === 'number' ? nic.activePort : 0,
      listening: !!nic?.listening,
      error: typeof nic?.error === 'string' ? nic.error : '',
      urls: Array.isArray(nic?.urls) ? nic.urls : [],
      baseUrls: Array.isArray(nic?.baseUrls) ? nic.baseUrls : [],
    })),
  }
}

function applySnapshot(raw?: Partial<NetworkSnapshot> | null) {
  const next = normalizeSnapshot(raw)
  snap.value = next
  loadErr.value = ''
  syncDrafts(next)
  markSyncNow()
  return next
}

function syncDrafts(next: NetworkSnapshot) {
  for (const nic of next.interfaces) {
    if (!dirtyPorts[nic.iface]) {
      portDrafts[nic.iface] = nic.port > 0 ? String(nic.port) : ''
    }
  }
  if (!extraHostsDirty.value) {
    extraHostsDraft.value = next.extraHosts.join('\n')
  }
}

function markSyncNow() {
  const d = new Date()
  const pad = (n: number) => String(n).padStart(2, '0')
  lastSyncText.value = `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

async function fetchStatus(forceReconcile = false, silent = false) {
  if (loading.value && silent) return
  const seq = ++snapSeq
  if (!silent) loading.value = true
  try {
    const res = forceReconcile ? await Network.Refresh() : await Network.Status()
    if (seq !== snapSeq) return
    applySnapshot(res)
  } catch (e) {
    if (seq !== snapSeq) return
    const msg = unwrap(e).message
    if (!silent) {
      loadErr.value = msg
      showError('刷新网络状态失败：' + msg)
    }
  } finally {
    if (!silent && seq === snapSeq) loading.value = false
  }
}

function buildRules(override?: {iface: string; enabled?: boolean; port?: number}): NicRule[] {
  const out: NicRule[] = []
  for (const nic of snap.value.interfaces) {
    let enabled = nic.enabled
    let port = nic.port
    if (override && override.iface === nic.iface) {
      if (override.enabled !== undefined) enabled = override.enabled
      if (override.port !== undefined) port = override.port
    }
    // 保留所有开启项、配置了自定义端口的项，或已存在的离线项
    if (enabled || port > 0 || !nic.online) {
      out.push({iface: nic.iface, enabled, port})
    }
  }
  return out
}

function parsePortInput(iface: string): number | null {
  const raw = String(portDrafts[iface] ?? '').trim()
  if (!raw) return 0 // 空 = 跟随本机主端口
  if (!/^\d+$/.test(raw)) {
    showWarning('端口必须是 1 ~ 65535 之间的整数（留空表示跟随主端口）')
    return null
  }
  const n = Number(raw)
  if (!Number.isInteger(n) || n < 1 || n > 65535) {
    showWarning('端口必须是 1 ~ 65535 之间的整数（留空表示跟随主端口）')
    return null
  }
  return n
}

async function onToggleNic(nic: NicState, on: boolean) {
  if (!canEdit.value || busy.value) return
  // 关闭网卡时跳过端口草稿校验（保留已存端口），避免输入框里的非法草稿把关闭开关锁死
  let port = nic.port
  if (on) {
    const parsed = parsePortInput(nic.iface)
    if (parsed === null) return
    port = parsed
  }
  busy.value = true
  ++snapSeq
  try {
    const raw = await Network.Apply(buildRules({iface: nic.iface, enabled: on, port}))
    if (on) dirtyPorts[nic.iface] = false
    ++snapSeq
    const res = applySnapshot(raw)
    const updated = res.interfaces.find((i) => i.iface === nic.iface)
    if (on && updated?.error) {
      showError(`${nic.iface} 监听失败：${updated.error}`)
    } else if (on && updated?.listening) {
      showSuccess(`已开启 ${nic.iface}（端口 ${updated.activePort}）`)
    } else if (on && !updated?.online) {
      showInfo(`已保存 ${nic.iface} 规则，网卡上线后将自动监听`)
    } else {
      showInfo(`已禁止 ${nic.iface} 访问`)
    }
  } catch (e) {
    showError('保存网卡规则失败：' + unwrap(e).message)
  } finally {
    busy.value = false
  }
}

async function onApplyPort(nic: NicState, presetPort?: number) {
  if (!canEdit.value || busy.value) return
  if (presetPort !== undefined) {
    portDrafts[nic.iface] = String(presetPort)
    dirtyPorts[nic.iface] = true
  }
  const port = parsePortInput(nic.iface)
  if (port === null) return
  busy.value = true
  ++snapSeq
  try {
    const raw = await Network.Apply(buildRules({iface: nic.iface, port}))
    dirtyPorts[nic.iface] = false
    ++snapSeq
    const res = applySnapshot(raw)
    const updated = res.interfaces.find((i) => i.iface === nic.iface)
    if (updated?.error) {
      showError(`${nic.iface} 端口绑定失败：${updated.error}`)
    } else if (updated?.listening) {
      showSuccess(`${nic.iface} 已热切换到端口 ${updated.activePort}`)
    } else if (updated && !updated.enabled) {
      showInfo(`端口已保存，请打开右上角开关使 ${nic.iface} 生效`)
    } else {
      showInfo(`已保存 ${nic.iface} 端口配置`)
    }
  } catch (e) {
    showError('应用端口失败：' + unwrap(e).message)
  } finally {
    busy.value = false
  }
}

async function onRemoveOffline(nic: NicState) {
  if (!canEdit.value || busy.value) return
  busy.value = true
  ++snapSeq
  try {
    const raw = await Network.RemoveRule(nic.iface)
    delete dirtyPorts[nic.iface]
    delete portDrafts[nic.iface]
    ++snapSeq
    applySnapshot(raw)
    showInfo(`已移除离线规则：${nic.iface}`)
  } catch (e) {
    showError('移除失败：' + unwrap(e).message)
  } finally {
    busy.value = false
  }
}

async function onRotateToken() {
  if (!canEdit.value || busy.value) return
  busy.value = true
  // 先递增序号作废在途 5s 轮询响应，防止旧令牌快照覆盖刚轮换的新令牌
  ++snapSeq
  try {
    const res = await Network.RotateToken()
    if (res?.token) {
      ++snapSeq
      snap.value = {...snap.value, token: res.token}
    }
    const seq = ++snapSeq
    const raw = await Network.Status()
    if (seq === snapSeq) applySnapshot(raw)
    showSuccess('访问令牌已重置并立即生效，所有旧设备需重新验证')
  } catch (e) {
    showError('重置令牌失败：' + unwrap(e).message)
  } finally {
    busy.value = false
  }
}

async function copyText(text: string, label: string) {
  if (!text) return
  if (await copyTextCompat(text)) showInfo(label)
  else showWarning('复制失败，请手动选中文本')
}

function kindLabel(k: NicState['kind']): string {
  if (k === 'vpn') return 'VPN / 组网'
  if (k === 'lan') return '局域网'
  return '虚拟网卡'
}

onMounted(() => {
  // 挂载统一走只读 /api/net/status，避免远端设备在 App.Session() 返回前误触发本机专属 /api/net/refresh 报 403
  void fetchStatus(false, false)
  refreshTimer = setInterval(() => {
    if (typeof document !== 'undefined' && document.hidden) return
    void fetchStatus(false, true)
  }, AUTO_REFRESH_MS)
})

onBeforeUnmount(() => {
  if (refreshTimer) {
    clearInterval(refreshTimer)
    refreshTimer = null
  }
})
</script>

<template>
  <div class="net-page">
    <PageHeader title="网络管理" icon="globe" :sub="headerSub">
      <template #actions>
        <span v-if="lastSyncText" class="sync-stamp" title="每 5 秒自动检测网卡上下线与 IP 变化">
          动态同步 {{ lastSyncText }}
        </span>
        <Button icon="update" :disabled="loading || busy" @click="fetchStatus(canEdit, false)">
          立即刷新
        </Button>
      </template>
    </PageHeader>

    <div class="net-scroll">
      <div class="net-col">
        <div v-if="loadErr" class="err-box">
          加载网络状态失败：{{ loadErr }}（请点击右上角「立即刷新」重试）
        </div>

        <!-- 本机常驻回环 -->
        <div class="group-title">本机常驻入口（始终允许）</div>
        <div class="net-card local-card">
          <div class="card-head">
            <div class="nic-title-wrap">
              <span class="nic-icon local-ic"><Icon name="lock" :size="17" /></span>
              <div>
                <div class="nic-name">
                  本机回环（127.0.0.1）
                  <span class="pill ok">始终允许</span>
                </div>
                <div class="nic-sub">不可禁用，保证本机始终可管理全部设置与密库</div>
              </div>
            </div>
            <div class="head-right">
              <code class="addr-pill" dir="ltr">{{ snap.localUrl || '127.0.0.1' }}</code>
              <Button v-if="snap.localUrl" icon="copy" @click="copyText(snap.localUrl, '本机地址已复制')">复制</Button>
            </div>
          </div>
        </div>

        <div v-if="snap.portShifted" class="notice-bar">
          <Icon name="info" :size="15" />
          <span>
            本机原配置端口 {{ snap.configuredPort }} 已被占用，已自动顺延至 {{ snap.localPort }}（跟随主端口的网卡将自动使用 {{ snap.localPort }}）。
          </span>
        </div>

        <div v-if="!canEdit" class="notice-bar">
          <Icon name="info" :size="15" />
          <span>当前为远端访问，出于安全考虑仅可查看状态；请在本机 127.0.0.1 页面修改网卡开关与端口。</span>
        </div>

        <!-- 网卡白名单列表 -->
        <div class="group-title">
          网卡访问与端口释放（共 {{ snap.interfaces.length }} 项 · 活跃监听 {{ snap.activeCount }}）
        </div>
        <div class="hint-row">
          白名单机制：未开启的网卡（例如 192.168.x.x Wi-Fi 或有线内网）不会监听端口且被访问闸门拦截。
          例如仅开启 WireGuard 网卡并设端口为 80，其他组网设备直接访问 WireGuard IP 即可进入。
        </div>

        <div v-if="!snap.interfaces.length" class="net-card empty-card">
          {{ loading ? '正在扫描本机网卡…' : '暂未检测到可用非回环网卡，请检查网络连接或点击右上角「立即刷新」。' }}
        </div>

        <div
          v-for="nic in snap.interfaces"
          :key="nic.iface"
          class="net-card"
          :class="{on: nic.enabled, listening: nic.listening, err: !!nic.error}"
        >
          <div class="card-head">
            <div class="nic-title-wrap">
              <span class="nic-icon" :class="nic.kind">
                <Icon :name="nic.kind === 'vpn' ? 'globe' : 'wifi'" :size="17" />
              </span>
              <div class="nic-meta">
                <div class="nic-name">
                  <span class="name-text">{{ nic.iface }}</span>
                  <span class="pill" :class="nic.kind">{{ kindLabel(nic.kind) }}</span>
                  <span v-if="nic.listening" class="pill ok">监听中 :{{ nic.activePort }}</span>
                  <span v-else-if="nic.enabled && !nic.online" class="pill warn">离线 · 上线自动监听</span>
                  <span v-else-if="nic.enabled && nic.error" class="pill danger">监听失败</span>
                  <span v-else class="pill muted">已禁止访问</span>
                </div>
                <div class="nic-sub" dir="ltr">
                  <template v-if="nic.ips.length">{{ nic.ips.join(' · ') }}</template>
                  <template v-else>当前网卡未连接或无可用 IP 地址</template>
                </div>
              </div>
            </div>

            <div class="head-right">
              <Button
                v-if="!nic.online && canEdit"
                icon="delete"
                title="移除此离线网卡规则"
                :disabled="busy"
                @click="onRemoveOffline(nic)"
              >
                移除
              </Button>
              <Switch
                :model-value="nic.enabled"
                :disabled="!canEdit || busy"
                @update:model-value="(v: boolean) => onToggleNic(nic, v)"
              />
            </div>
          </div>

          <!-- 独立端口控制行 -->
          <div class="port-row">
            <span class="port-label">释放端口</span>
            <input
              v-model="portDrafts[nic.iface]"
              type="text"
              inputmode="numeric"
              autocomplete="off"
              class="port-input"
              :placeholder="snap.localPort > 0 ? `默认 ${snap.localPort}` : '跟随本机主端口'"
              :disabled="!canEdit || busy"
              @input="dirtyPorts[nic.iface] = true"
              @keydown.enter="onApplyPort(nic)"
            />
            <Button
              v-if="canEdit"
              class="preset-btn"
              title="一键设为 80 端口（访问无需输入端口号）"
              :disabled="busy"
              @click="onApplyPort(nic, 80)"
            >
              80 端口
            </Button>
            <PrimaryButton
              v-if="canEdit"
              :disabled="busy"
              @click="onApplyPort(nic)"
            >
              应用端口
            </PrimaryButton>
          </div>

          <!-- 监听错误提示 -->
          <div v-if="nic.error" class="err-box">
            {{ nic.error }}
          </div>

          <!-- 活跃访问地址（本机展示带令牌直达链接 + 简洁地址；远端仅展示无令牌简洁地址） -->
          <div v-if="nic.urls.length || nic.baseUrls.length" class="url-list">
            <div
              v-for="(addr, idx) in (nic.baseUrls.length ? nic.baseUrls : nic.urls)"
              :key="addr"
              class="url-row"
            >
              <Icon name="link" :size="14" class="url-ic" />
              <span class="url-main" dir="ltr">{{ addr }}</span>
              <Button
                v-if="nic.urls[idx]"
                icon="qrcode"
                title="显示手机扫码直达二维码"
                @click="openQr(nic.iface, nic.urls[idx], addr)"
              >
                扫码
              </Button>
              <Button
                v-if="nic.urls[idx]"
                icon="copy"
                @click="copyText(nic.urls[idx], '带令牌直达链接已复制')"
              >
                复制直达链接
              </Button>
              <Button icon="copy" @click="copyText(addr, '简洁地址已复制')">
                {{ nic.urls[idx] ? '仅地址' : '复制地址' }}
              </Button>
            </div>
          </div>
        </div>

        <!-- 访问令牌管理 -->
        <div class="group-title">远端访问令牌（热生效）</div>
        <div class="net-card">
          <div class="card-head">
            <div class="nic-title-wrap">
              <span class="nic-icon"><Icon name="lock" :size="17" /></span>
              <div class="nic-meta">
                <div class="nic-name">全局访问令牌</div>
                <div class="nic-sub">
                  非本机设备首次访问需凭此令牌认证（种 HttpOnly Cookie）；重置后所有旧设备立即失效
                </div>
              </div>
            </div>
          </div>
          <div class="port-row token-row">
            <code class="addr-pill token-pill selectable" dir="ltr">{{ maskedToken }}</code>
            <div class="head-right token-acts">
              <Button
                :icon="showToken ? 'hide' : 'eye'"
                iconOnly
                :title="showToken ? '隐藏令牌' : '显示令牌'"
                :disabled="!snap.token"
                @click="showToken = !showToken"
              />
              <Button
                icon="copy"
                :disabled="!snap.token"
                @click="copyText(snap.token, '访问令牌已复制')"
              >
                复制
              </Button>
              <Button v-if="canEdit" icon="update" :disabled="busy" @click="onRotateToken">
                重置令牌
              </Button>
            </div>
          </div>
        </div>

        <!-- 自定义额外放行域名 / NAT 端口映射（M1-7） -->
        <div class="group-title">额外放行域名与端口映射（Host 白名单）</div>
        <div class="net-card">
          <div class="nic-sub">
            当手机通过自定义域名、DDNS 或路由器端口映射（如 <code dir="ltr">home.example.com:17840</code>）访问时，请将其加入下方列表，保存后立即生效。
            <template v-if="snap.mdnsHost">
              本机局域网 mDNS 主机名：<code dir="ltr">{{ snap.mdnsHost }}</code>（开启对应网卡监听后自动放行）。
            </template>
          </div>
          <div v-if="canEdit" class="extra-hosts-wrap">
            <textarea
              v-model="extraHostsDraft"
              class="extra-hosts-input"
              rows="2"
              placeholder="每行或逗号分隔一条，例如：home.example.com:17840"
              :disabled="busy"
              @input="extraHostsDirty = true"
            />
            <div class="extra-hosts-acts">
              <PrimaryButton :disabled="busy" @click="onSaveExtraHosts">保存放行域名</PrimaryButton>
            </div>
          </div>
          <div v-else class="nic-sub">
            {{ snap.extraHosts.length ? snap.extraHosts.join('、') : '未配置额外放行域名（请在本机修改）' }}
          </div>
        </div>

        <div v-if="snap.allowedHosts.length" class="hint-row">
          当前 config.json 额外放行域名：{{ snap.allowedHosts.join('、') }}
        </div>
        <div class="hint-row">
          提示：首次绑定非回环网卡端口（尤其是 80 端口）时，请在 Windows 防火墙弹窗选择「允许」，并确保 80 端口未被 IIS / Nginx / 系统服务占用。
        </div>
      </div>
    </div>

    <!-- 手机扫码直达二维码弹窗（本地纯 SVG 生成，零外部请求） -->
    <ModalShell
      :open="qrOpen"
      :title="qrTitle"
      sub="手机相机或微信扫码打开（微信内请点右上角在系统浏览器打开）"
      icon="qrcode"
      :width="380"
      closable
      @close="qrOpen = false"
    >
      <div class="qr-box">
        <div v-if="qrSvg" class="qr-frame">
          <svg
            class="qr-svg"
            :viewBox="qrSvg.viewBox"
            shape-rendering="crispEdges"
            role="img"
            aria-label="带令牌直达链接二维码"
          >
            <rect width="100%" height="100%" fill="#ffffff" />
            <path :d="qrSvg.path" fill="#111111" />
          </svg>
        </div>
        <div v-else class="err-box">链接过长，无法生成二维码，请直接复制直达链接。</div>
        <div v-if="qrBase" class="qr-base" dir="ltr">{{ qrBase }}</div>
        <div class="qr-tip">此二维码包含当前全局访问令牌，请勿向他人展示；重置令牌后旧二维码立即失效。</div>
      </div>
      <template #actions>
        <Button icon="copy" @click="copyText(qrUrl, '带令牌直达链接已复制')">复制直达链接</Button>
        <PrimaryButton @click="qrOpen = false">关闭</PrimaryButton>
      </template>
    </ModalShell>
  </div>
</template>

<style scoped>
.net-page {
  display: flex;
  flex-direction: column;
  height: 100%;
  min-height: 0;
  position: relative;
}

.sync-stamp {
  font-size: 0.786rem;
  color: var(--text2);
  font-variant-numeric: tabular-nums;
}

.net-scroll {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  padding: calc(var(--page-head-h) + 12px) 24px 36px;
}

.net-col {
  max-width: 820px;
  margin: 0 auto;
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.group-title {
  margin: 12px 2px 2px;
  font-size: 0.857rem;
  font-weight: 600;
  color: var(--text2);
  letter-spacing: 0.02em;
}

.hint-row {
  margin: 0 2px;
  font-size: 0.82rem;
  color: var(--text2);
  line-height: 1.55;
}

.notice-bar {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 14px;
  border-radius: var(--radius-card);
  background: var(--accent-softer);
  color: var(--text);
  font-size: 0.857rem;
}

.net-card {
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 14px 16px;
  border-radius: var(--radius-card);
  background: var(--glass-card);
  border: 1px solid var(--stroke-card);
  box-shadow: var(--shadow-card);
}

.net-card.listening {
  border-color: color-mix(in srgb, var(--ok) 35%, transparent);
}

.net-card.err {
  border-color: color-mix(in srgb, var(--err) 40%, transparent);
}

.empty-card {
  color: var(--text2);
  text-align: center;
  padding: 24px;
}

.card-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}

.nic-title-wrap {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
  flex: 1 1 280px;
}

.nic-icon {
  width: 34px;
  height: 34px;
  border-radius: 10px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  background: var(--fill-quiet);
  color: var(--text2);
}

.nic-icon.local-ic,
.nic-icon.vpn {
  background: var(--accent-soft);
  color: var(--accent);
}

.nic-meta {
  min-width: 0;
  flex: 1;
}

.nic-name {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
  font-weight: 600;
  color: var(--heading);
}

.name-text {
  word-break: break-word;
}

.nic-sub {
  margin-top: 2px;
  font-size: 0.82rem;
  color: var(--text2);
  word-break: break-all;
}

.head-right {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.pill {
  display: inline-flex;
  align-items: center;
  padding: 1px 8px;
  border-radius: var(--radius-round);
  font-size: 0.75rem;
  font-weight: 500;
  background: var(--fill-quiet);
  color: var(--text2);
}

.pill.vpn {
  background: var(--accent-soft);
  color: var(--accent);
}

.pill.ok {
  background: color-mix(in srgb, var(--ok) 15%, transparent);
  color: var(--ok);
}

.pill.warn {
  background: color-mix(in srgb, var(--warn) 16%, transparent);
  color: var(--warn);
}

.pill.danger {
  background: color-mix(in srgb, var(--err) 15%, transparent);
  color: var(--err);
}

.pill.muted {
  opacity: 0.8;
}

.addr-pill {
  padding: 4px 10px;
  border-radius: var(--radius-ctrl);
  background: var(--surface-2);
  border: 1px solid var(--stroke);
  font-size: 0.82rem;
  color: var(--text);
}

.port-row {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  padding-top: 8px;
  border-top: 1px solid var(--divider);
}

.port-label {
  font-size: 0.857rem;
  color: var(--text2);
}

.port-input {
  width: 116px;
  height: 32px;
  padding: 0 10px;
  border-radius: var(--radius-ctrl);
  border: 1px solid var(--stroke);
  background: var(--surface);
  color: var(--text);
  font-family: inherit;
  font-size: 0.857rem;
  font-variant-numeric: tabular-nums;
}

.port-input:focus {
  outline: none;
  border-color: var(--accent);
  box-shadow: 0 0 0 3px var(--accent-ring);
}

.err-box {
  padding: 8px 12px;
  border-radius: var(--radius-ctrl);
  background: color-mix(in srgb, var(--err) 10%, transparent);
  color: var(--err);
  font-size: 0.82rem;
  word-break: break-word;
}

.url-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding-top: 4px;
}

.url-row {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  padding: 6px 10px;
  border-radius: var(--radius-ctrl);
  background: var(--surface-2);
}

.url-ic {
  color: var(--accent);
  flex: none;
}

.url-main {
  flex: 1;
  min-width: 120px;
  font-size: 0.857rem;
  font-weight: 500;
  color: var(--text);
  word-break: break-all;
}

.token-row {
  justify-content: space-between;
}

.token-pill {
  max-width: 100%;
  word-break: break-all;
}

.token-acts {
  justify-content: flex-end;
}

.extra-hosts-wrap {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.extra-hosts-input {
  width: 100%;
  min-height: 60px;
  padding: 8px 10px;
  border-radius: var(--radius-ctrl);
  border: 1px solid var(--stroke);
  background: var(--surface);
  color: var(--text);
  font-family: Consolas, 'Cascadia Mono', monospace;
  font-size: 0.857rem;
  line-height: 1.5;
  resize: vertical;
  box-sizing: border-box;
}

.extra-hosts-input:focus {
  outline: none;
  border-color: var(--accent);
  box-shadow: 0 0 0 3px var(--accent-ring);
}

.extra-hosts-acts {
  display: flex;
  justify-content: flex-end;
}

.qr-box {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
  padding: 6px 0;
  text-align: center;
}

.qr-frame {
  padding: 12px;
  border-radius: var(--radius-card);
  background: #ffffff;
  border: 1px solid var(--stroke);
  box-shadow: var(--shadow-card);
}

.qr-svg {
  display: block;
  width: 224px;
  height: 224px;
}

.qr-base {
  font-family: Consolas, 'Cascadia Mono', monospace;
  font-size: 0.82rem;
  color: var(--text);
  word-break: break-all;
}

.qr-tip {
  font-size: 0.786rem;
  color: var(--text2);
  line-height: 1.5;
}

/* M2-2：移动触屏下将输入框字号维持在 16px，避免 iOS Safari 聚焦时自动放大视口 */
@media (max-width: 640px), (hover: none) and (pointer: coarse) {
  .port-input,
  .extra-hosts-input {
    font-size: max(16px, 1rem);
  }
}
</style>
