/**
 * 時間の表（タイムライン）の座標計算・帯配置・時刻整形・操作判定を行う純粋関数群。
 */

import type { DeviceView, Lease, Reservation } from './types'

export const MS_PER_MINUTE = 60 * 1000
export const MS_PER_HOUR = 60 * MS_PER_MINUTE
export const SLOT_MINUTES = 30
export const SLOT_MS = SLOT_MINUTES * MS_PER_MINUTE
/** 予約フォームの日付入力で許可する最小・最大年 */
export const MIN_INPUT_YEAR = 1900
export const MAX_INPUT_YEAR = 9999
/** 「返すまで」の開始時刻を「今から」として許容する過去側の猶予（画面を開いて数分後に押す操作を壊さない） */
export const PAST_START_GRACE_MS = 5 * MS_PER_MINUTE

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
 * 人が手動で横送りしていないとき、「今」を表示窓と可視幅の中に保ち続けるために窓をずらすべきか判定する。
 */
export function shouldFollowNowWindow(
  windowStartMs: number,
  windowHours: number,
  nowMs: number,
  userPanned: boolean,
  viewport?: {
    scrollLeftPx: number
    viewportTrackWidthPx: number
    pxPerHour: number
  },
): boolean {
  if (userPanned) return false
  const windowEndMs = windowStartMs + windowHours * MS_PER_HOUR
  // 左端から 2 時間未満、または右端から 12 時間未満になったら追従する
  const minNow = windowStartMs + 2 * MS_PER_HOUR
  const maxNow = windowEndMs - 12 * MS_PER_HOUR
  if (nowMs < minNow || nowMs > maxNow) return true

  if (viewport && viewport.viewportTrackWidthPx > 0 && viewport.pxPerHour > 0) {
    const nowX = timeToX(nowMs, windowStartMs, viewport.pxPerHour)
    const visStart = viewport.scrollLeftPx
    const visEnd = viewport.scrollLeftPx + viewport.viewportTrackWidthPx
    const rightMargin = Math.min(viewport.pxPerHour * 1.0, viewport.viewportTrackWidthPx * 0.25)
    const leftMargin = Math.min(viewport.pxPerHour * 0.5, viewport.viewportTrackWidthPx * 0.1)
    if (nowX < visStart + leftMargin || nowX > visEnd - rightMargin) {
      return true
    }
  }
  return false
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

/**
 * 横スクロール位置から、表の左端に見えている時刻の日付ラベル（M/D）を返す。
 */
export function computeVisibleDateLabel(
  windowStartMs: number,
  scrollLeftPx: number,
  pxPerHour: number,
): string {
  const safeScroll = Math.max(0, scrollLeftPx)
  const safePx = pxPerHour > 0 ? pxPerHour : 64
  const visibleStartMs = windowStartMs + (safeScroll / safePx) * MS_PER_HOUR
  const d = new Date(visibleStartMs)
  return `${d.getMonth() + 1}/${d.getDate()}`
}

/**
 * 横スクロール位置から、表の左端に見えている時刻の日付（YYYY-MM-DD）を返す。
 */
export function computeVisibleDateValue(
  windowStartMs: number,
  scrollLeftPx: number,
  pxPerHour: number,
): string {
  const safeScroll = Math.max(0, scrollLeftPx)
  const safePx = pxPerHour > 0 ? pxPerHour : 64
  const visibleStartMs = windowStartMs + (safeScroll / safePx) * MS_PER_HOUR
  return formatDateInputValue(visibleStartMs)
}

/**
 * ローカルタイムの時刻（ms）を `input[type="date"]` 用の `YYYY-MM-DD` に整形する。
 */
export function formatDateInputValue(ms: number): string {
  const d = new Date(ms)
  const y = String(d.getFullYear()).padStart(4, '0')
  const m = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  return `${y}-${m}-${day}`
}

/**
 * `input[type="date"]` の `YYYY-MM-DD` をローカルタイム当日 00:00 の ms へ変換する。
 * 不正な形式や実在しない日付（例: 2026-02-31）は null を返す。
 */
export function parseDateInputToWindowStart(value: string): number | null {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(value.trim())
  if (!m) return null
  const year = Number(m[1])
  const month = Number(m[2])
  const day = Number(m[3])
  if (month < 1 || month > 12 || day < 1 || day > 31) return null
  const d = new Date(year, month - 1, day, 0, 0, 0, 0)
  if (d.getFullYear() !== year || d.getMonth() !== month - 1 || d.getDate() !== day) {
    return null
  }
  return d.getTime()
}

/**
 * `YYYY-MM-DDTHH:mm` を日付部と時刻部に分ける。
 */
export function splitLocalDateTime(value: string): { date: string; time: string } {
  const [date = '', time = ''] = value.split('T')
  return { date, time: time.slice(0, 5) }
}

/**
 * 日付部と時刻部を `YYYY-MM-DDTHH:mm` に結合する。
 */
export function joinLocalDateTime(date: string, time: string): string {
  return `${date}T${time}`
}

/**
 * `YYYY-MM-DD` または `YYYY-MM-DDTHH:mm` の年が入力許可範囲（1900〜9999）かを判定する。
 */
export function isValidInputYear(value: string): boolean {
  const match = /^(\d+)-/.exec(value)
  if (!match) return false
  const year = Number(match[1])
  return Number.isFinite(year) && year >= MIN_INPUT_YEAR && year <= MAX_INPUT_YEAR
}

/**
 * `YYYY-MM-DDTHH:mm` の年が許可範囲かつ有効なローカル日時であればエポックミリ秒を返す。
 */
export function parseValidLocalDateTimeMs(value: string): number | null {
  if (!isValidInputYear(value)) return null
  const ms = new Date(value).getTime()
  return Number.isFinite(ms) ? ms : null
}

/**
 * 「返すまで」の予約開始が現在時刻より許容猶予を超えて過去かを判定する。
 */
export function isStartTooFarInPast(
  startMs: number,
  nowMs: number,
  graceMs = PAST_START_GRACE_MS,
): boolean {
  return startMs < nowMs - graceMs
}

/**
 * スロット [slotMs, slotMs + SLOT_MS) が完全に過去かを判定する。
 * 現在時刻を含む進行中のスロットは過去扱いしない。
 */
export function isSlotPast(slotMs: number, nowMs: number): boolean {
  return slotMs + SLOT_MS <= nowMs
}

function intervalOverlaps(
  aStart: number,
  aEnd: number | null,
  bStart: number,
  bEnd: number | null,
): boolean {
  if (aEnd !== null && aEnd <= bStart) return false
  if (bEnd !== null && bEnd <= aStart) return false
  return true
}

/**
 * 指定時間帯 [startMs, endMs) と重なる進行中の貸出（あれば）を返す。
 * endMs が null の場合は「返すまで」（正の無限大）として扱う。
 */
export function findOverlappingLease(
  view: DeviceView | undefined,
  startMs: number,
  endMs: number | null,
): Lease | null {
  if (!view?.active_lease || !Number.isFinite(startMs)) return null
  if (endMs !== null && (!Number.isFinite(endMs) || endMs <= startMs)) return null
  const leaseStart = Date.parse(view.active_lease.started_at)
  const leaseEnd = Date.parse(view.active_lease.expires_at)
  if (!Number.isFinite(leaseStart) || !Number.isFinite(leaseEnd)) return null
  return intervalOverlaps(startMs, endMs, leaseStart, leaseEnd) ? view.active_lease : null
}

export type LeaseOverlapKind = 'immediate' | 'shorten'

/**
 * 指定時間帯 [startMs, endMs) と重なる進行中の貸出を、即時切断（immediate）か期限短縮（shorten）かに分類する。
 */
export function classifyLeaseOverlap(
  view: DeviceView | undefined,
  startMs: number,
  endMs: number | null,
  nowMs: number,
): { lease: Lease; kind: LeaseOverlapKind } | null {
  const lease = findOverlappingLease(view, startMs, endMs)
  if (!lease) return null
  return {
    lease,
    kind: startMs <= nowMs ? 'immediate' : 'shorten',
  }
}

/**
 * 指定スロットが進行中の貸出または未解除の予約と重なるかを判定する。
 */
export function isSlotOccupied(view: DeviceView, slotMs: number): boolean {
  const slotEnd = slotMs + SLOT_MS
  if (findOverlappingLease(view, slotMs, slotEnd)) {
    return true
  }
  for (const res of view.reservations) {
    if (res.released_at) continue
    const rStart = Date.parse(res.starts_at)
    if (!Number.isFinite(rStart)) continue
    const rEnd = res.mode === 'until_released' || !res.ends_at ? null : Date.parse(res.ends_at)
    if (rEnd !== null && !Number.isFinite(rEnd)) continue
    if (intervalOverlaps(slotMs, slotEnd, rStart, rEnd)) {
      return true
    }
  }
  return false
}

/**
 * 指定スロットから新規予約を開始できるか（過去でなく、帯と重ならないか）を返す。
 */
export function isSlotSelectable(view: DeviceView, slotMs: number, nowMs: number): boolean {
  return !isSlotPast(slotMs, nowMs) && !isSlotOccupied(view, slotMs)
}

/**
 * スロットを押して新規予約を開くときの開始・終了時刻を決める。
 * 現在時刻を含むスロットなら開始を現在時刻（分単位切り上げ）に合わせ、
 * 終了は既定 +1 時間としつつ、直後の予約・貸出開始で止める。
 */
export function computeInitialBookingRange(
  view: DeviceView,
  slotMs: number,
  nowMs: number,
): [number, number] {
  const minStart = Math.ceil(nowMs / MS_PER_MINUTE) * MS_PER_MINUTE
  const startMs = slotMs < minStart && slotMs + SLOT_MS > nowMs ? minStart : slotMs
  let endMs = startMs + MS_PER_HOUR

  const nextStarts: number[] = []
  if (view.active_lease) {
    const lStart = Date.parse(view.active_lease.started_at)
    if (Number.isFinite(lStart) && lStart > startMs) {
      nextStarts.push(lStart)
    }
  }
  for (const res of view.reservations) {
    if (res.released_at) continue
    const rStart = Date.parse(res.starts_at)
    if (Number.isFinite(rStart) && rStart > startMs) {
      nextStarts.push(rStart)
    }
  }
  for (const nextStart of nextStarts) {
    if (nextStart < endMs) {
      endMs = nextStart
    }
  }
  if (endMs <= startMs) {
    endMs = Math.min(slotMs + SLOT_MS, startMs + SLOT_MS)
  }
  return [startMs, endMs]
}

/**
 * ドラッグ選択の終了スロットを、過去・帯と重なる位置を越えない範囲へ制限する。
 */
export function clampSlotRangeEnd(
  view: DeviceView,
  anchorSlotMs: number,
  currentSlotMs: number,
  nowMs: number,
): number {
  if (currentSlotMs === anchorSlotMs) return anchorSlotMs
  const step = currentSlotMs > anchorSlotMs ? SLOT_MS : -SLOT_MS
  let lastValid = anchorSlotMs
  for (let s = anchorSlotMs + step; step > 0 ? s <= currentSlotMs : s >= currentSlotMs; s += step) {
    if (!isSlotSelectable(view, s, nowMs)) break
    lastValid = s
  }
  return lastValid
}

/**
 * 最初にキーボードフォーカス（tabIndex=0）を置くセルを決める。
 * 各台の行で「今以降かつ空いている最初のスロット」を探す。
 */
export function findInitialTabCell(
  devices: ReadonlyArray<DeviceView>,
  windowStartMs: number,
  windowHours: number,
  nowMs: number,
): { row: number; col: number } | null {
  const slotsCount = (windowHours * 60) / SLOT_MINUTES
  const startCol = Math.max(0, Math.min(slotsCount - 1, Math.floor((nowMs - windowStartMs) / SLOT_MS)))

  for (let row = 0; row < devices.length; row++) {
    for (let col = startCol; col < slotsCount; col++) {
      const slotMs = windowStartMs + col * SLOT_MS
      if (isSlotSelectable(devices[row], slotMs, nowMs)) {
        return { row, col }
      }
    }
  }
  return null
}

/**
 * 矢印キー移動先の選択可能スロットを探す。見つからなければ null を返す。
 */
export function findNextSelectableCell(
  devices: ReadonlyArray<DeviceView>,
  rowIdx: number,
  colIdx: number,
  dir: 'left' | 'right' | 'up' | 'down',
  windowStartMs: number,
  windowHours: number,
  nowMs: number,
): { row: number; col: number } | null {
  const slotsCount = (windowHours * 60) / SLOT_MINUTES
  if (devices.length === 0 || slotsCount === 0) return null

  if (dir === 'left' || dir === 'right') {
    const view = devices[rowIdx]
    if (!view) return null
    const step = dir === 'right' ? 1 : -1
    for (let col = colIdx + step; col >= 0 && col < slotsCount; col += step) {
      const slotMs = windowStartMs + col * SLOT_MS
      if (isSlotSelectable(view, slotMs, nowMs)) {
        return { row: rowIdx, col }
      }
    }
    return null
  }

  const rowStep = dir === 'down' ? 1 : -1
  for (let row = rowIdx + rowStep; row >= 0 && row < devices.length; row += rowStep) {
    const view = devices[row]
    const sameColMs = windowStartMs + colIdx * SLOT_MS
    if (isSlotSelectable(view, sameColMs, nowMs)) {
      return { row, col: colIdx }
    }
    // 同じ列が塞がっていれば、近い左右の空きスロットを探す
    for (let delta = 1; delta < slotsCount; delta++) {
      const right = colIdx + delta
      if (right < slotsCount && isSlotSelectable(view, windowStartMs + right * SLOT_MS, nowMs)) {
        return { row, col: right }
      }
      const left = colIdx - delta
      if (left >= 0 && isSlotSelectable(view, windowStartMs + left * SLOT_MS, nowMs)) {
        return { row, col: left }
      }
    }
  }
  return null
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
