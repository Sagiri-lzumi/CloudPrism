// api.ts —— 前端唯一封装层（v32 起 Web 服务模式）。
//
// 职责：
//  1. re-export 各域的 fetch 调用（视图层一律从这里 import，不直接碰 fetch）；
//  2. 统一解包后端 ApiError —— HTTP 错误响应带 {code, message}，还原为
//     带 code 的 ApiError 供 UI 按类别分流。
//
// Go 侧错误约定见 internal/bind/apierr.go：Code 常量 + {code,message} JSON。

import type {appstate} from '../types/appstate'
// 仅取类型（type-only import），避免与 upload.ts 形成运行期循环
import type {UploadItem} from './upload'

/** ApiCode 全集（镜像 internal/bind/apierr.go）。 */
export const ApiCode = {
  Locked: 'locked',
  Busy: 'busy',
  NoResume: 'no-resume',
  SyncDirUnset: 'sync-dir-unset',
  BadPassword: 'bad-password',
  NoVault: 'no-vault',
  VaultExists: 'vault-exists',
  BadRecovery: 'bad-recovery',
  NotFound: 'not-found',
  NotDir: 'not-dir',
  IsDir: 'is-dir',
  Range: 'range',
  NotVaultFile: 'not-vault-file',
  Backend: 'backend',
  Timeout: 'timeout',
  Unauthorized: 'unauthorized',
  Internal: 'internal',
} as const

export type ApiCodeValue = (typeof ApiCode)[keyof typeof ApiCode]

/** ApiError：保留 Go 侧分类 code，UI 可按 code 决定文案与恢复动作。 */
export class ApiError extends Error {
  constructor(
    public readonly code: ApiCodeValue | string,
    message: string,
  ) {
    super(`[${code}] ${message}`)
    this.name = 'ApiError'
  }
}

/** 解包 HTTP 错误响应为 ApiError。 */
export function unwrap(err: unknown): ApiError {
  if (err instanceof ApiError) return err
  if (err && typeof err === 'object') {
    const o = err as {code?: unknown; message?: unknown}
    if (typeof o.code === 'string' && typeof o.message === 'string') {
      return new ApiError(o.code, o.message)
    }
  }
  if (err instanceof Error) return new ApiError(ApiCode.Internal, err.message)
  return new ApiError(ApiCode.Internal, String(err))
}

/** 分类错误快速判断。 */
export function isApiCode(err: unknown, code: ApiCodeValue | string): boolean {
  return unwrap(err).code === code
}

/* ------------------------------------------------------------- HTTP 层 */

const BASE = '/api'

