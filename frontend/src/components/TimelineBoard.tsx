import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent, type PointerEvent } from 'react'
import { Plus } from 'lucide-react'
import {
  buildDeviceBands,
  buildHourTicks,
  defaultEndFromSlot,
  formatClock,
  formatShortDateTime,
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

  const pxPerHour = compact ? 88 : 64
  const slotWidth = (pxPerHour * SLOT_MINUTES) / 60
  const slotsCount = (windowHours * 60) / SLOT_MINUTES
  const trackWidth = windowHours * pxPerHour
  const windowEndMs = windowStartMs + windowHours * MS_PER_HOUR

  const [drag, setDrag] = useState<DragState | null>(null)
  const dragRef = useRef<DragState | null>(null)
  dragRef.current = drag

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

  const defaultTabSlotIdx = useMemo(() => {
    if (nowMs >= windowStartMs && nowMs < windowEndMs) {
      return Math.max(0, Math.min(slotsCount - 1, Math.floor((nowMs - windowStartMs) / SLOT_MS)))
    }
    return 0
  }, [nowMs, windowStartMs, windowEndMs, slotsCount])

  const [activeCell, setActiveCell] = useState<{ row: number; col: number }>({
    row: 0,
    col: defaultTabSlotIdx,
  })

  useEffect(() => {
    setActiveCell((prev) => ({
      row: Math.max(0, Math.min(devices.length - 1, prev.row)),
      col: Math.max(0, Math.min(slotsCount - 1, defaultTabSlotIdx)),
    }))
  }, [devices.length, slotsCount, defaultTabSlotIdx])

  const cornerDayLabel = useMemo(() => {
    const d = new Date(windowStartMs)
    return `${d.getMonth() + 1}/${d.getDate()}`
  }, [windowStartMs])

  const nowInWindow = nowMs >= windowStartMs && nowMs <= windowEndMs
  const nowX = nowInWindow ? timeToX(nowMs, windowStartMs, pxPerHour) : null

  const scrollToNow = useCallback(() => {
    const el = scrollRef.current
    if (!el || nowX === null) return
    const lead = compact ? Math.round(pxPerHour * 0.9) : pxPerHour * 3
    el.scrollLeft = Math.max(0, nowX - lead)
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

  const handleTrackPointerDown = (e: PointerEvent<HTMLDivElement>, deviceId: string) => {
    // タッチ操作では横スクロールを優先する。ドラッグ範囲選択はマウス操作のみ行う。
    if (e.pointerType !== 'mouse' || e.button !== 0) return
    if ((e.target as HTMLElement).closest('[data-band="true"]')) return
    const rect = e.currentTarget.getBoundingClientRect()
    const slotMs = xToSlotMs(e.clientX - rect.left, windowStartMs, windowHours, pxPerHour)
    e.currentTarget.setPointerCapture(e.pointerId)
    setDrag({
      deviceId,
      anchorSlotMs: slotMs,
      currentSlotMs: slotMs,
      pointerId: e.pointerId,
    })
  }

  const handleTrackPointerMove = (e: PointerEvent<HTMLDivElement>, deviceId: string) => {
    const cur = dragRef.current
    if (!cur || cur.deviceId !== deviceId || cur.pointerId !== e.pointerId) return
    const rect = e.currentTarget.getBoundingClientRect()
    const slotMs = xToSlotMs(e.clientX - rect.left, windowStartMs, windowHours, pxPerHour)
    if (slotMs !== cur.currentSlotMs) {
      setDrag({ ...cur, currentSlotMs: slotMs })
    }
  }

  const handleTrackPointerUp = (e: PointerEvent<HTMLDivElement>, deviceId: string) => {
    const cur = dragRef.current
    if (!cur || cur.deviceId !== deviceId || cur.pointerId !== e.pointerId) return
    if (e.currentTarget.hasPointerCapture(e.pointerId)) {
      e.currentTarget.releasePointerCapture(e.pointerId)
    }
    setDrag(null)
    if (cur.anchorSlotMs === cur.currentSlotMs) {
      onPickRange(deviceId, cur.anchorSlotMs, defaultEndFromSlot(cur.anchorSlotMs))
    } else {
      const [startMs, endMs] = normalizeSlotRange(cur.anchorSlotMs, cur.currentSlotMs)
      onPickRange(deviceId, startMs, endMs)
    }
  }

  const handleTrackPointerCancel = (e: PointerEvent<HTMLDivElement>) => {
    const cur = dragRef.current
    if (cur && cur.pointerId === e.pointerId) {
      setDrag(null)
    }
  }

  const moveFocus = (nextRow: number, nextCol: number) => {
    const row = Math.max(0, Math.min(devices.length - 1, nextRow))
    const col = Math.max(0, Math.min(slotsCount - 1, nextCol))
    setActiveCell({ row, col })
    const btn = slotButtonRefs.current.get(`${row}:${col}`)
    if (btn) {
      btn.focus()
    }
  }

  const handleSlotKeyDown = (
    e: KeyboardEvent<HTMLButtonElement>,
    rowIdx: number,
    colIdx: number,
    deviceId: string,
    slotMs: number,
  ) => {
    switch (e.key) {
      case 'ArrowRight':
        e.preventDefault()
        moveFocus(rowIdx, colIdx + 1)
        break
      case 'ArrowLeft':
        e.preventDefault()
        moveFocus(rowIdx, colIdx - 1)
        break
      case 'ArrowDown':
        e.preventDefault()
        moveFocus(rowIdx + 1, colIdx)
        break
      case 'ArrowUp':
        e.preventDefault()
        moveFocus(rowIdx - 1, colIdx)
        break
      case 'Enter':
      case ' ':
        e.preventDefault()
        onPickRange(deviceId, slotMs, defaultEndFromSlot(slotMs))
        break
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
      role="region"
      aria-label="デバイスの時間表"
    >
      <div className="df-tl-inner" style={{ width: `calc(var(--df-label-col) + ${trackWidth}px)` }}>
        {/* 時刻目盛りヘッダー */}
        <div className="df-tl-header">
          <div className="df-tl-corner">
            <span className="df-tl-corner-label df-mono df-tabular">
              {cornerDayLabel}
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

            const statusNotes: string[] = []
            if (device.needs_attention) statusNotes.push('要確認')
            if (hasHealthIssue) statusNotes.push(healthErrorLabel(device.health_error_kind))
            if (device.disabled) statusNotes.push('貸出停止')

            const dragPreview =
              drag && drag.deviceId === device.id
                ? (() => {
                    const [s, e] = normalizeSlotRange(drag.anchorSlotMs, drag.currentSlotMs)
                    const left = timeToX(s, windowStartMs, pxPerHour)
                    const width = timeToX(e, windowStartMs, pxPerHour) - left
                    return { left, width, label: `${formatClock(s)}–${formatClock(e)}` }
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
                    <span className={`df-tl-device-status${hasWarn ? ' df-tl-status-warn' : ''}`}>
                      {statusNotes.join(' · ')}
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
                  onPointerDown={(e) => handleTrackPointerDown(e, device.id)}
                  onPointerMove={(e) => handleTrackPointerMove(e, device.id)}
                  onPointerUp={(e) => handleTrackPointerUp(e, device.id)}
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

                  {/* 30 分スロット（キーボード操作とタップ予約の入口） */}
                  <div className="df-tl-slots">
                    {slotTimes.map((slotMs, colIdx) => {
                      const isTabTarget = activeCell.row === rowIdx && activeCell.col === colIdx
                      return (
                        <button
                          key={slotMs}
                          ref={(el) => {
                            const key = `${rowIdx}:${colIdx}`
                            if (el) slotButtonRefs.current.set(key, el)
                            else slotButtonRefs.current.delete(key)
                          }}
                          type="button"
                          tabIndex={isTabTarget ? 0 : -1}
                          className="df-tl-slot"
                          style={{ width: `${slotWidth}px` }}
                          aria-label={`${heading.title} ${formatShortDateTime(slotMs)} から予約`}
                          onFocus={() => setActiveCell({ row: rowIdx, col: colIdx })}
                          onKeyDown={(e) =>
                            handleSlotKeyDown(e, rowIdx, colIdx, device.id, slotMs)
                          }
                          onClick={(e) => {
                            // マウス操作は pointerup で処理済みのため detail===0（キーボード）またはタッチのみ開く
                            if (e.detail !== 0 && !compact && !window.matchMedia('(pointer: coarse)').matches) {
                              return
                            }
                            onPickRange(device.id, slotMs, defaultEndFromSlot(slotMs))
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
