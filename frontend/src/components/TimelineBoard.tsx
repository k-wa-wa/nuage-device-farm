import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent, type PointerEvent } from 'react'
import { Calendar, Plus } from 'lucide-react'
import {
  buildDeviceBands,
  buildHourTicks,
  clampSlotRangeEnd,
  computeInitialBookingRange,
  computeVisibleDateLabel,
  computeVisibleDateValue,
  findInitialTabCell,
  findNextSelectableCell,
  formatClock,
  formatDateInputValue,
  formatShortDateTime,
  isSlotPast,
  isSlotSelectable,
  MS_PER_HOUR,
  normalizeSlotRange,
  parseDateInputToWindowStart,
  shouldFollowNowWindow,
  SLOT_MINUTES,
  SLOT_MS,
  timeToX,
  xToSlotMs,
  type TimelineBand,
} from '../timeline'
import type { DeviceView, Lease, Reservation } from '../types'
import { formatDeviceHeading, formatTimelineDeviceName } from '../utils'
import { healthErrorLabel } from './DeviceDetailModal'

export interface FocusAfterBookingTarget {
  deviceId: string
  reservationId?: string
  startMs: number
}

export interface FocusAfterReleaseTarget {
  deviceId: string
  reservationId: string
  startMs: number
}

interface TimelineBoardProps {
  devices: DeviceView[]
  suffixes?: string[]
  windowStartMs: number
  windowHours: number
  nowMs: number
  focusNowSignal: number
  focusWindowStartSignal: number
  userPanned: boolean
  modalOpen: boolean
  focusAfterBooking: FocusAfterBookingTarget | null
  onConsumeFocusAfterBooking: () => void
  focusAfterRelease: FocusAfterReleaseTarget | null
  onConsumeFocusAfterRelease: () => void
  onSelectDate: (targetWindowStartMs: number) => void
  onFollowNowWindow: (nowMs: number) => void
  onUserPan: () => void
  onSelectDevice: (view: DeviceView) => void
  onSelectLease: (view: DeviceView, lease: Lease) => void
  onSelectReservation: (view: DeviceView, reservation: Reservation) => void
  onPickRange: (deviceId: string, startMs: number, endMs: number) => void
  onAddDevice: () => void
}

interface DragState {
  deviceId: string
  anchorSlotMs: number
  currentSlotMs: number
  pointerId: number
}

function useIsCompactViewport(): boolean {
  const [compact, setCompact] = useState(() =>
    typeof window !== 'undefined' ? window.matchMedia('(max-width: 767px)').matches : false,
  )
  useEffect(() => {
    const mq = window.matchMedia('(max-width: 767px)')
    const onChange = (e: MediaQueryListEvent) => setCompact(e.matches)
    setCompact(mq.matches)
    mq.addEventListener('change', onChange)
    return () => mq.removeEventListener('change', onChange)
  }, [])
  return compact
}

