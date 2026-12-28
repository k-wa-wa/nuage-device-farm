/**
 * 時間の表（タイムライン）の座標計算・帯配置・時刻整形を行う純粋関数群。
 */

import type { DeviceView, Lease, Reservation } from './types'

export const MS_PER_MINUTE = 60 * 1000
export const MS_PER_HOUR = 60 * MS_PER_MINUTE
export const SLOT_MINUTES = 30
export const SLOT_MS = SLOT_MINUTES * MS_PER_MINUTE

/** 1 回の表示窓の長さ（時間） */
export const WINDOW_HOURS = 48
/** 移動ボタン 1 回あたりのシフト量（時間） */
export const SHIFT_HOURS = 12
/** 「今」を左端から何時間分オフセットして見せるか */
export const NOW_LEAD_HOURS = 3

/**
 * 指定時刻を最も近い過去（または同時）の正時（00 分 00 秒）に丸める。
 */
export function floorToHour(ms: number): number {
  const d = new Date(ms)
  d.setMinutes(0, 0, 0)
  return d.getTime()
}

/**
 * 指定時刻を 30 分刻みへ切り下げる。
 */
export function floorToSlot(ms: number, slotMinutes = SLOT_MINUTES): number {
  const d = new Date(ms)
  const mins = d.getMinutes()
  d.setMinutes(Math.floor(mins / slotMinutes) * slotMinutes, 0, 0)
  return d.getTime()
}

/**
 * 指定時刻を 30 分刻みへ切り上げる（ちょうど境界ならそのまま）。
 */
export function ceilToSlot(ms: number, slotMinutes = SLOT_MINUTES): number {
  const floored = floorToSlot(ms, slotMinutes)
  return floored === ms ? ms : floored + slotMinutes * MS_PER_MINUTE
}

/**
 * 「今」を含む初期表示窓の開始時刻（正時）を計算する。
 */
export function computeDefaultWindowStart(nowMs: number): number {
  return floorToHour(nowMs) - NOW_LEAD_HOURS * MS_PER_HOUR
}

/**
 * 表示窓内の時間（ms）を横位置（px）へ変換する。
 */
export function timeToX(timeMs: number, windowStartMs: number, pxPerHour: number): number {
  return ((timeMs - windowStartMs) / MS_PER_HOUR) * pxPerHour
}

/**
 * 横位置（px）を表示窓内の 30 分スロット時刻（ms）へ変換する。
 */
export function xToSlotMs(
  x: number,
  windowStartMs: number,
  windowHours: number,
  pxPerHour: number,
): number {
  const totalSlots = (windowHours * 60) / SLOT_MINUTES
  const slotWidth = (pxPerHour * SLOT_MINUTES) / 60
  const rawIndex = Math.floor(x / slotWidth)
  const clamped = Math.max(0, Math.min(totalSlots - 1, rawIndex))
  return windowStartMs + clamped * SLOT_MS
}

export interface TimelineBand {
  id: string
  kind: 'lease' | 'reservation'
  deviceId: string
  leftPx: number
  widthPx: number
  /** 現在時刻の線までの長さ（使用中の帯で、進行中部分と延長猶予部分を分ける） */
  elapsedWidthPx: number
  openEnded: boolean
  clippedLeft: boolean
  clippedRight: boolean
  label: string
  subLabel: string
  lease?: Lease
  reservation?: Reservation
}

/**
 * デバイス 1 台分の貸出・予約を表示窓に収まる帯へ変換する。
 */
