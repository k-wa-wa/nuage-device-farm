import { useEffect, useMemo, useRef, useState, type ClipboardEvent, type KeyboardEvent } from 'react'
import { Check, Plus, Radar, X } from 'lucide-react'
import { Alert, Button, Chip, Modal, SelectField, Stack } from '@nuage/ui'
import { ApiError, discoverDevices, formatApiError } from '../api'
import type { Device, DeviceInput, DiscoveredDevice, PolicyInfo } from '../types'
import {
  normalizeSuffixes,
  normalizeTag,
  splitHostname,
  stripPastedSuffix,
  validateHostLabel,
  validateHostLabelInput,
  validateTag,
} from '../utils'

interface DeviceFormModalProps {
  open: boolean
  mode: 'create' | 'edit'
  initialDevice?: Device | null
  policy: PolicyInfo | null
  existingTags: string[]
  registeredHostnames: string[]
  onClose: () => void
  onSubmit: (input: DeviceInput) => Promise<void>
}

export function DeviceFormModal({
  open,
  mode,
  initialDevice,
  policy,
  existingTags,
  registeredHostnames,
  onClose,
  onSubmit,
}: DeviceFormModalProps) {
  const typeOptions = Object.keys(policy?.device_types ?? {})
  const networkOptions = policy?.networks?.length ? policy.networks : ['lan']
  const suffixes = normalizeSuffixes(policy?.allowed_suffixes)
  const defaultSuffix = suffixes[0] ?? '.local'

  const [hostLabel, setHostLabel] = useState('')
  const [hostSuffix, setHostSuffix] = useState(defaultSuffix)
  const [hostError, setHostError] = useState<string | null>(null)
  const [deviceType, setDeviceType] = useState('')
  const [network, setNetwork] = useState('')
  const [tags, setTags] = useState<string[]>([])
  const [tagDraft, setTagDraft] = useState('')
  const [tagError, setTagError] = useState<string | null>(null)
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const hostComposingRef = useRef(false)
  const tagComposingRef = useRef(false)

  const [discovering, setDiscovering] = useState(false)
  const [candidates, setCandidates] = useState<DiscoveredDevice[]>([])
  const [discoverTried, setDiscoverTried] = useState(false)
  const [discoverError, setDiscoverError] = useState<string | null>(null)

  useEffect(() => {
    if (!open) return
    setError(null)
    setHostError(null)
    setTagError(null)
    setTagDraft('')
    setCandidates([])
    setDiscoverTried(false)
    setDiscoverError(null)
    if (mode === 'edit' && initialDevice) {
      const split = splitHostname(initialDevice.hostname, suffixes)
      setHostLabel(split.label)
      setHostSuffix(split.suffix)
      setDeviceType(initialDevice.device_type)
      setNetwork(initialDevice.network)
      setTags(initialDevice.tags)
    } else {
      setHostLabel('')
      setHostSuffix(defaultSuffix)
      setDeviceType(typeOptions[0] ?? 'raspberry-pi-5')
      setNetwork(networkOptions[0] ?? 'lan')
      setTags([])
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, mode, initialDevice?.id])

  const registeredSet = useMemo(
    () => new Set(registeredHostnames.map((h) => h.trim().toLowerCase())),
    [registeredHostnames],
  )

  const suggestedTags = useMemo(() => {
    const selected = new Set(tags)
    return existingTags.filter((t) => !selected.has(t))
  }, [existingTags, tags])

  const handleHostChange = (raw: string, isComposing: boolean) => {
    if (isComposing) {
      setHostLabel(raw)
      return
    }
    const next = stripPastedSuffix(raw, suffixes)
    setHostLabel(next)
    setHostError(validateHostLabelInput(next))
  }

  const handleHostPaste = (e: ClipboardEvent<HTMLInputElement>) => {
    const pasted = e.clipboardData.getData('text')
    if (!pasted) return
    const stripped = stripPastedSuffix(pasted, suffixes)
    if (stripped !== pasted) {
      e.preventDefault()
      setHostLabel(stripped)
      if (!hostComposingRef.current) {
        setHostError(validateHostLabelInput(stripped))
      }
    }
  }

  const handleTagChange = (raw: string, isComposing: boolean) => {
    setTagDraft(raw)
    if (isComposing) return
    setTagError(raw.trim() === '' ? null : validateTag(raw))
  }

  const addTag = (raw: string): boolean => {
    const err = validateTag(raw)
    if (err) {
      setTagError(err)
      return false
    }
    const norm = normalizeTag(raw)
    setTagError(null)
    if (!norm) return true
    setTags((prev) => (prev.includes(norm) ? prev : [...prev, norm]))
    setTagDraft('')
    return true
  }

  const removeTag = (target: string) => {
    setTags((prev) => prev.filter((t) => t !== target))
  }

  const handleTagKeyDown = (e: KeyboardEvent<HTMLInputElement>) => {
    if (e.key === 'Enter' && !e.nativeEvent.isComposing && !tagComposingRef.current) {
      e.preventDefault()
      addTag(tagDraft)
    }
  }

  const handleDiscover = async () => {
    setDiscovering(true)
    setDiscoverError(null)
    setDiscoverTried(true)
    try {
      const list = await discoverDevices(network || networkOptions[0] || 'lan')
      setCandidates(list)
    } catch (err) {
      setDiscoverError(formatApiError(err, '機器の探索に失敗しました。'))
      setCandidates([])
    } finally {
      setDiscovering(false)
    }
  }

  const applyCandidate = (c: DiscoveredDevice) => {
    const split = splitHostname(c.hostname, suffixes)
    setHostLabel(split.label)
    setHostSuffix(split.suffix)
    setHostError(null)
    if (c.network) {
      setNetwork(c.network)
    }
  }

  const handleSave = async () => {
    setError(null)
    const cleanLabel = hostLabel.trim().toLowerCase()
    const nextHostError = validateHostLabel(cleanLabel)
    if (nextHostError) {
      setHostError(nextHostError)
      return
    }
    setHostError(null)

    let nextTags = tags
    if (tagDraft.trim()) {
      const draftErr = validateTag(tagDraft)
      if (draftErr) {
        setTagError(draftErr)
        return
      }
      const norm = normalizeTag(tagDraft)
      if (norm && !nextTags.includes(norm)) {
        nextTags = [...nextTags, norm]
      }
      setTags(nextTags)
      setTagDraft('')
    }
    setTagError(null)

    const fullHostname = `${cleanLabel}${hostSuffix}`
    // 名前はホスト名から決める。編集時に既存の別名がある場合のみ保持する。
    let derivedName = cleanLabel
    if (mode === 'edit' && initialDevice) {
      const prev = splitHostname(initialDevice.hostname, suffixes)
      const prevName = initialDevice.name.trim()
      if (
        prevName &&
        prevName.toLowerCase() !== prev.label.toLowerCase() &&
        prevName.toLowerCase() !== initialDevice.hostname.trim().toLowerCase()
      ) {
        derivedName = prevName
      }
    }

    setSaving(true)
    try {
      await onSubmit({
        name: derivedName,
        hostname: fullHostname,
        device_type: deviceType || typeOptions[0] || 'raspberry-pi-5',
        network: network || networkOptions[0] || 'lan',
        tags: nextTags,
      })
      onClose()
    } catch (err) {
      const msg = formatApiError(err, '保存に失敗しました。')
      if (
        err instanceof ApiError &&
        (err.code === 'policy_denied' || msg.includes('ホスト名') || msg.includes('IP アドレス'))
      ) {
        setHostError(msg)
      } else {
        setError(msg)
      }
    } finally {
      setSaving(false)
    }
  }

  return (
    <Modal
      open={open}
      onClose={onClose}
      closeDisabled={saving}
      title={mode === 'create' ? 'デバイスを登録' : 'デバイスを編集'}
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

        <div className="nui-field" data-invalid={hostError ? 'true' : undefined}>
          <label className="nui-field-label" htmlFor="df-hostname-input">
            ホスト名
          </label>
          <div className="df-suffix-field">
            <input
              id="df-hostname-input"
              type="text"
              className="df-suffix-input"
              placeholder="vertfx-1"
              value={hostLabel}
              onChange={(e) => {
                const composing =
                  (e.nativeEvent as InputEvent).isComposing || hostComposingRef.current
                handleHostChange(e.target.value, composing)
              }}
              onCompositionStart={() => {
                hostComposingRef.current = true
              }}
              onCompositionEnd={(e) => {
                hostComposingRef.current = false
                handleHostChange(e.currentTarget.value, false)
              }}
              onPaste={handleHostPaste}
              autoCapitalize="none"
              autoCorrect="off"
              spellCheck={false}
            />
            <span className="df-suffix-label" aria-hidden="true">
              {hostSuffix}
            </span>
          </div>
          {hostError && (
            <span className="nui-field-error" role="alert">
              {hostError}
            </span>
          )}
        </div>

        {mode === 'create' && (
          <Stack gap="sm">
            <Button
              variant="secondary"
              size="sm"
              className="df-discover-btn"
              icon={<Radar size={16} />}
              onClick={() => void handleDiscover()}
              loading={discovering}
            >
              機器を探す
            </Button>

            {discoverError && <Alert tone="warn">{discoverError}</Alert>}

            {discoverTried && !discovering && !discoverError && candidates.length === 0 && (
              <div className="df-muted">見つかりませんでした。</div>
            )}

            {candidates.length > 0 && (
              <div className="df-candidate-list">
                {candidates.map((c) => {
                  const split = splitHostname(c.hostname, suffixes)
                  const selected = hostLabel.trim().toLowerCase() === split.label
                  const registered = registeredSet.has(c.hostname.trim().toLowerCase())
                  return (
                    <button
                      key={c.hostname}
                      type="button"
                      className="df-candidate-item"
                      data-selected={selected ? 'true' : undefined}
                      onClick={() => applyCandidate(c)}
                    >
                      <span className="df-mono">{c.hostname}</span>
                      <span className="df-candidate-end">
                        {registered && <Chip tone="neutral">登録済み</Chip>}
                        {selected && <Check size={16} aria-hidden="true" />}
                      </span>
                    </button>
                  )
                })}
              </div>
            )}
          </Stack>
        )}

        {typeOptions.length > 1 && (
          <SelectField
            label="デバイスタイプ"
            value={deviceType}
            onChange={(e) => setDeviceType(e.target.value)}
            options={typeOptions.map((t) => ({ value: t, label: t }))}
          />
        )}

        {networkOptions.length > 1 && (
          <SelectField
            label="ネットワーク"
            value={network}
            onChange={(e) => setNetwork(e.target.value)}
            options={networkOptions.map((n) => ({ value: n, label: n }))}
          />
        )}

        <div className="nui-field" data-invalid={tagError ? 'true' : undefined}>
          <label className="nui-field-label" htmlFor="df-tag-input">
            タグ
          </label>
          <div className="df-tag-editor">
            {tags.length > 0 && (
              <div className="df-tag-row">
                {tags.map((tag) => (
                  <span key={tag} className="df-tag-chip">
                    <span>{tag}</span>
                    <button
                      type="button"
                      className="df-tag-chip-remove"
                      aria-label={`${tag} を削除`}
                      onClick={() => removeTag(tag)}
                    >
                      <X size={14} aria-hidden="true" />
                    </button>
                  </span>
                ))}
              </div>
            )}

            <div className="df-tag-input-row">
              <input
                id="df-tag-input"
                type="text"
                className="nui-input"
                placeholder="タグ名"
                value={tagDraft}
                onChange={(e) => {
                  const composing =
                    (e.nativeEvent as InputEvent).isComposing || tagComposingRef.current
                  handleTagChange(e.target.value, composing)
                }}
                onCompositionStart={() => {
                  tagComposingRef.current = true
                }}
                onCompositionEnd={(e) => {
                  tagComposingRef.current = false
                  handleTagChange(e.currentTarget.value, false)
                }}
                onKeyDown={handleTagKeyDown}
                autoCapitalize="none"
                autoCorrect="off"
                spellCheck={false}
              />
              <Button
                variant="secondary"
                size="sm"
                icon={<Plus size={15} />}
                onClick={() => addTag(tagDraft)}
                disabled={!tagDraft.trim()}
              >
                追加
              </Button>
            </div>

            {tagError && (
              <span className="nui-field-error" role="alert">
                {tagError}
              </span>
            )}

            {suggestedTags.length > 0 && (
              <div className="df-tag-suggestions">
                {suggestedTags.map((tag) => (
                  <button
                    key={tag}
                    type="button"
                    className="df-tag-suggest-btn"
                    onClick={() => addTag(tag)}
                  >
                    <Plus size={12} aria-hidden="true" />
                    <span>{tag}</span>
                  </button>
                ))}
              </div>
            )}
          </div>
        </div>
      </Stack>
    </Modal>
  )
}
