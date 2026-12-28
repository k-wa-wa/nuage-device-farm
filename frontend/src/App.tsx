import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Calendar, ChevronLeft, ChevronRight, Plus, X } from 'lucide-react'
import {
  Alert,
  AppShell,
  Button,
  EmptyState,
  IconButton,
  LoadingState,
  Modal,
  ToastProvider,
  useToast,
} from '@nuage/ui'
import {
  ApiError,
  acknowledgeDevice,
  cancelQueueEntry,
  createDevice,
  createReservation,
  deleteDevice,
  fetchOverview,
  fetchPolicy,
  formatApiError,
  releaseReservation,
  setDeviceDisabled,
  updateDevice,
} from './api'
import { LeaseDetailModal, ReservationDetailModal } from './components/BandDetailModal'
import { DeviceDetailModal } from './components/DeviceDetailModal'
import { DeviceFormModal } from './components/DeviceFormModal'
import { ReservationModal } from './components/ReservationModal'
import {
  TimelineBoard,
  type FocusAfterBookingTarget,
  type FocusAfterReleaseTarget,
} from './components/TimelineBoard'
import {
  computeDefaultWindowStart,
  formatDateInputValue,
  formatShortDateTime,
  MS_PER_HOUR,
  parseDateInputToWindowStart,
  SHIFT_HOURS,
  WINDOW_HOURS,
} from './timeline'
import type {
  CreateReservationInput,
  Device,
  DeviceInput,
  DeviceView,
  Lease,
  OverviewResponse,
  PolicyInfo,
  Reservation,
} from './types'
import { formatDeviceHeading } from './utils'

function deleteConfirmText(name: string, activeLeases: number, activeReservations: number): string {
  const parts: string[] = []
  if (activeLeases > 0) parts.push(`貸出（${activeLeases} 件）`)
  if (activeReservations > 0) parts.push(`予約（${activeReservations} 件）`)
  if (parts.length === 0) {
    return `${name} を削除します。`
  }
  return `${name} には進行中の${parts.join('と')}があります。削除すると通信も切断されます。`
}

function formatDateButtonLabel(dateValue: string): string {
  const m = /^\d{4}-(\d{2})-(\d{2})$/.exec(dateValue)
  if (!m) return dateValue
  return `${Number(m[1])}月${Number(m[2])}日`
}

