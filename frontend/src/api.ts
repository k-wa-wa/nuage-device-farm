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
  const json = text ? (JSON.parse(text) as Record<string, unknown>) : {}
  if (!res.ok) {
    throw new ApiError(
      res.status,
      typeof json.code === 'string' ? json.code : 'error',
      typeof json.error === 'string' ? json.error : `エラーが発生しました (${res.status})`,
      json,
    )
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