export function TimelineBoard({
  devices,
  suffixes,
  windowStartMs,
  windowHours,
  nowMs,
  focusNowSignal,
  focusWindowStartSignal,
  userPanned,
  modalOpen,
  focusAfterBooking,
  onConsumeFocusAfterBooking,
  focusAfterRelease,
  onConsumeFocusAfterRelease,
  onSelectDate,
  onFollowNowWindow,
  onUserPan,
  onSelectDevice,
  onSelectLease,
  onSelectReservation,
  onPickRange,
  onAddDevice,
}: TimelineBoardProps) {
  const compact = useIsCompactViewport()
  const scrollRef = useRef<HTMLDivElement | null>(null)
  const cornerRef = useRef<HTMLDivElement | null>(null)
  const slotButtonRefs = useRef<Map<string, HTMLButtonElement>>(new Map())
  const deviceButtonRefs = useRef<Map<string, HTMLButtonElement>>(new Map())
  const didInitialScrollRef = useRef(false)
  const lastFocusSignalRef = useRef(focusNowSignal)
  const lastWindowStartSignalRef = useRef(focusWindowStartSignal)
  const programmaticScrollRef = useRef(false)
  const expectedScrollLeftRef = useRef<number | null>(null)
  const savedScrollLeftRef = useRef<number | null>(null)
  const prevModalOpenRef = useRef(modalOpen)
  const lastTriggerRef = useRef<{
    el: HTMLElement | null
    deviceId: string | null
    rowIdx: number
    colIdx: number | null
  } | null>(null)

  const pxPerHour = compact ? 88 : 64
  const slotWidth = (pxPerHour * SLOT_MINUTES) / 60
  const slotsCount = (windowHours * 60) / SLOT_MINUTES
  const trackWidth = windowHours * pxPerHour
  const windowEndMs = windowStartMs + windowHours * MS_PER_HOUR

  const [scrollLeft, setScrollLeft] = useState(0)
  const [drag, setDrag] = useState<DragState | null>(null)
  const [draftDate, setDraftDate] = useState<string | null>(null)
  const dateTypingRef = useRef(false)
  const dragRef = useRef<DragState | null>(null)
  dragRef.current = drag

  const deviceById = useMemo(() => {
    const map = new Map<string, DeviceView>()
    for (const v of devices) map.set(v.device.id, v)
    return map
  }, [devices])

  const ticks = useMemo(
    () => buildHourTicks(windowStartMs, windowHours, pxPerHour),
    [windowStartMs, windowHours, pxPerHour],
  )

  const slotTimes = useMemo(() => {
    const list: number[] = []
    for (let i = 0; i < slotsCount; i++) {
      list.push(windowStartMs + i * SLOT_MS)
    }
    return list
  }, [windowStartMs, slotsCount])

  const initialTabCell = useMemo(
    () => findInitialTabCell(devices, windowStartMs, windowHours, nowMs),
    [devices, windowStartMs, windowHours, nowMs],
  )

  const [activeCell, setActiveCell] = useState<{ row: number; col: number } | null>(initialTabCell)

  useEffect(() => {
    setActiveCell((prev) => {
      if (prev && devices[prev.row]) {
        const slotMs = windowStartMs + prev.col * SLOT_MS
        if (prev.col >= 0 && prev.col < slotsCount && isSlotSelectable(devices[prev.row], slotMs, nowMs)) {
          return prev
        }
      }
      return initialTabCell
    })
  }, [devices, windowStartMs, slotsCount, nowMs, initialTabCell])

  const visibleDateLabel = useMemo(
    () => computeVisibleDateLabel(windowStartMs, scrollLeft, pxPerHour),
    [windowStartMs, scrollLeft, pxPerHour],
  )
  const visibleDateValue = useMemo(
    () => computeVisibleDateValue(windowStartMs, scrollLeft, pxPerHour),
    [windowStartMs, scrollLeft, pxPerHour],
  )
  const minDateValue = useMemo(() => formatDateInputValue(nowMs), [nowMs])
  const commitDateInput = useCallback(
    (raw: string) => {
      dateTypingRef.current = false
      setDraftDate(null)
      const nextStart = parseDateInputToWindowStart(raw)
      const todayStart = parseDateInputToWindowStart(minDateValue)
      if (nextStart === null) return
      if (todayStart !== null && nextStart < todayStart) return
      onSelectDate(nextStart)
    },
    [minDateValue, onSelectDate],
  )

  const nowInWindow = nowMs >= windowStartMs && nowMs <= windowEndMs
  const nowX = nowInWindow ? timeToX(nowMs, windowStartMs, pxPerHour) : null

  const getLabelColWidth = useCallback((): number => {
    const corner = cornerRef.current
    if (corner) return corner.getBoundingClientRect().width
    return compact ? 128 : 220
  }, [compact])

  const applyProgrammaticScroll = useCallback((nextLeft: number) => {
    const el = scrollRef.current
    if (!el) return
    const clamped = Math.max(0, nextLeft)
    programmaticScrollRef.current = true
    expectedScrollLeftRef.current = clamped
    el.scrollLeft = clamped
    setScrollLeft(clamped)
    window.requestAnimationFrame(() => {
      programmaticScrollRef.current = false
      if (expectedScrollLeftRef.current !== null && Math.abs(el.scrollLeft - expectedScrollLeftRef.current) <= 2) {
        expectedScrollLeftRef.current = null
      }
    })
  }, [])

  const scrollToNow = useCallback(() => {
    const el = scrollRef.current
    if (!el || nowX === null) return
    const lead = compact ? Math.round(pxPerHour * 0.9) : pxPerHour * 3
    applyProgrammaticScroll(nowX - lead)
  }, [nowX, compact, pxPerHour, applyProgrammaticScroll])

  const captureBeforeOpen = useCallback(
    (
      trigger: HTMLElement | null,
      info?: { deviceId?: string | null; rowIdx?: number; colIdx?: number | null },
    ) => {
      const el = scrollRef.current
      if (el) {
        savedScrollLeftRef.current = el.scrollLeft
      }
      lastTriggerRef.current = {
        el: trigger,
        deviceId: info?.deviceId ?? null,
        rowIdx: info?.rowIdx ?? -1,
        colIdx: info?.colIdx ?? null,
      }
      // @nuage/ui の Modal は閉鎖時に previousActive.focus() を preventScroll なしで呼ぶため、
      // 表内要素のフォーカスをいったん外し、閉鎖時に自前で preventScroll: true で戻す。
      if (trigger && document.activeElement === trigger) {
        trigger.blur()
      } else if (
        el &&
        document.activeElement instanceof HTMLElement &&
        el.contains(document.activeElement)
      ) {
        document.activeElement.blur()
      }
    },
    [],
  )

  const focusFallbackInRow = useCallback(
    (deviceId: string | null, preferredCol: number | null) => {
      const el = scrollRef.current
      if (!el) return
      if (deviceId !== null) {
        const rowIdx = devices.findIndex((v) => v.device.id === deviceId)
        if (rowIdx >= 0) {
          const view = devices[rowIdx]
          const startCol =
            preferredCol !== null && preferredCol >= 0 && preferredCol < slotsCount
              ? preferredCol
              : Math.max(0, Math.min(slotsCount - 1, Math.floor((nowMs - windowStartMs) / SLOT_MS)))
          for (let col = startCol; col < slotsCount; col++) {
            const slotMs = windowStartMs + col * SLOT_MS
            if (isSlotSelectable(view, slotMs, nowMs)) {
              const slotBtn = slotButtonRefs.current.get(`${rowIdx}:${col}`)
              if (slotBtn && !slotBtn.disabled) {
                setActiveCell({ row: rowIdx, col })
                slotBtn.focus({ preventScroll: true })
                return
              }
            }
          }
        }
        const devBtn = deviceButtonRefs.current.get(deviceId)
        if (devBtn && devBtn.isConnected) {
          devBtn.focus({ preventScroll: true })
        }
      }
    },
    [devices, slotsCount, nowMs, windowStartMs],
  )

  useEffect(() => {
    if (!didInitialScrollRef.current && nowX !== null) {
      didInitialScrollRef.current = true
      scrollToNow()
      return
    }
    if (lastFocusSignalRef.current !== focusNowSignal) {
      lastFocusSignalRef.current = focusNowSignal
      scrollToNow()
    }
  }, [nowX, focusNowSignal, scrollToNow])

  useEffect(() => {
    if (lastWindowStartSignalRef.current !== focusWindowStartSignal) {
      lastWindowStartSignalRef.current = focusWindowStartSignal
      applyProgrammaticScroll(0)
    }
  }, [focusWindowStartSignal, applyProgrammaticScroll])

  // 開いたまま時刻が進んだとき、人が手動で送っていなければ「今」が可視幅から外れる前に追従させる。
  useEffect(() => {
    if (!didInitialScrollRef.current || userPanned || modalOpen) return
    const el = scrollRef.current
    if (!el) return
    const labelWidth = getLabelColWidth()
    const viewportTrackWidthPx = Math.max(0, el.clientWidth - labelWidth)
    if (
      shouldFollowNowWindow(windowStartMs, windowHours, nowMs, userPanned, {
        scrollLeftPx: el.scrollLeft,
        viewportTrackWidthPx,
        pxPerHour,
      })
    ) {
      onFollowNowWindow(nowMs)
    }
  }, [nowMs, windowStartMs, windowHours, userPanned, modalOpen, pxPerHour, getLabelColWidth, onFollowNowWindow])

  const ensureElementVisible = useCallback(
    (target: HTMLElement) => {
      const scroller = scrollRef.current
      if (!scroller) return
      const labelWidth = getLabelColWidth()
      const sRect = scroller.getBoundingClientRect()
      const bRect = target.getBoundingClientRect()
      const visLeft = sRect.left + labelWidth
      const visRight = sRect.right
      if (bRect.left < visLeft) {
        scroller.scrollLeft = Math.max(0, scroller.scrollLeft - (visLeft - bRect.left))
      } else if (bRect.right > visRight) {
        // 幅が可視領域より広い帯（返すまでの予約など）は、先頭（左端）が見える位置で止める。
        const maxShift = Math.max(0, bRect.left - visLeft)
        scroller.scrollLeft = scroller.scrollLeft + Math.min(bRect.right - visRight, maxShift)
      }
    },
    [getLabelColWidth],
  )

  const ensureBandStartVisible = useCallback(
    (target: HTMLElement) => {
      const scroller = scrollRef.current
      if (!scroller) return
      const labelWidth = getLabelColWidth()
      const sRect = scroller.getBoundingClientRect()
      const bRect = target.getBoundingClientRect()
      const visLeft = sRect.left + labelWidth
      const visRight = sRect.right
      const visWidth = Math.max(0, visRight - visLeft)
      // 帯の左端（開始位置）がすでに可視範囲内なら動かさない。
      // 「返すまで」など右端が表示窓の外まで伸びる帯で、横送りや「今」の追従停止を起こさないためである。
      if (bRect.left >= visLeft && bRect.left < visRight) {
        return
      }
      const lead = Math.min(pxPerHour * 0.5, visWidth * 0.2)
      const nextLeft = Math.max(0, scroller.scrollLeft + (bRect.left - visLeft) - lead)
      const nowStillVisible =
        nowX !== null && nowX >= nextLeft && nowX <= nextLeft + visWidth
      if (nowStillVisible) {
        applyProgrammaticScroll(nextLeft)
      } else {
        scroller.scrollLeft = nextLeft
      }
    },
    [getLabelColWidth, pxPerHour, nowX, applyProgrammaticScroll],
  )

  // モーダル閉鎖時に横位置を保ち、キーボード予約後は作成した帯（または次の空きマス）へフォーカスを移す。
  useEffect(() => {
    const wasOpen = prevModalOpenRef.current
    prevModalOpenRef.current = modalOpen
    if (!wasOpen && modalOpen) {
      if (savedScrollLeftRef.current === null && scrollRef.current) {
        savedScrollLeftRef.current = scrollRef.current.scrollLeft
      }
      return
    }
    if (wasOpen && !modalOpen) {
      const savedLeft = savedScrollLeftRef.current
      savedScrollLeftRef.current = null
      const el = scrollRef.current
      if (el && savedLeft !== null && Math.abs(el.scrollLeft - savedLeft) > 1) {
        applyProgrammaticScroll(savedLeft)
      }

      const booked = focusAfterBooking
      const released = focusAfterRelease
      const triggerInfo = lastTriggerRef.current
      lastTriggerRef.current = null

      if (booked) {
        onConsumeFocusAfterBooking()
        if (el && booked.reservationId) {
          const bandBtn = el.querySelector<HTMLButtonElement>(
            `button[data-reservation-id="${CSS.escape(booked.reservationId)}"]`,
          )
          if (bandBtn && bandBtn.isConnected) {
            bandBtn.focus({ preventScroll: true })
            ensureBandStartVisible(bandBtn)
            return
          }
        }
        focusFallbackInRow(booked.deviceId, triggerInfo?.colIdx ?? null)
        return
      }

      if (released) {
        const stillPresent = devices.some((v) =>
          v.reservations.some((r) => r.id === released.reservationId && !r.released_at),
        )
        if (!stillPresent) {
          onConsumeFocusAfterRelease()
          const preferredCol = Math.max(
            0,
            Math.min(slotsCount - 1, Math.floor((released.startMs - windowStartMs) / SLOT_MS)),
          )
          focusFallbackInRow(released.deviceId, preferredCol)
        }
        return
      }

      const triggerEl = triggerInfo?.el
      if (
        triggerEl &&
        triggerEl.isConnected &&
        !(triggerEl instanceof HTMLButtonElement && triggerEl.disabled)
      ) {
        triggerEl.focus({ preventScroll: true })
      } else if (triggerInfo?.deviceId) {
        focusFallbackInRow(triggerInfo.deviceId, triggerInfo.colIdx)
      }
    }
  }, [
    modalOpen,
    devices,
    slotsCount,
    windowStartMs,
    focusAfterBooking,
    onConsumeFocusAfterBooking,
    focusAfterRelease,
    onConsumeFocusAfterRelease,
    applyProgrammaticScroll,
    ensureBandStartVisible,
    focusFallbackInRow,
  ])

  // 予約取消後、再取得の反映がモーダル閉鎖より遅れても帯が消えた直後にフォーカスを戻す。
  useEffect(() => {
    if (modalOpen || !focusAfterRelease) return
    const stillPresent = devices.some((v) =>
      v.reservations.some((r) => r.id === focusAfterRelease.reservationId && !r.released_at),
    )
    if (stillPresent) return
    onConsumeFocusAfterRelease()
    const preferredCol = Math.max(
      0,
      Math.min(slotsCount - 1, Math.floor((focusAfterRelease.startMs - windowStartMs) / SLOT_MS)),
    )
    focusFallbackInRow(focusAfterRelease.deviceId, preferredCol)
  }, [
    modalOpen,
    focusAfterRelease,
    devices,
    slotsCount,
    windowStartMs,
    onConsumeFocusAfterRelease,
    focusFallbackInRow,
  ])

  const handleScroll = () => {
    const el = scrollRef.current
    if (!el) return
    setScrollLeft(el.scrollLeft)
    if (programmaticScrollRef.current) {
      return
    }
    if (
      expectedScrollLeftRef.current !== null &&
      Math.abs(el.scrollLeft - expectedScrollLeftRef.current) <= 2
    ) {
      expectedScrollLeftRef.current = null
      return
    }
    expectedScrollLeftRef.current = null
    onUserPan()
  }

  const handleTrackPointerDown = (e: PointerEvent<HTMLDivElement>, view: DeviceView) => {
    // タッチ操作では横スクロールを優先する。ドラッグ範囲選択はマウス操作のみ行う。
    if (e.pointerType !== 'mouse' || e.button !== 0) return
    if ((e.target as HTMLElement).closest('[data-band="true"]')) return
    const rect = e.currentTarget.getBoundingClientRect()
    const slotMs = xToSlotMs(e.clientX - rect.left, windowStartMs, windowHours, pxPerHour)
    if (!isSlotSelectable(view, slotMs, nowMs)) return
    e.currentTarget.setPointerCapture(e.pointerId)
    setDrag({
      deviceId: view.device.id,
      anchorSlotMs: slotMs,
      currentSlotMs: slotMs,
      pointerId: e.pointerId,
    })
  }

  const handleTrackPointerMove = (e: PointerEvent<HTMLDivElement>, view: DeviceView) => {
    const cur = dragRef.current
    if (!cur || cur.deviceId !== view.device.id || cur.pointerId !== e.pointerId) return
    const rect = e.currentTarget.getBoundingClientRect()
    const rawSlotMs = xToSlotMs(e.clientX - rect.left, windowStartMs, windowHours, pxPerHour)
    const clampedSlotMs = clampSlotRangeEnd(view, cur.anchorSlotMs, rawSlotMs, nowMs)
    if (clampedSlotMs !== cur.currentSlotMs) {
      setDrag({ ...cur, currentSlotMs: clampedSlotMs })
    }
  }

  const handleTrackPointerUp = (e: PointerEvent<HTMLDivElement>, view: DeviceView, rowIdx: number) => {
    const cur = dragRef.current
    if (!cur || cur.deviceId !== view.device.id || cur.pointerId !== e.pointerId) return
    if (e.currentTarget.hasPointerCapture(e.pointerId)) {
      e.currentTarget.releasePointerCapture(e.pointerId)
    }
    setDrag(null)
    const targetSlotMs =
      cur.anchorSlotMs === cur.currentSlotMs
        ? cur.anchorSlotMs
        : Math.min(cur.anchorSlotMs, cur.currentSlotMs)
    const colIdx = Math.max(
      0,
      Math.min(slotsCount - 1, Math.round((targetSlotMs - windowStartMs) / SLOT_MS)),
    )
    const slotBtn = slotButtonRefs.current.get(`${rowIdx}:${colIdx}`) ?? null
    captureBeforeOpen(slotBtn, { deviceId: view.device.id, rowIdx, colIdx })
    if (cur.anchorSlotMs === cur.currentSlotMs) {
      const [startMs, endMs] = computeInitialBookingRange(view, cur.anchorSlotMs, nowMs)
      onPickRange(view.device.id, startMs, endMs)
    } else {
      const [rawStart, rawEnd] = normalizeSlotRange(cur.anchorSlotMs, cur.currentSlotMs)
      const [startMs] = computeInitialBookingRange(view, rawStart, nowMs)
      onPickRange(view.device.id, startMs, Math.max(startMs + SLOT_MS, rawEnd))
    }
  }

  const handleTrackPointerCancel = (e: PointerEvent<HTMLDivElement>) => {
    const cur = dragRef.current
    if (cur && cur.pointerId === e.pointerId) {
      setDrag(null)
    }
  }

  const handleSlotKeyDown = (
    e: KeyboardEvent<HTMLButtonElement>,
    rowIdx: number,
    colIdx: number,
    view: DeviceView,
    slotMs: number,
  ) => {
    const dirMap: Record<string, 'left' | 'right' | 'up' | 'down' | undefined> = {
      ArrowRight: 'right',
      ArrowLeft: 'left',
      ArrowDown: 'down',
      ArrowUp: 'up',
    }
    const dir = dirMap[e.key]
    if (dir) {
      e.preventDefault()
      const next = findNextSelectableCell(devices, rowIdx, colIdx, dir, windowStartMs, windowHours, nowMs)
      if (!next) return
      setActiveCell(next)
      const btn = slotButtonRefs.current.get(`${next.row}:${next.col}`)
      if (btn) {
        btn.focus({ preventScroll: true })
        ensureElementVisible(btn)
      }
      return
    }
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault()
      if (!isSlotSelectable(view, slotMs, nowMs)) return
      captureBeforeOpen(e.currentTarget, { deviceId: view.device.id, rowIdx, colIdx })
      const [startMs, endMs] = computeInitialBookingRange(view, slotMs, nowMs)
      onPickRange(view.device.id, startMs, endMs)
    }
  }

  const renderBand = (view: DeviceView, band: TimelineBand) => {
    const isLease = band.kind === 'lease'
    const deviceHeading = formatDeviceHeading(view.device.name, view.device.hostname, suffixes)
    const ariaLabel = isLease
      ? `${deviceHeading.title} 使用中 ${band.label} ${band.subLabel}`
      : `${deviceHeading.title} 予約 ${band.label}${band.openEnded ? ' 返すまで' : ''}`

    return (
      <button
        key={band.id}
        type="button"
        data-band="true"
        data-kind={band.kind}
        data-reservation-id={band.reservation?.id}
        data-open-ended={band.openEnded ? 'true' : undefined}
        data-clipped-left={band.clippedLeft ? 'true' : undefined}
        data-clipped-right={band.clippedRight ? 'true' : undefined}
        className={`df-tl-band df-tl-band-${band.kind}`}
        style={{ left: `${band.leftPx}px`, width: `${band.widthPx}px` }}
        aria-label={ariaLabel}
        onPointerDown={(e) => e.stopPropagation()}
        onClick={(e) => {
          e.stopPropagation()
          captureBeforeOpen(e.currentTarget, { deviceId: view.device.id })
          if (band.kind === 'lease' && band.lease) {
            onSelectLease(view, band.lease)
          } else if (band.kind === 'reservation' && band.reservation) {
            onSelectReservation(view, band.reservation)
          }
        }}
      >
        {isLease && band.elapsedWidthPx > 0 && (
          <span
            className="df-tl-band-elapsed"
            data-full={band.elapsedWidthPx >= band.widthPx ? 'true' : undefined}
            aria-hidden="true"
            style={{ width: `${band.elapsedWidthPx}px` }}
          />
        )}
        <span className="df-tl-band-content">
          <span className="df-tl-band-title">{band.label}</span>
          {band.subLabel && (
            <span className={`df-tl-band-sub${isLease ? ' df-mono' : ''}`}>
              {band.subLabel}
              {band.openEnded && band.kind === 'reservation' && ' →'}
            </span>
          )}
        </span>
      </button>
    )
  }

  return (
    <div
      ref={scrollRef}
      className={`df-tl-scroll${drag ? ' df-tl-dragging' : ''}`}
      data-compact={compact ? 'true' : undefined}
      onScroll={handleScroll}
      role="region"
      aria-label="デバイスの時間表"
    >
      <div className="df-tl-inner" style={{ width: `calc(var(--df-label-col) + ${trackWidth}px)` }}>
        {/* 時刻目盛りヘッダー */}
        <div className="df-tl-header">
          <div ref={cornerRef} className="df-tl-corner">
            <label className="df-tl-date-picker">
              <span className="df-tl-date-label df-mono df-tabular">
                {visibleDateLabel}
              </span>
              <Calendar size={13} className="df-tl-date-icon" aria-hidden="true" />
              <input
                type="date"
                className="df-tl-date-input"
                aria-label="表示する日付を選択"
                min={minDateValue}
                value={draftDate ?? visibleDateValue}
                onClick={(e) => {
                  dateTypingRef.current = false
                  try {
                    e.currentTarget.showPicker?.()
                  } catch {
                    // showPicker 非対応または制限環境ではブラウザ既定動作に任せる
                  }
                }}
                onKeyDown={(e) => {
                  if (/^[0-9]$/.test(e.key)) {
                    dateTypingRef.current = true
                    return
                  }
                  if (e.key === 'Enter') {
                    if (dateTypingRef.current && draftDate !== null) {
                      e.preventDefault()
                      commitDateInput(draftDate)
                      return
                    }
                    try {
                      e.currentTarget.showPicker?.()
                    } catch {
                      // 同上
                    }
                  } else if (e.key === ' ') {
                    try {
                      e.currentTarget.showPicker?.()
                    } catch {
                      // 同上
                    }
                  } else if (e.key === 'Escape') {
                    dateTypingRef.current = false
                    setDraftDate(null)
                  }
                }}
                onChange={(e) => {
                  const raw = e.target.value
                  const yearPrefix = /^(\d{4})-/.exec(raw)
                  if (dateTypingRef.current || (yearPrefix && Number(yearPrefix[1]) < 1900)) {
                    dateTypingRef.current = true
                    setDraftDate(raw)
                    return
                  }
                  commitDateInput(raw)
                }}
                onBlur={() => {
                  if (draftDate !== null) {
                    commitDateInput(draftDate)
                  } else {
                    dateTypingRef.current = false
                  }
                }}
              />
            </label>
          </div>
          <div className="df-tl-axis" style={{ width: `${trackWidth}px` }}>
            {ticks.map((t) => (
              <div
                key={t.timeMs}
                className={`df-tl-tick${t.isMidnight ? ' df-tl-tick-midnight' : ''}`}
                style={{ left: `${t.leftPx}px`, width: `${pxPerHour}px` }}
              >
                <span className="df-tl-tick-day df-mono">{t.dayLabel ?? ''}</span>
                <span className="df-tl-tick-hour df-mono df-tabular">{t.hourLabel}</span>
              </div>
            ))}
            {nowX !== null && (
              <div
                className="df-tl-now-badge df-mono df-tabular"
                style={{ left: `${nowX}px` }}
                aria-hidden="true"
              >
                {formatClock(nowMs)}
              </div>
            )}
          </div>
        </div>

        {/* 各デバイスの行 */}
        <div className="df-tl-body">
          {devices.map((view, rowIdx) => {
            const { device } = view
            const heading = formatDeviceHeading(device.name, device.hostname, suffixes)
            const tlName = formatTimelineDeviceName(device.name, device.hostname, suffixes)
            const hasHealthIssue = device.health_status !== 'healthy'
            const hasWarn = device.needs_attention || hasHealthIssue
            const bands = buildDeviceBands(view, windowStartMs, windowHours, pxPerHour, nowMs)

            const statusNotes: Array<{ text: string; warn: boolean }> = []
            if (device.needs_attention) statusNotes.push({ text: '要確認', warn: true })
            if (hasHealthIssue) statusNotes.push({ text: healthErrorLabel(device.health_error_kind), warn: true })
            if (device.disabled) statusNotes.push({ text: '貸出停止', warn: false })

            const dragPreview =
              drag && drag.deviceId === device.id
                ? (() => {
                    const [s, e] = normalizeSlotRange(drag.anchorSlotMs, drag.currentSlotMs)
                    const [startMs] = computeInitialBookingRange(view, s, nowMs)
                    const endMs = Math.max(startMs + SLOT_MS, e)
                    const left = timeToX(s, windowStartMs, pxPerHour)
                    const width = timeToX(e, windowStartMs, pxPerHour) - left
                    return { left, width, label: `${formatClock(startMs)}–${formatClock(endMs)}` }
                  })()
                : null

            return (
              <div
                key={device.id}
                className="df-tl-row"
                data-warn={hasWarn ? 'true' : undefined}
                data-disabled={device.disabled ? 'true' : undefined}
                data-health-down={hasHealthIssue ? 'true' : undefined}
              >
                <button
                  ref={(el) => {
                    if (el) deviceButtonRefs.current.set(device.id, el)
                    else deviceButtonRefs.current.delete(device.id)
                  }}
                  type="button"
                  className="df-tl-device-cell"
                  onClick={(e) => {
                    captureBeforeOpen(e.currentTarget, { deviceId: device.id, rowIdx })
                    onSelectDevice(view)
                  }}
                  aria-label={`${heading.title} を管理`}
                >
                  <span className={`df-tl-device-name${tlName.isHostname ? ' df-mono' : ' df-tl-device-name-sans'}`}>
                    {tlName.text}
                  </span>
                  {statusNotes.length > 0 ? (
                    <span className="df-tl-device-statuses">
                      {statusNotes.map((note) => (
                        <span
                          key={note.text}
                          className={`df-tl-device-status${note.warn ? ' df-tl-status-warn' : ''}`}
                        >
                          {note.text}
                        </span>
                      ))}
                    </span>
                  ) : (
                    !compact &&
                    device.tags.length > 0 && (
                      <span className="df-tl-device-tags df-mono">
                        {device.tags.slice(0, 3).join(' ')}
                      </span>
                    )
                  )}
                </button>

                <div
                  className="df-tl-track"
                  style={{ width: `${trackWidth}px` }}
                  onPointerDown={(e) => handleTrackPointerDown(e, view)}
                  onPointerMove={(e) => handleTrackPointerMove(e, view)}
                  onPointerUp={(e) => handleTrackPointerUp(e, view, rowIdx)}
                  onPointerCancel={handleTrackPointerCancel}
                >
                  {/* 縦グリッド線（1 時間ごと・日付境界） */}
                  {ticks.map((t) => (
                    <span
                      key={t.timeMs}
                      aria-hidden="true"
                      className={`df-tl-gridline${t.isMidnight ? ' df-tl-gridline-midnight' : ''}`}
                      style={{ left: `${t.leftPx}px`, width: `${pxPerHour}px` }}
                    />
                  ))}

                  {/* 30 分スロット（空きマスだけ操作可能） */}
                  <div className="df-tl-slots">
                    {slotTimes.map((slotMs, colIdx) => {
                      const selectable = isSlotSelectable(view, slotMs, nowMs)
                      const past = isSlotPast(slotMs, nowMs)
                      const isTabTarget =
                        selectable && activeCell !== null && activeCell.row === rowIdx && activeCell.col === colIdx
                      return (
                        <button
                          key={slotMs}
                          ref={(el) => {
                            const key = `${rowIdx}:${colIdx}`
                            if (el) slotButtonRefs.current.set(key, el)
                            else slotButtonRefs.current.delete(key)
                          }}
                          type="button"
                          disabled={!selectable}
                          tabIndex={isTabTarget ? 0 : -1}
                          data-past={past ? 'true' : undefined}
                          className="df-tl-slot"
                          style={{ width: `${slotWidth}px` }}
                          aria-label={
                            selectable
                              ? `${heading.title} ${formatShortDateTime(slotMs)} から予約`
                              : undefined
                          }
                          aria-hidden={selectable ? undefined : 'true'}
                          onFocus={() => setActiveCell({ row: rowIdx, col: colIdx })}
                          onKeyDown={(e) =>
                            handleSlotKeyDown(e, rowIdx, colIdx, view, slotMs)
                          }
                          onClick={(e) => {
                            if (!selectable) return
                            // マウス操作は pointerup で処理済みのため detail===0（キーボード）またはタッチのみ開く
                            if (e.detail !== 0 && !compact && !window.matchMedia('(pointer: coarse)').matches) {
                              return
                            }
                            captureBeforeOpen(e.currentTarget, { deviceId: view.device.id, rowIdx, colIdx })
                            const currentView = deviceById.get(view.device.id) ?? view
                            const [startMs, endMs] = computeInitialBookingRange(currentView, slotMs, nowMs)
                            onPickRange(view.device.id, startMs, endMs)
                          }}
                        />
                      )
                    })}
                  </div>

                  {/* ドラッグ選択中のプレビュー */}
                  {dragPreview && (
                    <div
                      className="df-tl-selection"
                      aria-hidden="true"
                      style={{
                        left: `${dragPreview.left}px`,
                        width: `${dragPreview.width}px`,
                      }}
                    >
                      <span className="df-mono df-tabular">{dragPreview.label}</span>
                    </div>
                  )}

                  {/* 使用中・予約の帯 */}
                  {bands.map((band) => renderBand(view, band))}

                  {/* 「今」の縦線 */}
                  {nowX !== null && (
                    <span
                      className="df-tl-now-line"
                      aria-hidden="true"
                      style={{ left: `${nowX}px` }}
                    />
                  )}
                </div>
              </div>
            )
          })}

          {/* デバイスの追加行 */}
          <div className="df-tl-add-row">
            <button
              type="button"
              className="df-tl-add-btn"
              onClick={(e) => {
                captureBeforeOpen(e.currentTarget)
                onAddDevice()
              }}
            >
              <Plus size={16} aria-hidden="true" />
              <span>デバイスを追加</span>
            </button>
            <div className="df-tl-add-fill" style={{ width: `${trackWidth}px` }} aria-hidden="true" />
          </div>
        </div>
      </div>
    </div>
  )
}
