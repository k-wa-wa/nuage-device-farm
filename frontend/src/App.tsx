import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  CalendarPlus,
  CheckCircle2,
  PauseCircle,
  Pencil,
  PlayCircle,
  Plus,
  RefreshCw,
  Trash2,
} from 'lucide-react'
import {
  Alert,
  AppShell,
  Button,
  Card,
  Chip,
  Container,
  EmptyState,
  IconButton,
  Modal,
  Page,
  Segmented,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeaderCell,
  TableRow,
  ToastProvider,
  useToast,
  type Tone,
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
  formatUiMessage,
  releaseReservation,
  setDeviceDisabled,
  updateDevice,
} from './api'
import { DeviceFormModal } from './components/DeviceFormModal'
import { ReservationModal } from './components/ReservationModal'
import type {
  CreateReservationInput,
  Device,
  DeviceInput,
  DeviceState,
  DeviceView,
  OverviewResponse,
  PolicyInfo,
} from './types'

const STATE_META: Record<DeviceState, { label: string; tone: Tone }> = {
  available: { label: '空き', tone: 'success' },
  leased: { label: '使用中', tone: 'accent' },
  reserved: { label: '予約中', tone: 'blocked' },
  offline: { label: '停止中', tone: 'warn' },
  needs_attention: { label: '要確認', tone: 'warn' },
  disabled: { label: '貸出停止', tone: 'neutral' },
}

function formatDateTime(iso?: string): string {
  if (!iso) return '-'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return d.toLocaleString('ja-JP', {
    month: 'numeric',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  })
}

function healthErrorLabel(kind: string): string {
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
      return '状態未確認です'
  }
}

