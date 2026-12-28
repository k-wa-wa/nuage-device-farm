import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import type { DeviceView } from './types'
import {
  buildDeviceBands,
  buildHourTicks,
  computeDefaultWindowStart,
  defaultEndFromSlot,
  floorToHour,
  formatWindowRangeLabel,
  MS_PER_HOUR,
  MS_PER_MINUTE,
  normalizeSlotRange,
  NOW_LEAD_HOURS,
  SLOT_MS,
  timeToX,
  xToSlotMs,
} from './timeline'

function makeDeviceView(overrides: Partial<DeviceView> = {}): DeviceView {
  return {
    device: {
      id: 'd1',
      name: 'vertfx-1',
      hostname: 'vertfx-1.local',
      device_type: 'raspberry-pi-5',
      tags: ['vertfx-pi'],
      network: 'lan',
      disabled: false,
      needs_attention: false,
      attention_reason: '',
      health_status: 'healthy',
      health_error_kind: '',
      health_message: '',
      created_at: '2026-12-28T00:00:00Z',
      updated_at: '2026-12-28T00:00:00Z',
    },
    state: 'available',
    reservations: [],
    ...overrides,
  }
}

describe('timeline coordinate helpers', () => {
  it('初期表示窓は現在時刻の正時から NOW_LEAD_HOURS 前で始まる', () => {
    const now = new Date(2026, 11, 28, 11, 42, 30).getTime()
    const start = computeDefaultWindowStart(now)
    assert.equal(start, floorToHour(now) - NOW_LEAD_HOURS * MS_PER_HOUR)
    assert.equal(new Date(start).getHours(), 8)
    assert.equal(new Date(start).getMinutes(), 0)
  })

  it('時刻と横位置の変換が 30 分スロット単位で一致する', () => {
    const start = new Date(2026, 11, 28, 8, 0, 0).getTime()
    const pxPerHour = 64
    assert.equal(timeToX(start, start, pxPerHour), 0)
    assert.equal(timeToX(start + 90 * MS_PER_MINUTE, start, pxPerHour), 96)
    assert.equal(xToSlotMs(0, start, 24, pxPerHour), start)
    assert.equal(xToSlotMs(35, start, 24, pxPerHour), start + SLOT_MS)
    assert.equal(xToSlotMs(-20, start, 24, pxPerHour), start)
    assert.equal(xToSlotMs(99999, start, 24, pxPerHour), start + 24 * MS_PER_HOUR - SLOT_MS)
  })

  it('ドラッグ選択範囲の正規化で逆方向にも対応する', () => {
    const base = new Date(2026, 11, 28, 12, 0, 0).getTime()
    assert.deepEqual(normalizeSlotRange(base + SLOT_MS * 3, base), [base, base + SLOT_MS * 4])
    assert.deepEqual(normalizeSlotRange(base, base), [base, base + SLOT_MS])
    assert.equal(defaultEndFromSlot(base), base + MS_PER_HOUR)
  })
})

describe('buildDeviceBands', () => {
  const start = new Date(2026, 11, 28, 8, 0, 0).getTime()
  const now = new Date(2026, 11, 28, 11, 0, 0).getTime()
  const pxPerHour = 60

  it('使用中貸出は進行中部分（今以前）と延長可能な右端を持つ', () => {
    const view = makeDeviceView({
      state: 'leased',
      active_lease: {
        id: 'lease-1',
        device_id: 'd1',
        app: 'vertfx',
        branch: 'feat/looper',
        requested_tags: ['vertfx-pi'],
        caller_spiffe_id: 'spiffe://nuage/host/atelier/device-farm',
        status: 'active',
        started_at: new Date(start + 2 * MS_PER_HOUR).toISOString(),
        last_activity_at: new Date(now).toISOString(),
        expires_at: new Date(now + MS_PER_HOUR).toISOString(),
      },
    })
    const bands = buildDeviceBands(view, start, 24, pxPerHour, now)
    assert.equal(bands.length, 1)
    assert.equal(bands[0].kind, 'lease')
    assert.equal(bands[0].leftPx, 120)
    assert.equal(bands[0].widthPx, 120)
    assert.equal(bands[0].elapsedWidthPx, 60)
    assert.equal(bands[0].openEnded, true)
    assert.equal(bands[0].label, 'vertfx')
    assert.equal(bands[0].subLabel, 'feat/looper')
  })

  it('返すまでの予約は表示窓の右端まで伸び openEnded=true になる', () => {
    const view = makeDeviceView({
      state: 'reserved',
      reservations: [
        {
          id: 'res-1',
          device_id: 'd1',
          reserved_by: 'k-wa-wa',
          note: '普段使い',
          mode: 'until_released',
          starts_at: new Date(start + 4 * MS_PER_HOUR).toISOString(),
          created_at: new Date(start).toISOString(),
        },
      ],
    })
    const bands = buildDeviceBands(view, start, 24, pxPerHour, now)
    assert.equal(bands.length, 1)
    assert.equal(bands[0].kind, 'reservation')
    assert.equal(bands[0].openEnded, true)
    assert.equal(bands[0].clippedRight, true)
    assert.equal(bands[0].leftPx, 240)
    assert.equal(bands[0].widthPx, 20 * 60)
    assert.equal(bands[0].subLabel, '返すまで')
  })

  it('表示窓の外の予約と解除済み予約は出さない', () => {
    const view = makeDeviceView({
      reservations: [
        {
          id: 'res-released',
          device_id: 'd1',
          reserved_by: 'a',
          note: '',
          mode: 'window',
          starts_at: new Date(start + 2 * MS_PER_HOUR).toISOString(),
          ends_at: new Date(start + 4 * MS_PER_HOUR).toISOString(),
          released_at: new Date(start + 3 * MS_PER_HOUR).toISOString(),
          created_at: new Date(start).toISOString(),
        },
        {
          id: 'res-future',
          device_id: 'd1',
          reserved_by: 'b',
          note: '',
          mode: 'window',
          starts_at: new Date(start + 30 * MS_PER_HOUR).toISOString(),
          ends_at: new Date(start + 32 * MS_PER_HOUR).toISOString(),
          created_at: new Date(start).toISOString(),
        },
      ],
    })
    const bands = buildDeviceBands(view, start, 24, pxPerHour, now)
    assert.equal(bands.length, 0)
  })
})

describe('buildHourTicks / formatWindowRangeLabel', () => {
  it('00:00 の境界だけに日付ラベルを付ける', () => {
    const start = new Date(2026, 11, 28, 22, 0, 0).getTime()
    const ticks = buildHourTicks(start, 4, 60)
    assert.equal(ticks[0].dayLabel, null)
    assert.equal(ticks[0].hourLabel, '22:00')
    assert.equal(ticks[1].dayLabel, null)
    assert.equal(ticks[2].dayLabel, '12/29')
    assert.equal(ticks[2].isMidnight, true)
    assert.equal(formatWindowRangeLabel(start, 4), '12月28日 – 12月29日')
  })
})
