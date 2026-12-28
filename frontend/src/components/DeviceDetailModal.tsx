import { CheckCircle2, PauseCircle, Pencil, PlayCircle, Trash2 } from 'lucide-react'
import { Alert, Button, IconButton, Modal, Stack } from '@nuage/ui'
import { formatUiMessage } from '../api'
import type { DeviceView } from '../types'
import { formatDeviceHeading } from '../utils'

export function healthErrorLabel(kind: string): string {
  switch (kind) {
    case 'dns_not_found':
      return '名前が引けません'
    case 'relay_unavailable':
      return '中継役に接続できません'
    case 'policy_denied':
      return '許可範囲外です'
    case 'unreachable':
      return '接続できません'
    default:
      return '状態未確認'
  }
}

interface DeviceDetailModalProps {
  view: DeviceView | null
  suffixes?: string[]
  showDeviceType: boolean
  showNetwork: boolean
  ackBusy: boolean
  toggleBusy: boolean
  deleteBusy: boolean
  onClose: () => void
  onAcknowledge: () => void
  onEdit: () => void
  onToggleDisabled: () => void
  onDelete: () => void
}

export function DeviceDetailModal({
  view,
  suffixes,
  showDeviceType,
  showNetwork,
  ackBusy,
  toggleBusy,
  deleteBusy,
  onClose,
  onAcknowledge,
  onEdit,
  onToggleDisabled,
  onDelete,
}: DeviceDetailModalProps) {
  if (!view) return null
  const { device } = view
  const heading = formatDeviceHeading(device.name, device.hostname, suffixes)
  const hasHealthIssue = device.health_status !== 'healthy'
  const showMetaRows = showDeviceType || showNetwork || device.tags.length > 0

  return (
    <Modal
      open
      onClose={onClose}
      title={heading.title}
      footer={
        <div
          className={`df-detail-footer${device.needs_attention ? ' df-detail-footer-stacked' : ''}`}
        >
          {device.needs_attention && (
            <Button
              variant="primary"
              size="sm"
              className="df-detail-primary-btn"
              icon={<CheckCircle2 size={15} />}
              loading={ackBusy}
              onClick={onAcknowledge}
            >
              確認済みにする
            </Button>
          )}
          <div className="df-detail-footer-secondary">
            <div className="df-detail-footer-main">
              <Button
                variant="secondary"
                size="sm"
                loading={toggleBusy}
                icon={device.disabled ? <PlayCircle size={15} /> : <PauseCircle size={15} />}
                onClick={onToggleDisabled}
              >
                {device.disabled ? '貸出を再開' : '貸出を停止'}
              </Button>
            </div>
            <div className="df-detail-footer-icons">
              <IconButton
                label="編集する"
                className="df-muted-icon-btn"
                icon={<Pencil size={18} />}
                onClick={onEdit}
              />
              <IconButton
                label="削除する"
                variant="danger"
                disabled={deleteBusy}
                icon={<Trash2 size={18} />}
                onClick={onDelete}
              />
            </div>
          </div>
        </div>
      }
    >
      <Stack gap="md">
        {heading.subtitle && <div className="df-mono df-muted">{heading.subtitle}</div>}

        {device.needs_attention && (() => {
          const reason = formatUiMessage(device.attention_reason)
          return reason ? (
            <Alert tone="warn" title="要確認">
              {reason}
            </Alert>
          ) : (
            <Alert tone="warn">要確認</Alert>
          )
        })()}

        {hasHealthIssue && (
          <Alert tone="warn">{healthErrorLabel(device.health_error_kind)}</Alert>
        )}

        {showMetaRows && (
          <dl className="df-kv-list">
            {showDeviceType && (
              <div className="df-kv-row">
                <dt>タイプ</dt>
                <dd className="df-mono">{device.device_type}</dd>
              </div>
            )}
            {showNetwork && (
              <div className="df-kv-row">
                <dt>ネットワーク</dt>
                <dd className="df-mono">{device.network}</dd>
              </div>
            )}
            {device.tags.length > 0 && (
              <div className="df-kv-row">
                <dt>タグ</dt>
                <dd className="df-mono">{device.tags.join(', ')}</dd>
              </div>
            )}
          </dl>
        )}
      </Stack>
    </Modal>
  )
}
