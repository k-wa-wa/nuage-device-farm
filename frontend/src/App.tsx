import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  CalendarPlus,
  CheckCircle2,
  PauseCircle,
  Pencil,
  PlayCircle,
  Plus,
  RefreshCw,
  Trash2,
  X,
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
import { formatDeviceHeading } from './utils'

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
      return '状態未確認'
  }
}

function deleteConfirmText(name: string, activeLeases: number, activeReservations: number): string {
  const parts: string[] = []
  if (activeLeases > 0) parts.push(`貸出（${activeLeases} 件）`)
  if (activeReservations > 0) parts.push(`予約（${activeReservations} 件）`)
  if (parts.length === 0) {
    return `${name} を削除します。`
  }
  return `${name} には進行中の${parts.join('と')}があります。削除すると通信も切断されます。`
}

type LoadMode = 'initial' | 'manual' | 'background'

function DeviceFarmMain() {
  const toast = useToast()
  const policyRef = useRef<PolicyInfo | null>(null)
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
  const [reservationConfirm, setReservationConfirm] = useState<{
    id: string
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

  const loadAll = useCallback(async (mode: LoadMode = 'background') => {
    if (mode === 'initial') setLoading(true)
    else if (mode === 'manual') setRefreshing(true)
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
      if (mode === 'initial') setLoading(false)
      else if (mode === 'manual') setRefreshing(false)
    }
  }, [])

  useEffect(() => {
    void loadAll('initial')
    const timer = window.setInterval(() => {
      void loadAll('background')
    }, 10000)
    return () => window.clearInterval(timer)
  }, [loadAll])

  const devices = overview?.devices ?? []
  const queue = overview?.queue ?? []
  const suffixes = policy?.allowed_suffixes
  const showDeviceType = Object.keys(policy?.device_types ?? {}).length > 1
  const showNetwork = (policy?.networks?.length ?? 0) > 1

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
      v.reservations.map((r) => ({
        ...r,
        deviceName: v.device.name,
        hostname: v.device.hostname,
      })),
    )
    rows.sort((a, b) => a.starts_at.localeCompare(b.starts_at))
    return rows
  }, [devices])

  const handleSaveDevice = async (input: DeviceInput) => {
    if (deviceModal?.mode === 'edit' && deviceModal.device) {
      await updateDevice(deviceModal.device.id, input)
      toast('更新しました。', 'success')
    } else {
      await createDevice(input)
      toast('登録しました。', 'success')
    }
    await loadAll('background')
  }

  const handleCreateReservation = async (input: CreateReservationInput) => {
    await createReservation(input)
    toast('予約しました。', 'success')
    await loadAll('background')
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
      await loadAll('background')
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
      await loadAll('background')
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
      await loadAll('background')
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
      toast('削除しました。', 'success')
      await loadAll('background')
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

  const handleReleaseReservation = async (id: string) => {
    const key = `res:${id}`
    if (busyKeys[key]) return
    setBusy(key, true)
    try {
      await releaseReservation(id)
      setReservationConfirm(null)
      toast('予約を終了しました。', 'success')
      await loadAll('background')
    } catch (err) {
      toast(formatApiError(err, '終了に失敗しました。'), 'warn')
    } finally {
      setBusy(key, false)
    }
  }

  const summaryItems = (
    [
      { key: 'available', tone: 'success', label: '空き', count: counts.available },
      { key: 'leased', tone: 'accent', label: '使用中', count: counts.leased },
      { key: 'reserved', tone: 'blocked', label: '予約中', count: counts.reserved },
      { key: 'offline', tone: 'warn', label: '停止中', count: counts.offline },
      { key: 'needs_attention', tone: 'warn', label: '要確認', count: counts.needs_attention },
      { key: 'disabled', tone: 'neutral', label: '貸出停止', count: counts.disabled },
      { key: 'queue', tone: 'accent', label: '順番待ち', count: queue.length },
    ] satisfies Array<{ key: string; tone: Tone; label: string; count: number }>
  ).filter((item) => item.count > 0)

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

  return (
    <Page
      title="Device Farm"
      autoHideBars
      loading={loading}
      loadingMessage="読み込んでいます..."
      end={
        <div className="df-toolbar-actions">
          <IconButton
            label="最新の状態に更新する"
            icon={<RefreshCw size={18} />}
            onClick={() => void loadAll('manual')}
            loading={refreshing}
          />
          {devices.length > 0 && (
            <IconButton
              label="デバイスを登録する"
              icon={<Plus size={20} />}
              onClick={() => setDeviceModal({ mode: 'create', device: null })}
            />
          )}
        </div>
      }
      headerExtra={
        <Container>
          <Segmented
            label="表示切り替え"
            value={tab}
            onChange={setTab}
            options={[
              {
                value: 'devices',
                label: devices.length > 0 ? `デバイス ${devices.length}` : 'デバイス',
              },
              {
                value: 'reservations',
                label: allReservations.length > 0 ? `予約表 ${allReservations.length}` : '予約表',
              },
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

          {tab === 'devices' && devices.length > 0 && summaryItems.length > 0 && (
            <div className="df-summary-bar">
              {summaryItems.map((item) => (
                <Chip key={item.key} tone={item.tone} className="df-tabular">
                  {item.label} {item.count}
                </Chip>
              ))}
            </div>
          )}

          {overview === null ? null : tab === 'devices' ? (
            <Stack gap="lg">
              {devices.length === 0 ? (
                <EmptyState>
                  <Stack gap="sm" align="center">
                    <strong>デバイスがありません</strong>
                    <div className="df-empty-actions">
                      <Button
                        variant="primary"
                        icon={<Plus size={16} />}
                        onClick={() => setDeviceModal({ mode: 'create', device: null })}
                      >
                        デバイスを登録する
                      </Button>
                    </div>
                  </Stack>
                </EmptyState>
              ) : (
                <div className="df-device-grid">
                  {devices.map((v) => (
                    <DeviceCard
                      key={v.device.id}
                      view={v}
                      suffixes={suffixes}
                      showDeviceType={showDeviceType}
                      showNetwork={showNetwork}
                      ackBusy={Boolean(busyKeys[`ack:${v.device.id}`])}
                      toggleBusy={Boolean(busyKeys[`toggle:${v.device.id}`])}
                      deleteBusy={Boolean(busyKeys[`delete:${v.device.id}`])}
                      onReserve={() => setReservationTargetId(v.device.id)}
                      onEdit={() => setDeviceModal({ mode: 'edit', device: v.device })}
                      onToggleDisabled={() => void handleToggleDisabled(v)}
                      onAcknowledge={() => void handleAcknowledge(v.device)}
                      onDelete={() => openDeleteConfirm(v)}
                    />
                  ))}
                </div>
              )}

              {queue.length > 0 && (
                <Stack gap="sm">
                  <h2 className="df-section-title">順番待ち</h2>

                  <div className="df-queue-desktop">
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
                            <TableCell className="df-tabular">{q.position ?? '-'}</TableCell>
                            <TableCell>{q.app}</TableCell>
                            <TableCell className="df-queue-branch">{q.branch}</TableCell>
                            <TableCell>
                              <div className="df-tag-row">
                                {q.requested_tags.length > 0
                                  ? q.requested_tags.map((t) => (
                                      <Chip key={t} tone="neutral">
                                        {t}
                                      </Chip>
                                    ))
                                  : '-'}
                              </div>
                            </TableCell>
                            <TableCell>
                              <Chip tone={q.status === 'assigned' ? 'success' : 'accent'}>
                                {q.status === 'assigned' ? '割当済み' : '待機中'}
                              </Chip>
                            </TableCell>
                            <TableCell>
                              <IconButton
                                label="順番待ちを取り消す"
                                size="sm"
                                className="df-muted-icon-btn"
                                disabled={Boolean(busyKeys[`queue:${q.id}`])}
                                icon={<X size={16} />}
                                onClick={() =>
                                  setQueueConfirm({ id: q.id, app: q.app, branch: q.branch })
                                }
                              />
                            </TableCell>
                          </TableRow>
                        ))}
                      </TableBody>
                    </Table>
                  </div>

                  <div className="df-queue-mobile">
                    {queue.map((q) => (
                      <div key={q.id} className="df-queue-card">
                        <div className="df-queue-card-body">
                          <div className="df-queue-card-head">
                            <span className="df-muted df-tabular">{q.position ?? '-'}</span>
                            <strong>{q.app}</strong>
                            <Chip tone={q.status === 'assigned' ? 'success' : 'accent'}>
                              {q.status === 'assigned' ? '割当済み' : '待機中'}
                            </Chip>
                          </div>
                          <div className="df-queue-branch df-muted">{q.branch}</div>
                          {q.requested_tags.length > 0 && (
                            <div className="df-tag-row">
                              {q.requested_tags.map((t) => (
                                <Chip key={t} tone="neutral">
                                  {t}
                                </Chip>
                              ))}
                            </div>
                          )}
                        </div>
                        <IconButton
                          label="順番待ちを取り消す"
                          className="df-muted-icon-btn"
                          disabled={Boolean(busyKeys[`queue:${q.id}`])}
                          icon={<X size={18} />}
                          onClick={() =>
                            setQueueConfirm({ id: q.id, app: q.app, branch: q.branch })
                          }
                        />
                      </div>
                    ))}
                  </div>
                </Stack>
              )}
            </Stack>
          ) : (
            <Stack gap="md">
              {allReservations.length === 0 ? (
                <EmptyState>
                  <Stack gap="sm" align="center">
                    <strong>予約はありません</strong>
                    {devices.length > 0 && (
                      <div className="df-empty-actions">
                        <Button
                          variant="primary"
                          icon={<CalendarPlus size={16} />}
                          onClick={() => setReservationTargetId(devices[0]?.device.id ?? '')}
                        >
                          予約する
                        </Button>
                      </div>
                    )}
                  </Stack>
                </EmptyState>
              ) : (
                <>
                  <div className="df-section-head">
                    <h2 className="df-section-title">予約一覧</h2>
                    <Button
                      variant="primary"
                      size="sm"
                      icon={<CalendarPlus size={16} />}
                      disabled={devices.length === 0}
                      onClick={() => setReservationTargetId(devices[0]?.device.id ?? '')}
                    >
                      予約する
                    </Button>
                  </div>
                  <div className="df-res-list">
                    {allReservations.map((r) => {
                      const heading = formatDeviceHeading(r.deviceName, r.hostname, suffixes)
                      const periodText = `${formatDateTime(r.starts_at)} 〜 ${
                        r.mode === 'until_released' ? '返すまで' : formatDateTime(r.ends_at)
                      }`
                      const busy = Boolean(busyKeys[`res:${r.id}`])
                      return (
                        <div key={r.id} className="df-res-row">
                          <div className="df-res-body">
                            <div className="df-summary-bar">
                              <span
                                className={`df-res-title${heading.subtitle ? ' df-res-title-named' : ''}`}
                              >
                                {heading.title}
                              </span>
                              {heading.subtitle && (
                                <span className="df-mono df-muted">{heading.subtitle}</span>
                              )}
                            </div>
                            <div className="df-muted df-tabular df-res-meta">
                              {r.reserved_by} ／ {periodText}
                            </div>
                            {r.note && <div className="df-muted df-res-note">{r.note}</div>}
                          </div>
                          <Button
                            variant="secondary"
                            size="sm"
                            disabled={busy}
                            onClick={() =>
                              setReservationConfirm({
                                id: r.id,
                                title: heading.title,
                                reservedBy: r.reserved_by,
                                mode: r.mode,
                                periodText,
                              })
                            }
                          >
                            {r.mode === 'until_released' ? '終了' : '取消'}
                          </Button>
                        </div>
                      )
                    })}
                  </div>
                </>
              )}
            </Stack>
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
          existingTags={existingTags}
          registeredHostnames={registeredHostnames}
          onClose={() => setDeviceModal(null)}
          onSubmit={handleSaveDevice}
        />
      )}

      {reservationTargetId !== null && (
        <ReservationModal
          key={reservationTargetId}
          open
          devices={devices}
          suffixes={suffixes}
          defaultDeviceId={reservationTargetId || undefined}
          onClose={() => setReservationTargetId(null)}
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
                onClick={() => void handleReleaseReservation(reservationConfirm.id)}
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
    </Page>
  )
}

interface DeviceCardProps {
  view: DeviceView
  suffixes?: string[]
  showDeviceType: boolean
  showNetwork: boolean
  ackBusy: boolean
  toggleBusy: boolean
  deleteBusy: boolean
  onReserve: () => void
  onEdit: () => void
  onToggleDisabled: () => void
  onAcknowledge: () => void
  onDelete: () => void
}

function DeviceCard({
  view,
  suffixes,
  showDeviceType,
  showNetwork,
  ackBusy,
  toggleBusy,
  deleteBusy,
  onReserve,
  onEdit,
  onToggleDisabled,
  onAcknowledge,
  onDelete,
}: DeviceCardProps) {
  const { device, state, active_lease: lease, active_reservation: res } = view
  const meta = STATE_META[state]
  const heading = formatDeviceHeading(device.name, device.hostname, suffixes)
  const hasAttributes = showDeviceType || showNetwork || device.tags.length > 0
  const showHealthDetail =
    device.health_status !== 'healthy' &&
    device.health_error_kind !== 'dns_not_found' &&
    device.health_error_kind !== 'relay_unavailable' &&
    Boolean(device.health_message) &&
    !/mDNS/i.test(device.health_message)

  return (
    <Card>
      <Stack gap="sm">
        <div className="df-card-header">
          <div className="df-card-identity">
            <h3 className={`df-card-title${heading.subtitle ? ' df-card-title-named' : ''}`}>
              {heading.title}
            </h3>
            {heading.subtitle && <div className="df-card-sub">{heading.subtitle}</div>}
          </div>
          <Chip tone={meta.tone}>{meta.label}</Chip>
        </div>

        {hasAttributes && (
          <div className="df-tag-row">
            {showDeviceType && <Chip tone="neutral">{device.device_type}</Chip>}
            {showNetwork && <Chip tone="neutral">{device.network}</Chip>}
            {device.tags.map((t) => (
              <Chip key={t} tone="neutral">
                {t}
              </Chip>
            ))}
          </div>
        )}

        {device.needs_attention && (
          <div className="df-detail-strip df-detail-strip-warn">
            <span>
              {formatUiMessage(device.attention_reason) ||
                '前回の貸出が正常に返却されていません。'}
            </span>
          </div>
        )}

        {device.health_status !== 'healthy' && (
          <div className="df-detail-strip df-detail-strip-warn">
            <strong>{healthErrorLabel(device.health_error_kind)}</strong>
            {showHealthDetail && <span>{formatUiMessage(device.health_message)}</span>}
          </div>
        )}

        {lease && (
          <div className="df-detail-strip df-detail-strip-accent">
            <strong>
              {lease.app} · {lease.branch}
            </strong>
            <span className="df-detail-meta">〜 {formatDateTime(lease.expires_at)}</span>
          </div>
        )}

        {res && (
          <div className="df-detail-strip df-detail-strip-blocked">
            <strong>{res.reserved_by}</strong>
            <span className="df-detail-meta">
              {formatDateTime(res.starts_at)} 〜{' '}
              {res.mode === 'until_released' ? '返すまで' : formatDateTime(res.ends_at)}
            </span>
          </div>
        )}

        <div className={`df-actions${device.needs_attention ? ' df-actions-wrap' : ''}`}>
          <div className="df-actions-primary">
            {device.needs_attention ? (
              <>
                <Button
                  variant="primary"
                  size="sm"
                  icon={<CheckCircle2 size={15} />}
                  loading={ackBusy}
                  onClick={onAcknowledge}
                >
                  確認済みにする
                </Button>
                <Button
                  variant="secondary"
                  size="sm"
                  icon={<CalendarPlus size={15} />}
                  onClick={onReserve}
                >
                  予約
                </Button>
              </>
            ) : (
              <Button
                variant="primary"
                size="sm"
                icon={<CalendarPlus size={15} />}
                onClick={onReserve}
              >
                予約する
              </Button>
            )}
          </div>
          <div className="df-actions-icons">
            <IconButton
              label={device.disabled ? '貸出を再開する' : '貸出を停止する'}
              className="df-muted-icon-btn"
              loading={toggleBusy}
              icon={device.disabled ? <PlayCircle size={18} /> : <PauseCircle size={18} />}
              onClick={onToggleDisabled}
            />
            <IconButton
              label="編集する"
              className="df-muted-icon-btn"
              icon={<Pencil size={17} />}
              onClick={onEdit}
            />
            <IconButton
              label="削除する"
              variant="danger"
              disabled={deleteBusy}
              icon={<Trash2 size={17} />}
              onClick={onDelete}
            />
          </div>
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