function DeviceFarmMain() {
  const toast = useToast()
  const policyRef = useRef<PolicyInfo | null>(null)
  const [policy, setPolicy] = useState<PolicyInfo | null>(null)
  const [overview, setOverview] = useState<OverviewResponse | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)

  const [nowMs, setNowMs] = useState(() => Date.now())
  const [windowStartMs, setWindowStartMs] = useState(() => computeDefaultWindowStart(Date.now()))
  const [focusNowSignal, setFocusNowSignal] = useState(0)
  const [focusWindowStartSignal, setFocusWindowStartSignal] = useState(0)
  const [userPanned, setUserPanned] = useState(false)
  const [visibleDateValue, setVisibleDateValue] = useState(() => formatDateInputValue(Date.now()))
  const [draftDate, setDraftDate] = useState<string | null>(null)
  const dateTypingRef = useRef(false)
  const [focusAfterBooking, setFocusAfterBooking] = useState<FocusAfterBookingTarget | null>(null)
  const [focusAfterRelease, setFocusAfterRelease] = useState<FocusAfterReleaseTarget | null>(null)

  const [deviceDetailId, setDeviceDetailId] = useState<string | null>(null)
  const [leaseDetail, setLeaseDetail] = useState<{ deviceTitle: string; lease: Lease } | null>(null)
  const [reservationDetail, setReservationDetail] = useState<{
    deviceTitle: string
    reservation: Reservation
  } | null>(null)

  const [deviceModal, setDeviceModal] = useState<{
    mode: 'create' | 'edit'
    device: Device | null
  } | null>(null)
  const [reservationModal, setReservationModal] = useState<{
    deviceId: string
    startMs: number
    endMs: number
  } | null>(null)
  const [deleteConfirm, setDeleteConfirm] = useState<{
    device: Device
    activeLeases: number
    activeReservations: number
  } | null>(null)
  const [disableConfirm, setDisableConfirm] = useState<DeviceView | null>(null)
  const [reservationConfirm, setReservationConfirm] = useState<{
    id: string
    deviceId: string
    startsAtMs: number
    title: string
    reservedBy: string
    mode: 'window' | 'until_released'
    periodText: string
  } | null>(null)
  const [queueConfirm, setQueueConfirm] = useState<{
    id: string
    app: string
    branch: string
  } | null>(null)

  const [busyKeys, setBusyKeys] = useState<Record<string, boolean>>({})

  const setBusy = useCallback((key: string, busy: boolean) => {
    setBusyKeys((prev) => {
      if (busy) {
        if (prev[key]) return prev
        return { ...prev, [key]: true }
      }
      if (!prev[key]) return prev
      const next = { ...prev }
      delete next[key]
      return next
    })
  }, [])

  const loadAll = useCallback(async (initial = false) => {
    if (initial) setLoading(true)
    try {
      const [ov, pol] = await Promise.all([
        fetchOverview(),
        policyRef.current ? Promise.resolve(policyRef.current) : fetchPolicy(),
      ])
      policyRef.current = pol
      setOverview(ov)
      setPolicy(pol)
      setError(null)
    } catch (err) {
      setError(formatApiError(err, '情報の取得に失敗しました。'))
    } finally {
      if (initial) setLoading(false)
    }
  }, [])

  useEffect(() => {
    void loadAll(true)
    const dataTimer = window.setInterval(() => {
      void loadAll(false)
    }, 10000)
    const clockTimer = window.setInterval(() => {
      setNowMs(Date.now())
    }, 60000)
    return () => {
      window.clearInterval(dataTimer)
      window.clearInterval(clockTimer)
    }
  }, [loadAll])

  const devices = overview?.devices ?? []
  const queue = overview?.queue ?? []
  const suffixes = policy?.allowed_suffixes
  const showDeviceType = Object.keys(policy?.device_types ?? {}).length > 1
  const showNetwork = (policy?.networks?.length ?? 0) > 1

  const deviceDetailView = useMemo(
    () => (deviceDetailId ? devices.find((v) => v.device.id === deviceDetailId) ?? null : null),
    [deviceDetailId, devices],
  )

  const existingTags = useMemo(() => {
    const set = new Set<string>()
    for (const v of devices) {
      for (const t of v.device.tags) {
        set.add(t)
      }
    }
    return [...set].sort()
  }, [devices])

  const registeredHostnames = useMemo(() => devices.map((v) => v.device.hostname), [devices])

  const handleShiftWindow = (deltaHours: number) => {
    setUserPanned(true)
    setWindowStartMs((prev) => prev + deltaHours * MS_PER_HOUR)
  }

  const handleGoNow = () => {
    setUserPanned(false)
    const current = Date.now()
    setNowMs(current)
    setWindowStartMs(computeDefaultWindowStart(current))
    setFocusNowSignal((n) => n + 1)
  }

  const handleSelectDate = useCallback((targetWindowStartMs: number) => {
    setUserPanned(true)
    setWindowStartMs(targetWindowStartMs)
    setFocusWindowStartSignal((n) => n + 1)
  }, [])

  const minDateValue = useMemo(() => formatDateInputValue(nowMs), [nowMs])
  const visibleDateButtonLabel = useMemo(
    () => formatDateButtonLabel(visibleDateValue),
    [visibleDateValue],
  )
  const commitDateInput = useCallback(
    (raw: string) => {
      dateTypingRef.current = false
      setDraftDate(null)
      const nextStart = parseDateInputToWindowStart(raw)
      const todayStart = parseDateInputToWindowStart(minDateValue)
      if (nextStart === null) return
      if (todayStart !== null && nextStart < todayStart) return
      handleSelectDate(nextStart)
    },
    [minDateValue, handleSelectDate],
  )

  const handleFollowNowWindow = useCallback((currentMs: number) => {
    setWindowStartMs(computeDefaultWindowStart(currentMs))
    setFocusNowSignal((n) => n + 1)
  }, [])

  const handleUserPan = useCallback(() => {
    setUserPanned(true)
  }, [])

  const handleConsumeFocusAfterBooking = useCallback(() => {
    setFocusAfterBooking(null)
  }, [])

  const handleConsumeFocusAfterRelease = useCallback(() => {
    setFocusAfterRelease(null)
  }, [])

  const handleSaveDevice = async (input: DeviceInput) => {
    if (deviceModal?.mode === 'edit' && deviceModal.device) {
      await updateDevice(deviceModal.device.id, input)
      toast('更新しました。', 'success')
    } else {
      await createDevice(input)
      toast('登録しました。', 'success')
    }
    await loadAll(false)
  }

  const handleCreateReservation = async (input: CreateReservationInput) => {
    const created = await createReservation(input)
    const startMs = Date.parse(created.starts_at)
    setFocusAfterBooking({
      deviceId: created.device_id,
      reservationId: created.id,
      startMs,
    })
    const windowEndMs = windowStartMs + WINDOW_HOURS * MS_PER_HOUR
    if (Number.isFinite(startMs) && (startMs < windowStartMs || startMs >= windowEndMs)) {
      const targetWindowStart = parseDateInputToWindowStart(formatDateInputValue(startMs))
      if (targetWindowStart !== null) {
        setUserPanned(true)
        setWindowStartMs(targetWindowStart)
        setFocusWindowStartSignal((n) => n + 1)
      }
    }
    toast('予約しました。', 'success')
    await loadAll(false)
  }

  const handleToggleDisabled = async (view: DeviceView, confirmed = false) => {
    const dev = view.device
    if (!dev.disabled && view.active_lease && !confirmed) {
      setDisableConfirm(view)
      return
    }
    const key = `toggle:${dev.id}`
    if (busyKeys[key]) return
    setBusy(key, true)
    try {
      await setDeviceDisabled(dev.id, !dev.disabled)
      setDisableConfirm(null)
      toast(dev.disabled ? '貸出を再開しました。' : '貸出を停止しました。', 'success')
      await loadAll(false)
    } catch (err) {
      toast(formatApiError(err, '操作に失敗しました。'), 'warn')
    } finally {
      setBusy(key, false)
    }
  }

  const handleAcknowledge = async (dev: Device) => {
    const key = `ack:${dev.id}`
    if (busyKeys[key]) return
    setBusy(key, true)
    try {
      await acknowledgeDevice(dev.id)
      toast('要確認を解除しました。', 'success')
      await loadAll(false)
    } catch (err) {
      toast(formatApiError(err, '解除に失敗しました。'), 'warn')
    } finally {
      setBusy(key, false)
    }
  }

  const handleCancelQueue = async (id: string) => {
    const key = `queue:${id}`
    if (busyKeys[key]) return
    setBusy(key, true)
    try {
      await cancelQueueEntry(id)
      setQueueConfirm(null)
      toast('順番待ちを取り消しました。', 'success')
      await loadAll(false)
    } catch (err) {
      toast(formatApiError(err, '取消に失敗しました。'), 'warn')
    } finally {
      setBusy(key, false)
    }
  }

  const openDeleteConfirm = (view: DeviceView) => {
    setDeleteConfirm({
      device: view.device,
      activeLeases: view.active_lease ? 1 : 0,
      activeReservations: view.reservations.length,
    })
  }

  const handleDelete = async (dev: Device, force: boolean) => {
    const key = `delete:${dev.id}`
    if (busyKeys[key]) return
    setBusy(key, true)
    try {
      await deleteDevice(dev.id, force)
      setDeleteConfirm(null)
      if (deviceDetailId === dev.id) setDeviceDetailId(null)
      toast('削除しました。', 'success')
      await loadAll(false)
    } catch (err) {
      if (err instanceof ApiError && err.code === 'confirm_required') {
        setDeleteConfirm({
          device: dev,
          activeLeases: Number(err.data.active_leases ?? 0),
          activeReservations: Number(err.data.active_reservations ?? 0),
        })
        return
      }
      toast(formatApiError(err, '削除に失敗しました。'), 'warn')
    } finally {
      setBusy(key, false)
    }
  }

  const handleReleaseReservation = async (target: {
    id: string
    deviceId: string
    startsAtMs: number
  }) => {
    const key = `res:${target.id}`
    if (busyKeys[key]) return
    setBusy(key, true)
    try {
      await releaseReservation(target.id)
      setFocusAfterRelease({
        deviceId: target.deviceId,
        reservationId: target.id,
        startMs: target.startsAtMs,
      })
      toast('予約を終了しました。', 'success')
      await loadAll(false)
      setReservationConfirm(null)
      setReservationDetail(null)
    } catch (err) {
      toast(formatApiError(err, '終了に失敗しました。'), 'warn')
    } finally {
      setBusy(key, false)
    }
  }

  const disableHeading = disableConfirm
    ? formatDeviceHeading(disableConfirm.device.name, disableConfirm.device.hostname, suffixes)
    : null
  const deleteHeading = deleteConfirm
    ? formatDeviceHeading(deleteConfirm.device.name, deleteConfirm.device.hostname, suffixes)
    : null
  const deleteHasActive =
    deleteConfirm !== null &&
    (deleteConfirm.activeLeases > 0 || deleteConfirm.activeReservations > 0)
  const deleteBusy = deleteConfirm ? Boolean(busyKeys[`delete:${deleteConfirm.device.id}`]) : false
  const disableBusy = disableConfirm
    ? Boolean(busyKeys[`toggle:${disableConfirm.device.id}`])
    : false
  const resConfirmBusy = reservationConfirm
    ? Boolean(busyKeys[`res:${reservationConfirm.id}`])
    : false
  const queueConfirmBusy = queueConfirm ? Boolean(busyKeys[`queue:${queueConfirm.id}`]) : false

  const anyModalOpen =
    deviceDetailView !== null ||
    leaseDetail !== null ||
    reservationDetail !== null ||
    deviceModal !== null ||
    reservationModal !== null ||
    deleteConfirm !== null ||
    disableConfirm !== null ||
    reservationConfirm !== null ||
    queueConfirm !== null

  return (
    <div className="df-shell">
      <header className="df-topbar">
        <div className="df-topbar-brand">
          <h1 className="df-brand-title">Device Farm</h1>
        </div>

        {devices.length > 0 && (
          <div className="df-time-nav" role="group" aria-label="表示時間の移動">
            <label className="df-date-btn">
              <Calendar size={14} className="df-date-btn-icon" aria-hidden="true" />
              <span className="df-date-btn-label df-tabular">{visibleDateButtonLabel}</span>
              <input
                type="date"
                className="df-date-btn-input"
                aria-label="表示する日付を選択"
                min={minDateValue}
                max="9999-12-31"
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
            <IconButton
              label="前の時間帯へ"
              icon={<ChevronLeft size={18} />}
              onClick={() => handleShiftWindow(-SHIFT_HOURS)}
            />
            <button type="button" className="df-now-btn" onClick={handleGoNow}>
              今
            </button>
            <IconButton
              label="次の時間帯へ"
              icon={<ChevronRight size={18} />}
              onClick={() => handleShiftWindow(SHIFT_HOURS)}
            />
          </div>
        )}
      </header>

      <main className="df-main nui-scroll">
        {error && (
          <div className="df-alert-wrap">
            <Alert tone="warn" title="取得できませんでした">
              {error}
            </Alert>
          </div>
        )}

        {loading && overview === null ? (
          <div className="df-center-pane">
            <LoadingState message="読み込んでいます..." />
          </div>
        ) : overview === null ? null : devices.length === 0 ? (
          <div className="df-center-pane">
            <EmptyState>
              <div className="df-empty-box">
                <strong>デバイスがありません</strong>
                <Button
                  variant="primary"
                  icon={<Plus size={16} />}
                  onClick={() => setDeviceModal({ mode: 'create', device: null })}
                >
                  デバイスを登録する
                </Button>
              </div>
            </EmptyState>
          </div>
        ) : (
          <div className="df-board-layout">
            <section className="df-board-section" aria-label="予約と貸出の予定表">
              <TimelineBoard
                devices={devices}
                suffixes={suffixes}
                windowStartMs={windowStartMs}
                windowHours={WINDOW_HOURS}
                nowMs={nowMs}
                focusNowSignal={focusNowSignal}
                focusWindowStartSignal={focusWindowStartSignal}
                userPanned={userPanned}
                modalOpen={anyModalOpen}
                focusAfterBooking={focusAfterBooking}
                onConsumeFocusAfterBooking={handleConsumeFocusAfterBooking}
                focusAfterRelease={focusAfterRelease}
                onConsumeFocusAfterRelease={handleConsumeFocusAfterRelease}
                onVisibleDateChange={setVisibleDateValue}
                onFollowNowWindow={handleFollowNowWindow}
                onUserPan={handleUserPan}
                onSelectDevice={(view) => setDeviceDetailId(view.device.id)}
                onSelectLease={(view, lease) => {
                  const heading = formatDeviceHeading(view.device.name, view.device.hostname, suffixes)
                  setLeaseDetail({ deviceTitle: heading.title, lease })
                }}
                onSelectReservation={(view, reservation) => {
                  const heading = formatDeviceHeading(view.device.name, view.device.hostname, suffixes)
                  setReservationDetail({ deviceTitle: heading.title, reservation })
                }}
                onPickRange={(deviceId, startMs, endMs) => {
                  setReservationModal({ deviceId, startMs, endMs })
                }}
                onAddDevice={() => setDeviceModal({ mode: 'create', device: null })}
              />
            </section>

            {queue.length > 0 && (
              <section className="df-queue-section" aria-labelledby="df-queue-heading">
                <h2 id="df-queue-heading" className="df-queue-heading">
                  順番待ち
                </h2>
                <ul className="df-queue-list">
                  {queue.map((q) => (
                    <li key={q.id} className="df-queue-row">
                      <span className="df-queue-pos df-mono df-tabular">
                        {q.position ?? '-'}
                      </span>
                      <div className="df-queue-main">
                        <div className="df-queue-primary">
                          <span className="df-queue-app">{q.app}</span>
                          <span className="df-queue-branch df-mono">{q.branch}</span>
                        </div>
                        <div className="df-queue-meta df-mono">
                          {q.requested_tags.length > 0 && <span>{q.requested_tags.join(' ')}</span>}
                          <span>{q.status === 'assigned' ? '割当済み' : '待機中'}</span>
                        </div>
                      </div>
                      <IconButton
                        label="順番待ちを取り消す"
                        className="df-muted-icon-btn"
                        disabled={Boolean(busyKeys[`queue:${q.id}`])}
                        icon={<X size={16} />}
                        onClick={() =>
                          setQueueConfirm({ id: q.id, app: q.app, branch: q.branch })
                        }
                      />
                    </li>
                  ))}
                </ul>
              </section>
            )}
          </div>
        )}
      </main>

      {deviceDetailView && (
        <DeviceDetailModal
          view={deviceDetailView}
          suffixes={suffixes}
          showDeviceType={showDeviceType}
          showNetwork={showNetwork}
          ackBusy={Boolean(busyKeys[`ack:${deviceDetailView.device.id}`])}
          toggleBusy={Boolean(busyKeys[`toggle:${deviceDetailView.device.id}`])}
          deleteBusy={Boolean(busyKeys[`delete:${deviceDetailView.device.id}`])}
          onClose={() => setDeviceDetailId(null)}
          onAcknowledge={() => void handleAcknowledge(deviceDetailView.device)}
          onEdit={() => {
            setDeviceDetailId(null)
            setDeviceModal({ mode: 'edit', device: deviceDetailView.device })
          }}
          onToggleDisabled={() => void handleToggleDisabled(deviceDetailView)}
          onDelete={() => openDeleteConfirm(deviceDetailView)}
        />
      )}

      {leaseDetail && (
        <LeaseDetailModal
          deviceTitle={leaseDetail.deviceTitle}
          lease={leaseDetail.lease}
          onClose={() => setLeaseDetail(null)}
        />
      )}

      {reservationDetail && (
        <ReservationDetailModal
          deviceTitle={reservationDetail.deviceTitle}
          reservation={reservationDetail.reservation}
          busy={Boolean(busyKeys[`res:${reservationDetail.reservation.id}`])}
          onClose={() => setReservationDetail(null)}
          onRequestRelease={() => {
            const r = reservationDetail.reservation
            const periodText = `${formatShortDateTime(r.starts_at)} – ${
              r.mode === 'until_released' ? '返すまで' : formatShortDateTime(r.ends_at)
            }`
            setReservationDetail(null)
            setReservationConfirm({
              id: r.id,
              deviceId: r.device_id,
              startsAtMs: Date.parse(r.starts_at),
              title: reservationDetail.deviceTitle,
              reservedBy: r.reserved_by,
              mode: r.mode,
              periodText,
            })
          }}
        />
      )}

      {deviceModal && (
        <DeviceFormModal
          key={deviceModal.mode === 'edit' ? deviceModal.device?.id : 'create'}
          open
          mode={deviceModal.mode}
          initialDevice={deviceModal.device}
          policy={policy}
          existingTags={existingTags}
          registeredHostnames={registeredHostnames}
          onClose={() => setDeviceModal(null)}
          onSubmit={handleSaveDevice}
        />
      )}

      {reservationModal !== null && (
        <ReservationModal
          key={`locked:${reservationModal.deviceId}:${reservationModal.startMs}:${reservationModal.endMs}`}
          open
          devices={devices}
          suffixes={suffixes}
          defaultDeviceId={reservationModal.deviceId}
          defaultStartsAtMs={reservationModal.startMs}
          defaultEndsAtMs={reservationModal.endMs}
          lockDevice
          onClose={() => setReservationModal(null)}
          onSubmit={handleCreateReservation}
        />
      )}

      {disableConfirm && disableHeading && (
        <Modal
          open
          onClose={() => setDisableConfirm(null)}
          closeDisabled={disableBusy}
          title="貸出を停止しますか？"
          footer={
            <>
              <Button variant="secondary" disabled={disableBusy} onClick={() => setDisableConfirm(null)}>
                キャンセル
              </Button>
              <Button
                variant="danger"
                loading={disableBusy}
                onClick={() => void handleToggleDisabled(disableConfirm, true)}
              >
                切断して停止する
              </Button>
            </>
          }
        >
          <Alert tone="warn">
            <span className="df-confirm-text">
              <strong>{disableHeading.title}</strong> は使用中です（
              {disableConfirm.active_lease?.app} / {disableConfirm.active_lease?.branch}
              ）。停止すると通信が切断され、要確認になります。
            </span>
          </Alert>
        </Modal>
      )}

      {deleteConfirm && deleteHeading && (
        <Modal
          open
          onClose={() => setDeleteConfirm(null)}
          closeDisabled={deleteBusy}
          title="デバイスを削除しますか？"
          footer={
            <>
              <Button variant="secondary" disabled={deleteBusy} onClick={() => setDeleteConfirm(null)}>
                キャンセル
              </Button>
              <Button
                variant="danger"
                loading={deleteBusy}
                onClick={() => void handleDelete(deleteConfirm.device, deleteHasActive)}
              >
                {deleteHasActive ? '切断して削除する' : '削除する'}
              </Button>
            </>
          }
        >
          <Alert tone={deleteHasActive ? 'warn' : 'neutral'}>
            <span className="df-confirm-text">
              {deleteConfirmText(
                deleteHeading.title,
                deleteConfirm.activeLeases,
                deleteConfirm.activeReservations,
              )}
            </span>
          </Alert>
        </Modal>
      )}

      {reservationConfirm && (
        <Modal
          open
          onClose={() => setReservationConfirm(null)}
          closeDisabled={resConfirmBusy}
          title={
            reservationConfirm.mode === 'until_released'
              ? '予約を終了しますか？'
              : '予約を取り消しますか？'
          }
          footer={
            <>
              <Button
                variant="secondary"
                disabled={resConfirmBusy}
                onClick={() => setReservationConfirm(null)}
              >
                キャンセル
              </Button>
              <Button
                variant="danger"
                loading={resConfirmBusy}
                onClick={() => void handleReleaseReservation(reservationConfirm)}
              >
                {reservationConfirm.mode === 'until_released' ? '終了する' : '取り消す'}
              </Button>
            </>
          }
        >
          <div className="df-confirm-text df-muted df-tabular">
            {reservationConfirm.title} ／ {reservationConfirm.reservedBy} ／{' '}
            {reservationConfirm.periodText}
          </div>
        </Modal>
      )}

      {queueConfirm && (
        <Modal
          open
          onClose={() => setQueueConfirm(null)}
          closeDisabled={queueConfirmBusy}
          title="順番待ちを取り消しますか？"
          footer={
            <>
              <Button
                variant="secondary"
                disabled={queueConfirmBusy}
                onClick={() => setQueueConfirm(null)}
              >
                キャンセル
              </Button>
              <Button
                variant="danger"
                loading={queueConfirmBusy}
                onClick={() => void handleCancelQueue(queueConfirm.id)}
              >
                取り消す
              </Button>
            </>
          }
        >
          <div className="df-confirm-text df-muted">
            <strong>{queueConfirm.app}</strong> ·{' '}
            <span className="df-mono">{queueConfirm.branch}</span>
          </div>
        </Modal>
      )}
    </div>
  )
}

export function App() {
  return (
    <AppShell>
      <ToastProvider>
        <DeviceFarmMain />
      </ToastProvider>
    </AppShell>
  )
}
