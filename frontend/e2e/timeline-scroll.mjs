import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import { mkdtempSync, rmSync } from 'node:fs'
import net from 'node:net'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const __dirname = dirname(fileURLToPath(import.meta.url))
const REPO_ROOT = resolve(__dirname, '../..')
const STATIC_DIR = resolve(REPO_ROOT, 'frontend/dist')
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

function findChromeBinary() {
  if (process.env.CHROME_BIN) return process.env.CHROME_BIN
  for (const name of ['chromium', 'chromium-browser', 'google-chrome']) {
    try {
      const out = execFileSync('which', [name], { encoding: 'utf8' }).trim()
      if (out) return out
    } catch {}
  }
  throw new Error('Chromium/Chrome が見つからない。CHROME_BIN を指定すること。')
}

async function getFreePort() {
  return new Promise((resolvePort, reject) => {
    const srv = net.createServer()
    srv.unref()
    srv.on('error', reject)
    srv.listen(0, '127.0.0.1', () => {
      const addr = srv.address()
      const port = typeof addr === 'object' && addr ? addr.port : 0
      srv.close(() => resolvePort(port))
    })
  })
}

async function waitForJSON(url, timeoutMs = 20000) {
  const start = Date.now()
  while (Date.now() - start < timeoutMs) {
    try {
      const res = await fetch(url)
      if (res.ok) return res.json()
    } catch {}
    await sleep(150)
  }
  throw new Error(`timeout waiting for ${url}`)
}

async function waitForOverview(baseUrl, pred, timeoutMs = 20000) {
  const start = Date.now()
  while (Date.now() - start < timeoutMs) {
    try {
      const res = await fetch(`${baseUrl}/api/v1/overview`)
      if (res.ok) {
        const data = await res.json()
        if (pred(data)) return data
      }
    } catch {}
    await sleep(200)
  }
  throw new Error('timeout waiting for overview condition')
}

function toLocalDateAndTime(ms) {
  const d = new Date(ms)
  const p = (n) => String(n).padStart(2, '0')
  return {
    date: `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`,
    time: `${p(d.getHours())}:${p(d.getMinutes())}`,
  }
}

class CDP {
  constructor(wsUrl) {
    this.ws = new WebSocket(wsUrl)
    this.nextId = 1
    this.pending = new Map()
    this.consoleErrors = []
    this.ready = new Promise((resolveReady, reject) => {
      this.ws.addEventListener('open', resolveReady)
      this.ws.addEventListener('error', reject)
    })
    this.ws.addEventListener('message', (ev) => {
      const msg = JSON.parse(String(ev.data))
      if (msg.method === 'Runtime.exceptionThrown') {
        this.consoleErrors.push(msg.params.exceptionDetails?.text || 'exception')
      }
      if (msg.method === 'Runtime.consoleAPICalled' && msg.params.type === 'error') {
        this.consoleErrors.push(
          (msg.params.args || []).map((a) => a.value ?? a.description ?? '').join(' '),
        )
      }
      if (msg.id && this.pending.has(msg.id)) {
        const { resolve: res, reject } = this.pending.get(msg.id)
        this.pending.delete(msg.id)
        if (msg.error) reject(new Error(JSON.stringify(msg.error)))
        else res(msg.result)
      }
    })
  }
  async send(method, params = {}) {
    await this.ready
    const id = this.nextId++
    return new Promise((res, reject) => {
      this.pending.set(id, { resolve: res, reject })
      this.ws.send(JSON.stringify({ id, method, params }))
    })
  }
  close() {
    this.ws.close()
  }
}

async function evalJS(cdp, expression) {
  const r = await cdp.send('Runtime.evaluate', {
    expression,
    awaitPromise: true,
    returnByValue: true,
  })
  if (r.exceptionDetails) {
    throw new Error(`JS error: ${JSON.stringify(r.exceptionDetails)}`)
  }
  return r.result?.value
}

async function waitForSelector(cdp, selector, timeoutMs = 8000) {
  const ok = await evalJS(
    cdp,
    `(async () => {
      const end = Date.now() + ${timeoutMs}
      while (Date.now() < end) {
        if (document.querySelector(${JSON.stringify(selector)})) return true
        await new Promise(r => setTimeout(r, 80))
      }
      return false
    })()`,
  )
  assert.equal(ok, true, `selector not found: ${selector}`)
}

async function waitForDialogClosed(cdp, timeoutMs = 8000) {
  const ok = await evalJS(
    cdp,
    `(async () => {
      const end = Date.now() + ${timeoutMs}
      while (Date.now() < end) {
        if (!document.querySelector('[role="dialog"]')) return true
        await new Promise(r => setTimeout(r, 80))
      }
      return false
    })()`,
  )
  assert.equal(ok, true, 'dialog did not close in time')
}

async function closeModalWithEscape(cdp) {
  await cdp.send('Input.dispatchKeyEvent', {
    type: 'keyDown',
    key: 'Escape',
    code: 'Escape',
    windowsVirtualKeyCode: 27,
  })
  await cdp.send('Input.dispatchKeyEvent', {
    type: 'keyUp',
    key: 'Escape',
    code: 'Escape',
    windowsVirtualKeyCode: 27,
  })
  await waitForDialogClosed(cdp)
  await sleep(150)
}

