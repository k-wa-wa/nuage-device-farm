import { Button, Modal, Stack } from '@nuage/ui'
import { formatShortDateTime } from '../timeline'
import type { Lease, Reservation } from '../types'

interface LeaseDetailModalProps {
  deviceTitle: string
  lease: Lease
  onClose: () => void
}

export function LeaseDetailModal({ deviceTitle, lease, onClose }: LeaseDetailModalProps) {
  return (
    <Modal
      open
      onClose={onClose}
      title={deviceTitle}
      footer={
        <Button variant="secondary" onClick={onClose}>
          閉じる
        </Button>
      }
    >
      <Stack gap="md">
        <div className="df-band-kind-label df-band-kind-lease">使用中（貸出）</div>
        <dl className="df-kv-list">
          <div className="df-kv-row">
            <dt>アプリ</dt>
            <dd>{lease.app}</dd>
          </div>
          <div className="df-kv-row">
            <dt>ブランチ</dt>
            <dd className="df-mono df-break">{lease.branch}</dd>
          </div>
          {lease.requested_tags.length > 0 && (
            <div className="df-kv-row">
              <dt>要求タグ</dt>
              <dd className="df-mono">{lease.requested_tags.join(', ')}</dd>
            </div>
          )}
          <div className="df-kv-row">
            <dt>開始</dt>
            <dd className="df-mono df-tabular">{formatShortDateTime(lease.started_at)}</dd>
          </div>
          <div className="df-kv-row">
            <dt>最終通信</dt>
            <dd className="df-mono df-tabular">{formatShortDateTime(lease.last_activity_at)}</dd>
          </div>
          <div className="df-kv-row">
            <dt>現在の期限</dt>
            <dd className="df-mono df-tabular">{formatShortDateTime(lease.expires_at)}</dd>
          </div>
        </dl>
        <div className="df-muted">通信が続いている間は期限が自動で延びます。</div>
      </Stack>
    </Modal>
  )
}

interface ReservationDetailModalProps {
  deviceTitle: string
  reservation: Reservation
  busy: boolean
  onClose: () => void
  onRequestRelease: () => void
}

export function ReservationDetailModal({
  deviceTitle,
  reservation,
  busy,
  onClose,
  onRequestRelease,
}: ReservationDetailModalProps) {
  const isUntilReleased = reservation.mode === 'until_released'
  const periodText = `${formatShortDateTime(reservation.starts_at)} – ${
    isUntilReleased ? '返すまで' : formatShortDateTime(reservation.ends_at)
  }`

  return (
    <Modal
      open
      onClose={onClose}
      closeDisabled={busy}
      title={deviceTitle}
      footer={
        <>
          <Button variant="secondary" disabled={busy} onClick={onClose}>
            閉じる
          </Button>
          <Button variant="danger" loading={busy} onClick={onRequestRelease}>
            {isUntilReleased ? '予約を終了する' : '予約を取り消す'}
          </Button>
        </>
      }
    >
      <Stack gap="md">
        <div className="df-band-kind-label df-band-kind-reservation">予約</div>
        <dl className="df-kv-list">
          <div className="df-kv-row">
            <dt>予約者</dt>
            <dd>{reservation.reserved_by}</dd>
          </div>
          <div className="df-kv-row">
            <dt>期間</dt>
            <dd className="df-mono df-tabular">{periodText}</dd>
          </div>
          {reservation.note && (
            <div className="df-kv-row">
              <dt>メモ</dt>
              <dd className="df-break">{reservation.note}</dd>
            </div>
          )}
        </dl>
      </Stack>
    </Modal>
  )
}
