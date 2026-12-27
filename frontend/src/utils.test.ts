import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { ApiError, formatApiError } from './api'
import {
  formatDeviceHeading,
  formatDeviceOptionLabel,
  normalizeTag,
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
})
