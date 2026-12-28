import type {
  CreateReservationInput,
  Device,
  DeviceInput,
  DiscoveredDevice,
  OverviewResponse,
  PolicyInfo,
  Reservation,
} from './types'

export class ApiError extends Error {
  status: number
  code: string
  data: Record<string, unknown>

  constructor(status: number, code: string, message: string, data: Record<string, unknown> = {}) {
    super(message)
    this.status = status
    this.code = code
    this.data = data
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(path, {
    ...init,
    headers: {
      ...(init?.body ? { 'Content-Type': 'application/json' } : {}),
      ...init?.headers,
    },
  })
  const text = await res.text()
  let json: Record<string, unknown> = {}
  let parseFailed = false
  if (text) {
    try {
      const parsed: unknown = JSON.parse(text)
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        json = parsed as Record<string, unknown>
      } else {
        parseFailed = true
      }
    } catch {
      parseFailed = true
    }
  }
  if (!res.ok) {
    if (parseFailed) {
      throw new ApiError(res.status, 'http_error', '')
    }
    throw new ApiError(
      res.status,
      typeof json.code === 'string' ? json.code : 'http_error',
      typeof json.error === 'string' ? json.error : '',
      json,
    )
  }
  if (parseFailed) {
    throw new ApiError(res.status, 'invalid_response', '')
  }
  return json as T
}

export function fetchPolicy(): Promise<PolicyInfo> {
  return request<PolicyInfo>('/api/v1/policy')
}

export function fetchOverview(): Promise<OverviewResponse> {
  return request<OverviewResponse>('/api/v1/overview')
}

export function createDevice(input: DeviceInput): Promise<Device> {
  return request<Device>('/api/v1/devices', {
    method: 'POST',
    body: JSON.stringify(input),
  })
}

export function updateDevice(id: string, input: DeviceInput): Promise<Device> {
  return request<Device>(`/api/v1/devices/${encodeURIComponent(id)}`, {
    method: 'PUT',
    body: JSON.stringify(input),
  })
}

export function deleteDevice(id: string, force = false): Promise<{ deleted: boolean }> {
  const suffix = force ? '?force=true' : ''
  return request<{ deleted: boolean }>(`/api/v1/devices/${encodeURIComponent(id)}${suffix}`, {
    method: 'DELETE',
  })
}

export function setDeviceDisabled(id: string, disabled: boolean): Promise<Device> {
  const action = disabled ? 'disable' : 'enable'
  return request<Device>(`/api/v1/devices/${encodeURIComponent(id)}/${action}`, {
    method: 'POST',
  })
}

export function acknowledgeDevice(id: string): Promise<Device> {
  return request<Device>(`/api/v1/devices/${encodeURIComponent(id)}/acknowledge`, {
    method: 'POST',
  })
}

export async function discoverDevices(network: string): Promise<DiscoveredDevice[]> {
  const q = new URLSearchParams({ network })
  const res = await request<{ devices: DiscoveredDevice[] }>(`/api/v1/discover?${q.toString()}`)
  return res.devices ?? []
}

export function createReservation(input: CreateReservationInput): Promise<Reservation> {
  return request<Reservation>('/api/v1/reservations', {
    method: 'POST',
    body: JSON.stringify(input),
  })
}

export function releaseReservation(id: string): Promise<Reservation> {
  return request<Reservation>(`/api/v1/reservations/${encodeURIComponent(id)}/release`, {
    method: 'POST',
  })
}

export function cancelQueueEntry(id: string): Promise<{ cancelled: boolean }> {
  return request<{ cancelled: boolean }>(`/api/v1/admin/queue/${encodeURIComponent(id)}`, {
    method: 'DELETE',
  })
}

/**
 * API エラーやサーバー由来のメッセージ（である調）を画面向けの、です・ます調に整える。
 */
export function formatUiMessage(raw: string): string {
  const s = raw.trim()
  if (!s) return ''
  const exactMap: Record<string, string> = {
    '返却されずにタイムアウト失効したため確認が必要':
      '返却されずにタイムアウト失効しました。',
    '予約開始に伴い返却前に終了したため確認が必要':
      '予約の開始に伴い返却前に終了しました。',
    '貸出停止に伴い返却前に終了したため確認が必要':
      '貸出停止に伴い返却前に終了しました。',
    '正常': '正常です。',
  }
  if (exactMap[s]) return exactMap[s]

  // 既知のプレフィックスを落としつつ語尾を、です・ます調へ寄せる
  let out = s
    .replace(/^入力が不正である:\s*/, '')
    .replace(/^ポリシーにより拒否された:\s*/, '')
    .replace(/^状態が競合している:\s*/, '')
    .replace(/^対象が見つからない:\s*/, '')
    .replace(/が必要である$/, 'が必要です。')
    .replace(/が空である$/, 'が空です。')
    .replace(/が必須である$/, 'が必須です。')
    .replace(/が不正である$/, 'が不正です。')
    .replace(/は変更できない$/, 'は変更できません。')
    .replace(/は許可されていない$/, 'は許可されていません。')
    .replace(/が得られない$/, 'が得られません。')
    .replace(/と時間帯が重なっている$/, 'と時間帯が重なっています。')
    .replace(/が重複している/, 'が重複しています')
    .replace(/が発生した$/, 'が発生しました。')
    .replace(/に拒否された$/, 'に拒否されました。')
    .replace(/が一致しない$/, 'が一致しません。')
    .replace(/が見つからない$/, 'が見つかりません。')
    .replace(/である$/, 'です。')
    .replace(/ない$/, 'ません。')
    .replace(/した$/, 'しました。')
  // 画面ではデバイス本体と中継役の不調を区別しない（「中継役」を出さない）。
  if (out.includes('中継役')) {
    return 'デバイスに接続できませんでした。'
  }
  return out
}

export function formatApiError(err: unknown, fallback: string): string {
  if (err instanceof ApiError) {
    switch (err.code) {
      case 'http_error':
        if (err.status === 502 || err.status === 503 || err.status === 504) {
          return 'サーバーに接続できませんでした。時間をおいて再度お試しください。'
        }
        return fallback
      case 'invalid_response':
        return fallback
      case 'invalid_content_type':
        return '送信形式が正しくありません。画面を再読み込みしてもう一度お試しください。'
      case 'csrf_rejected':
        return '送信元の検証に失敗しました。この画面からもう一度操作してください。'
      case 'internal_error':
        return 'サーバー内部でエラーが発生しました。時間をおいて再度お試しください。'
      case 'not_found':
        return '対象が見つかりませんでした。最新の状態に更新してからお試しください。'
      case 'policy_denied':
        return formatUiMessage(err.message) || '許可された範囲外のため登録・変更できません。'
      case 'conflict':
        if (/重複|_key|duplicate/i.test(err.message)) {
          return 'このホスト名は登録済みです。'
        }
        return formatUiMessage(err.message) || '現在の状態と競合しています。最新の状態を確認してください。'
      case 'invalid_input':
        return formatUiMessage(err.message) || '入力内容を確認してください。'
      default:
        return formatUiMessage(err.message) || fallback
    }
  }
  return fallback
}