async function main() {
  const chromeBin = findChromeBinary()
  const appPort = await getFreePort()
  const cdpPort = await getFreePort()
  const baseUrl = `http://127.0.0.1:${appPort}`
  const tmpDir = mkdtempSync(join(tmpdir(), 'dfarm-ui-e2e-'))
  const jwtDir = join(tmpDir, 'jwt')
  const profileDir = join(tmpDir, 'chrome')

  const devstackBin = process.env.DEVSTACK_BIN
  const devstack = devstackBin
    ? spawn(devstackBin, ['-listen', `127.0.0.1:${appPort}`, '-static', STATIC_DIR, '-jwt-dir', jwtDir], {
        cwd: REPO_ROOT,
        stdio: ['ignore', 'ignore', 'pipe'],
        detached: true,
      })
    : spawn('go', ['run', './cmd/devstack', '-listen', `127.0.0.1:${appPort}`, '-static', STATIC_DIR, '-jwt-dir', jwtDir], {
        cwd: REPO_ROOT,
        stdio: ['ignore', 'ignore', 'pipe'],
        detached: true,
      })
  devstack.stderr.on('data', (d) => process.stderr.write(d))

  const chrome = spawn(
    chromeBin,
    [
      '--headless=new',
      `--remote-debugging-port=${cdpPort}`,
      `--user-data-dir=${profileDir}`,
      '--no-sandbox',
      '--disable-gpu',
      '--disable-dev-shm-usage',
      'about:blank',
    ],
    { stdio: ['ignore', 'ignore', 'ignore'], detached: true },
  )

  let cdp
  try {
    await waitForOverview(baseUrl, (d) => (d.devices || []).length >= 4)
    const targets = await waitForJSON(`http://127.0.0.1:${cdpPort}/json/list`)
    const pageTarget = targets.find((t) => t.type === 'page')
    assert.ok(pageTarget, 'CDP page target not found')
    cdp = new CDP(pageTarget.webSocketDebuggerUrl)
    await cdp.send('Page.enable')
    await cdp.send('Runtime.enable')
    await cdp.send('DOM.enable')

    // 1. 390x844: 台名・帯・空きマスのモーダル開閉とフォーカスで scrollLeft が動かないこと
    await cdp.send('Emulation.setDeviceMetricsOverride', {
      width: 390,
      height: 844,
      deviceScaleFactor: 2,
      mobile: true,
      hasTouch: true,
    })
    await cdp.send('Emulation.setTouchEmulationEnabled', { enabled: true })
    await cdp.send('Page.navigate', { url: baseUrl })
    await waitForSelector(cdp, '.df-tl-scroll')
    await sleep(500)

    const mobileCases = [
      ['device-initial', null, `document.querySelector('.df-tl-device-cell').click()`],
      ['device-scrolled-252', 252, `document.querySelector('.df-tl-device-cell').click()`],
      ['band-lease-scrolled', 252, `document.querySelector('.df-tl-band-lease').click()`],
      ['band-res-scrolled', 252, `document.querySelector('.df-tl-band-reservation').click()`],
      [
        'slot-enter-scrolled',
        252,
        `(() => {
          const slot = document.querySelectorAll('.df-tl-row')[0].querySelector('.df-tl-slot:not([disabled])')
          slot.focus({ preventScroll: true })
          slot.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
        })()`,
      ],
    ]

    for (const [label, targetScroll, openExpr] of mobileCases) {
      if (targetScroll !== null) {
        await evalJS(cdp, `document.querySelector('.df-tl-scroll').scrollLeft = ${targetScroll}`)
        await sleep(120)
      }
      const before = await evalJS(cdp, `document.querySelector('.df-tl-scroll').scrollLeft`)
      await evalJS(cdp, openExpr)
      await waitForSelector(cdp, '[role="dialog"]')
      await closeModalWithEscape(cdp)
      const after = await evalJS(cdp, `document.querySelector('.df-tl-scroll').scrollLeft`)
      assert.equal(after, before, `[${label}] scrollLeft moved: ${before} -> ${after}`)
    }

    const beforeFocus = await evalJS(cdp, `document.querySelector('.df-tl-scroll').scrollLeft`)
    await evalJS(cdp, `document.querySelector('.df-tl-device-cell').focus()`)
    await sleep(150)
    const afterFocus = await evalJS(cdp, `document.querySelector('.df-tl-scroll').scrollLeft`)
    assert.equal(afterFocus, beforeFocus, `[device-focus] scrollLeft moved: ${beforeFocus} -> ${afterFocus}`)

    // 2. 1440x900: スクロール後のマウス空きマス押下→Esc 閉鎖でフォーカスが別の時刻へ飛ばないこと
    await cdp.send('Emulation.setTouchEmulationEnabled', { enabled: false })
    await cdp.send('Emulation.setDeviceMetricsOverride', {
      width: 1440,
      height: 900,
      deviceScaleFactor: 1,
      mobile: false,
      hasTouch: false,
    })
    await cdp.send('Page.navigate', { url: baseUrl })
    await waitForSelector(cdp, '.df-tl-scroll')
    await sleep(500)

    const slotPoint = await evalJS(
      cdp,
      `(async () => {
        const scroller = document.querySelector('.df-tl-scroll')
        scroller.scrollLeft = 1500
        await new Promise(r => setTimeout(r, 150))
        const sr = scroller.getBoundingClientRect()
        const cr = document.querySelector('.df-tl-corner').getBoundingClientRect()
        const row = document.querySelectorAll('.df-tl-row')[3]
        const candidates = [...row.querySelectorAll('.df-tl-slot:not([disabled])')]
        const slot = candidates.find(s => {
          const r = s.getBoundingClientRect()
          return r.left > cr.right + 120 && r.right < sr.right - 120
        })
        if (!slot) throw new Error('visible slot not found at scrollLeft=1500')
        const r = slot.getBoundingClientRect()
        return {
          x: r.left + r.width / 2,
          y: r.top + r.height / 2,
          beforeScroll: scroller.scrollLeft,
          visLeft: cr.right,
          visRight: sr.right,
        }
      })()`,
    )

    await cdp.send('Input.dispatchMouseEvent', {
      type: 'mousePressed',
      x: slotPoint.x,
      y: slotPoint.y,
      button: 'left',
      clickCount: 1,
    })
    await cdp.send('Input.dispatchMouseEvent', {
      type: 'mouseReleased',
      x: slotPoint.x,
      y: slotPoint.y,
      button: 'left',
      clickCount: 1,
    })
    await waitForSelector(cdp, '[role="dialog"]')
    await closeModalWithEscape(cdp)

    const afterMouseCancel = await evalJS(
      cdp,
      `(() => {
        const scroller = document.querySelector('.df-tl-scroll')
        const active = document.activeElement
        const ar = active?.getBoundingClientRect()
        return {
          scrollLeft: scroller.scrollLeft,
          isBody: active === document.body,
          isSlot: active?.classList.contains('df-tl-slot'),
          activeLeft: ar ? ar.left : null,
          activeRight: ar ? ar.right : null,
        }
      })()`,
    )
    assert.equal(afterMouseCancel.isBody, false, 'focus fell back to BODY after mouse slot cancel')
    assert.equal(afterMouseCancel.isSlot, true, 'focus should return to the clicked slot')
    assert.equal(
      afterMouseCancel.scrollLeft,
      slotPoint.beforeScroll,
      `scrollLeft moved after mouse slot cancel: ${slotPoint.beforeScroll} -> ${afterMouseCancel.scrollLeft}`,
    )
    assert.ok(
      afterMouseCancel.activeLeft >= slotPoint.visLeft && afterMouseCancel.activeRight <= slotPoint.visRight,
      `focus jumped offscreen: left=${afterMouseCancel.activeLeft}, vis=[${slotPoint.visLeft}, ${slotPoint.visRight}]`,
    )

    // 3. 1440x900: キーボード予約→帯フォーカス→取消→帯消失後のフォーカス保持
    const kbBookResult = await evalJS(
      cdp,
      `(async () => {
        const scroller = document.querySelector('.df-tl-scroll')
        scroller.scrollLeft = 0
        await new Promise(r => setTimeout(r, 120))
        // 初期位置へ戻す（「今」ボタン）
        document.querySelector('.df-now-btn').click()
        await new Promise(r => setTimeout(r, 200))
        const row = document.querySelectorAll('.df-tl-row')[2]
        const slot = row.querySelector('.df-tl-slot:not([disabled])')
        slot.focus({ preventScroll: true })
        const beforeScroll = scroller.scrollLeft
        slot.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
        await new Promise(r => setTimeout(r, 250))
        const nameInput = document.querySelector('[role="dialog"] input[type="text"], [role="dialog"] input:not([type])')
        const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set
        setter.call(nameInput, 'e2e-kb')
        nameInput.dispatchEvent(new Event('input', { bubbles: true }))
        nameInput.dispatchEvent(new Event('change', { bubbles: true }))
        const submitBtn = [...document.querySelectorAll('[role="dialog"] .nui-modal-footer button')].find(b => b.textContent.includes('予約する'))
        submitBtn.click()
        const end = Date.now() + 8000
        while (Date.now() < end && document.querySelector('[role="dialog"]')) {
          await new Promise(r => setTimeout(r, 80))
        }
        await new Promise(r => setTimeout(r, 250))
        const active = document.activeElement
        return {
          beforeScroll,
          afterScroll: scroller.scrollLeft,
          isBody: active === document.body,
          isBand: active?.getAttribute('data-band'),
          resId: active?.getAttribute('data-reservation-id'),
        }
      })()`,
    )
    assert.equal(kbBookResult.isBody, false, 'focus fell back to BODY after keyboard booking')
    assert.equal(kbBookResult.isBand, 'true', 'focus should move to the newly created band')
    assert.ok(kbBookResult.resId, 'created band should have data-reservation-id')
    assert.equal(
      kbBookResult.afterScroll,
      kbBookResult.beforeScroll,
      `scrollLeft moved after keyboard booking: ${kbBookResult.beforeScroll} -> ${kbBookResult.afterScroll}`,
    )

    const releaseResult = await evalJS(
      cdp,
      `(async () => {
        const active = document.activeElement
        active.click()
        await new Promise(r => setTimeout(r, 250))
        const openConfirmBtn = [...document.querySelectorAll('[role="dialog"] .nui-modal-footer button')].find(b => b.textContent.includes('取り消す'))
        openConfirmBtn.click()
        await new Promise(r => setTimeout(r, 250))
        const confirmBtn = [...document.querySelectorAll('[role="dialog"] .nui-modal-footer button')].find(b => b.textContent.trim() === '取り消す')
        confirmBtn.click()
        const end = Date.now() + 8000
        while (Date.now() < end && (document.querySelector('[role="dialog"]') || document.querySelector('button[data-reservation-id="' + ${JSON.stringify(kbBookResult.resId)} + '"]'))) {
          await new Promise(r => setTimeout(r, 80))
        }
        await new Promise(r => setTimeout(r, 300))
        const nextActive = document.activeElement
        return {
          isBody: nextActive === document.body,
          tag: nextActive?.tagName,
          isSlotOrDevice: Boolean(
            nextActive?.classList.contains('df-tl-slot') ||
            nextActive?.classList.contains('df-tl-device-cell')
          ),
        }
      })()`,
    )
    assert.equal(releaseResult.isBody, false, 'focus fell back to BODY after releasing reservation')
    assert.equal(releaseResult.isSlotOrDevice, true, `unexpected focus target after release: ${releaseResult.tag}`)

    // 4. 390x844: 開始時刻を 20 時間後に変えて予約したとき、帯が見える位置までスクロールすること
    await cdp.send('Emulation.setDeviceMetricsOverride', {
      width: 390,
      height: 844,
      deviceScaleFactor: 2,
      mobile: true,
      hasTouch: true,
    })
    await cdp.send('Emulation.setTouchEmulationEnabled', { enabled: true })
    await cdp.send('Page.navigate', { url: baseUrl })
    await waitForSelector(cdp, '.df-tl-scroll')
    await sleep(500)

    const futureStartParts = toLocalDateAndTime(Date.now() + 20 * 3600 * 1000)
    const futureEndParts = toLocalDateAndTime(Date.now() + 21 * 3600 * 1000)
    const futureResult = await evalJS(
      cdp,
      `(async () => {
        const scroller = document.querySelector('.df-tl-scroll')
        const row = document.querySelectorAll('.df-tl-row')[3]
        const slot = row.querySelector('.df-tl-slot:not([disabled])')
        slot.focus({ preventScroll: true })
        slot.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
        await new Promise(r => setTimeout(r, 250))
        const setVal = (el, v) => {
          const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set
          setter.call(el, v)
          el.dispatchEvent(new Event('input', { bubbles: true }))
          el.dispatchEvent(new Event('change', { bubbles: true }))
        }
        const nameInput = document.querySelector('[role="dialog"] input[type="text"], [role="dialog"] input:not([type])')
        setVal(nameInput, 'e2e-future')
        setVal(document.querySelector('#res-start-date'), ${JSON.stringify(futureStartParts.date)})
        setVal(document.querySelector('#res-start-time'), ${JSON.stringify(futureStartParts.time)})
        setVal(document.querySelector('#res-end-date'), ${JSON.stringify(futureEndParts.date)})
        setVal(document.querySelector('#res-end-time'), ${JSON.stringify(futureEndParts.time)})
        const hasDatePickers =
          document.querySelector('#res-start-date')?.type === 'date' &&
          document.querySelector('#res-end-date')?.type === 'date'
        const submitBtn = [...document.querySelectorAll('[role="dialog"] .nui-modal-footer button')].find(b => b.textContent.includes('予約する'))
        submitBtn.click()
        const end = Date.now() + 8000
        while (Date.now() < end && document.querySelector('[role="dialog"]')) {
          await new Promise(r => setTimeout(r, 80))
        }
        await new Promise(r => setTimeout(r, 250))
        const active = document.activeElement
        const ar = active?.getBoundingClientRect()
        const cr = document.querySelector('.df-tl-corner').getBoundingClientRect()
        const sr = scroller.getBoundingClientRect()
        return {
          hasDatePickers,
          isBand: active?.getAttribute('data-band'),
          scrollLeft: scroller.scrollLeft,
          activeLeft: ar ? ar.left : null,
          activeRight: ar ? ar.right : null,
          visLeft: cr.right,
          visRight: sr.right,
        }
      })()`,
    )
    assert.equal(futureResult.hasDatePickers, true, 'reservation modal should use type=date pickers')
    assert.equal(futureResult.isBand, 'true', 'focus should move to the future band')
    assert.ok(
      futureResult.activeLeft >= futureResult.visLeft - 1 && futureResult.activeLeft < futureResult.visRight,
      `future band should be scrolled into view: left=${futureResult.activeLeft}, vis=[${futureResult.visLeft}, ${futureResult.visRight}]`,
    )

    // 5. inbox-3: 文言（「デバイス」）、帯 1 色と凡例削除、カレンダー日付ジャンプ、中継役の非表示
    const ov = await waitForJSON(`${baseUrl}/api/v1/overview`)
    const farDay = new Date(Date.now() + 10 * 24 * 3600 * 1000)
    farDay.setHours(10, 0, 0, 0)
    const farEnd = new Date(farDay.getTime() + 2 * 3600 * 1000)
    const farResResp = await fetch(`${baseUrl}/api/v1/reservations`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        device_id: ov.devices[3].device.id,
        reserved_by: 'e2e-far-day',
        note: '',
        mode: 'window',
        starts_at: farDay.toISOString(),
        ends_at: farEnd.toISOString(),
      }),
    })
    assert.equal(farResResp.ok, true, 'failed to create far-day reservation')
    const farDateValue = toLocalDateAndTime(farDay.getTime()).date
    const farDayLabel = `${farDay.getMonth() + 1}月${farDay.getDate()}日`
    // 作成した予約をすぐ反映するため再読み込みする
    await cdp.send('Page.navigate', { url: baseUrl })
    await waitForSelector(cdp, '.df-tl-scroll')
    await sleep(400)

    const uiChecks = await evalJS(
      cdp,
      `(async () => {
        const bodyText = document.body.innerText
        const legend = document.querySelector('.df-legend')
        const leaseBand = document.querySelector('.df-tl-band-lease')
        const resBand = document.querySelector('.df-tl-band-reservation')
        const openResBand = document.querySelector('.df-tl-band-reservation[data-open-ended="true"]')
        const leaseBg = leaseBand ? getComputedStyle(leaseBand, '::before').backgroundColor : null
        const resBg = resBand ? getComputedStyle(resBand, '::before').backgroundColor : null
        const leaseBorder = leaseBand ? getComputedStyle(leaseBand).borderLeftColor : null
        const resBorder = resBand ? getComputedStyle(resBand).borderLeftColor : null
        const leaseRightStyle = leaseBand ? getComputedStyle(leaseBand).borderRightStyle : null
        const openResRightStyle = openResBand ? getComputedStyle(openResBand).borderRightStyle : null
        const leaseAria = leaseBand?.getAttribute('aria-label') || ''
        const resAria = resBand?.getAttribute('aria-label') || ''

        // 左上コーナーに日付ピッカーが無いこと
        const cornerText = document.querySelector('.df-tl-corner')?.textContent?.trim() || ''

        // 上部の日付カレンダーで 10 日後へ移動
        const dateInput = document.querySelector('.df-date-btn-input')
        const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set
        setter.call(dateInput, ${JSON.stringify(farDateValue)})
        dateInput.dispatchEvent(new Event('input', { bubbles: true }))
        dateInput.dispatchEvent(new Event('change', { bubbles: true }))
        await new Promise(r => setTimeout(r, 300))
        const afterJumpText = document.body.innerText
        const afterJumpDateLabel = document.querySelector('.df-date-btn-label')?.textContent?.trim()

        // 「今」ボタンで戻れること
        document.querySelector('.df-now-btn').click()
        await new Promise(r => setTimeout(r, 300))
        const nowLineVisible = Boolean(document.querySelector('.df-tl-now-line'))

        return {
          hasAddDevice: bodyText.includes('デバイスを追加'),
          hasOldAddUnit: bodyText.includes('台を追加'),
          hasOldSelectUnit: bodyText.includes('予約する台'),
          hasRelayText: bodyText.includes('中継役'),
          hasLegend: Boolean(legend),
          cornerText,
          leaseBg,
          resBg,
          leaseBorder,
          resBorder,
          leaseRightStyle,
          openResRightStyle,
          leaseAria,
          resAria,
          afterJumpHasFarRes: afterJumpText.includes('e2e-far-day'),
          afterJumpDateLabel,
          nowLineVisible,
        }
      })()`,
    )
    assert.equal(uiChecks.hasAddDevice, true, 'should show デバイスを追加')
    assert.equal(uiChecks.hasOldAddUnit, false, 'should not show 台を追加')
    assert.equal(uiChecks.hasOldSelectUnit, false, 'should not show 予約する台')
    assert.equal(uiChecks.hasRelayText, false, 'should not show 中継役 anywhere in UI')
    assert.equal(uiChecks.hasLegend, false, 'legend should be removed')
    assert.equal(uiChecks.cornerText, '', 'top-left corner should not contain date text')
    assert.equal(uiChecks.leaseBg, uiChecks.resBg, 'lease and reservation bands should share one background color')
    assert.equal(uiChecks.leaseBorder, uiChecks.resBorder, 'lease and reservation bands should share one border color')
    assert.equal(uiChecks.leaseRightStyle, 'dashed', 'lease band should keep dashed right border')
    assert.equal(uiChecks.openResRightStyle, 'dashed', 'until_released reservation band should keep dashed right border')
    assert.ok(uiChecks.leaseAria.includes('使用中'), 'lease aria-label should include 使用中')
    assert.ok(uiChecks.resAria.includes('予約'), 'reservation aria-label should include 予約')
    assert.equal(uiChecks.afterJumpHasFarRes, true, 'far-day reservation should appear after picking date')
    assert.equal(uiChecks.afterJumpDateLabel, farDayLabel, `date label should jump to ${farDayLabel}`)
    assert.equal(uiChecks.nowLineVisible, true, 'clicking 今 should return to current window')

    // カレンダー入力欄の min 属性、クリック・Enter で showPicker が呼ばれること、390px で横はみ出ししないこと
    const todayValue = toLocalDateAndTime(Date.now()).date
    const pickerCheck = await evalJS(
      cdp,
      `(async () => {
        const input = document.querySelector('.df-date-btn-input')
        const dateBtn = document.querySelector('.df-date-btn')
        const nowBtn = document.querySelector('.df-now-btn')
        const topbar = document.querySelector('.df-topbar')
        const minAttr = input.getAttribute('min')
        const maxAttr = input.getAttribute('max')
        let calls = 0
        const orig = input.showPicker
        input.showPicker = () => { calls++ }
        input.click()
        input.focus({ preventScroll: true })
        input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
        input.showPicker = orig
        return {
          minAttr,
          maxAttr,
          calls,
          dateBtnHeight: dateBtn.getBoundingClientRect().height,
          nowBtnHeight: nowBtn.getBoundingClientRect().height,
          topbarOverflow: topbar.scrollWidth > topbar.clientWidth,
        }
      })()`,
    )
    assert.equal(pickerCheck.minAttr, todayValue, `date input min should be today (${todayValue})`)
    assert.equal(pickerCheck.maxAttr, '9999-12-31', 'date input max should be 9999-12-31')
    assert.equal(pickerCheck.calls, 2, `showPicker should be called on click and Enter, got ${pickerCheck.calls}`)
    assert.equal(pickerCheck.dateBtnHeight, pickerCheck.nowBtnHeight, 'date button height should match 今 button height')
    assert.equal(pickerCheck.topbarOverflow, false, 'topbar should not overflow horizontally on 390px')

    // 実際のキー入力 (CDP Input.dispatchKeyEvent) による上部の日付入力の検証
    // - 途中の保持、Escape の取り消し、Enter での確定 (20270105 連続入力)、blur での確定、過去日の拒否
    const typeDigits = async (text) => {
      for (const ch of text) {
        await cdp.send('Input.dispatchKeyEvent', {
          type: 'keyDown',
          key: ch,
          text: ch,
          unmodifiedText: ch,
          code: `Digit${ch}`,
          windowsVirtualKeyCode: ch.charCodeAt(0),
        })
        await cdp.send('Input.dispatchKeyEvent', {
          type: 'keyUp',
          key: ch,
          code: `Digit${ch}`,
          windowsVirtualKeyCode: ch.charCodeAt(0),
        })
        await sleep(30)
      }
    }
    const pressKey = async (key, code, vk) => {
      await cdp.send('Input.dispatchKeyEvent', {
        type: 'keyDown',
        key,
        code,
        windowsVirtualKeyCode: vk,
      })
      await cdp.send('Input.dispatchKeyEvent', {
        type: 'keyUp',
        key,
        code,
        windowsVirtualKeyCode: vk,
      })
      await sleep(50)
    }
    const isJA = await evalJS(cdp, `navigator.language.startsWith('ja')`)
    const formatDateKeys = (yyyy, mm, dd) => (isJA ? `${yyyy}${mm}${dd}` : `${mm}${dd}${yyyy}`)
    const focusDateSegment = async (selector, segment) => {
      await evalJS(cdp, `document.querySelector(${JSON.stringify(selector)}).focus({ preventScroll: true })`)
      await pressKey('ArrowLeft', 'ArrowLeft', 37)
      await pressKey('ArrowLeft', 'ArrowLeft', 37)
      await pressKey('ArrowLeft', 'ArrowLeft', 37)
      if (segment === 'year' && !isJA) {
        await pressKey('ArrowRight', 'ArrowRight', 39)
        await pressKey('ArrowRight', 'ArrowRight', 39)
      }
      await sleep(50)
    }
    const getDateInputState = () =>
      evalJS(cdp, `(() => ({
        value: document.querySelector('.df-date-btn-input')?.value,
        label: document.querySelector('.df-date-btn-label')?.textContent?.trim(),
      }))()`)

    const initialDateState = await getDateInputState()
    // 1. 途中保持 + Escape 取り消し
    await focusDateSegment('.df-date-btn-input', 'year')
    await typeDigits('2')
    const duringTyping = await getDateInputState()
    assert.equal(
      duringTyping.label,
      initialDateState.label,
      `date label should not jump during partial year typing (got ${duringTyping.label})`,
    )
    await pressKey('Escape', 'Escape', 27)
    await sleep(100)
    const afterEscape = await getDateInputState()
    assert.equal(afterEscape.value, initialDateState.value, 'Escape should cancel partial date edit')

    // 2. 実行日から 8 日後を連続入力 + Enter 確定（ja では YYYYMMDD の年 4 桁で月へ進むこと）
    const enterTarget = toLocalDateAndTime(Date.now() + 8 * 24 * 3600 * 1000).date
    const [enterY, enterM, enterD] = enterTarget.split('-')
    await focusDateSegment('.df-date-btn-input', 'start')
    await typeDigits(formatDateKeys(enterY, enterM, enterD))
    await pressKey('Enter', 'Enter', 13)
    await sleep(250)
    const afterEnterFuture = await getDateInputState()
    assert.equal(
      afterEnterFuture.value,
      enterTarget,
      `typing ${enterTarget} + Enter should move to ${enterTarget}, got ${afterEnterFuture.value}`,
    )

    // 3. blur 確定 (実行日から 11 日後)
    const blurTarget = toLocalDateAndTime(Date.now() + 11 * 24 * 3600 * 1000).date
    const [blurY, blurM, blurD] = blurTarget.split('-')
    await focusDateSegment('.df-date-btn-input', 'start')
    await typeDigits(formatDateKeys(blurY, blurM, blurD))
    await evalJS(cdp, `document.querySelector('.df-date-btn-input').blur()`)
    await sleep(250)
    const afterBlur = await getDateInputState()
    assert.equal(
      afterBlur.value,
      blurTarget,
      `typing ${blurTarget} + blur should move to ${blurTarget}, got ${afterBlur.value}`,
    )

    // 4. 過去日の拒否 (2020-01-01)
    await focusDateSegment('.df-date-btn-input', 'start')
    await typeDigits(formatDateKeys('2020', '01', '01'))
    await pressKey('Enter', 'Enter', 13)
    await sleep(250)
    const afterPast = await getDateInputState()
    assert.equal(
      afterPast.value,
      blurTarget,
      `past date should be rejected and stay at ${blurTarget}, got ${afterPast.value}`,
    )

    // 「今」で戻る
    await evalJS(cdp, `document.querySelector('.df-now-btn').click()`)
    await sleep(250)

    // 1440x900 で上部の範囲表示（.df-range-label）が無いこと
    await cdp.send('Emulation.setTouchEmulationEnabled', { enabled: false })
    await cdp.send('Emulation.setDeviceMetricsOverride', {
      width: 1440,
      height: 900,
      deviceScaleFactor: 1,
      mobile: false,
      hasTouch: false,
    })
    await sleep(200)
    const hasRangeLabel = await evalJS(cdp, `Boolean(document.querySelector('.df-range-label'))`)
    assert.equal(hasRangeLabel, false, 'PC header should not show duplicate .df-range-label')

    // 390x844: 開始日を 5 日後に変えると終了日も追従し、そのまま予約すると表示窓がその日へ移ること
    await cdp.send('Emulation.setDeviceMetricsOverride', {
      width: 390,
      height: 844,
      deviceScaleFactor: 2,
      mobile: true,
      hasTouch: true,
    })
    await cdp.send('Emulation.setTouchEmulationEnabled', { enabled: true })
    await sleep(200)
    const fiveDaysLaterParts = toLocalDateAndTime(Date.now() + 5 * 24 * 3600 * 1000)
    const shiftEndAndJumpCheck = await evalJS(
      cdp,
      `(async () => {
        const row = document.querySelectorAll('.df-tl-row')[3]
        const slot = row.querySelector('.df-tl-slot:not([disabled])')
        slot.focus({ preventScroll: true })
        slot.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
        await new Promise(r => setTimeout(r, 250))
        const startDateEl = document.querySelector('#res-start-date')
        const startTimeEl = document.querySelector('#res-start-time')
        const endDateEl = document.querySelector('#res-end-date')
        const endTimeEl = document.querySelector('#res-end-time')
        const startMax = startDateEl.getAttribute('max')
        const endMax = endDateEl.getAttribute('max')
        const beforeStartMs = new Date(startDateEl.value + 'T' + startTimeEl.value).getTime()
        const beforeEndMs = new Date(endDateEl.value + 'T' + endTimeEl.value).getTime()
        const beforeDiffMs = beforeEndMs - beforeStartMs
        const setVal = (el, v) => {
          const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set
          setter.call(el, v)
          el.dispatchEvent(new Event('input', { bubbles: true }))
          el.dispatchEvent(new Event('change', { bubbles: true }))
        }
        const nameInput = document.querySelector('[role="dialog"] input[type="text"], [role="dialog"] input:not([type])')
        setVal(nameInput, 'e2e-5days')
        setVal(startDateEl, ${JSON.stringify(fiveDaysLaterParts.date)})
        await new Promise(r => setTimeout(r, 100))
        const afterStartMs = new Date(startDateEl.value + 'T' + startTimeEl.value).getTime()
        const afterEndMs = new Date(endDateEl.value + 'T' + endTimeEl.value).getTime()
        const afterDiffMs = afterEndMs - afterStartMs
        const endDateAfterShift = endDateEl.value
        return {
          startMax,
          endMax,
          beforeDiffMs,
          afterDiffMs,
          startDateAfterShift: startDateEl.value,
          endDateAfterShift,
        }
      })()`,
    )
    assert.equal(shiftEndAndJumpCheck.startMax, '9999-12-31', '#res-start-date should have max=9999-12-31')
    assert.equal(shiftEndAndJumpCheck.endMax, '9999-12-31', '#res-end-date should have max=9999-12-31')
    assert.equal(
      shiftEndAndJumpCheck.startDateAfterShift,
      fiveDaysLaterParts.date,
      `start date should be ${fiveDaysLaterParts.date}, got ${shiftEndAndJumpCheck.startDateAfterShift}`,
    )
    assert.equal(
      shiftEndAndJumpCheck.afterDiffMs,
      shiftEndAndJumpCheck.beforeDiffMs,
      `duration between start and end should be preserved after date shift: expected ${shiftEndAndJumpCheck.beforeDiffMs}ms, got ${shiftEndAndJumpCheck.afterDiffMs}ms (endDate=${shiftEndAndJumpCheck.endDateAfterShift})`,
    )

    // 予約画面の開始日を実際のキー入力で直前の年+1の先頭桁 -> 残りの桁と打ち、終了日が消えず期間が保たれること
    const resBeforeTyping = await evalJS(
      cdp,
      `(() => {
        const sD = document.querySelector('#res-start-date')
        const sT = document.querySelector('#res-start-time')
        const eD = document.querySelector('#res-end-date')
        const eT = document.querySelector('#res-end-time')
        return {
          startDate: sD.value,
          endDate: eD.value,
          diffMs: new Date(eD.value + 'T' + eT.value).getTime() - new Date(sD.value + 'T' + sT.value).getTime(),
        }
      })()`,
    )
    const beforeYear = Number(resBeforeTyping.startDate.slice(0, 4))
    const targetYear = String(beforeYear + 1)
    const targetYearFirst = targetYear[0]
    const targetYearRest = targetYear.slice(1)
    await focusDateSegment('#res-start-date', 'year')
    await typeDigits(targetYearFirst)
    const resDuringTyping = await evalJS(
      cdp,
      `document.querySelector('#res-end-date')?.value`,
    )
    assert.equal(
      resDuringTyping,
      resBeforeTyping.endDate,
      `#res-end-date must not be cleared while typing partial year '${targetYearFirst}', got '${resDuringTyping}'`,
    )
    await typeDigits(targetYearRest)
    await sleep(100)
    const resAfterTyping = await evalJS(
      cdp,
      `(() => {
        const sD = document.querySelector('#res-start-date')
        const sT = document.querySelector('#res-start-time')
        const eD = document.querySelector('#res-end-date')
        const eT = document.querySelector('#res-end-time')
        return {
          startDate: sD.value,
          endDate: eD.value,
          diffMs: new Date(eD.value + 'T' + eT.value).getTime() - new Date(sD.value + 'T' + sT.value).getTime(),
        }
      })()`,
    )
    assert.notEqual(
      resAfterTyping.startDate.slice(0, 4),
      resBeforeTyping.startDate.slice(0, 4),
      `start date year should change from ${resBeforeTyping.startDate.slice(0, 4)}`,
    )
    assert.ok(
      resAfterTyping.startDate.startsWith(`${targetYear}-`),
      `start date year should be ${targetYear}, got ${resAfterTyping.startDate}`,
    )
    assert.ok(resAfterTyping.endDate.length > 0, '#res-end-date must not be empty after typing target year')
    assert.equal(
      resAfterTyping.diffMs,
      resBeforeTyping.diffMs,
      `duration must be preserved after keyboard year edit: expected ${resBeforeTyping.diffMs}ms, got ${resAfterTyping.diffMs}ms`,
    )

    // 2 桁の年 (西暦 27 年) で送信しようとすると、開始欄のエラーになり送信されないこと
    const twoDigitYearCheck = await evalJS(
      cdp,
      `(async () => {
        const setVal = (el, v) => {
          const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set
          setter.call(el, v)
          el.dispatchEvent(new Event('input', { bubbles: true }))
          el.dispatchEvent(new Event('change', { bubbles: true }))
        }
        setVal(document.querySelector('#res-start-date'), '0027-01-05')
        await new Promise(r => setTimeout(r, 80))
        const submitBtn = [...document.querySelectorAll('[role="dialog"] .nui-modal-footer button')].find(b => b.textContent.includes('予約する'))
        submitBtn.click()
        await new Promise(r => setTimeout(r, 150))
        const dialog = document.querySelector('[role="dialog"]')
        const errText = [...(dialog?.querySelectorAll('.nui-field-error') || [])].map(e => e.textContent?.trim()).join(' ')
        return {
          dialogStillOpen: Boolean(dialog),
          errText,
        }
      })()`,
    )
    assert.equal(
      twoDigitYearCheck.dialogStillOpen,
      true,
      'submitting a 2-digit year (0027) must be rejected and keep modal open',
    )
    assert.ok(
      twoDigitYearCheck.errText.includes('開始時刻が正しくありません。'),
      `expected start time error for 2-digit year, got: ${twoDigitYearCheck.errText}`,
    )

    // 再び 5 日後に戻して予約を送信し、表示窓がその日へ移ることを確認する
    const jumpAfterSubmit = await evalJS(
      cdp,
      `(async () => {
        const setVal = (el, v) => {
          const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set
          setter.call(el, v)
          el.dispatchEvent(new Event('input', { bubbles: true }))
          el.dispatchEvent(new Event('change', { bubbles: true }))
        }
        setVal(document.querySelector('#res-start-date'), ${JSON.stringify(fiveDaysLaterParts.date)})
        await new Promise(r => setTimeout(r, 100))
        const submitBtn = [...document.querySelectorAll('[role="dialog"] .nui-modal-footer button')].find(b => b.textContent.includes('予約する'))
        submitBtn.click()
        const end = Date.now() + 8000
        while (Date.now() < end && document.querySelector('[role="dialog"]')) {
          await new Promise(r => setTimeout(r, 80))
        }
        await new Promise(r => setTimeout(r, 300))
        return {
          hasBandInBoard: document.body.innerText.includes('e2e-5days'),
        }
      })()`,
    )
    assert.equal(
      jumpAfterSubmit.hasBandInBoard,
      true,
      'booking 5 days ahead should shift the board window so the new band is visible',
    )

    // 要件 1: 「返すまで」で開始日を過去にすると入力時点でエラーが出て送信できず、既定の開始（今から）はエラーにならないこと
    const pastUntilReleasedCheck = await evalJS(
      cdp,
      `(async () => {
        const row = document.querySelectorAll('.df-tl-row')[3]
        const slot = row.querySelector('.df-tl-slot:not([disabled])')
        slot.focus({ preventScroll: true })
        slot.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
        await new Promise(r => setTimeout(r, 200))
        const setVal = (el, v) => {
          const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set
          setter.call(el, v)
          el.dispatchEvent(new Event('input', { bubbles: true }))
          el.dispatchEvent(new Event('change', { bubbles: true }))
        }
        const nameInput = document.querySelector('[role="dialog"] input[type="text"], [role="dialog"] input:not([type])')
        setVal(nameInput, 'e2e-past-until')
        const untilBtn = [...document.querySelectorAll('[role="dialog"] button')].find(b => b.textContent?.trim() === '返すまで')
        untilBtn.click()
        await new Promise(r => setTimeout(r, 100))
        const errInitial = [...(document.querySelectorAll('[role="dialog"] .nui-field-error'))].map(e => e.textContent?.trim()).join(' ')
        const prevYearDate = '${new Date().getFullYear() - 1}-01-05'
        setVal(document.querySelector('#res-start-date'), prevYearDate)
        await new Promise(r => setTimeout(r, 100))
        const errBeforeSubmit = [...(document.querySelectorAll('[role="dialog"] .nui-field-error'))].map(e => e.textContent?.trim()).join(' ')
        let postReservationCount = 0
        const origFetch = window.fetch.bind(window)
        window.fetch = async (input, init) => {
          const url = typeof input === 'string' ? input : input?.url || ''
          const method = (init?.method || 'GET').toUpperCase()
          if (method === 'POST' && url.includes('/api/v1/reservations')) {
            postReservationCount += 1
          }
          return origFetch(input, init)
        }
        let result
        try {
          const submitBtn = [...document.querySelectorAll('[role="dialog"] .nui-modal-footer button')].find(b => b.textContent.includes('予約する'))
          submitBtn.click()
          await new Promise(r => setTimeout(r, 500))
          const dialogStillOpen = Boolean(document.querySelector('[role="dialog"]'))
          const overviewRes = await origFetch('/api/v1/overview')
          const overview = await overviewRes.json()
          const createdCount = (overview.devices || [])
            .flatMap(d => d.reservations || [])
            .filter(r => r.reserved_by === 'e2e-past-until').length
          const windowBtn = [...document.querySelectorAll('[role="dialog"] button')].find(b => b.textContent?.trim() === '時間帯')
          windowBtn?.click()
          await new Promise(r => setTimeout(r, 100))
          const errAfterSwitchToWindow = [...(document.querySelectorAll('[role="dialog"] .nui-field-error'))].map(e => e.textContent?.trim()).join(' ')
          result = { errInitial, errBeforeSubmit, dialogStillOpen, postReservationCount, createdCount, errAfterSwitchToWindow }
        } finally {
          window.fetch = origFetch
        }
        return result
      })()`,
    )
    assert.equal(
      pastUntilReleasedCheck.errInitial,
      '',
      `default start time in until_released mode should have no error, got: ${pastUntilReleasedCheck.errInitial}`,
    )
    assert.ok(
      pastUntilReleasedCheck.errBeforeSubmit.includes('開始時刻に過去の日時は設定できません。'),
      `expected past start error immediately on input, got: ${pastUntilReleasedCheck.errBeforeSubmit}`,
    )
    assert.equal(
      pastUntilReleasedCheck.dialogStillOpen,
      true,
      'submitting past start date in until_released mode must keep dialog open',
    )
    assert.equal(
      pastUntilReleasedCheck.postReservationCount,
      0,
      'submitting past start date in until_released mode must not call POST /api/v1/reservations',
    )
    assert.equal(
      pastUntilReleasedCheck.createdCount,
      0,
      'submitting past start date in until_released mode must not create a reservation',
    )
    assert.equal(
      pastUntilReleasedCheck.errAfterSwitchToWindow,
      '',
      `past start error should clear after switching to window mode, got: ${pastUntilReleasedCheck.errAfterSwitchToWindow}`,
    )
    await closeModalWithEscape(cdp)

    // 要件 2: 使用中デバイスで開始日の年を打っている間（1900 未満の途中値）、切断警告と赤いボタンが出ないこと
    for (const vp of [
      { label: 'PC', width: 1280, height: 800, mobile: false, hasTouch: false },
      { label: '390px', width: 390, height: 844, mobile: true, hasTouch: true },
    ]) {
      await cdp.send('Emulation.setDeviceMetricsOverride', {
        width: vp.width,
        height: vp.height,
        deviceScaleFactor: vp.mobile ? 2 : 1,
        mobile: vp.mobile,
        hasTouch: vp.hasTouch,
      })
      await cdp.send('Emulation.setTouchEmulationEnabled', { enabled: vp.hasTouch })
      await sleep(150)
      await evalJS(
        cdp,
        `(async () => {
          document.querySelector('.df-now-btn')?.click()
          await new Promise(r => setTimeout(r, 250))
          const leaseBand = document.querySelector('.df-tl-band-lease')
          if (!leaseBand) throw new Error('active lease band not found after returning to now')
          const row = leaseBand.closest('.df-tl-row')
          const slot = row?.querySelector('.df-tl-slot:not([disabled])')
          if (!slot) throw new Error('no selectable slot found on leased device row')
          slot.focus({ preventScroll: true })
          slot.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
        })()`,
      )
      await waitForSelector(cdp, '#res-start-date')
      await focusDateSegment('#res-start-date', 'year')
      for (const digit of ['2', '0', '2']) {
        await typeDigits(digit)
        await sleep(60)
        const duringWarn = await evalJS(
          cdp,
          `(() => {
            const dialog = document.querySelector('[role="dialog"]')
            const text = dialog?.innerText || ''
            const hasWarn = text.includes('切断され、要確認になります')
            const hasDangerBtn = [...(dialog?.querySelectorAll('.nui-modal-footer button') || [])].some(b => b.textContent?.includes('切断して予約する'))
            return { hasWarn, hasDangerBtn, val: document.querySelector('#res-start-date')?.value }
          })()`,
        )
        assert.equal(
          duringWarn.hasWarn,
          false,
          `[${vp.label}] partial year input (${duringWarn.val}) must not show disconnect warning`,
        )
        assert.equal(
          duringWarn.hasDangerBtn,
          false,
          `[${vp.label}] partial year input (${duringWarn.val}) must not show danger button`,
        )
      }
      await closeModalWithEscape(cdp)
    }

    // dns_not_found / policy_denied / relay_unavailable / unreachable がすべて「デバイスに接続できません」になり「中継役」が出ないこと
    await cdp.send('Page.addScriptToEvaluateOnNewDocument', {
      source: `(() => {
        const origFetch = window.fetch.bind(window)
        window.fetch = async (input, init) => {
          const url = typeof input === 'string' ? input : input?.url || ''
          const res = await origFetch(input, init)
          if (url.includes('/api/v1/overview')) {
            const data = await res.json()
            if (data.devices?.[0]) {
              data.devices[0].device.health_status = 'down'
              data.devices[0].device.health_error_kind = 'relay_unavailable'
            }
            if (data.devices?.[1]) {
              data.devices[1].device.health_status = 'down'
              data.devices[1].device.health_error_kind = 'unreachable'
            }
            if (data.devices?.[2]) {
              data.devices[2].device.health_status = 'down'
              data.devices[2].device.health_error_kind = 'policy_denied'
            }
            if (data.devices?.[3]) {
              data.devices[3].device.health_status = 'down'
              data.devices[3].device.health_error_kind = 'dns_not_found'
            }
            return new Response(JSON.stringify(data), { status: 200, headers: { 'Content-Type': 'application/json' } })
          }
          return res
        }
      })()`,
    })
    await cdp.send('Page.navigate', { url: baseUrl })
    await waitForSelector(cdp, '.df-tl-scroll')
    await sleep(400)
    const healthCheck = await evalJS(
      cdp,
      `(() => {
        const els = [...document.querySelectorAll('.df-tl-device-status')]
        const texts = els.map(el => el.textContent?.trim())
        const overflowed = els
          .filter(el => el.textContent?.trim() === 'デバイスに接続できません' && el.scrollWidth > el.clientWidth)
          .map(el => ({ text: el.textContent?.trim(), scrollWidth: el.scrollWidth, clientWidth: el.clientWidth }))
        return {
          texts,
          overflowed,
          bodyHasRelay: document.body.innerText.includes('中継役'),
          bodyHasDns: document.body.innerText.includes('名前が引けません'),
          bodyHasPolicy: document.body.innerText.includes('許可範囲外です'),
        }
      })()`,
    )
    assert.equal(healthCheck.bodyHasRelay, false, 'relay_unavailable must not render 中継役')
    assert.equal(healthCheck.bodyHasDns, false, 'dns_not_found must not render 名前が引けません')
    assert.equal(healthCheck.bodyHasPolicy, false, 'policy_denied must not render 許可範囲外です')
    assert.equal(
      healthCheck.texts.filter((t) => t === 'デバイスに接続できません').length,
      4,
      `all 4 health error kinds should render デバイスに接続できません, got: ${JSON.stringify(healthCheck.texts)}`,
    )
    assert.deepEqual(
      healthCheck.overflowed,
      [],
      `device status text must wrap without horizontal truncation: ${JSON.stringify(healthCheck.overflowed)}`,
    )

    assert.deepEqual(cdp.consoleErrors, [], `console errors found: ${cdp.consoleErrors.join('; ')}`)
    console.log('ui-e2e timeline-scroll: ALL PASSED')
  } finally {
    if (cdp) cdp.close()
    for (const proc of [chrome, devstack]) {
      if (proc.pid) {
        try {
          process.kill(-proc.pid, 'SIGTERM')
        } catch {}
      }
    }
    await sleep(300)
    for (const proc of [chrome, devstack]) {
      if (proc.pid) {
        try {
          process.kill(-proc.pid, 'SIGKILL')
        } catch {}
      }
    }
    rmSync(tmpDir, { recursive: true, force: true })
  }
}

main().catch((err) => {
  console.error(err)
  process.exit(1)
})
