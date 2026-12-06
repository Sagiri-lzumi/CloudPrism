// media.ts —— 文件预览类别判定（对照 WindowsPy/gui/preview_panel.py:39-42
// 四类扩展名集合）。网格缩略图、预览面板分流共用同一分类，避免口径分叉。

import {extOf} from './format'

/** 可内嵌流式播放的视频扩展名（大小写不敏感，比对时已小写，与后端 mime.go 对齐） */
export const VIDEO_EXTS = [
  '.mp4',
  '.m4v',
  '.mkv',
  '.avi',
  '.mov',
  '.webm',
  '.flv',
  '.3gp',
  '.ts',
  '.m2ts',
  '.wmv',
  '.mpg',
  '.mpeg',
]

/** 可内嵌播放的音频扩展名（与后端 mime.go 对齐） */
export const AUDIO_EXTS = ['.mp3', '.flac', '.wav', '.aac', '.ogg', '.oga', '.opus', '.m4a']

/** 可请求加密缩略图并展示的图片扩展名（覆盖 iOS HEIC/HEIF、AVIF 与 TIFF/ICO） */
export const IMAGE_EXTS = [
  '.jpg',
  '.jpeg',
  '.png',
  '.gif',
  '.bmp',
  '.webp',
  '.avif',
  '.heic',
  '.heif',
  '.tif',
  '.tiff',
  '.ico',
]

/** 可代理拉取并纯文本渲染的扩展名（含外挂字幕 .srt/.vtt） */
export const TEXT_EXTS = ['.txt', '.md', '.log', '.json', '.xml', '.csv', '.srt', '.vtt']

/** 交给浏览器内置阅读器内嵌翻阅的扩展名（/s/ 以 application/pdf 内联输出） */
export const DOC_EXTS = ['.pdf']

export type MediaKind = 'video' | 'audio' | 'image' | 'text' | 'pdf' | 'other'

/** 按展示名扩展名归类预览类别；目录/无扩展名一律 other。 */
export function kindOf(display: string): MediaKind {
  const ext = extOf(display)
  if (VIDEO_EXTS.includes(ext)) return 'video'
  if (AUDIO_EXTS.includes(ext)) return 'audio'
  if (IMAGE_EXTS.includes(ext)) return 'image'
  if (TEXT_EXTS.includes(ext)) return 'text'
  if (DOC_EXTS.includes(ext)) return 'pdf'
  return 'other'
}

/** 预览类别图标（网格占位 / 预览面板头部共用）。 */
export const KIND_ICON: Record<MediaKind, string> = {
  video: 'video',
  audio: 'headphone',
  image: 'photo',
  text: 'document',
  pdf: 'document',
  other: 'document',
}
