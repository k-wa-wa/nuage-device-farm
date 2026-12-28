import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import type { DeviceView } from './types'
import {
  buildDeviceBands,
  buildHourTicks,
  clampSlotRangeEnd,
  classifyLeaseOverlap,
  computeDefaultWindowStart,
  computeInitialBookingRange,
  computeVisibleDateLabel,
  computeVisibleDateValue,
  defaultEndFromSlot,
  findInitialTabCell,
  findNextSelectableCell,
  findOverlappingLease,
  floorToHour,
  formatDateInputValue,
  formatWindowRangeLabel,
  isSlotOccupied,
  isSlotPast,
  isSlotSelectable,
  isStartTooFarInPast,
  isValidInputYear,
  joinLocalDateTime,
  MS_PER_HOUR,
  MS_PER_MINUTE,
  normalizeSlotRange,
  NOW_LEAD_HOURS,
  parseDateInputToWindowStart,
  parseValidLocalDateTimeMs,
  PAST_START_GRACE_MS,
  shouldFollowNowWindow,
  SLOT_MS,
  splitLocalDateTime,
  timeToX,
  xToSlotMs,
} from './timeline'

function makeDeviceView(id = 'd1', overrides: Partial<DeviceView> = {}): DeviceView {
  return {
    device: {
      id,
      name: id,
      hostname: `${id}.local`,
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

  it('横スクロール位置に応じた左端の日付ラベルを返す', () => {
    const start = new Date(2026, 11, 28, 21, 0, 0).getTime()
    const pxPerHour = 88
    assert.equal(computeVisibleDateLabel(start, 0, pxPerHour), '12/28')
    assert.equal(computeVisibleDateLabel(start, 2 * pxPerHour, pxPerHour), '12/28')
    assert.equal(computeVisibleDateLabel(start, 3 * pxPerHour, pxPerHour), '12/29')
    assert.equal(computeVisibleDateLabel(start, 27 * pxPerHour, pxPerHour), '12/30')
    assert.equal(computeVisibleDateValue(start, 0, pxPerHour), '2026-12-28')
    assert.equal(computeVisibleDateValue(start, 3 * pxPerHour, pxPerHour), '2026-12-29')
  })

  it('日付入力値の整形・解析・日時分割結合が正しく動く', () => {
    const day = new Date(2027, 0, 15, 0, 0, 0, 0).getTime()
    assert.equal(formatDateInputValue(day), '2027-01-15')
    assert.equal(parseDateInputToWindowStart('2027-01-15'), day)
    assert.equal(parseDateInputToWindowStart('2026-02-31'), null)
    assert.equal(parseDateInputToWindowStart('invalid'), null)
    assert.deepEqual(splitLocalDateTime('2026-12-28T13:45'), {
      date: '2026-12-28',
      time: '13:45',
    })
    assert.equal(joinLocalDateTime('2026-12-28', '13:45'), '2026-12-28T13:45')
  })

  it('手動スクロールしていない間だけ、390px と 1440px の表示幅で「今」が見えるように追従させる', () => {
    const start = new Date(2026, 11, 28, 8, 0, 0).getTime()

    // 390px 相当（ラベル 128px、トラック幅 262px、88px/h、初期 lead = 79px）
    const spPxPerHour = 88
    const spViewport = {
      scrollLeftPx: (3 * spPxPerHour) - Math.round(spPxPerHour * 0.9), // 11:00 が左から 79px
      viewportTrackWidthPx: 262,
      pxPerHour: spPxPerHour,
    }
    // 11:00 時点では画面内に収まっている
    assert.equal(shouldFollowNowWindow(start, 48, start + 3 * MS_PER_HOUR, false, spViewport), false)
    // 12:30 時点では右端マージンに入り追従が必要になる（画面外へ出る前）
    assert.equal(shouldFollowNowWindow(start, 48, start + 4.5 * MS_PER_HOUR, false, spViewport), true)
    // 人が手動で送った後は追従しない
    assert.equal(shouldFollowNowWindow(start, 48, start + 4.5 * MS_PER_HOUR, true, spViewport), false)
    assert.equal(shouldFollowNowWindow(start, 48, start + 38 * MS_PER_HOUR, true, spViewport), false)

    // 1440px 相当（ラベル 220px、トラック幅 1220px、64px/h、初期 lead = 192px）
    const pcPxPerHour = 64
    const pcViewport = {
      scrollLeftPx: 0, // 08:00 が左端、27:04 付近が右端
      viewportTrackWidthPx: 1220,
      pxPerHour: pcPxPerHour,
    }
    // 11:00 時点では画面内
    assert.equal(shouldFollowNowWindow(start, 48, start + 3 * MS_PER_HOUR, false, pcViewport), false)
    // 26:30（start + 18.5h）時点では右端マージンに入り追従が必要になる
    assert.equal(shouldFollowNowWindow(start, 48, start + 18.5 * MS_PER_HOUR, false, pcViewport), true)
    // 人が手動で送った後は追従しない
    assert.equal(shouldFollowNowWindow(start, 48, start + 18.5 * MS_PER_HOUR, true, pcViewport), false)

    // 左端を過ぎているときも追従する
    assert.equal(shouldFollowNowWindow(start, 48, start + 1 * MS_PER_HOUR, false, spViewport), true)
    // 48h 表示窓の端に近い場合も追従する（viewport 未指定）
    assert.equal(shouldFollowNowWindow(start, 48, start + 38 * MS_PER_HOUR, false), true)
  })

  it('使用中の貸出と予約の重なりを、即時切断と期限短縮に分類する', () => {
    const start = new Date(2026, 11, 28, 10, 0, 0).getTime()
    const now = new Date(2026, 11, 28, 11, 0, 0).getTime()
    const v = makeDeviceView('vertfx-1', {
      state: 'leased',
      active_lease: {
        id: 'l1',
        device_id: 'vertfx-1',
        app: 'vertfx',
        branch: 'feat/looper',
        requested_tags: ['vertfx-pi'],
        caller_spiffe_id: 'spiffe://nuage/host/atelier/device-farm',
        status: 'active',
        started_at: new Date(start).toISOString(),
        last_activity_at: new Date(now).toISOString(),
        expires_at: new Date(now + 3 * MS_PER_HOUR).toISOString(), // 14:00
      },
    })
    assert.equal(classifyLeaseOverlap(v, now, now + MS_PER_HOUR, now)?.kind, 'immediate')
    assert.equal(classifyLeaseOverlap(v, now - 10 * MS_PER_MINUTE, null, now)?.kind, 'immediate')
    assert.equal(classifyLeaseOverlap(v, now + MS_PER_HOUR, now + 2 * MS_PER_HOUR, now)?.kind, 'shorten')
    assert.equal(classifyLeaseOverlap(v, now + MS_PER_HOUR, null, now)?.kind, 'shorten')
    assert.equal(classifyLeaseOverlap(v, now + 3 * MS_PER_HOUR, now + 4 * MS_PER_HOUR, now), null)
  })

  it('ドラッグ選択範囲の正規化で逆方向にも対応する', () => {
    const base = new Date(2026, 11, 28, 12, 0, 0).getTime()
    assert.deepEqual(normalizeSlotRange(base + SLOT_MS * 3, base), [base, base + SLOT_MS * 4])
    assert.deepEqual(normalizeSlotRange(base, base), [base, base + SLOT_MS])
    assert.equal(defaultEndFromSlot(base), base + MS_PER_HOUR)
  })
})

describe('slot availability / overlap / keyboard helpers', () => {
  const winStart = new Date(2026, 11, 28, 8, 0, 0).getTime()
  const now = new Date(2026, 11, 28, 11, 20, 0).getTime()

  it('過去スロットと使用中・予約スロットを判定する', () => {
    const v1 = makeDeviceView('vertfx-1', {
      state: 'leased',
      active_lease: {
        id: 'l1',
        device_id: 'vertfx-1',
        app: 'vertfx',
        branch: 'feat/looper',
        requested_tags: ['vertfx-pi'],
        caller_spiffe_id: 'spiffe://nuage/host/atelier/device-farm',
        status: 'active',
        started_at: new Date(winStart + 2.5 * MS_PER_HOUR).toISOString(), // 10:30
        last_activity_at: new Date(now).toISOString(),
        expires_at: new Date(winStart + 4 * MS_PER_HOUR).toISOString(), // 12:00
      },
      reservations: [
        {
          id: 'r1',
          device_id: 'vertfx-1',
          reserved_by: 'sato',
          note: '',
          mode: 'window',
          starts_at: new Date(winStart + 5 * MS_PER_HOUR).toISOString(), // 13:00
          ends_at: new Date(winStart + 7 * MS_PER_HOUR).toISOString(), // 15:00
          created_at: new Date(winStart).toISOString(),
        },
      ],
    })
    assert.equal(isSlotPast(winStart + 2.5 * MS_PER_HOUR, now), true) // 10:30-11:00
    assert.equal(isSlotPast(winStart + 3 * MS_PER_HOUR, now), false) // 11:00-11:30
    assert.equal(isSlotOccupied(v1, winStart + 3 * MS_PER_HOUR), true) // 貸出中
    assert.equal(isSlotOccupied(v1, winStart + 4 * MS_PER_HOUR), false) // 12:00-12:30 空き
    assert.equal(isSlotSelectable(v1, winStart + 3 * MS_PER_HOUR, now), false)
    assert.equal(isSlotSelectable(v1, winStart + 4 * MS_PER_HOUR, now), true)
    assert.equal(isSlotOccupied(v1, winStart + 5.5 * MS_PER_HOUR), true) // 予約中
    assert.ok(findOverlappingLease(v1, winStart + 3 * MS_PER_HOUR, winStart + 4 * MS_PER_HOUR))
    assert.equal(findOverlappingLease(v1, winStart + 4 * MS_PER_HOUR, winStart + 5 * MS_PER_HOUR), null)
  })

  it('初期フォーカスは帯と重なるマスを避けて最初の空きマスへ止まる', () => {
    const v1 = makeDeviceView('vertfx-1', {
      active_lease: {
        id: 'l1',
        device_id: 'vertfx-1',
        app: 'vertfx',
        branch: 'feat/looper',
        requested_tags: ['vertfx-pi'],
        caller_spiffe_id: 'spiffe://nuage/host/atelier/device-farm',
        status: 'active',
        started_at: new Date(winStart + 2 * MS_PER_HOUR).toISOString(), // 10:00
        last_activity_at: new Date(now).toISOString(),
        expires_at: new Date(winStart + 4 * MS_PER_HOUR).toISOString(), // 12:00
      },
    })
    const initial = findInitialTabCell([v1], winStart, 24, now)
    assert.deepEqual(initial, { row: 0, col: 8 }) // 12:00 (winStart + 4h)
  })

  it('矢印キー移動は使用中・予約・過去スロットを飛び越える', () => {
    const v1 = makeDeviceView('vertfx-1', {
      reservations: [
        {
          id: 'r1',
          device_id: 'vertfx-1',
          reserved_by: 'sato',
          note: '',
          mode: 'window',
          starts_at: new Date(winStart + 5 * MS_PER_HOUR).toISOString(), // 13:00 (col 10)
          ends_at: new Date(winStart + 6 * MS_PER_HOUR).toISOString(), // 14:00 (col 12)
          created_at: new Date(winStart).toISOString(),
        },
      ],
    })
    const v2 = makeDeviceView('vertfx-2', {
      reservations: [
        {
          id: 'r2',
          device_id: 'vertfx-2',
          reserved_by: 'k-wa-wa',
          note: '',
          mode: 'until_released',
          starts_at: new Date(winStart + 2 * MS_PER_HOUR).toISOString(),
          created_at: new Date(winStart).toISOString(),
        },
      ],
    })
    const v3 = makeDeviceView('vertfx-3')
    const devs = [v1, v2, v3]

    // 12:30 (col 9) から右へ → 13:00〜14:00 を飛ばして 14:00 (col 12)
    assert.deepEqual(findNextSelectableCell(devs, 0, 9, 'right', winStart, 24, now), { row: 0, col: 12 })
    // 11:00 (col 6) から左へ → 過去のみなので null
    assert.equal(findNextSelectableCell(devs, 0, 6, 'left', winStart, 24, now), null)
    // 12:30 (col 9) から下へ → v2 は返すまでで全埋まりのため v3 の col 9
    assert.deepEqual(findNextSelectableCell(devs, 0, 9, 'down', winStart, 24, now), { row: 2, col: 9 })
  })

  it('予約の初期終了時刻を次の予約の開始で止め、現在スロットは開始を今に合わせる', () => {
    const v1 = makeDeviceView('vertfx-1', {
      reservations: [
        {
          id: 'r1',
          device_id: 'vertfx-1',
          reserved_by: 'sato',
          note: '',
          mode: 'window',
          starts_at: new Date(winStart + 5 * MS_PER_HOUR).toISOString(), // 13:00
          ends_at: new Date(winStart + 6 * MS_PER_HOUR).toISOString(), // 14:00
          created_at: new Date(winStart).toISOString(),
        },
      ],
    })
    // 12:30 を押した場合、13:30 ではなく 13:00 で止まる
    const [s1, e1] = computeInitialBookingRange(v1, winStart + 4.5 * MS_PER_HOUR, now)
    assert.equal(s1, winStart + 4.5 * MS_PER_HOUR)
    assert.equal(e1, winStart + 5 * MS_PER_HOUR)

    // 現在時刻 11:20 を含む 11:00 スロットを押した場合、開始は 11:20・終了は 12:20
    const [s2, e2] = computeInitialBookingRange(v1, winStart + 3 * MS_PER_HOUR, now)
    assert.equal(s2, now)
    assert.equal(e2, now + MS_PER_HOUR)
  })

  it('ドラッグ選択は帯や過去スロットを越えない', () => {
    const v1 = makeDeviceView('vertfx-1', {
      reservations: [
        {
          id: 'r1',
          device_id: 'vertfx-1',
          reserved_by: 'sato',
          note: '',
          mode: 'window',
          starts_at: new Date(winStart + 5 * MS_PER_HOUR).toISOString(), // 13:00
          ends_at: new Date(winStart + 6 * MS_PER_HOUR).toISOString(),
          created_at: new Date(winStart).toISOString(),
        },
      ],
    })
    assert.equal(
      clampSlotRangeEnd(v1, winStart + 4 * MS_PER_HOUR, winStart + 6 * MS_PER_HOUR, now),
      winStart + 4.5 * MS_PER_HOUR,
    )
    assert.equal(
      clampSlotRangeEnd(v1, winStart + 4 * MS_PER_HOUR, winStart + 1 * MS_PER_HOUR, now),
      winStart + 3 * MS_PER_HOUR,
    )
  })
})

describe('buildDeviceBands', () => {
  const start = new Date(2026, 11, 28, 8, 0, 0).getTime()
  const now = new Date(2026, 11, 28, 11, 0, 0).getTime()
  const pxPerHour = 60

  it('使用中貸出は進行中部分（今以前）と延長可能な右端を持つ', () => {
    const view = makeDeviceView('d1', {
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
    const view = makeDeviceView('d1', {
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
    const view = makeDeviceView('d1', {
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

describe('isValidInputYear / parseValidLocalDateTimeMs / isStartTooFarInPast', () => {
  it('1900〜9999 の年だけを有効として扱う', () => {
    assert.equal(isValidInputYear('1900-01-01'), true)
    assert.equal(isValidInputYear('2027-01-05T12:00'), true)
    assert.equal(isValidInputYear('9999-12-31T23:59'), true)
    assert.equal(isValidInputYear('1899-12-31T23:59'), false)
    assert.equal(isValidInputYear('0027-01-05T12:00'), false)
    assert.equal(isValidInputYear('2-01-05T12:00'), false)
    assert.equal(isValidInputYear('202-01-05T12:00'), false)
    assert.equal(isValidInputYear('10000-01-01T00:00'), false)
    assert.equal(isValidInputYear(''), false)
    assert.equal(isValidInputYear('T12:00'), false)
  })

  it('年が範囲外または不正な日時には null を返す', () => {
    const valid = parseValidLocalDateTimeMs('2027-01-05T12:30')
    assert.equal(valid, new Date(2027, 0, 5, 12, 30).getTime())
    assert.equal(parseValidLocalDateTimeMs('0027-01-05T12:30'), null)
    assert.equal(parseValidLocalDateTimeMs('2-01-05T12:30'), null)
    assert.equal(parseValidLocalDateTimeMs('2027-13-05T12:30'), null)
    assert.equal(parseValidLocalDateTimeMs(''), null)
  })

  it('「返すまで」の過去判定は猶予内を許容し、猶予超の過去を拒否する', () => {
    const now = new Date(2026, 11, 28, 12, 0, 0).getTime()
    assert.equal(isStartTooFarInPast(now, now), false)
    assert.equal(isStartTooFarInPast(now - PAST_START_GRACE_MS, now), false)
    assert.equal(isStartTooFarInPast(now - PAST_START_GRACE_MS - 1, now), true)
    assert.equal(isStartTooFarInPast(now - 60 * MS_PER_MINUTE, now), true)
    assert.equal(isStartTooFarInPast(now + MS_PER_MINUTE, now), false)
  })
})
