import { useEffect, useState } from 'react'
import { Alert, Button, Modal, Segmented, SelectField, Stack, TextField } from '@nuage/ui'
import { formatApiError } from '../api'
import type { CreateReservationInput, DeviceView } from '../types'

interface ReservationModalProps {
  open: boolean
  devices: DeviceView[]
  defaultDeviceId?: string
  onClose: () => void
  onSubmit: (input: CreateReservationInput) => Promise<void>
}

function toLocalInputValue(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
}

export function ReservationModal({
  open,
  devices,
  defaultDeviceId,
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

  useEffect(() => {
    if (!open) return
    const now = new Date()
    const end = new Date(now.getTime() + 60 * 60 * 1000)
    setDeviceId(defaultDeviceId || devices[0]?.device.id || '')
    setReservedBy('')
    setNote('')
    setMode('window')
    setStartsAt(toLocalInputValue(now))
    setEndsAt(toLocalInputValue(end))
    setError(null)
    // 定期再取得で devices 配列が新しくなるたびにフォーム入力を消さない
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, defaultDeviceId])

  useEffect(() => {
    if (!open || deviceId) return
    if (devices[0]?.device.id) {
      setDeviceId(defaultDeviceId || devices[0].device.id)
    }
  }, [open, deviceId, defaultDeviceId, devices])

  const handleSave = async () => {
    setError(null)
    if (!deviceId) {
      setError('予約する台を選択してください。')
      return
    }
    if (!reservedBy.trim()) {
      setError('予約者名を入力してください。')
      return
    }
    const startDate = new Date(startsAt)
    if (Number.isNaN(startDate.getTime())) {
      setError('開始時刻が正しくありません。')
      return
    }
    const payload: CreateReservationInput = {
      device_id: deviceId,
      reserved_by: reservedBy.trim(),
      note: note.trim(),
      mode,
      starts_at: startDate.toISOString(),
    }
    if (mode === 'window') {
      const endDate = new Date(endsAt)
      if (Number.isNaN(endDate.getTime()) || endDate <= startDate) {
        setError('終了時刻は開始時刻より後に設定してください。')
        return
      }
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

  return (
    <Modal
      open={open}
      onClose={onClose}
      closeDisabled={saving}
      title="デバイスを予約する"
      footer={
        <>
          <Button variant="secondary" onClick={onClose} disabled={saving}>
            キャンセル
          </Button>
          <Button variant="primary" onClick={() => void handleSave()} loading={saving}>
            予約する
          </Button>
        </>
      }
    >
      <Stack gap="md">
        {error && <Alert tone="warn">{error}</Alert>}

        <SelectField
          label="対象デバイス"
          value={deviceId}
          onChange={(e) => setDeviceId(e.target.value)}
          options={devices.map((v) => ({
            value: v.device.id,
            label: `${v.device.name} (${v.device.hostname})`,
          }))}
        />

        <TextField
          label="予約者名"
          placeholder="例: k-wa-wa"
          value={reservedBy}
          onChange={(e) => setReservedBy(e.target.value)}
        />

        <Segmented
          label="予約の終了方式"
          value={mode}
          onChange={setMode}
          options={[
            { value: 'window', label: '時間帯で指定' },
            { value: 'until_released', label: '返すまで' },
          ]}
        />

        <div className="df-input-datetime">
          <label className="df-label" htmlFor="res-start">
            開始時刻
          </label>
          <input
            id="res-start"
            type="datetime-local"
            className="df-native-input"
            value={startsAt}
            onChange={(e) => setStartsAt(e.target.value)}
          />
        </div>

        {mode === 'window' && (
          <div className="df-input-datetime">
            <label className="df-label" htmlFor="res-end">
              終了時刻
            </label>
            <input
              id="res-end"
              type="datetime-local"
              className="df-native-input"
              value={endsAt}
              onChange={(e) => setEndsAt(e.target.value)}
            />
          </div>
        )}

        <TextField
          label="メモ（任意）"
          placeholder="例: 実機の音響確認"
          value={note}
          onChange={(e) => setNote(e.target.value)}
        />

        <div className="df-policy-note">
          すでに貸出中の台を予約した場合、その貸出は予約の開始時刻までに限られます。重なる予約は作成できません。
        </div>
      </Stack>
    </Modal>
  )
}
