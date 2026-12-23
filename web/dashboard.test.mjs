import assert from 'node:assert/strict'
import { mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { isAbsolute, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { afterEach, test } from 'bun:test'
import { chromium } from 'playwright-core'

// Serve the packaged page against an isolated registry. Only timing-sensitive
// interaction tests substitute HTTP responses.
const cleanup = []
afterEach(async () => {
  while (cleanup.length) await cleanup.pop()()
})

async function openDashboard(api, devices = []) {
  const dir = await mkdtemp(join(tmpdir(), 'devlease-web-'))
  cleanup.push(() => rm(dir, { recursive: true, force: true }))
  const home = join(dir, 'home')
  const fake = join(dir, 'devices.json')
  await mkdir(home)
  await writeFile(fake, JSON.stringify({ devices }))
  const binary = process.env.DEVLEASE_BIN ?? fileURLToPath(new URL('../devlease', import.meta.url))
  assert.ok(isAbsolute(binary), 'DEVLEASE_BIN must be an absolute path')
  const env = { HOME: home, DEVLEASE_DIR: join(dir, 'state'), DEVLEASE_FAKE_FILE: fake }
  const config = Bun.spawnSync([binary, 'config', 'port', '0'], { env })
  assert.equal(config.exitCode, 0, config.stderr.toString())
  if (devices.length) {
    const lease = Bun.spawnSync([binary, 'acquire', '--kind', devices[0].kind, '--ttl', '5m'], { env })
    assert.equal(lease.exitCode, 0, lease.stderr.toString())
  }
  const server = Bun.spawn([binary, 'serve', '--port', '0'], {
    env,
    stdout: 'pipe',
    stderr: 'inherit',
  })
  cleanup.push(async () => { server.kill(); await server.exited })
  const reader = server.stdout.getReader()
  const decoder = new TextDecoder()
  let banner = ''
  let timer
  const startup = (async () => {
    while (!banner.includes('\n')) {
      const { value, done } = await reader.read()
      if (done) throw new Error(`devlease exited before announcing its URL: ${banner}`)
      banner += decoder.decode(value, { stream: true })
    }
    const match = /^devlease: (http:\/\/127\.0\.0\.1:\d+)\r?\n/.exec(banner)
    assert.ok(match, `unexpected devlease startup banner: ${banner}`)
    return match[1]
  })()
  let url
  try {
    url = await Promise.race([startup, new Promise((_, reject) => {
      timer = setTimeout(() => reject(new Error('devlease startup timed out')), 4000)
    })])
  } finally {
    clearTimeout(timer)
  }
  const browser = await chromium.launch({ channel: 'chrome' })
  cleanup.push(() => browser.close())
  const page = await browser.newPage()
  page.setDefaultTimeout(4000)
  if (api) {
    await page.clock.install()
    await page.route('**/api/**', api)
  }
  await page.goto(url)
  return page
}

test('the packaged dashboard releases a real lease and persists it across reload', async () => {
  const page = await openDashboard(null, [
    { kind: 'ios', native_id: 'TEST-PAD', name: 'Test iPad', profile: 'tablet', os: '27' },
  ])
  const deviceRow = page.getByRole('row').filter({ hasText: 'Test iPad' })
  page.on('dialog', dialog => dialog.accept())
  const response = page.waitForResponse('**/api/leases/1/release')
  await deviceRow.getByRole('button', { name: /Release/ }).click()
  assert.equal((await response).status(), 200)
  await deviceRow.getByText('Free', { exact: true }).waitFor()
  await page.reload()
  await deviceRow.getByText('Free', { exact: true }).waitFor()
})

const now = 1800000000
const device = { id: 8, name: 'Pixel 9', kind: 'android', os: '36', serial: 'emulator-5554', native_id: 'Pixel_9',
  lease: { id: 13, holder: 'tester', expires_at: now + 600 } }
const state = { now, memory: { used: 1, total: 4, disk_free: 2, disk_total: 4 }, device_memory: {}, top: [],
  limits: { limit_ios: 2, limit_android: 2, max_ttl: 1800 }, devices: [device], requests: [], waiters: [], history: [] }

test('a background update keeps keyboard focus and the selected device action', async () => {
  let polls = 0
  const page = await openDashboard(route => route.fulfill({ json: route.request().url().endsWith('/state')
    ? { ...state, now: now + polls++, devices: [{ ...device, os: polls === 1 ? '36' : '37' }] } : [] }))
  const release = page.getByRole('button', { name: /Release/ })
  await release.focus()
  await page.clock.fastForward(3500)
  await page.getByRole('row').filter({ hasText: 'Pixel 9' }).getByText(/37/).first().waitFor()
  assert.equal(await release.evaluate(el => el === document.activeElement), true)
})

test('a focused release action never transfers to a new lease on the same device', async () => {
  let polls = 0
  const page = await openDashboard(route => route.fulfill({ json: {
    ...state, devices: [{ ...device, lease: { ...device.lease, id: ++polls, holder: `owner-${polls}` } }],
  } }))
  const release = page.getByRole('button', { name: 'Release' })
  await release.focus()
  await page.clock.fastForward(3500)
  await page.getByText('owner-2').waitFor()
  assert.equal(await release.evaluate(el => el === document.activeElement), false)
})

test('filtering during an outage cannot revive an expired lease countdown', async () => {
  let polls = 0
  const page = await openDashboard(route => ++polls > 1
    ? route.fulfill({ status: 503, json: { error: 'offline' } })
    : route.fulfill({ json: { ...state, devices: [{ ...device, lease: { ...device.lease, expires_at: now + 5 } }] } }))
  const search = page.getByRole('searchbox')
  await search.fill('not found')
  await page.clock.fastForward(7000)
  await page.getByRole('alert').waitFor()
  await search.clear()
  await page.getByText('Expired', { exact: true }).waitFor()
})

test('partial cache cleanup refreshes the size without hiding the warning', async () => {
  let cleaned = false
  const page = await openDashboard(route => {
    const req = route.request()
    if (req.url().endsWith('/state')) return route.fulfill({ json: state })
    if (req.method() === 'POST') {
      cleaned = true
      return route.fulfill({ json: { status: 'ok', errors: 2 } })
    }
    return route.fulfill({ json: [{ key: 'demo', label: 'Demo', size: cleaned ? 1e9 : 2e9 }] })
  })
  await page.getByRole('button', { name: 'Caches' }).click()
  await page.getByText('2.0 GB').waitFor()
  await page.getByRole('button', { name: 'Clean' }).click()
  await page.getByText('1.0 GB').waitFor()
  assert.match(await page.getByRole('alert').textContent(), /2 entries/)
})

test('slow reads never overlap, cache scans are lazy and a failed refresh keeps the last snapshot', async () => {
  let polls = 0, cacheReads = 0
  const gate = Promise.withResolvers()
  const page = await openDashboard(async route => {
    if (route.request().url().includes('caches')) {
      cacheReads++
      return route.fulfill({ json: [] })
    }
    if (++polls === 2) {
      await gate.promise
      return route.fulfill({ status: 503, json: { error: 'registry busy' } })
    }
    return route.fulfill({ json: state })
  })
  await page.getByText('Pixel 9').waitFor()
  const slow = page.waitForRequest('**/api/state')
  await page.clock.fastForward(3500)
  await slow
  await page.clock.fastForward(9000)
  assert.equal(polls, 2)
  assert.equal(cacheReads, 0)
  gate.resolve()
  await page.getByText(/registry busy/).waitFor()
  assert.equal(await page.getByText('Pixel 9').isVisible(), true)
  await page.getByRole('button', { name: 'Retry' }).click()
  await page.getByText(/registry busy/).waitFor({ state: 'hidden' })
  await page.getByRole('button', { name: 'Caches' }).click()
  await page.getByText('No cache data available.').waitFor()
  assert.equal(cacheReads, 1)
})

test('release targets the selected lease and does not reset the search or platform', async () => {
  let released = false
  const page = await openDashboard(route => {
    const req = route.request()
    if (req.method() === 'POST') {
      released = req.url().endsWith('/api/leases/13/release') && req.headers()['x-devlease'] === '1'
      return route.fulfill({ json: { cleanup_pending: false } })
    }
    return route.fulfill({ json: { ...state, devices: [released ? { ...device, lease: null } : device] } })
  })
  await page.setViewportSize({ width: 390, height: 844 })
  const search = page.getByRole('searchbox')
  await search.fill('pixel')
  const android = page.getByRole('button', { name: 'Android' })
  await android.click()
  await page.getByRole('button', { name: 'Release' }).click()
  await page.getByText('Free', { exact: true }).waitFor()
  assert.equal(await search.inputValue(), 'pixel')
  assert.equal(await android.getAttribute('aria-pressed'), 'true')
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
  assert.equal(await page.locator('nav').evaluate(el => el.scrollWidth <= el.clientWidth), true)
})
