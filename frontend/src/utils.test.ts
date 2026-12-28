import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { ApiError, formatApiError } from './api'
import {
  formatDeviceHeading,
  formatDeviceOptionLabel,
  formatTimelineDeviceName,
  healthErrorLabel,
  normalizeTag,
  resolveHostInputState,
  resolveReservationModalTarget,
  resolveTagInputError,
  splitHostname,
  stripPastedSuffix,
  validateHostLabel,
  validateHostLabelInput,
  validateTag,
} from './utils'

describe('stripPastedSuffix', () => {
  it('末尾の .local を大文字小文字問わず取り除く', () => {
    assert.equal(stripPastedSuffix('vertfx-1.local'), 'vertfx-1')
    assert.equal(stripPastedSuffix('VERTFX-1.LOCAL.'), 'vertfx-1')
    assert.equal(stripPastedSuffix('vertfx-1.local  '), 'vertfx-1')
  })

  it('サフィックスだけや IP アドレスは変更しない', () => {
    assert.equal(stripPastedSuffix('.local'), '.local')
    assert.equal(stripPastedSuffix('192.168.1.125'), '192.168.1.125')
    assert.equal(stripPastedSuffix('vertfx-1'), 'vertfx-1')
  })

  it('許可サフィックスが複数なら一致するものを除く', () => {
    assert.equal(stripPastedSuffix('pi-1.home', ['.local', '.home']), 'pi-1')
  })
})

describe('splitHostname', () => {
  it('ホスト名をラベルと接尾辞へ分ける', () => {
    assert.deepEqual(splitHostname('vertfx-1.local'), { label: 'vertfx-1', suffix: '.local' })
    assert.deepEqual(splitHostname('pi-1.HOME.', ['.local', '.home']), {
      label: 'pi-1',
      suffix: '.home',
    })
  })
})

describe('validateHostLabel', () => {
  it('正常なラベルは null を返す', () => {
    assert.equal(validateHostLabel('vertfx-1'), null)
    assert.equal(validateHostLabel('pi2'), null)
  })

  it('空・IP・不正文字を拒む', () => {
    assert.equal(validateHostLabel(''), 'ホスト名を入力してください。')
    assert.equal(validateHostLabel('192.168.1.125'), 'IP アドレスは指定できません。')
    assert.equal(validateHostLabel('fe80::1'), 'IP アドレスは指定できません。')
    assert.equal(validateHostLabel('bad name'), '使えない文字が含まれています。')
    assert.equal(validateHostLabel('-bad'), '英小文字・数字・ハイフンで入力してください。')
    assert.equal(validateHostLabel('bad-'), '英小文字・数字・ハイフンで入力してください。')
    assert.equal(validateHostLabel('bad_name'), '英小文字・数字・ハイフンで入力してください。')
  })
})

describe('validateHostLabelInput', () => {
  it('空欄と入力途中の末尾ハイフンはエラーにしない', () => {
    assert.equal(validateHostLabelInput(''), null)
    assert.equal(validateHostLabelInput('   '), null)
    assert.equal(validateHostLabelInput('vertfx-'), null)
    assert.equal(validateHostLabelInput('vertfx-1'), null)
  })

  it('使えない文字・IP・先頭ハイフンは入力時点で拒む', () => {
    assert.equal(validateHostLabelInput('192.168.1.125'), 'IP アドレスは指定できません。')
    assert.equal(validateHostLabelInput('fe80::1'), 'IP アドレスは指定できません。')
    assert.equal(validateHostLabelInput('bad name'), '使えない文字が含まれています。')
    assert.equal(validateHostLabelInput('bad_name'), '英小文字・数字・ハイフンで入力してください。')
    assert.equal(validateHostLabelInput('-bad'), '英小文字・数字・ハイフンで入力してください。')
    assert.equal(validateHostLabelInput('あいう'), '英小文字・数字・ハイフンで入力してください。')
  })
})

describe('formatDeviceHeading / formatDeviceOptionLabel', () => {
  it('名前とホスト名が同じなら 1 つにまとめる', () => {
    assert.deepEqual(formatDeviceHeading('fake-pi-1', 'fake-pi-1.local'), {
      title: 'fake-pi-1.local',
      subtitle: null,
    })
    assert.equal(formatDeviceOptionLabel('fake-pi-1', 'fake-pi-1.local'), 'fake-pi-1.local')
  })

  it('別名が付いているときだけ両方返す', () => {
    assert.deepEqual(formatDeviceHeading('offline-pi', 'missing-pi.local'), {
      title: 'offline-pi',
      subtitle: 'missing-pi.local',
    })
    assert.equal(
      formatDeviceOptionLabel('offline-pi', 'missing-pi.local'),
      'offline-pi (missing-pi.local)',
    )
  })
})

describe('formatTimelineDeviceName', () => {
  it('時間の表では許可接尾辞（.local）を省く', () => {
    assert.deepEqual(formatTimelineDeviceName('vertfx-bench-1', 'vertfx-bench-1.local'), {
      text: 'vertfx-bench-1',
      isHostname: true,
    })
    assert.deepEqual(formatTimelineDeviceName('', 'vertfx-bench-2.local'), {
      text: 'vertfx-bench-2',
      isHostname: true,
    })
    assert.deepEqual(formatTimelineDeviceName('vertfx-bench-1.local', 'vertfx-bench-1.local'), {
      text: 'vertfx-bench-1',
      isHostname: true,
    })
  })

  it('別名が付いているときは別名をそのまま返す', () => {
    assert.deepEqual(formatTimelineDeviceName('offline-pi', 'missing-pi.local'), {
      text: 'offline-pi',
      isHostname: false,
    })
  })
})

