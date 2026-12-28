import { useEffect, useMemo, useRef, useState } from 'react'
import { Alert, Button, Modal, Segmented, SelectField, Stack, TextField } from '@nuage/ui'
import { formatApiError } from '../api'
import {
  classifyLeaseOverlap,
  formatShortDateTime,
  joinLocalDateTime,
  splitLocalDateTime,
} from '../timeline'
import type { CreateReservationInput, DeviceView } from '../types'
import { formatDeviceOptionLabel, resolveReservationModalTarget } from '../utils'

interface ReservationModalProps {
  open: boolean
  devices: DeviceView[]
  suffixes?: string[]
  defaultDeviceId?: string
  defaultStartsAtMs?: number
  defaultEndsAtMs?: number
  lockDevice?: boolean
  onClose: () => void
  onSubmit: (input: CreateReservationInput) => Promise<void>
}

function toLocalInputValue(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0')
  const year = String(d.getFullYear()).padStart(4, '0')
  return `${year}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
}

export function ReservationModal({
  open,
  devices,
  suffixes,
  defaultDeviceId,
  defaultStartsAtMs,
  defaultEndsAtMs,
  lockDevice = false,
  onClose,
  onSubmit,
}: ReservationModalProps) {
  const [deviceId, setDeviceId] = useState('')
  const [reservedBy, setReservedBy] = useState('')
  const [note, setNote] = useState('')
  const [mode, setMode] = useState<'window' | 'until_released'>('window')
  const [startsAt, setStartsAt] = useState('')
  const [endsAt, setEndsAt] = useState('')
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [deviceError, setDeviceError] = useState<string | null>(null)
  const [reservedByError, setReservedByError] = useState<string | null>(null)
  const [startsAtError, setStartsAtError] = useState<string | null>(null)
  const [endsAtError, setEndsAtError] = useState<string | null>(null)
  const lastValidStartMsRef = useRef<number | null>(null)

  useEffect(() => {
    if (!open) return
    const nowMs = Date.now()
    const startMs =
      defaultStartsAtMs !== undefined && Number.isFinite(defaultStartsAtMs)
        ? defaultStartsAtMs
        : nowMs
    const endMs =
      defaultEndsAtMs !== undefined && Number.isFinite(defaultEndsAtMs) && defaultEndsAtMs > startMs
        ? defaultEndsAtMs
        : startMs + 60 * 60 * 1000
    lastValidStartMsRef.current = startMs
    setDeviceId(defaultDeviceId || devices[0]?.device.id || '')
    setReservedBy('')
    setNote('')
    setMode('window')
    setStartsAt(toLocalInputValue(new Date(startMs)))
    setEndsAt(toLocalInputValue(new Date(endMs)))
    setError(null)
    setDeviceError(null)
    setReservedByError(null)
    setStartsAtError(null)
    setEndsAtError(null)
    // 定期再取得で devices 配列が新しくなるたびにフォーム入力を消さない
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, defaultDeviceId, defaultStartsAtMs, defaultEndsAtMs])

  useEffect(() => {
    if (!open || deviceId) return
    if (devices[0]?.device.id) {
      setDeviceId(defaultDeviceId || devices[0].device.id)
    }
  }, [open, deviceId, defaultDeviceId, devices])

  const handleSave = async () => {
    setError(null)
    setDeviceError(null)
    setReservedByError(null)
    setStartsAtError(null)
    setEndsAtError(null)

    let hasError = false
    if (!deviceId) {
      if (devices.length > 1) {
        setDeviceError('予約するデバイスを選択してください。')
      } else {
        setError('予約するデバイスを選択してください。')
      }
      hasError = true
    }
    if (!reservedBy.trim()) {
      setReservedByError('予約者名を入力してください。')
      hasError = true
    }
    const startDate = new Date(startsAt)
    const startYearMatch = /^(\d+)-/.exec(startsAt)
    const startYear = startYearMatch ? Number(startYearMatch[1]) : NaN
    if (
      Number.isNaN(startDate.getTime()) ||
      !Number.isFinite(startYear) ||
      startYear < 1900 ||
      startYear > 9999
    ) {
      setStartsAtError('開始時刻が正しくありません。')
      hasError = true
    }
    let endDate: Date | null = null
    if (mode === 'window') {
      endDate = new Date(endsAt)
      const endYearMatch = /^(\d+)-/.exec(endsAt)
      const endYear = endYearMatch ? Number(endYearMatch[1]) : NaN
      if (
        Number.isNaN(endDate.getTime()) ||
        !Number.isFinite(endYear) ||
        endYear < 1900 ||
        endYear > 9999 ||
        (!Number.isNaN(startDate.getTime()) && endDate <= startDate)
      ) {
        setEndsAtError('終了時刻は開始時刻より後に設定してください。')
        hasError = true
      }
    }
    if (hasError) return

    const payload: CreateReservationInput = {
      device_id: deviceId,
      reserved_by: reservedBy.trim(),
      note: note.trim(),
      mode,
      starts_at: startDate.toISOString(),
    }
    if (mode === 'window' && endDate) {
      payload.ends_at = endDate.toISOString()
    }

    setSaving(true)
    try {
      await onSubmit(payload)
      onClose()
    } catch (err) {
      setError(formatApiError(err, '予約の作成に失敗しました。'))
    } finally {
      setSaving(false)
    }
  }

  const { title, showDeviceSelect } = resolveReservationModalTarget(devices, {
    lockDevice,
    defaultDeviceId,
    selectedDeviceId: deviceId,
    suffixes,
  })

  const selectedView = useMemo(
    () => devices.find((v) => v.device.id === deviceId),
    [devices, deviceId],
  )

  const leaseOverlap = useMemo(() => {
    const startMs = new Date(startsAt).getTime()
    if (!Number.isFinite(startMs)) return null
    const nowMs = Date.now()
    if (mode === 'until_released') {
      return classifyLeaseOverlap(selectedView, startMs, null, nowMs)
    }
    const endMs = new Date(endsAt).getTime()
    if (!Number.isFinite(endMs) || endMs <= startMs) return null
    return classifyLeaseOverlap(selectedView, startMs, endMs, nowMs)
  }, [selectedView, startsAt, endsAt, mode])
  const isImmediatePreempt = leaseOverlap?.kind === 'immediate'

  const startParts = splitLocalDateTime(startsAt)
  const endParts = splitLocalDateTime(endsAt)
  const openPickerSafe = (el: HTMLInputElement) => {
    try {
      el.showPicker?.()
    } catch {
      // showPicker 非対応または制限環境ではブラウザ既定動作に任せる
    }
  }

  return (
    <Modal
      open
      onClose={onClose}
      closeDisabled={saving}
      title={title}
      footer={
        <>
          <Button variant="secondary" onClick={onClose} disabled={saving}>
            キャンセル
          </Button>
          <Button
            variant={isImmediatePreempt ? 'danger' : 'primary'}
            onClick={() => void handleSave()}
            loading={saving}
          >
            {isImmediatePreempt ? '切断して予約する' : '予約する'}
          </Button>
        </>
      }
    >
      <Stack gap="md">
        {error && <Alert tone="warn">{error}</Alert>}

        {leaseOverlap && leaseOverlap.kind === 'immediate' && (
          <Alert tone="warn">
            <span className="df-confirm-text">
              使用中の貸出（<strong>{leaseOverlap.lease.app}</strong> /{' '}
              <span className="df-mono">{leaseOverlap.lease.branch}</span>
              ）と重なっています。予約すると貸出が切断され、要確認になります。
            </span>
          </Alert>
        )}

        {leaseOverlap && leaseOverlap.kind === 'shorten' && (
          <Alert tone="neutral">
            <span className="df-confirm-text">
              使用中の貸出（<strong>{leaseOverlap.lease.app}</strong> /{' '}
              <span className="df-mono">{leaseOverlap.lease.branch}</span>
              ）は、この予約の開始（
              <span className="df-mono df-tabular">{formatShortDateTime(startsAt)}</span>
              ）までになります。
            </span>
          </Alert>
        )}

        {showDeviceSelect && (
          <SelectField
            label="対象デバイス"
            value={deviceId}
            error={deviceError}
            onChange={(e) => {
              setDeviceId(e.target.value)
              if (deviceError) setDeviceError(null)
            }}
            options={devices.map((v) => ({
              value: v.device.id,
              label: formatDeviceOptionLabel(v.device.name, v.device.hostname, suffixes),
            }))}
          />
        )}

        <TextField
          label="予約者名"
          value={reservedBy}
          error={reservedByError}
          onChange={(e) => {
            setReservedBy(e.target.value)
            if (reservedByError) setReservedByError(null)
          }}
        />

        <Segmented
          label="終了方式"
          value={mode}
          onChange={(next) => {
            setMode(next)
            setEndsAtError(null)
          }}
          options={[
            { value: 'window', label: '時間帯' },
            { value: 'until_released', label: '返すまで' },
          ]}
        />

        <div className="nui-field" data-invalid={startsAtError ? 'true' : undefined}>
          <label className="nui-field-label" htmlFor="res-start-date">
            開始時刻
          </label>
          <div className="df-datetime-row">
            <input
              id="res-start-date"
              type="date"
              aria-label="開始日"
              className="nui-input df-native-input df-date-input df-tabular"
              max="9999-12-31"
              value={startParts.date}
              onClick={(e) => openPickerSafe(e.currentTarget)}
              onKeyDown={(e) => {
                if (e.key === 'Enter' || e.key === ' ') openPickerSafe(e.currentTarget)
              }}
              onChange={(e) => {
                const nextDate = e.target.value
                const nextStartsAt = joinLocalDateTime(nextDate, startParts.time)
                setStartsAt(nextStartsAt)
                if (startsAtError) setStartsAtError(null)
                const yearMatch = /^(\d{4,})-/.exec(nextDate)
                const year = yearMatch ? Number(yearMatch[1]) : NaN
                if (!Number.isFinite(year) || year < 1900 || year > 9999) {
                  return
                }
                const nextStartMs = new Date(nextStartsAt).getTime()
                if (!Number.isFinite(nextStartMs)) {
                  return
                }
                const prevStartMs = lastValidStartMsRef.current
                const prevEndMs = new Date(endsAt).getTime()
                lastValidStartMsRef.current = nextStartMs
                if (
                  prevStartMs !== null &&
                  Number.isFinite(prevEndMs) &&
                  prevStartMs !== nextStartMs
                ) {
                  setEndsAt(toLocalInputValue(new Date(prevEndMs + (nextStartMs - prevStartMs))))
                  if (endsAtError) setEndsAtError(null)
                }
              }}
            />
            <input
              id="res-start-time"
              type="time"
              aria-label="開始時刻"
              className="nui-input df-native-input df-time-input df-tabular"
              value={startParts.time}
              onChange={(e) => {
                const nextStartsAt = joinLocalDateTime(startParts.date, e.target.value)
                setStartsAt(nextStartsAt)
                if (startsAtError) setStartsAtError(null)
                const yearMatch = /^(\d{4,})-/.exec(startParts.date)
                const year = yearMatch ? Number(yearMatch[1]) : NaN
                if (Number.isFinite(year) && year >= 1900 && year <= 9999) {
                  const nextStartMs = new Date(nextStartsAt).getTime()
                  if (Number.isFinite(nextStartMs)) {
                    lastValidStartMsRef.current = nextStartMs
                  }
                }
              }}
            />
          </div>
          {startsAtError && (
            <span className="nui-field-error" role="alert">
              {startsAtError}
            </span>
          )}
        </div>

        {mode === 'window' && (
          <div className="nui-field" data-invalid={endsAtError ? 'true' : undefined}>
            <label className="nui-field-label" htmlFor="res-end-date">
              終了時刻
            </label>
            <div className="df-datetime-row">
              <input
                id="res-end-date"
                type="date"
                aria-label="終了日"
                className="nui-input df-native-input df-date-input df-tabular"
                max="9999-12-31"
                value={endParts.date}
                onClick={(e) => openPickerSafe(e.currentTarget)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' || e.key === ' ') openPickerSafe(e.currentTarget)
                }}
                onChange={(e) => {
                  setEndsAt(joinLocalDateTime(e.target.value, endParts.time))
                  if (endsAtError) setEndsAtError(null)
                }}
              />
              <input
                id="res-end-time"
                type="time"
                aria-label="終了時刻"
                className="nui-input df-native-input df-time-input df-tabular"
                value={endParts.time}
                onChange={(e) => {
                  setEndsAt(joinLocalDateTime(endParts.date, e.target.value))
                  if (endsAtError) setEndsAtError(null)
                }}
              />
            </div>
            {endsAtError && (
              <span className="nui-field-error" role="alert">
                {endsAtError}
              </span>
            )}
          </div>
        )}

        <TextField label="メモ" value={note} onChange={(e) => setNote(e.target.value)} />
      </Stack>
    </Modal>
  )
}
