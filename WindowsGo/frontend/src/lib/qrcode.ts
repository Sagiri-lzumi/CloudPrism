// qrcode.ts —— 零依赖纯 TypeScript ISO/IEC 18004 二维码生成器（Byte 模式，ECC-L/M，Version 1~10）。
//
// 用于「网络管理」页为每个带令牌直达链接生成离线本地 SVG 二维码，绝不向任何外部服务发送含 token 的 URL。
// Version 10 + ECC-L 最多承载 271 字节 UTF-8，远超局域网/IPv6 + 64 字符令牌 URL 长度（约 90~130 字节）。

// GF(256) 本原多项式 0x11d 的指数/对数表（用于 Reed-Solomon 纠错码计算）
const GF_EXP = new Uint8Array(512)
const GF_LOG = new Uint8Array(256)
{
  let x = 1
  for (let i = 0; i < 255; i++) {
    GF_EXP[i] = x
    GF_LOG[x] = i
    x <<= 1
    if (x & 0x100) x ^= 0x11d
  }
  for (let i = 255; i < 512; i++) GF_EXP[i] = GF_EXP[i - 255]
}

function gfMul(a: number, b: number): number {
  return a === 0 || b === 0 ? 0 : GF_EXP[GF_LOG[a] + GF_LOG[b]]
}

/** 构造度为 degree 的 Reed-Solomon 生成多项式（系数从高次到低次，首项 1 省略）。 */
function rsGenPoly(degree: number): Uint8Array {
  let poly: number[] = [1]
  for (let i = 0; i < degree; i++) {
    const next = new Array<number>(poly.length + 1).fill(0)
    const root = GF_EXP[i]
    for (let j = 0; j < poly.length; j++) {
      next[j] ^= poly[j]
      next[j + 1] ^= gfMul(poly[j], root)
    }
    poly = next
  }
  return Uint8Array.from(poly.slice(1))
}

function rsRemainder(data: Uint8Array, ecCount: number): Uint8Array {
  const gen = rsGenPoly(ecCount)
  const rem = new Uint8Array(ecCount)
  for (let i = 0; i < data.length; i++) {
    const factor = data[i] ^ rem[0]
    rem.copyWithin(0, 1)
    rem[ecCount - 1] = 0
    if (factor !== 0) {
      for (let j = 0; j < ecCount; j++) {
        rem[j] ^= gfMul(gen[j], factor)
      }
    }
  }
  return rem
}

// ECC Level M（15% 容错，扫码兼顾密度与抗反光）Version 1..10 的块结构表：
// [总数据码字, 每块纠错码字, 组1块数, 组1数据码字, 组2块数, 组2数据码字]
type VersionSpec = readonly [number, number, number, number, number, number]

const SPEC_M: readonly (VersionSpec | null)[] = [
  null,
  [16, 10, 1, 16, 0, 0], // V1  21x21
  [28, 16, 1, 28, 0, 0], // V2  25x25
  [44, 26, 1, 44, 0, 0], // V3  29x29
  [64, 18, 2, 32, 0, 0], // V4  33x33
  [86, 24, 2, 43, 0, 0], // V5  37x37
  [108, 16, 4, 27, 0, 0], // V6  41x41
  [124, 18, 4, 31, 0, 0], // V7  45x45
  [154, 22, 2, 38, 2, 39], // V8  49x49
  [182, 22, 3, 36, 2, 37], // V9  53x53
  [216, 26, 4, 43, 1, 44], // V10 57x57
]

// 对齐图形中心坐标（ISO/IEC 18004 Annex E，Version 1..10）
const ALIGN_POS: readonly (readonly number[])[] = [
  [],
  [],
  [6, 18],
  [6, 22],
  [6, 26],
  [6, 30],
  [6, 34],
  [6, 22, 38],
  [6, 24, 42],
  [6, 26, 46],
  [6, 28, 50],
]

// Version 7..10 的 18 位版本信息 BCH(18,6) 码字
const VERSION_INFO: Record<number, number> = {
  7: 0x07c94,
  8: 0x085bc,
  9: 0x09a99,
  10: 0x0a4d3,
}

