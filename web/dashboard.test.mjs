import assert from 'node:assert/strict'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { afterEach, test } from 'bun:test'
import { chromium } from 'playwright-core'

// Serve the packaged page. Only the API is simulated; the test cannot touch the host registry.
const cleanup = []
afterEach(async () => {
  while (cleanup.length) await cleanup.pop()()
})

async function openDashboard(api) {
  const dir = await mkdtemp(join(tmpdir(), 'devlease-web-'))
  cleanup.push(() => rm(dir, { recursive: true, force: true }))
  const server = Bun.spawn(['python3', '-c', `
from devlease.server import make_server
with make_server(0) as server:
    print(server.server_port, flush=True)
    server.serve_forever()
`], { env: { ...process.env, PYTHONPATH: '../src', DEVLEASE_DIR: dir } })
  cleanup.push(async () => { server.kill(); await server.exited })
  const { value } = await server.stdout.getReader().read()
  const port = new TextDecoder().decode(value).trim()
  const browser = await chromium.launch({ channel: 'chrome' })
  cleanup.push(() => browser.close())
  const page = await browser.newPage()
  page.setDefaultTimeout(4000)
  await page.clock.install()
  await page.route('**/api/**', api)
  await page.goto(`http://127.0.0.1:${Number(port)}`)
  return page
}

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
