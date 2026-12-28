import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent, type PointerEvent } from 'react'
import { Plus } from 'lucide-react'
import {
  buildDeviceBands,
  buildHourTicks,
  clampSlotRangeEnd,
  computeInitialBookingRange,
  computeVisibleDateLabel,
  findInitialTabCell,
  findNextSelectableCell,
  formatClock,
  formatShortDateTime,
  isSlotPast,
  isSlotSelectable,
  MS_PER_HOUR,
  normalizeSlotRange,
  SLOT_MINUTES,
  SLOT_MS,
  timeToX,
  xToSlotMs,
  type TimelineBand,
} from '../timeline'
import type { DeviceView, Lease, Reservation } from '../types'
import { formatDeviceHeading } from '../utils'
import { healthErrorLabel } from './DeviceDetailModal'

interface TimelineBoardProps {
  devices: DeviceView[]
  suffixes?: string[]
  windowStartMs: number
  windowHours: number
  nowMs: number
  focusNowSignal: number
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
  onUserPan,
  onSelectDevice,
  onSelectLease,
  onSelectReservation,
  onPickRange,
  onAddDevice,
}: TimelineBoardProps) {
  const compact = useIsCompactViewport()
  const scrollRef = useRef<HTMLDivElement | null>(null)
  const slotButtonRefs = useRef<Map<string, HTMLButtonElement>>(new Map())
  const didInitialScrollRef = useRef(false)
  const lastFocusSignalRef = useRef(focusNowSignal)
  const programmaticScrollRef = useRef(false)

  const pxPerHour = compact ? 88 : 64
  const slotWidth = (pxPerHour * SLOT_MINUTES) / 60
  const slotsCount = (windowHours * 60) / SLOT_MINUTES
  const trackWidth = windowHours * pxPerHour
  const windowEndMs = windowStartMs + windowHours * MS_PER_HOUR

  const [scrollLeft, setScrollLeft] = useState(0)
  const [drag, setDrag] = useState<DragState | null>(null)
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

  const nowInWindow = nowMs >= windowStartMs && nowMs <= windowEndMs
  const nowX = nowInWindow ? timeToX(nowMs, windowStartMs, pxPerHour) : null

  const scrollToNow = useCallback(() => {
    const el = scrollRef.current
    if (!el || nowX === null) return
    const lead = compact ? Math.round(pxPerHour * 0.9) : pxPerHour * 3
    const nextLeft = Math.max(0, nowX - lead)
    programmaticScrollRef.current = true
    el.scrollLeft = nextLeft
    setScrollLeft(nextLeft)
    window.requestAnimationFrame(() => {
      programmaticScrollRef.current = false
    })
  }, [nowX, compact, pxPerHour])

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

  const handleScroll = () => {
    const el = scrollRef.current
    if (!el) return
    setScrollLeft(el.scrollLeft)
    if (!programmaticScrollRef.current) {
      onUserPan()
    }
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

  const handleTrackPointerUp = (e: PointerEvent<HTMLDivElement>, view: DeviceView) => {
    const cur = dragRef.current
    if (!cur || cur.deviceId !== view.device.id || cur.pointerId !== e.pointerId) return
    if (e.currentTarget.hasPointerCapture(e.pointerId)) {
      e.currentTarget.releasePointerCapture(e.pointerId)
    }
    setDrag(null)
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
        btn.focus()
      }
      return
    }
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault()
      if (!isSlotSelectable(view, slotMs, nowMs)) return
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
        data-open-ended={band.openEnded ? 'true' : undefined}
        data-clipped-left={band.clippedLeft ? 'true' : undefined}
        data-clipped-right={band.clippedRight ? 'true' : undefined}
        className={`df-tl-band df-tl-band-${band.kind}`}
        style={{ left: `${band.leftPx}px`, width: `${band.widthPx}px` }}
        aria-label={ariaLabel}
        onPointerDown={(e) => e.stopPropagation()}
        onClick={(e) => {
          e.stopPropagation()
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
          <div className="df-tl-corner">
            <span className="df-tl-corner-label df-mono df-tabular">
              {visibleDateLabel}
            </span>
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
                  type="button"
                  className="df-tl-device-cell"
                  onClick={() => onSelectDevice(view)}
                  aria-label={`${heading.title} を管理`}
                >
                  <span className={`df-tl-device-name${heading.subtitle ? ' df-tl-device-name-sans' : ' df-mono'}`}>
                    {heading.title}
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
                  onPointerUp={(e) => handleTrackPointerUp(e, view)}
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

          {/* 台の追加行 */}
          <div className="df-tl-add-row">
            <button type="button" className="df-tl-add-btn" onClick={onAddDevice}>
              <Plus size={16} aria-hidden="true" />
              <span>台を追加</span>
            </button>
            <div className="df-tl-add-fill" style={{ width: `${trackWidth}px` }} aria-hidden="true" />
          </div>
        </div>
      </div>
    </div>
  )
}