function DeviceFarmMain() {
  const toast = useToast()
  const [policy, setPolicy] = useState<PolicyInfo | null>(null)
  const [overview, setOverview] = useState<OverviewResponse | null>(null)
  const [loading, setLoading] = useState(true)
  const [refreshing, setRefreshing] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [tab, setTab] = useState<'devices' | 'reservations'>('devices')

  const [deviceModal, setDeviceModal] = useState<{
    mode: 'create' | 'edit'
    device: Device | null
  } | null>(null)
  const [reservationTargetId, setReservationTargetId] = useState<string | null>(null)
  const [deleteConfirm, setDeleteConfirm] = useState<{
    device: Device
    activeLeases: number
    activeReservations: number
  } | null>(null)
  const [disableConfirm, setDisableConfirm] = useState<DeviceView | null>(null)

  const loadAll = useCallback(async (isInitial = false) => {
    if (isInitial) setLoading(true)
    else setRefreshing(true)
    try {
      const [ov, pol] = await Promise.all([
        fetchOverview(),
        policy ? Promise.resolve(policy) : fetchPolicy(),
      ])
      setOverview(ov)
      setPolicy(pol)
      setError(null)
    } catch (err) {
      setError(formatApiError(err, '情報の取得に失敗しました。'))
    } finally {
      setLoading(false)
      setRefreshing(false)
    }
  }, [policy])

  useEffect(() => {
    void loadAll(true)
    const timer = window.setInterval(() => {
      void loadAll(false)
    }, 10000)
    return () => window.clearInterval(timer)
  }, [loadAll])

  const devices = overview?.devices ?? []
  const queue = overview?.queue ?? []

  const counts = useMemo(() => {
    const c: Record<DeviceState, number> = {
      available: 0,
      leased: 0,
      reserved: 0,
      offline: 0,
      needs_attention: 0,
      disabled: 0,
    }
    for (const v of devices) c[v.state]++
    return c
  }, [devices])

  const allReservations = useMemo(() => {
    const rows = devices.flatMap((v) =>
      v.reservations.map((r) => ({ ...r, deviceName: v.device.name, hostname: v.device.hostname })),
    )
    rows.sort((a, b) => a.starts_at.localeCompare(b.starts_at))
    return rows
  }, [devices])

  const handleSaveDevice = async (input: DeviceInput) => {
    if (deviceModal?.mode === 'edit' && deviceModal.device) {
      await updateDevice(deviceModal.device.id, input)
      toast('デバイスを更新しました。', 'success')
    } else {
      await createDevice(input)
      toast('デバイスを登録しました。', 'success')
    }
    await loadAll(false)
  }

  const handleCreateReservation = async (input: CreateReservationInput) => {
    await createReservation(input)
    toast('予約を作成しました。', 'success')
    await loadAll(false)
  }

  const handleToggleDisabled = async (view: DeviceView, confirmed = false) => {
    const dev = view.device
    if (!dev.disabled && view.active_lease && !confirmed) {
      setDisableConfirm(view)
      return
    }
    try {
      await setDeviceDisabled(dev.id, !dev.disabled)
      setDisableConfirm(null)
      toast(dev.disabled ? '貸出を再開しました。' : '貸出を停止しました。', 'success')
      await loadAll(false)
    } catch (err) {
      toast(formatApiError(err, '操作に失敗しました。'), 'warn')
    }
  }

  const handleAcknowledge = async (dev: Device) => {
    try {
      await acknowledgeDevice(dev.id)
      toast('「要確認」を解除しました。', 'success')
      await loadAll(false)
    } catch (err) {
      toast(formatApiError(err, '解除に失敗しました。'), 'warn')
    }
  }

  const handleCancelQueue = async (id: string) => {
    try {
      await cancelQueueEntry(id)
      toast('順番待ちを取り消しました。', 'success')
      await loadAll(false)
    } catch (err) {
      toast(formatApiError(err, '取消に失敗しました。'), 'warn')
    }
  }

  const handleDelete = async (dev: Device, force = false) => {
    try {
      await deleteDevice(dev.id, force)
      setDeleteConfirm(null)
      toast('デバイスを削除しました。', 'success')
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
    }
  }

  const handleReleaseReservation = async (id: string) => {
    try {
      await releaseReservation(id)
      toast('予約を終了しました。', 'success')
      await loadAll(false)
    } catch (err) {
      toast(formatApiError(err, '終了に失敗しました。'), 'warn')
    }
  }

  return (
    <Page
      title="Device Farm"
      subtitle="実機・常設デバイスの状態と予約"
      loading={loading}
      loadingMessage="状態を読み込んでいます..."
      end={
        <div className="df-toolbar-actions">
          <IconButton
            label="最新の状態に更新する"
            icon={<RefreshCw size={18} />}
            onClick={() => void loadAll(false)}
            loading={refreshing}
          />
          <Button
            variant="primary"
            size="sm"
            icon={<Plus size={16} />}
            onClick={() => setDeviceModal({ mode: 'create', device: null })}
          >
            登録
          </Button>
        </div>
      }
      headerExtra={
        <Container>
          <Segmented
            label="表示切り替え"
            value={tab}
            onChange={setTab}
            options={[
              { value: 'devices', label: `デバイス (${devices.length})` },
              { value: 'reservations', label: `予約表 (${allReservations.length})` },
            ]}
          />
        </Container>
      }
    >
      <Container>
        <Stack gap="lg">
          {error && (
            <Alert tone="warn" title="取得できませんでした">
              {error}
            </Alert>
          )}

          {policy && (
            <div className="df-summary-bar">
              <Chip tone="success">空き {counts.available}</Chip>
              <Chip tone="accent">使用中 {counts.leased}</Chip>
              <Chip tone="blocked">予約中 {counts.reserved}</Chip>
              {counts.offline > 0 && <Chip tone="warn">停止中 {counts.offline}</Chip>}
              {counts.needs_attention > 0 && <Chip tone="warn">要確認 {counts.needs_attention}</Chip>}
              {counts.disabled > 0 && <Chip tone="neutral">貸出停止 {counts.disabled}</Chip>}
              {queue.length > 0 && <Chip tone="accent">順番待ち {queue.length}</Chip>}
            </div>
          )}

          {overview === null ? null : tab === 'devices' ? (
            <Stack gap="lg">
              {devices.length === 0 ? (
                <EmptyState>
                  <Stack gap="xs">
                    <strong>登録されたデバイスはありません</strong>
                    <span>
                      右上の「登録」ボタンから、同じ網で見つかった機器や .local のホスト名を追加してください。
                    </span>
                  </Stack>
                </EmptyState>
              ) : (
                <div className="df-device-grid">
                  {devices.map((v) => (
                    <DeviceCard
                      key={v.device.id}
                      view={v}
                      onReserve={() => setReservationTargetId(v.device.id)}
                      onEdit={() => setDeviceModal({ mode: 'edit', device: v.device })}
                      onToggleDisabled={() => void handleToggleDisabled(v)}
                      onAcknowledge={() => void handleAcknowledge(v.device)}
                      onDelete={() => void handleDelete(v.device, false)}
                    />
                  ))}
                </div>
              )}

              {queue.length > 0 && (
                <Stack gap="sm">
                  <h2 className="df-section-title">順番待ち</h2>
                  <div className="df-table-wrap">
                    <Table>
                      <TableHead>
                        <TableRow>
                          <TableHeaderCell>順位</TableHeaderCell>
                          <TableHeaderCell>アプリ</TableHeaderCell>
                          <TableHeaderCell>ブランチ</TableHeaderCell>
                          <TableHeaderCell>要求タグ</TableHeaderCell>
                          <TableHeaderCell>状態</TableHeaderCell>
                          <TableHeaderCell>操作</TableHeaderCell>
                        </TableRow>
                      </TableHead>
                      <TableBody>
                        {queue.map((q) => (
                          <TableRow key={q.id}>
                            <TableCell>{q.position ?? '-'}</TableCell>
                            <TableCell>{q.app}</TableCell>
                            <TableCell className="df-mono">{q.branch}</TableCell>
                            <TableCell>{q.requested_tags.join(', ') || '-'}</TableCell>
                            <TableCell>
                              <Chip tone={q.status === 'assigned' ? 'success' : 'accent'}>
                                {q.status === 'assigned' ? '割当済み' : '待機中'}
                              </Chip>
                            </TableCell>
                            <TableCell>
                              <Button
                                variant="secondary"
                                size="sm"
                                onClick={() => void handleCancelQueue(q.id)}
                              >
                                取消
                              </Button>
                            </TableCell>
                          </TableRow>
                        ))}
                      </TableBody>
                    </Table>
                  </div>
                </Stack>
              )}
            </Stack>
          ) : (
            <Stack gap="md">
              <div className="df-section-head">
                <h2 className="df-section-title">現在および今後の予約</h2>
                <Button
                  variant="primary"
                  size="sm"
                  icon={<CalendarPlus size={16} />}
                  disabled={devices.length === 0}
                  onClick={() => setReservationTargetId(devices[0]?.device.id ?? '')}
                >
                  予約を作る
                </Button>
              </div>

              {allReservations.length === 0 ? (
                <EmptyState>
                  <Stack gap="xs">
                    <strong>予定されている予約はありません</strong>
                    <span>「予約を作る」から時間帯または「返すまで」で台を押さえられます。</span>
                  </Stack>
                </EmptyState>
              ) : (
                <div className="df-res-list">
                  {allReservations.map((r) => (
                    <div key={r.id} className="df-res-row">
                      <Stack gap="xs">
                        <div className="df-summary-bar">
                          <strong>{r.deviceName}</strong>
                          <span className="df-mono">{r.hostname}</span>
                          <Chip tone="blocked">
                            {r.mode === 'until_released' ? '返すまで' : '時間帯'}
                          </Chip>
                        </div>
                        <div className="df-muted">
                          予約者: {r.reserved_by} ／ {formatDateTime(r.starts_at)} 〜{' '}
                          {r.mode === 'until_released' ? '返すまで' : formatDateTime(r.ends_at)}
                        </div>
                        {r.note && <div className="df-muted">メモ: {r.note}</div>}
                      </Stack>
                      <Button
                        variant="secondary"
                        size="sm"
                        onClick={() => void handleReleaseReservation(r.id)}
                      >
                        終了・取消
                      </Button>
                    </div>
                  ))}
                </div>
              )}
            </Stack>
          )}

          {policy && (
            <div className="df-policy-note">
              許可される名前: {policy.allowed_suffixes.join(', ')} ／ 許可される範囲:{' '}
              {policy.allowed_cidrs.join(', ')}（設定は git で管理されており、画面からは変更できません）。
              この画面からデバイスへの接続や貸出秘密値の閲覧はできません。
            </div>
          )}
        </Stack>
      </Container>

      {deviceModal && (
        <DeviceFormModal
          key={deviceModal.mode === 'edit' ? deviceModal.device?.id : 'create'}
          open
          mode={deviceModal.mode}
          initialDevice={deviceModal.device}
          policy={policy}
          onClose={() => setDeviceModal(null)}
          onSubmit={handleSaveDevice}
        />
      )}

      {reservationTargetId !== null && (
        <ReservationModal
          key={reservationTargetId}
          open
          devices={devices}
          defaultDeviceId={reservationTargetId || undefined}
          onClose={() => setReservationTargetId(null)}
          onSubmit={handleCreateReservation}
        />
      )}

      {disableConfirm && (
        <Modal
          open
          onClose={() => setDisableConfirm(null)}
          title="貸出を停止しますか？"
          footer={
            <>
              <Button variant="secondary" onClick={() => setDisableConfirm(null)}>
                キャンセル
              </Button>
              <Button
                variant="danger"
                onClick={() => void handleToggleDisabled(disableConfirm, true)}
              >
                切断して停止する
              </Button>
            </>
          }
        >
          <Alert tone="warn">
            <strong>{disableConfirm.device.name}</strong> は現在使用中です（
            {disableConfirm.active_lease?.app} / {disableConfirm.active_lease?.branch}
            ）。停止すると進行中の通信が切断され、この台は「要確認」になります。
          </Alert>
        </Modal>
      )}

      {deleteConfirm && (
        <Modal
          open
          onClose={() => setDeleteConfirm(null)}
          title="デバイスを削除しますか？"
          footer={
            <>
              <Button variant="secondary" onClick={() => setDeleteConfirm(null)}>
                キャンセル
              </Button>
              <Button
                variant="danger"
                onClick={() => void handleDelete(deleteConfirm.device, true)}
              >
                切断して削除する
              </Button>
            </>
          }
        >
          <Alert tone="warn">
            <strong>{deleteConfirm.device.name}</strong> には進行中の貸出（
            {deleteConfirm.activeLeases} 件）または予約（{deleteConfirm.activeReservations}{' '}
            件）があります。削除すると進行中の通信も切断されます。
          </Alert>
        </Modal>
      )}
    </Page>
  )
}