describe('normalizeTag / validateTag', () => {
  it('前後空白を除き小文字化する', () => {
    assert.equal(normalizeTag(' Vertfx-Pi '), 'vertfx-pi')
  })

  it('空白やカンマを含むタグを拒む', () => {
    assert.equal(validateTag('vertfx-pi'), null)
    assert.equal(validateTag('a b'), 'タグに空白やカンマは含められません。')
    assert.equal(validateTag('a,b'), 'タグに空白やカンマは含められません。')
  })
})

describe('resolveHostInputState', () => {
  it('日本語入力の変換中は値とエラーを変更しない', () => {
    assert.deepEqual(resolveHostInputState('あいう', true, null), {
      value: 'あいう',
      error: null,
    })
    assert.deepEqual(resolveHostInputState('vertfx-1.local', true, '既存のエラー'), {
      value: 'vertfx-1.local',
      error: '既存のエラー',
    })
  })

  it('確定時はサフィックス除去と即時検証を行う', () => {
    assert.deepEqual(resolveHostInputState('vertfx-1.local', false, '既存のエラー'), {
      value: 'vertfx-1',
      error: null,
    })
    assert.deepEqual(resolveHostInputState('bad_name', false, null), {
      value: 'bad_name',
      error: '英小文字・数字・ハイフンで入力してください。',
    })
    assert.deepEqual(resolveHostInputState('', false, '既存のエラー'), {
      value: '',
      error: null,
    })
  })
})

describe('resolveTagInputError', () => {
  it('日本語入力の変換中は判定しない', () => {
    assert.equal(resolveTagInputError('あ い', true, null), null)
    assert.equal(resolveTagInputError('ok', true, '既存のエラー'), '既存のエラー')
  })

  it('確定時は空白・カンマを即座に拒み、直したり空欄にしたら消す', () => {
    assert.equal(resolveTagInputError('a b', false, null), 'タグに空白やカンマは含められません。')
    assert.equal(resolveTagInputError('a,b', false, null), 'タグに空白やカンマは含められません。')
    assert.equal(resolveTagInputError('vertfx-pi', false, 'タグに空白やカンマは含められません。'), null)
    assert.equal(resolveTagInputError('', false, 'タグに空白やカンマは含められません。'), null)
  })
})

describe('resolveReservationModalTarget', () => {
  const dev1 = { device: { id: 'd1', name: 'vertfx-1', hostname: 'vertfx-1.local' } }
  const dev2 = { device: { id: 'd2', name: 'vertfx-2', hostname: 'vertfx-2.local' } }

  it('カードから開いたときは複数台でも選択欄を出さず見出しに台名を出す', () => {
    assert.deepEqual(
      resolveReservationModalTarget([dev1, dev2], { lockDevice: true, defaultDeviceId: 'd2' }),
      { title: 'vertfx-2.local を予約', showDeviceSelect: false },
    )
  })

  it('予約表から開いたときは複数台なら選択欄を出す', () => {
    assert.deepEqual(
      resolveReservationModalTarget([dev1, dev2], { lockDevice: false, defaultDeviceId: 'd1' }),
      { title: 'デバイスを予約', showDeviceSelect: true },
    )
  })

  it('台が 1 台だけのときは選択欄を出さず見出しに台名を出す', () => {
    assert.deepEqual(
      resolveReservationModalTarget([dev1], { lockDevice: false, defaultDeviceId: 'd1' }),
      { title: 'vertfx-1.local を予約', showDeviceSelect: false },
    )
  })
})

describe('formatApiError', () => {
  it('PostgreSQL の重複制約エラーから制約名を隠して欄向けの文にする', () => {
    const err = new ApiError(409, 'conflict', '状態が競合している: 重複している (devices_name_key)')
    assert.equal(formatApiError(err, '保存に失敗しました。'), 'このホスト名は登録済みです。')
  })

  it('貸出中による競合メッセージは重複扱いにしない', () => {
    const err = new ApiError(
      409,
      'conflict',
      '状態が競合している: 貸出中のためホスト名・デバイスタイプ・所属ネットワークは変更できない',
    )
    assert.equal(
      formatApiError(err, '保存に失敗しました。'),
      '貸出中のためホスト名・デバイスタイプ・所属ネットワークは変更できません。',
    )
  })

  it('502 や非 JSON・通信切断で英語の内部エラーを出さない', () => {
    assert.equal(
      formatApiError(new ApiError(502, 'http_error', ''), '情報の取得に失敗しました。'),
      'サーバーに接続できませんでした。時間をおいて再度お試しください。',
    )
    assert.equal(
      formatApiError(new TypeError('Failed to fetch'), '情報の取得に失敗しました。'),
      '情報の取得に失敗しました。',
    )
    assert.equal(
      formatApiError(new SyntaxError("Unexpected token '<'"), '情報の取得に失敗しました。'),
      '情報の取得に失敗しました。',
    )
  })

  it('サーバーから「中継役」を含む文が来ても画面には出さない', () => {
    const err = new ApiError(500, 'relay_error', '中継役の機器探索が失敗した')
    const msg = formatApiError(err, '取得に失敗しました。')
    assert.equal(msg.includes('中継役'), false)
    assert.equal(msg, 'デバイスに接続できませんでした。')
  })
})

describe('healthErrorLabel', () => {
  it('接続エラー種別をすべて「デバイスに接続できません」にする', () => {
    assert.equal(healthErrorLabel('relay_unavailable'), 'デバイスに接続できません')
    assert.equal(healthErrorLabel('unreachable'), 'デバイスに接続できません')
    assert.equal(healthErrorLabel('dns_not_found'), 'デバイスに接続できません')
    assert.equal(healthErrorLabel('policy_denied'), 'デバイスに接続できません')
    assert.equal(healthErrorLabel('unknown'), '状態未確認')
  })
})