/** 计算 ECC-M（format 2bit=00）对应掩码 0..7 的 15 位格式信息（已与 0x5412 异或）。 */
function formatBitsM(mask: number): number {
  const data = (0b00 << 3) | (mask & 7) // ECC Level M = 00
  let rem = data << 10
  for (let i = 4; i >= 0; i--) {
    if ((rem >> (i + 10)) & 1) rem ^= 0x537 << i
  }
  return ((data << 10) | rem) ^ 0x5412
}

/** 构造最终交织后的码字序列（数据块 + 纠错块）。 */
function encodeCodewords(bytes: Uint8Array, ver: number, spec: VersionSpec): Uint8Array {
  const [totalData, ecPerBlock, g1Count, g1Data, g2Count, g2Data] = spec
  const bits: number[] = []
  const pushBits = (val: number, len: number) => {
    for (let i = len - 1; i >= 0; i--) bits.push((val >> i) & 1)
  }

  // 模式指示：Byte = 0100；字符计数位宽：V1~9 为 8 位，V10+ 为 16 位
  pushBits(0b0100, 4)
  pushBits(bytes.length, ver <= 9 ? 8 : 16)
  for (const b of bytes) pushBits(b, 8)

  const capBits = totalData * 8
  const term = Math.min(4, capBits - bits.length)
  pushBits(0, term)
  while (bits.length % 8 !== 0) bits.push(0)

  const dataCw = new Uint8Array(totalData)
  for (let i = 0; i < bits.length / 8; i++) {
    let v = 0
    for (let j = 0; j < 8; j++) v = (v << 1) | bits[i * 8 + j]
    dataCw[i] = v
  }
  let padIdx = bits.length / 8
  const pads = [0xec, 0x11]
  let p = 0
  while (padIdx < totalData) {
    dataCw[padIdx++] = pads[p++ & 1]
  }

  // 拆块并生成 RS 纠错码
  const dataBlocks: Uint8Array[] = []
  const ecBlocks: Uint8Array[] = []
  let off = 0
  for (let i = 0; i < g1Count; i++) {
    const blk = dataCw.subarray(off, off + g1Data)
    off += g1Data
    dataBlocks.push(blk)
    ecBlocks.push(rsRemainder(blk, ecPerBlock))
  }
  for (let i = 0; i < g2Count; i++) {
    const blk = dataCw.subarray(off, off + g2Data)
    off += g2Data
    dataBlocks.push(blk)
    ecBlocks.push(rsRemainder(blk, ecPerBlock))
  }

  // 按列交织数据块与纠错块
  const out: number[] = []
  const maxDataLen = Math.max(g1Data, g2Data)
  for (let i = 0; i < maxDataLen; i++) {
    for (const blk of dataBlocks) {
      if (i < blk.length) out.push(blk[i])
    }
  }
  for (let i = 0; i < ecPerBlock; i++) {
    for (const ec of ecBlocks) out.push(ec[i])
  }
  return Uint8Array.from(out)
}

function maskCond(mask: number, r: number, c: number): boolean {
  switch (mask) {
    case 0:
      return (r + c) % 2 === 0
    case 1:
      return r % 2 === 0
    case 2:
      return c % 3 === 0
    case 3:
      return (r + c) % 3 === 0
    case 4:
      return (Math.floor(r / 2) + Math.floor(c / 3)) % 2 === 0
    case 5:
      return ((r * c) % 2) + ((r * c) % 3) === 0
    case 6:
      return (((r * c) % 2) + ((r * c) % 3)) % 2 === 0
    default:
      return (((r + c) % 2) + ((r * c) % 3)) % 2 === 0
  }
}