interface DeviceCardProps {
  view: DeviceView
  onReserve: () => void
  onEdit: () => void
  onToggleDisabled: () => void
  onAcknowledge: () => void
  onDelete: () => void
}

function DeviceCard({
  view,
  onReserve,
  onEdit,
  onToggleDisabled,
  onAcknowledge,
  onDelete,
}: DeviceCardProps) {
  const { device, state, active_lease: lease, active_reservation: res } = view
  const meta = STATE_META[state]

  return (
    <Card>
      <Stack gap="sm">
        <div className="df-card-header">
          <div>
            <h3 className="df-card-title">{device.name}</h3>
            <div className="df-card-sub">{device.hostname}</div>
          </div>
          <Chip tone={meta.tone}>{meta.label}</Chip>
        </div>

        <div className="df-tag-row">
          <Chip tone="neutral">{device.device_type}</Chip>
          <Chip tone="neutral">{device.network}</Chip>
          {device.tags.map((t) => (
            <Chip key={t} tone="accent">
              #{t}
            </Chip>
          ))}
        </div>

        {device.needs_attention && (
          <div className="df-detail-box df-detail-box-warn">
            <strong>要確認</strong>
            <span>
              {formatUiMessage(device.attention_reason) ||
                '前回の貸出が正常に返却されていません。'}
            </span>
          </div>
        )}

        {device.health_status !== 'healthy' && (
          <div className="df-detail-box df-detail-box-warn">
            <strong>{healthErrorLabel(device.health_error_kind)}</strong>
            {device.health_message && <span>{formatUiMessage(device.health_message)}</span>}
          </div>
        )}

        {lease && (
          <div className="df-detail-box df-detail-box-accent">
            <strong>
              借り手: {lease.app} ({lease.branch})
            </strong>
            <span>期限: {formatDateTime(lease.expires_at)}</span>
          </div>
        )}

        {res && (
          <div className="df-detail-box df-detail-box-blocked">
            <strong>予約者: {res.reserved_by}</strong>
            <span>
              {formatDateTime(res.starts_at)} 〜{' '}
              {res.mode === 'until_released' ? '返すまで' : formatDateTime(res.ends_at)}
            </span>
          </div>
        )}

        <div className="df-muted">最終確認: {formatDateTime(device.last_checked_at)}</div>

        <div className="df-actions">
          {device.needs_attention && (
            <Button
              variant="primary"
              size="sm"
              icon={<CheckCircle2 size={15} />}
              onClick={onAcknowledge}
            >
              確認済みにする
            </Button>
          )}
          <Button variant="secondary" size="sm" icon={<CalendarPlus size={15} />} onClick={onReserve}>
            予約
          </Button>
          <Button
            variant="ghost"
            size="sm"
            icon={device.disabled ? <PlayCircle size={15} /> : <PauseCircle size={15} />}
            onClick={onToggleDisabled}
          >
            {device.disabled ? '再開' : '停止'}
          </Button>
          <IconButton label="編集する" icon={<Pencil size={16} />} onClick={onEdit} />
          <IconButton
            label="削除する"
            variant="danger"
            icon={<Trash2 size={16} />}
            onClick={onDelete}
          />
        </div>
      </Stack>
    </Card>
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