export function buildDeviceBands(
  view: DeviceView,
  windowStartMs: number,
  windowHours: number,
  pxPerHour: number,
  nowMs: number,
): TimelineBand[] {
  const windowEndMs = windowStartMs + windowHours * MS_PER_HOUR
  const totalWidth = windowHours * pxPerHour
  const bands: TimelineBand[] = []

  const lease = view.active_lease
  if (lease) {
    const startMs = Date.parse(lease.started_at)
    const endMs = Date.parse(lease.expires_at)
    if (Number.isFinite(startMs) && Number.isFinite(endMs) && endMs > windowStartMs && startMs < windowEndMs) {
      const clippedLeft = startMs < windowStartMs
      const clippedRight = endMs > windowEndMs
      const visStart = Math.max(startMs, windowStartMs)
      const visEnd = Math.min(endMs, windowEndMs)
      const leftPx = timeToX(visStart, windowStartMs, pxPerHour)
      const rawWidth = timeToX(visEnd, windowStartMs, pxPerHour) - leftPx
      const widthPx = Math.max(24, Math.min(rawWidth, totalWidth - leftPx))
      const nowX = timeToX(Math.min(Math.max(nowMs, visStart), visEnd), windowStartMs, pxPerHour)
      const elapsedWidthPx = Math.max(0, Math.min(widthPx, nowX - leftPx))

      bands.push({
        id: `lease:${lease.id}`,
        kind: 'lease',
        deviceId: view.device.id,
        leftPx,
        widthPx,
        elapsedWidthPx,
        openEnded: true,
        clippedLeft,
        clippedRight,
        label: lease.app,
        subLabel: lease.branch,
        lease,
      })
    }
  }

  for (const res of view.reservations) {
    if (res.released_at) continue
    const startMs = Date.parse(res.starts_at)
    if (!Number.isFinite(startMs)) continue
    const openEnded = res.mode === 'until_released' || !res.ends_at
    const endMs = openEnded ? windowEndMs : Date.parse(res.ends_at!)
    if (!Number.isFinite(endMs) || endMs <= windowStartMs || startMs >= windowEndMs) {
      continue
    }
    const clippedLeft = startMs < windowStartMs
    const clippedRight = openEnded ? true : endMs > windowEndMs
    const visStart = Math.max(startMs, windowStartMs)
    const visEnd = Math.min(endMs, windowEndMs)
    const leftPx = timeToX(visStart, windowStartMs, pxPerHour)
    const rawWidth = timeToX(visEnd, windowStartMs, pxPerHour) - leftPx
    const widthPx = Math.max(24, Math.min(rawWidth, totalWidth - leftPx))

    bands.push({
      id: `res:${res.id}`,
      kind: 'reservation',
      deviceId: view.device.id,
      leftPx,
      widthPx,
      elapsedWidthPx: 0,
      openEnded,
      clippedLeft,
      clippedRight,
      label: res.reserved_by,
      subLabel: openEnded ? '返すまで' : res.note,
      reservation: res,
    })
  }

  return bands
}

export interface HourTick {
  timeMs: number
  leftPx: number
  hourLabel: string
  dayLabel: string | null
  isMidnight: boolean
}

/**
 * 時間軸の目盛り（1 時間ごと）と日付境界ラベルを生成する。
 */
export function buildHourTicks(
  windowStartMs: number,
  windowHours: number,
  pxPerHour: number,
): HourTick[] {
  const ticks: HourTick[] = []
  for (let i = 0; i < windowHours; i++) {
    const timeMs = windowStartMs + i * MS_PER_HOUR
    const d = new Date(timeMs)
    const h = d.getHours()
    const isMidnight = h === 0
    const hourLabel = `${String(h).padStart(2, '0')}:00`
    const dayLabel = isMidnight ? `${d.getMonth() + 1}/${d.getDate()}` : null
    ticks.push({
      timeMs,
      leftPx: i * pxPerHour,
      hourLabel,
      dayLabel,
      isMidnight,
    })
  }
  return ticks
}

/**
 * ヘッダーに出す表示期間ラベル（例: 12月28日 – 12月30日）。
 */
export function formatWindowRangeLabel(windowStartMs: number, windowHours: number): string {
  const start = new Date(windowStartMs)
  const end = new Date(windowStartMs + windowHours * MS_PER_HOUR - MS_PER_MINUTE)
  const s = `${start.getMonth() + 1}月${start.getDate()}日`
  const e = `${end.getMonth() + 1}月${end.getDate()}日`
  return s === e ? s : `${s} – ${e}`
}

/**
 * 「HH:MM」形式の等幅時刻表示。
 */
export function formatClock(timeMs: number): string {
  const d = new Date(timeMs)
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

/**
 * 「M/D HH:MM」形式の短い日時表示。
 */
export function formatShortDateTime(isoOrMs: string | number | undefined): string {
  if (isoOrMs === undefined || isoOrMs === '') return '-'
  const d = typeof isoOrMs === 'number' ? new Date(isoOrMs) : new Date(isoOrMs)
  if (Number.isNaN(d.getTime())) return '-'
  return `${d.getMonth() + 1}/${d.getDate()} ${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

/**
 * ドラッグ開始・終了スロットから、正規化された [startMs, endMs] を返す。
 * endMs は終了スロットの末尾（+30 分）。
 */
export function normalizeSlotRange(anchorSlotMs: number, currentSlotMs: number): [number, number] {
  const startMs = Math.min(anchorSlotMs, currentSlotMs)
  const endMs = Math.max(anchorSlotMs, currentSlotMs) + SLOT_MS
  return [startMs, endMs]
}

/**
 * 単一スロット押下時のデフォルト終了時刻（+1 時間）。
 */
export function defaultEndFromSlot(startMs: number): number {
  return startMs + MS_PER_HOUR
}