/** 计算单个候选掩码的 ISO/IEC 18004 惩罚分（越低越易扫描）。 */
function penaltyScore(mod: Uint8Array, size: number): number {
  let score = 0
  const at = (r: number, c: number) => mod[r * size + c]

  // 规则 1：同行/同列连续 5+ 同色模块
  for (let r = 0; r < size; r++) {
    let run = 1
    for (let c = 1; c < size; c++) {
      if (at(r, c) === at(r, c - 1)) run++
      else {
        if (run >= 5) score += 3 + (run - 5)
        run = 1
      }
    }
    if (run >= 5) score += 3 + (run - 5)
  }
  for (let c = 0; c < size; c++) {
    let run = 1
    for (let r = 1; r < size; r++) {
      if (at(r, c) === at(r - 1, c)) run++
      else {
        if (run >= 5) score += 3 + (run - 5)
        run = 1
      }
    }
    if (run >= 5) score += 3 + (run - 5)
  }

  // 规则 2：2x2 同色块
  for (let r = 0; r < size - 1; r++) {
    for (let c = 0; c < size - 1; c++) {
      const v = at(r, c)
      if (v === at(r, c + 1) && v === at(r + 1, c) && v === at(r + 1, c + 1)) score += 3
    }
  }

  // 规则 4：深色模块比例偏离 50%
  let dark = 0
  for (let i = 0; i < mod.length; i++) if (mod[i]) dark++
  const k = Math.floor(Math.abs((dark * 100) / mod.length - 50) / 5)
  score += k * 10
  return score
}

export interface QrMatrix {
  size: number
  /** 行优先布尔数组（1 = 黑块，0 = 白块） */
  modules: Uint8Array
}

