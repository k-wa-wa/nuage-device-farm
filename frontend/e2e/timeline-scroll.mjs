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

function toLocalInputValue(ms) {
  const d = new Date(ms)
  const p = (n) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`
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

    const futureStartVal = toLocalInputValue(Date.now() + 20 * 3600 * 1000)
    const futureEndVal = toLocalInputValue(Date.now() + 21 * 3600 * 1000)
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
        setVal(document.querySelector('#res-start'), ${JSON.stringify(futureStartVal)})
        setVal(document.querySelector('#res-end'), ${JSON.stringify(futureEndVal)})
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
          isBand: active?.getAttribute('data-band'),
          scrollLeft: scroller.scrollLeft,
          activeLeft: ar ? ar.left : null,
          activeRight: ar ? ar.right : null,
          visLeft: cr.right,
          visRight: sr.right,
        }
      })()`,
    )
    assert.equal(futureResult.isBand, 'true', 'focus should move to the future band')
    assert.ok(
      futureResult.activeLeft >= futureResult.visLeft - 1 && futureResult.activeLeft < futureResult.visRight,
      `future band should be scrolled into view: left=${futureResult.activeLeft}, vis=[${futureResult.visLeft}, ${futureResult.visRight}]`,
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
