import { useEffect, useState } from 'react'
import { Radar } from 'lucide-react'
import { Alert, Button, Chip, Modal, SelectField, Stack, TextField } from '@nuage/ui'
import { discoverDevices } from '../api'
import type { Device, DeviceInput, DiscoveredDevice, PolicyInfo } from '../types'

interface DeviceFormModalProps {
  open: boolean
  mode: 'create' | 'edit'
  initialDevice?: Device | null
  policy: PolicyInfo | null
  onClose: () => void
  onSubmit: (input: DeviceInput) => Promise<void>
}

export function DeviceFormModal({
  open,
  mode,
  initialDevice,
  policy,
  onClose,
  onSubmit,
}: DeviceFormModalProps) {
  const typeOptions = Object.keys(policy?.device_types ?? {})
  const networkOptions = policy?.networks?.length ? policy.networks : ['lan']

  const [name, setName] = useState('')
  const [hostname, setHostname] = useState('')
  const [deviceType, setDeviceType] = useState('')
  const [network, setNetwork] = useState('')
  const [tagsRaw, setTagsRaw] = useState('')
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const [discovering, setDiscovering] = useState(false)
  const [candidates, setCandidates] = useState<DiscoveredDevice[]>([])
  const [discoverTried, setDiscoverTried] = useState(false)
  const [discoverError, setDiscoverError] = useState<string | null>(null)

  useEffect(() => {
    if (!open) return
    setError(null)
    setCandidates([])
    setDiscoverTried(false)
    setDiscoverError(null)
    if (mode === 'edit' && initialDevice) {
      setName(initialDevice.name)
      setHostname(initialDevice.hostname)
      setDeviceType(initialDevice.device_type)
      setNetwork(initialDevice.network)
      setTagsRaw(initialDevice.tags.join(', '))
    } else {
      setName('')
      setHostname('')
      setDeviceType(typeOptions[0] ?? 'raspberry-pi-5')
      setNetwork(networkOptions[0] ?? 'lan')
      setTagsRaw('')
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, mode, initialDevice?.id])

  const handleDiscover = async () => {
    setDiscovering(true)
    setDiscoverError(null)
    setDiscoverTried(true)
    try {
      const list = await discoverDevices(network || networkOptions[0] || 'lan')
      setCandidates(list)
    } catch (err) {
      setDiscoverError(err instanceof Error ? err.message : '機器の探索に失敗しました。')
      setCandidates([])
    } finally {
      setDiscovering(false)
    }
  }

  const applyCandidate = (c: DiscoveredDevice) => {
    setHostname(c.hostname)
    if (!name.trim()) {
      setName(c.hostname.replace(/\.local$/i, ''))
    }
    if (c.network) {
      setNetwork(c.network)
    }
  }

  const handleSave = async () => {
    setError(null)
    const tags = tagsRaw
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
    setSaving(true)
    try {
      await onSubmit({
        name: name.trim(),
        hostname: hostname.trim(),
        device_type: deviceType,
        network,
        tags,
      })
      onClose()
    } catch (err) {
      setError(err instanceof Error ? err.message : '保存に失敗しました。')
    } finally {
      setSaving(false)
    }
  }

  return (
    <Modal
      open={open}
      onClose={onClose}
      closeDisabled={saving}
      title={mode === 'create' ? 'デバイスを登録する' : 'デバイスを編集する'}
      footer={
        <>
          <Button variant="secondary" onClick={onClose} disabled={saving}>
            キャンセル
          </Button>
          <Button variant="primary" onClick={() => void handleSave()} loading={saving}>
            {mode === 'create' ? '登録する' : '保存する'}
          </Button>
        </>
      }
    >
      <Stack gap="md">
        {error && <Alert tone="warn">{error}</Alert>}

        <TextField
          label="名前"
          placeholder="例: vertfx-pi-1"
          value={name}
          onChange={(e) => setName(e.target.value)}
        />

        <TextField
          label="ホスト名（.local のみ・IP アドレスは入力しません）"
          placeholder="例: vertfx-1.local"
          value={hostname}
          onChange={(e) => setHostname(e.target.value)}
        />

        <SelectField
          label="デバイスタイプ"
          value={deviceType}
          onChange={(e) => setDeviceType(e.target.value)}
          options={typeOptions.map((t) => {
            const ports = policy?.device_types[t]?.allowed_ports ?? []
            return { value: t, label: `${t}（許可ポート: ${ports.join(', ')}）` }
          })}
        />

        <SelectField
          label="所属ネットワーク"
          value={network}
          onChange={(e) => setNetwork(e.target.value)}
          options={networkOptions.map((n) => ({ value: n, label: n }))}
        />

        <TextField
          label="タグ（カンマ区切り）"
          placeholder="例: vertfx-pi, arm64"
          value={tagsRaw}
          onChange={(e) => setTagsRaw(e.target.value)}
        />

        {mode === 'create' && (
          <Stack gap="sm">
            <Button
              variant="secondary"
              size="sm"
              icon={<Radar size={16} />}
              onClick={() => void handleDiscover()}
              loading={discovering}
            >
              同じ網で見つかった機器を候補に出す
            </Button>

            {discoverError && <Alert tone="warn">{discoverError}</Alert>}

            {discoverTried && !discovering && !discoverError && candidates.length === 0 && (
              <div className="df-muted">見つかった機器はありませんでした。ホスト名を直接入力してください。</div>
            )}

            {candidates.length > 0 && (
              <div className="df-candidate-list">
                {candidates.map((c) => (
                  <button
                    key={c.hostname}
                    type="button"
                    className="df-candidate-item"
                    onClick={() => applyCandidate(c)}
                  >
                    <div>
                      <div className="df-mono">{c.hostname}</div>
                      {c.services.length > 0 && (
                        <div className="df-muted">{c.services.join(', ')}</div>
                      )}
                    </div>
                    <Chip tone="accent">選択</Chip>
                  </button>
                ))}
              </div>
            )}
          </Stack>
        )}

        <div className="df-policy-note">
          登録時に中継役経由で接続確認を行います。つながらなくても「停止中」として登録できます。
          許可される範囲（{policy?.allowed_suffixes.join(', ') || '.local'} /{' '}
          {policy?.allowed_cidrs.join(', ') || '-'}）とポートは画面からは変更できません。
        </div>
      </Stack>
    </Modal>
  )
}