/** 将 UTF-8 文本编码为二维码矩阵（失败返回 null，例如超过 V10-M 容量上限 213 字节）。 */
export function encodeQr(text: string): QrMatrix | null {
  const bytes = new TextEncoder().encode(text)
  let ver = 0
  let spec: VersionSpec | null = null
  for (let v = 1; v < SPEC_M.length; v++) {
    const s = SPEC_M[v]!
    const countBits = v <= 9 ? 8 : 16
    const maxBytes = Math.floor((s[0] * 8 - 4 - countBits) / 8)
    if (bytes.length <= maxBytes) {
      ver = v
      spec = s
      break
    }
  }
  if (!ver || !spec) return null

  const size = ver * 4 + 17
  const base = new Uint8Array(size * size)
  const isFunc = new Uint8Array(size * size)
  const setFunc = (r: number, c: number, dark: boolean) => {
    if (r < 0 || r >= size || c < 0 || c >= size) return
    base[r * size + c] = dark ? 1 : 0
    isFunc[r * size + c] = 1
  }

  // 三个定位图形（7x7 + 1 格白边）
  const drawFinder = (tr: number, tc: number) => {
    for (let dr = -1; dr <= 7; dr++) {
      for (let dc = -1; dc <= 7; dc++) {
        const r = tr + dr
        const c = tc + dc
        if (r < 0 || r >= size || c < 0 || c >= size) continue
        const inBox = dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6
        const dark =
          inBox &&
          (dr === 0 || dr === 6 || dc === 0 || dc === 6 || (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4))
        setFunc(r, c, dark)
      }
    }
  }
  drawFinder(0, 0)
  drawFinder(0, size - 7)
  drawFinder(size - 7, 0)

  // 对齐图形（5x5）
  const aligns = ALIGN_POS[ver]
  for (const ar of aligns) {
    for (const ac of aligns) {
      if (isFunc[ar * size + ac]) continue
      for (let dr = -2; dr <= 2; dr++) {
        for (let dc = -2; dc <= 2; dc++) {
          const dark = Math.max(Math.abs(dr), Math.abs(dc)) !== 1
          setFunc(ar + dr, ac + dc, dark)
        }
      }
    }
  }

  // 时序图形（第 6 行与第 6 列）
  for (let i = 8; i < size - 8; i++) {
    if (!isFunc[6 * size + i]) setFunc(6, i, i % 2 === 0)
    if (!isFunc[i * size + 6]) setFunc(i, 6, i % 2 === 0)
  }

  // 格式信息预留区 + 暗模块 (4*ver+9, 8)
  for (let i = 0; i <= 8; i++) {
    if (i !== 6) {
      setFunc(8, i, false)
      setFunc(i, 8, false)
    }
  }
  for (let i = 0; i < 8; i++) setFunc(8, size - 1 - i, false)
  for (let i = 0; i < 7; i++) setFunc(size - 1 - i, 8, false)
  setFunc(size - 8, 8, true)

  // Version 7+ 版本信息区
  const vInfo = VERSION_INFO[ver]
  if (vInfo !== undefined) {
    for (let i = 0; i < 18; i++) {
      const dark = ((vInfo >> i) & 1) === 1
      const a = Math.floor(i / 3)
      const b = size - 11 + (i % 3)
      setFunc(a, b, dark)
      setFunc(b, a, dark)
    }
  }

  // 蛇形填充数据与纠错位流
  const codewords = encodeCodewords(bytes, ver, spec)
  let bitIdx = 0
  const totalBits = codewords.length * 8
  for (let right = size - 1; right >= 1; right -= 2) {
    if (right === 6) right = 5 // 跳过竖向时序列
    const upward = ((right + 1) & 2) === 0
    for (let vert = 0; vert < size; vert++) {
      const r = upward ? size - 1 - vert : vert
      for (let j = 0; j < 2; j++) {
        const c = right - j
        if (isFunc[r * size + c]) continue
        let bit = 0
        if (bitIdx < totalBits) {
          bit = (codewords[bitIdx >> 3] >> (7 - (bitIdx & 7))) & 1
          bitIdx++
        }
        base[r * size + c] = bit
      }
    }
  }

  // 写入格式信息辅助函数
  const writeFormat = (buf: Uint8Array, mask: number) => {
    const bits = formatBitsM(mask)
    const set = (r: number, c: number, bit: number) => {
      buf[r * size + c] = bit
    }
    for (let i = 0; i <= 5; i++) set(8, i, (bits >> (14 - i)) & 1)
    set(8, 7, (bits >> 8) & 1)
    set(8, 8, (bits >> 7) & 1)
    set(7, 8, (bits >> 6) & 1)
    for (let i = 9; i < 15; i++) set(14 - i, 8, (bits >> (14 - i)) & 1)
    for (let i = 0; i < 8; i++) set(8, size - 1 - i, (bits >> i) & 1)
    for (let i = 0; i < 7; i++) set(size - 1 - i, 8, (bits >> (14 - i)) & 1)
  }

  // 评估 8 种掩码并挑选惩罚分最低者
  let bestMask = 0
  let bestScore = Infinity
  let bestMod = new Uint8Array(size * size)
  for (let m = 0; m < 8; m++) {
    const cand = base.slice()
    for (let r = 0; r < size; r++) {
      for (let c = 0; c < size; c++) {
        if (!isFunc[r * size + c] && maskCond(m, r, c)) {
          cand[r * size + c] ^= 1
        }
      }
    }
    writeFormat(cand, m)
    const sc = penaltyScore(cand, size)
    if (sc < bestScore) {
      bestScore = sc
      bestMask = m
      bestMod = cand
    }
  }
  void bestMask
  return {size, modules: bestMod}
}

/** 将文本转为带 4 格静区的紧凑单路径 SVG Data 信息，供模板直接渲染 <svg><path /></svg>。 */
export function buildQrSvg(text: string, quiet = 4): {viewBox: string; path: string} | null {
  const qr = encodeQr(text)
  if (!qr) return null
  const dim = qr.size + quiet * 2
  const segs: string[] = []
  for (let r = 0; r < qr.size; r++) {
    let c = 0
    while (c < qr.size) {
      if (!qr.modules[r * qr.size + c]) {
        c++
        continue
      }
      const start = c
      while (c < qr.size && qr.modules[r * qr.size + c]) c++
      const len = c - start
      segs.push(`M${start + quiet},${r + quiet}h${len}v1h-${len}z`)
    }
  }
  return {
    viewBox: `0 0 ${dim} ${dim}`,
    path: segs.join(''),
  }
}
