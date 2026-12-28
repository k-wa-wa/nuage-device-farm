/**
 * ホスト名・デバイス表示名に関する共通処理。
 */

const DEFAULT_SUFFIXES = ['.local']

export function normalizeSuffixes(suffixes?: string[]): string[] {
  if (!suffixes || suffixes.length === 0) return DEFAULT_SUFFIXES
  return suffixes.map((s) => s.trim().toLowerCase()).filter(Boolean)
}

/**
 * 許可サフィックス（例: `.local`）付きのホスト名を、入力欄の値（接尾辞抜き）と接尾辞に分ける。
 */
export function splitHostname(
  hostname: string,
  suffixes?: string[],
): { label: string; suffix: string } {
  const list = normalizeSuffixes(suffixes)
  const trimmed = hostname.trim().toLowerCase().replace(/\.$/, '')
  for (const s of list) {
    if (trimmed.endsWith(s) && trimmed.length > s.length) {
      return {
        label: trimmed.slice(0, trimmed.length - s.length),
        suffix: s,
      }
    }
  }
  return { label: trimmed, suffix: list[0] ?? '.local' }
}

/**
 * 貼り付けや入力の文字列から、末尾の許可サフィックス（`.local` 等）だけを取り除く。
 * IP アドレスや不正な値はそのまま残し、バリデーションでエラーを出す。
 */
export function stripPastedSuffix(raw: string, suffixes?: string[]): string {
  const list = normalizeSuffixes(suffixes)
  const lower = raw.trimStart().toLowerCase()
  const withoutTrailingDot = lower.trimEnd().replace(/\.$/, '')
  for (const s of list) {
    if (withoutTrailingDot.endsWith(s) && withoutTrailingDot.length > s.length) {
      return withoutTrailingDot.slice(0, withoutTrailingDot.length - s.length)
    }
  }
  return raw
}

/**
 * 名前がホスト名から自動生成されたものと同じなら、同じ値を 2 か所に出さないようにまとめる。
 */
export function formatDeviceHeading(
  name: string,
  hostname: string,
  suffixes?: string[],
): { title: string; subtitle: string | null } {
  const cleanName = name.trim()
  const cleanHost = hostname.trim()
  const { label } = splitHostname(cleanHost, suffixes)
  if (!cleanName || cleanName.toLowerCase() === label.toLowerCase() || cleanName.toLowerCase() === cleanHost.toLowerCase()) {
    return { title: cleanHost, subtitle: null }
  }
  return { title: cleanName, subtitle: cleanHost }
}

/**
 * 時間の表の左列に出す短い台名。どの台にも付く許可接尾辞（`.local` 等）は省く。
 */
export function formatTimelineDeviceName(
  name: string,
  hostname: string,
  suffixes?: string[],
): { text: string; isHostname: boolean } {
  const cleanName = name.trim()
  const cleanHost = hostname.trim()
  const { label } = splitHostname(cleanHost, suffixes)
  if (
    !cleanName ||
    cleanName.toLowerCase() === label.toLowerCase() ||
    cleanName.toLowerCase() === cleanHost.toLowerCase()
  ) {
    return { text: label || cleanHost, isHostname: true }
  }
  return { text: cleanName, isHostname: false }
}

/**
 * Select の option などに使う 1 行のデバイス表示名。
 */
export function formatDeviceOptionLabel(
  name: string,
  hostname: string,
  suffixes?: string[],
): string {
  const { title, subtitle } = formatDeviceHeading(name, hostname, suffixes)
  return subtitle ? `${title} (${subtitle})` : title
}

function looksLikeIPv4(value: string): boolean {
  const parts = value.split('.')
  if (parts.length !== 4) return false
  return parts.every((p) => /^\d{1,3}$/.test(p) && Number(p) <= 255)
}

function looksLikeIPv6(value: string): boolean {
  return value.includes(':') && /^[0-9a-f:.]+$/i.test(value)
}

/**
 * 固定接尾辞（`.local`）を除いたホスト名部分の入力検証。
 * 問題がなければ null、問題があればその欄に出すエラー文を返す。
 */