async function call<T>(path: string, body?: unknown): Promise<T> {
  const resp = await fetch(`${BASE}${path}`, {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  if (!resp.ok) {
    if (resp.status === 401 && typeof window !== 'undefined') {
      // 通知全局 store 立刻停止 SSE/轮询并回到登录页，防反复重连触发限流
      window.dispatchEvent(new CustomEvent('cp:unauthorized'))
    }
    let err: unknown
    try {
      err = await resp.json()
    } catch {
      err = {
        code: resp.status === 401 ? ApiCode.Unauthorized : ApiCode.Internal,
        message: `HTTP ${resp.status}`,
      }
    }
    throw unwrap(err)
  }
  const text = await resp.text()
  if (!text) return undefined as T
  try {
    return JSON.parse(text) as T
  } catch {
    return text as unknown as T
  }
}

/* ------------------------------------------------------------- 域绑定 */

/** Vault 域：密库连接/锁定/状态/最近记录/恢复码/百度凭证。 */
export const Vault = {
  State: () => call<appstate.Snapshot>('/vault/state'),
  Open: (req: appstate.OpenRequest) => call<appstate.OpenVaultResult>('/vault/open', req),
  Lock: () => call<void>('/vault/lock'),
  RecentVaults: () => call<appstate.RecentVault[]>('/vault/recents'),
  ForgetRecent: (key: string) => call<void>('/vault/forget', {key}),
  ListOtherVaults: () => call<string[]>('/vault/listother'),
  ConnectOtherVault: (vaultPath: string, masterPassword: string) =>
    call<void>('/vault/connectother', {vaultPath, masterPassword}),
  RenameVault: (newName: string) => call<void>('/vault/renamevault', {newName}),
  RegenerateRecoveryCode: (masterPassword: string) =>
    call<string>('/vault/regenrecovery', {masterPassword}),
  ResumePending: () => call<number>('/vault/resume'),
  RequestStats: () => call<void>('/vault/requeststats'),
  BaiduStatus: () => call<{authorized: boolean; appKey: string; appId: string}>('/vault/baidustatus'),
  BaiduAuthURL: (appID: string, appKey: string) =>
    call<string>('/vault/baiduauthurl', {appID, appKey}),
  BaiduSaveAuth: (appID: string, appKey: string, secretKey: string, signKey: string, code: string) =>
    call<void>('/vault/baidusaveauth', {appID, appKey, secretKey, signKey, code}),
  BaiduClearAuth: () => call<void>('/vault/baiduclearauth'),
}

/**
 * LocalFS 域：本机目录浏览（网页版目录选择器的数据源）。
 *
 * 为什么要有这一域：浏览器原生选择器**给不出绝对路径** ——
 * `<input type="file" webkitdirectory>` 只有 `webkitRelativePath`（所选根目录
 * 之下的相对路径），File 对象没有任何路径属性。而密库存放目录 / 同步目录 /
 * 缓存目录 / 导出位置需要的正是绝对路径，于是改由本机后端列目录、网页自己
 * 渲染选择器（见 components/layout/FolderPicker.vue）。
 *
 * 这三个端点仅限本机（远端即使有令牌也会被 403 挡下，理由：能枚举主机目录名）。
 */
export interface LocalDrive {
  path: string // `C:\`
  label: string // 卷标；可能为空
  kind: string // fixed/removable/remote/cdrom/ramdisk/other
}

export interface LocalDirEntry {
  name: string
  path: string
  hidden: boolean // 隐藏或系统属性，选择器默认折叠
}

/** 一个本机文件（仅在 includeFiles 模式下返回，「上传文件」选择器用）。 */
export interface LocalFileEntry {
  name: string
  path: string
  size: number
  hidden: boolean
}

export interface LocalListing {
  path: string // 当前目录；空串 = 「此电脑」视图（只列盘符）
  parent: string // 上一级；空串 = 已在最上层
  drives?: LocalDrive[]
  dirs: LocalDirEntry[]
  files?: LocalFileEntry[] // 仅 includeFiles 时有值
  truncated?: boolean
}

export const LocalFS = {
  Drives: () => call<LocalListing>('/fs/drives'),
  // includeFiles：目录选择器一律不传（列文件既无用、又要为每项多付一次 stat）；
  // 只有「上传文件」选择器需要它。
  ListDir: (path: string, includeFiles = false) =>
    call<LocalListing>('/fs/dirs', {path, files: includeFiles}),
  MakeDir: (parent: string, name: string) => call<string>('/fs/mkdir', {parent, name}),
}

/** Files 域：目录列表/新建/重命名/删除/导出。 */
export const Files = {
  List: (remote: string, silent = false) =>
    call<appstate.FileEntry[]>('/files/list', silent ? {remote, silent: true} : {remote}),
  NewFolder: (parent: string, name: string) => call<void>('/files/newfolder', {parent, name}),
  Rename: (remote: string, name: string) => call<void>('/files/rename', {remote, name}),
  // 删除为**异步**：返回入队任务数（enqueued），真正的进度与成败在传输任务
  // 列表里（用户要求「删除也要能在传输中看到」）。调用方提示「已开始删除」。
  Delete: (remotes: string[]) => call<{enqueued: number}>('/files/delete', {remotes}),
  // dir 由网页版目录选择器给出（后端不再弹原生框）；返回落盘路径。
  Export: (remote: string, dir: string) => call<string>('/files/export', {remote, dir}),
}

/** CacheInfo：缓存目录与占用（镜像 appstate.CacheInfo）。 */
export interface CacheInfo {
  dir: string // 实际生效的缓存根目录
  scope: string // 当前密库的作用域目录（未连接为空）
  chunkMb: number // 生效的分块大小（MB）
  limitMb: number // 容量上限（MB）
  bytes: number // 已占用字节
  entries: number // 条目数
  enabled: boolean // 分块缓存是否可用
}

/** Settings 域：偏好读写。 */
export const Settings = {
  Get: () => call<Record<string, unknown>>('/settings/get'),
  SetTheme: (index: number) => call<void>('/settings/settheme', {index}),
  SetFontSize: (px: number) => call<void>('/settings/setfontsize', {px}),
  SetCache: (limitMB: number, path: string) => call<void>('/settings/setcache', {limitMB, path}),
  // 分块大小 = 分块阈值（MB）：大于等于该值的文件按块缓存
  SetChunkSize: (mb: number) => call<void>('/settings/setchunksize', {mb}),
  CacheInfo: () => call<CacheInfo>('/settings/cacheinfo'),
  PurgeCache: () => call<CacheInfo>('/settings/purgecache'),
  SetTransfer: (chunkIndex: number, concurrent: number) =>
    call<void>('/settings/settransfer', {chunkIndex, concurrent}),
  SetAutoLock: (index: number) => call<void>('/settings/setautolock', {index}),
  SetMaxCores: (n: number) => call<void>('/settings/setmaxcores', {n}),
  SetSyncDir: (dir: string) => call<void>('/settings/setsyncdir', {dir}),
  SyncNow: () => call<number>('/settings/syncnow'),
}

/** 一个待上传条目（清单预览用；rel 是相对目标目录的逻辑路径）。 */
export interface UploadPlanItem {
  rel: string
  size: number
}

/**
 * 上传前清单（镜像 appstate.UploadPlan）。
 *
 * 直读本机路径上传前的「确认」依据：这些文件全部来自用户在本机选的路径，
 * 前端拿不到（也不该拿）它们的清单，只能让后端扫一遍报回来。
 */
export interface UploadPlan {
  items: UploadPlanItem[] // 明细，最多若干条（见后端 scanMaxDetail）
  totalFiles: number
  totalDirs: number
  totalBytes: number
  truncated: boolean // 已达后端扫描上限，统计不完整（必须如实告知用户）
}

/** Transfer 域：上传/下载/任务管理。 */
export const Transfer = {
  // 浏览器 multipart 流上传：items 为「File + 相对路径」（见 lib/upload.ts），
  // 后端按 paths 把 staging 镜像成嵌套目录再入队，从而保留文件夹结构。
  //
  // paths 与 files 是**同序平行数组**：第 i 个文件的相对路径即 paths[i]。
  // 旧客户端不带 paths 时后端退化为按文件名平铺上传。
  //
  // ⚠️ 这条通路**只能**用于拖放：浏览器拖放只给 File 对象，没有绝对路径，
  // 内容必须经浏览器读一遍并落到后端暂存目录（在用户机器上就是 C 盘）。
  // 主动点按钮选文件/文件夹请走下面的 UploadPaths。
  Upload: async (items: UploadItem[], remoteDir: string): Promise<void> => {
    const fd = new FormData()
    // 元数据字段排在 files 之前，便于服务端 MultipartReader 纯流式边读边落盘
    fd.append('remoteDir', remoteDir)
    fd.append('paths', JSON.stringify(items.map((it) => it.rel)))
    for (const it of items) fd.append('files', it.file, it.file.name)
    const resp = await fetch('/api/transfer/upload', {method: 'POST', body: fd})
    if (!resp.ok) {
      if (resp.status === 401 && typeof window !== 'undefined') {
        window.dispatchEvent(new CustomEvent('cp:unauthorized'))
      }
      let err: unknown
      try {
        err = await resp.json()
      } catch {
        err = {
          code: resp.status === 401 ? ApiCode.Unauthorized : ApiCode.Internal,
          message: `HTTP ${resp.status}`,
        }
      }
      throw unwrap(err)
    }
  },
  // 直读本机路径：后端自己打开这些文件，内容**完全不经过浏览器**，
  // 因此不在 C 盘留一份等大的暂存副本（用户 2026-09-27 的诉求）。
  //
  // 两个端点在后端都登记为「仅限本机」—— 它们能读主机任意路径的内容，
  // 远端调用会被 403 挡下。
  ScanPaths: (paths: string[]) => call<UploadPlan>('/transfer/scanpaths', {paths}),
  UploadPaths: (paths: string[], remoteDir: string) =>
    call<{enqueued: number}>('/transfer/uploadpaths', {paths, remoteDir}),
  // 下载端点 URL：浏览器 <a download> 触发保存（后端 /d/ 流式解密）。
  DownloadURL: (remote: string, display: string) =>
    call<{url: string}>('/transfer/downloadurl', {remote, display}),
  Tasks: () => call<appstate.TaskView[]>('/transfer/tasks'),
  Retry: (id: number) => call<void>('/transfer/retry', {id}),
  CancelAll: () => call<void>('/transfer/cancelall'),
  ClearFinished: () => call<void>('/transfer/clearfinished'),
}

/** Preview 域：媒体/缩略图代理 URL（走 /s/ /t/ 路径，非 JSON API）。 */
export const Preview = {
  MediaURL: (remote: string, display: string) =>
    call<string>('/preview/mediaurl', {remote, display}),
  ThumbURL: (remote: string) => call<string>('/preview/thumburl', {remote}),
  Revoke: (token: string) => call<void>('/preview/revoke', {token}),
}

/** LanAddr：一个可用于局域网访问的地址及其来源网卡（镜像 bind.LanAddr）。 */
export interface LanAddr {
  ip: string // IPv4 地址
  iface: string // 网卡名称（如「以太网」「WLAN」）
  url: string // 带访问令牌的完整地址（复制即用）
  virtual: boolean // 虚拟网卡/隧道上的地址：手机通常连不上，UI 需标注
}

/** LanStatus：局域网访问档状态（镜像 bind.Lan.Status 返回的 map）。 */
export interface LanStatus {
  enabled: boolean // 设置里已保存的开关
  active: boolean // 当前进程是否真的对局域网监听（切换开关需重启才生效）
  port: number // 实际监听端口（0 = 尚未监听）
  token: string // 访问令牌（拼接分享链接用；能拿到即已通过闸门）
  localUrl: string // 本机地址
  addrs: LanAddr[] // 局域网可分享地址（真实网卡在前、虚拟网卡在后）
}

/** Lan 域：局域网访问档（开关 / 分享地址 / 访问令牌）。 */
export const Lan = {
  Status: () => call<LanStatus>('/lan/status'),
  // 仅写设置、不热重载监听：开启后需重启程序才会真正绑到局域网，
  // 因此 UI 必须同时显示 enabled（已保存）与 active（当前生效）。
  SetEnabled: (on: boolean) => call<void>('/lan/setenabled', {on}),
  // 重新生成令牌：旧令牌立即失效，所有已授权远端设备需用新链接重新进入。
  RotateToken: () => call<{token: string}>('/lan/rotatetoken'),
}

/** 单张网卡的规则配置（镜像 bind.NicRule）。 */
export interface NicRule {
  iface: string
  enabled: boolean
  port: number // 0 = 跟随主端口；1..65535 = 该网卡独立绑定端口（如 80）
}

/** 单张网卡实时监听状态（镜像 web.NicState）。 */
export interface NicState {
  iface: string
  kind: 'vpn' | 'lan' | 'virtual'
  online: boolean
  ips: string[]
  enabled: boolean
  port: number
  activePort: number
  listening: boolean
  error: string
  urls: string[]
  baseUrls: string[]
}

/** 「网络管理」单列页实时快照（镜像 web.NetworkSnapshot）。 */
export interface NetworkSnapshot {
  localUrl: string
  localPort: number
  token: string
  activeCount: number
  legacyLan: boolean
  allowedHosts: string[]
  isLocal: boolean
  interfaces: NicState[]
}

/** Network 域：动态多网卡/多端口访问管理（热重载，无需重启）。 */
export const Network = {
  Status: () => call<NetworkSnapshot>('/net/status'),
  Refresh: () => call<NetworkSnapshot>('/net/refresh'),
  Apply: (rules: NicRule[]) => call<NetworkSnapshot>('/net/apply', {rules}),
  RemoveRule: (iface: string) => call<NetworkSnapshot>('/net/removerule', {iface}),
  RotateToken: () => call<{token: string}>('/net/rotatetoken'),
}

/** 会话来源信息：判断当前浏览器处于本机回环还是远端（WireGuard / 局域网）。 */
export interface SessionInfo {
  isLocal: boolean
  hasRemote: boolean
}

/** App 域：全局操作。 */
export const App = {
  Quit: () => call<void>('/app/quit'),
  Ping: (token: string) => call<string>('/app/ping', {token}),
  Version: () => call<string>('/app/version'),
  Session: () => call<SessionInfo>('/app/session'),
  Logout: async () => {
    await fetch('/auth/logout', {method: 'POST'})
  },
}

export type {appstate}
