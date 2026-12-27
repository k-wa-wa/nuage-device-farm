export interface PolicyInfo {
  allowed_suffixes: string[]
  allowed_cidrs: string[]
  networks: string[]
  device_types: Record<string, { allowed_ports: number[] }>
}

export type HealthStatus = 'unknown' | 'healthy' | 'down'
export type HealthErrorKind =
  | ''
  | 'dns_not_found'
  | 'unreachable'
  | 'relay_unavailable'
  | 'policy_denied'
export type DeviceState =
  | 'available'
  | 'leased'
  | 'reserved'
  | 'offline'
  | 'needs_attention'
  | 'disabled'

export interface Device {
  id: string
  name: string
  hostname: string
  device_type: string
  tags: string[]
  network: string
  disabled: boolean
  needs_attention: boolean
  attention_reason: string
  health_status: HealthStatus
  health_error_kind: HealthErrorKind
  health_message: string
  last_checked_at?: string
  created_at: string
  updated_at: string
}

export interface Lease {
  id: string
  device_id: string
  app: string
  branch: string
  requested_tags: string[]
  caller_spiffe_id: string
  status: string
  ended_reason?: string
  started_at: string
  last_activity_at: string
  expires_at: string
  ended_at?: string
}

export interface Reservation {
  id: string
  device_id: string
  reserved_by: string
  note: string
  mode: 'window' | 'until_released'
  starts_at: string
  ends_at?: string
  released_at?: string
  created_at: string
}

export interface QueueEntry {
  id: string
  app: string
  branch: string
  requested_tags: string[]
  caller_spiffe_id: string
  status: string
  assigned_device_id?: string
  position?: number
  created_at: string
}

export interface DeviceView {
  device: Device
  state: DeviceState
  active_lease?: Lease
  active_reservation?: Reservation
  reservations: Reservation[]
}

export interface OverviewResponse {
  devices: DeviceView[]
  queue: QueueEntry[]
}

export interface DiscoveredDevice {
  hostname: string
  services: string[]
  network: string
}

export interface DeviceInput {
  name: string
  hostname: string
  device_type: string
  tags: string[]
  network: string
}

export interface CreateReservationInput {
  device_id: string
  reserved_by: string
  note: string
  mode: 'window' | 'until_released'
  starts_at: string
  ends_at?: string
}