export function validateHostLabel(raw: string): string | null {
  const value = raw.trim().toLowerCase()
  if (!value) {
    return 'ホスト名を入力してください。'
  }
  if (looksLikeIPv4(value) || looksLikeIPv6(value)) {
    return 'IP アドレスは指定できません。'
  }
  if (/\s|[/:@?#]/.test(value)) {
    return '使えない文字が含まれています。'
  }
  if (value.startsWith('.') || value.endsWith('.') || value.includes('..')) {
    return '英小文字・数字・ハイフンで入力してください。'
  }
  const labels = value.split('.')
  for (const label of labels) {
    if (!label || label.startsWith('-') || label.endsWith('-')) {
      return '英小文字・数字・ハイフンで入力してください。'
    }
    if (!/^[a-z0-9-]+$/.test(label)) {
      return '英小文字・数字・ハイフンで入力してください。'
    }
  }
  return null
}

/**
 * ホスト名入力中の即時検証。
 * 空欄はエラーにせず、末尾のハイフン（例: `vertfx-1` の入力途中）は送信時に検査する。
 */
export function validateHostLabelInput(raw: string): string | null {
  const value = raw.trim().toLowerCase()
  if (!value) {
    return null
  }
  if (looksLikeIPv4(value) || looksLikeIPv6(value)) {
    return 'IP アドレスは指定できません。'
  }
  if (/\s|[/:@?#]/.test(value)) {
    return '使えない文字が含まれています。'
  }
  if (value.startsWith('.') || value.includes('..')) {
    return '英小文字・数字・ハイフンで入力してください。'
  }
  const labels = value.split('.')
  for (const label of labels) {
    if (!label) continue
    if (label.startsWith('-')) {
      return '英小文字・数字・ハイフンで入力してください。'
    }
    if (!/^[a-z0-9-]+$/.test(label)) {
      return '英小文字・数字・ハイフンで入力してください。'
    }
  }
  return null
}

/**
 * タグ 1 件の正規化と簡易検証。
 */
export function normalizeTag(raw: string): string {
  return raw.trim().toLowerCase()
}

export function validateTag(raw: string): string | null {
  const tag = normalizeTag(raw)
  if (!tag) return null
  if (/\s/.test(tag) || tag.includes(',')) {
    return 'タグに空白やカンマは含められません。'
  }
  return null
}

/**
 * ホスト名入力欄の値と即時エラーを更新する。
 * 日本語入力の変換中は値もエラー判定も変更しない。
 */
export function resolveHostInputState(
  raw: string,
  isComposing: boolean,
  currentError: string | null,
  suffixes?: string[],
): { value: string; error: string | null } {
  if (isComposing) {
    return { value: raw, error: currentError }
  }
  const value = stripPastedSuffix(raw, suffixes)
  return { value, error: validateHostLabelInput(value) }
}

/**
 * タグ入力欄の即時エラーを更新する。
 * 日本語入力の変換中は判定せず、空欄はエラーにしない。
 */
export function resolveTagInputError(
  raw: string,
  isComposing: boolean,
  currentError: string | null,
): string | null {
  if (isComposing) {
    return currentError
  }
  return raw.trim() === '' ? null : validateTag(raw)
}

/**
 * 死活監視エラー種別を画面向けの文言に変換する。
 * デバイス本体と中継役の不調は画面では区別せず、どちらも「デバイスに接続できません」とする。
 */
export function healthErrorLabel(kind: string): string {
  switch (kind) {
    case 'dns_not_found':
      return '名前が引けません'
    case 'relay_unavailable':
    case 'unreachable':
      return 'デバイスに接続できません'
    case 'policy_denied':
      return '許可範囲外です'
    default:
      return '状態未確認'
  }
}

/**
 * 予約モーダルの見出しと対象デバイス選択欄の表示有無を決める。
 * カードから開いたとき（lockDevice=true）や台が 1 台以下のときは選択欄を出さない。
 */
export function resolveReservationModalTarget(
  devices: ReadonlyArray<{ device: { id: string; name: string; hostname: string } }>,
  opts: {
    lockDevice: boolean
    defaultDeviceId?: string
    selectedDeviceId?: string
    suffixes?: string[]
  },
): { title: string; showDeviceSelect: boolean } {
  const targetId = opts.defaultDeviceId || opts.selectedDeviceId
  const lockedDevice = opts.lockDevice
    ? (devices.find((v) => v.device.id === targetId) ?? null)
    : devices.length === 1
      ? devices[0]
      : null
  const showDeviceSelect = !opts.lockDevice && devices.length > 1
  const label = lockedDevice
    ? formatDeviceOptionLabel(lockedDevice.device.name, lockedDevice.device.hostname, opts.suffixes)
    : null
  return {
    title: label ? `${label} を予約` : 'デバイスを予約',
    showDeviceSelect,
  }
}
