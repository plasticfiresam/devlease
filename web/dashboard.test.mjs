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

async function openDashboard(api, devices = [], { lease = true, apps = {} } = {}) {
  const dir = await mkdtemp(join(tmpdir(), 'devlease-web-'))
  cleanup.push(() => rm(dir, { recursive: true, force: true }))
  const home = join(dir, 'home')
  const fake = join(dir, 'devices.json')
  await mkdir(home)
  await writeFile(fake, JSON.stringify({ devices, apps }))
  const binary = process.env.DEVLEASE_BIN ?? fileURLToPath(new URL('../devlease', import.meta.url))
  assert.ok(isAbsolute(binary), 'DEVLEASE_BIN must be an absolute path')
  const env = { HOME: home, DEVLEASE_DIR: join(dir, 'state'), DEVLEASE_FAKE_FILE: fake }
  if (process.env.GOCOVERDIR) env.GOCOVERDIR = process.env.GOCOVERDIR
  const config = Bun.spawnSync([binary, 'config', 'port', '0'], { env })
  assert.equal(config.exitCode, 0, config.stderr.toString())
  if (lease && devices.length) {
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

test('packaged dashboard controls a free device and refreshes the real app list after removal', async () => {
  const page = await openDashboard(null, [
    { kind: 'ios', native_id: 'TEST', name: 'Test Phone', profile: 'phone', os: '27' },
  ], { lease: false, apps: { TEST: [{ id: 'com.example.demo', name: 'Demo', type: 'user' }] } })
  await page.getByRole('button', { name: 'Rescan devices' }).click()
  const row = page.getByRole('row').filter({ hasText: 'Test Phone' })
  await row.getByRole('button', { name: 'Start', exact: true }).click()
  await row.getByText('Running', { exact: true }).waitFor()
  await row.getByText('Free', { exact: true }).waitFor()
  await row.getByRole('button', { name: 'Apps' }).click()
  page.once('dialog', dialog => dialog.accept())
  await page.getByRole('button', { name: 'Uninstall com.example.demo' }).click()
  await page.getByText('No installed apps found.').waitFor()
  await page.reload()
  await row.getByRole('button', { name: 'Apps' }).click()
  await page.getByText('No installed apps found.').waitFor()
  await page.getByRole('button', { name: 'Close apps' }).click()
  await row.getByRole('button', { name: 'Shut down' }).click()
  await row.getByText('Off', { exact: true }).waitFor()
  await row.getByText('Free', { exact: true }).waitFor()
})

const now = 1800000000
const device = { id: 8, name: 'Pixel 9', kind: 'android', os: '36', serial: 'emulator-5554', native_id: 'Pixel_9',
  runtime: { state: 'running', serial: 'emulator-5566', port: 5566, checked_at: now },
  lease: { id: 13, holder: 'tester', expires_at: now + 600 } }
const state = { now, memory: { used: 1, total: 4, disk_free: 2, disk_total: 4 }, device_memory: {}, top: [],
  limits: { limit_ios: 2, limit_android: 2, max_ttl: 1800 }, devices: [device], requests: [], waiters: [], history: [] }

test('mobile free-device controls reflect runtime and leave a manual start free', async () => {
  let runtime = { state: 'off' }
  const posts = []
  const page = await openDashboard(route => {
    const req = route.request()
    if (req.method() === 'POST') {
      posts.push(req.url().split('/api/')[1])
      assert.equal(req.headers()['x-devlease'], '1')
      runtime = req.url().endsWith('/start') ? { state: 'running', serial: 'emulator-5566' } : { state: 'off' }
      return route.fulfill({ json: { status: 'ok' } })
    }
    return route.fulfill({ json: { ...state, devices: [{ ...device, lease: null, runtime }] } })
  })
  await page.setViewportSize({ width: 390, height: 844 })
  const start = page.getByRole('button', { name: 'Start', exact: true })
  const shutdown = page.getByRole('button', { name: 'Shut down', exact: true })
  const apps = page.getByRole('button', { name: 'Apps', exact: true })
  await page.getByText('Off', { exact: true }).waitFor()
  assert.equal(await start.isEnabled(), true)
  assert.equal(await shutdown.isEnabled(), false)
  assert.equal(await apps.isEnabled(), false)
  await start.click()
  await page.getByText('Running', { exact: true }).waitFor()
  await page.getByText('Free', { exact: true }).waitFor()
  assert.equal(await start.isEnabled(), false)
  assert.equal(await shutdown.isEnabled(), true)
  assert.equal(await apps.isEnabled(), true)
  await page.getByRole('button', { name: 'Copy emulator-5566', exact: true }).waitFor()
  await page.getByRole('button', { name: 'Copy emulator-5554', exact: true }).waitFor()
  await shutdown.click()
  await page.getByText('Off', { exact: true }).waitFor()
  assert.deepEqual(posts, ['devices/8/start', 'devices/8/shutdown'])
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
})

test('concurrent actions show the status of the action whose message is visible', async () => {
  const first = Promise.withResolvers(), second = Promise.withResolvers()
  const off = { ...device, lease: null, runtime: { state: 'off' } }
  const page = await openDashboard(async route => {
    const url = route.request().url()
    if (url.endsWith('/state')) return route.fulfill({ json: { ...state, devices: [off, { ...off, id: 9, name: 'Tablet' }] } })
    if (url.endsWith('/8/start')) {
      await first.promise
      return route.fulfill({ status: 500, json: { error: 'Could not start phone' } })
    }
    await second.promise
    return route.fulfill({ json: { status: 'ok' } })
  })
  for (const name of ['Pixel 9', 'Tablet']) {
    await page.getByRole('row').filter({ hasText: name }).getByRole('button', { name: 'Start' }).click()
  }
  first.resolve()
  await page.getByRole('alert').filter({ hasText: 'Could not start phone' }).waitFor()
  second.resolve()
  await page.getByRole('status').filter({ hasText: 'Started Tablet' }).waitFor()
  assert.equal(await page.getByRole('alert').count(), 0)
})

test('unknown, leased and cleanup devices cannot be manually controlled', async () => {
  const unknown = { ...device, id: 9, name: 'Unknown device', native_id: 'Unknown', lease: null, runtime: { state: 'unknown' } }
  const cleanup = { ...device, id: 10, name: 'Cleanup device', native_id: 'Cleanup',
    lease: { ...device.lease, cleanup_pending: true, released_at: now } }
  const page = await openDashboard(route => route.fulfill({ json: { ...state, devices: [device, unknown, cleanup] } }))
  for (const name of ['Pixel 9', 'Unknown device', 'Cleanup device']) {
    const row = page.getByRole('row').filter({ hasText: name })
    for (const action of ['Start', 'Shut down', 'Apps']) {
      assert.equal(await row.getByRole('button', { name: action, exact: true }).isEnabled(), false)
    }
  }
})

test('apps search, protection, explicit target confirmation and refreshed uninstall work on mobile', async () => {
  let apps = [{ id: 'com.demo.app', name: 'Demo', type: 'user', removable: true },
    { id: 'com.android.settings', name: 'Settings', type: 'system' },
    { id: 'com.demo.unknown', name: null, type: 'unknown' }]
  let removed = false
  const page = await openDashboard(route => {
    const req = route.request()
    if (req.url().endsWith('/state')) return route.fulfill({ json: { ...state, devices: [{ ...device, lease: null }] } })
    assert.equal(req.headers()['x-devlease'], '1')
    if (req.url().endsWith('/uninstall')) {
      assert.deepEqual(req.postDataJSON(), { app_id: 'com.demo.app', confirm: true, generation: 42 })
      removed = true
      apps = apps.filter(app => app.id !== 'com.demo.app')
      return route.fulfill({ json: { status: 'ok' } })
    }
    assert.equal(req.url().endsWith('/devices/8/apps'), true)
    return route.fulfill({ json: { device: 8, native_id: 'Pixel_9', generation: 42, apps } })
  })
  await page.setViewportSize({ width: 390, height: 844 })
  await page.getByRole('button', { name: 'Apps', exact: true }).click()
  const modal = page.getByRole('dialog', { name: 'Installed apps' })
  await modal.getByText('Demo', { exact: true }).waitFor()
  assert.equal(await modal.getByRole('button', { name: 'Uninstall com.android.settings', exact: true }).isEnabled(), false)
  assert.equal(await modal.getByRole('button', { name: 'Uninstall com.demo.unknown', exact: true }).isEnabled(), false)
  const search = modal.getByRole('searchbox', { name: 'Search installed apps' })
  await search.fill('demo.app')
  assert.equal(await modal.getByText('Settings', { exact: true }).count(), 0)
  page.once('dialog', async dialog => { assert.match(dialog.message(), /com.demo.app.*Pixel 9.*Pixel_9/s); assert.match(dialog.message(), /deletes.*data/s); await dialog.dismiss() })
  await modal.getByRole('button', { name: 'Uninstall com.demo.app', exact: true }).click()
  assert.equal(removed, false)
  page.once('dialog', dialog => dialog.accept())
  await modal.getByRole('button', { name: 'Uninstall com.demo.app', exact: true }).click()
  await modal.getByText('No matching apps.').waitFor()
  assert.equal(removed, true)
  await search.clear()
  await modal.getByText('Settings', { exact: true }).waitFor()
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
  await modal.getByRole('button', { name: 'Close apps' }).click()
  await modal.waitFor({ state: 'hidden' })
})

test('apps show empty state, list errors and uninstall errors without claiming success', async () => {
  let reads = 0
  const page = await openDashboard(route => {
    const url = route.request().url()
    if (url.endsWith('/state')) return route.fulfill({ json: { ...state, devices: [{ ...device, lease: null }] } })
    if (url.endsWith('/uninstall')) return route.fulfill({ status: 500, json: { error: 'uninstall refused' } })
    if (++reads === 1) return route.fulfill({ status: 500, json: { error: 'device offline' } })
    return route.fulfill({ json: { apps: reads === 2 ? [] : [{ id: 'com.demo.app', name: 'Demo', type: 'user', removable: true }] } })
  })
  await page.getByRole('button', { name: 'Apps', exact: true }).click()
  const modal = page.getByRole('dialog')
  await modal.getByRole('alert').getByText('device offline').waitFor()
  await modal.getByRole('button', { name: 'Refresh apps' }).click()
  await modal.getByText('No installed apps found.').waitFor()
  await modal.getByRole('button', { name: 'Refresh apps' }).click()
  await modal.getByText('Demo', { exact: true }).waitFor()
  page.once('dialog', dialog => dialog.accept())
  await modal.getByRole('button', { name: 'Uninstall com.demo.app', exact: true }).click()
  await modal.getByRole('alert').getByText('uninstall refused').waitFor()
  assert.equal(await modal.getByText('Demo', { exact: true }).isVisible(), true)
  assert.equal(await modal.getByText('Uninstalled com.demo.app.').count(), 0)
})

test('an intervening lease invalidates the app list until a fresh inventory arrives', async () => {
  let leased = false, replaced = false
  const page = await openDashboard(route => route.fulfill({ json: route.request().url().endsWith('/state')
    ? { ...state, devices: [{ ...device, lease: leased ? device.lease : null }] }
    : replaced ? { apps: [{ id: 'org.new.app', name: 'New app', type: 'user', removable: true }] }
    : { apps: [{ id: 'com.demo.app', name: 'Demo', type: 'user', removable: true }] } }))
  await page.getByRole('button', { name: 'Apps', exact: true }).click()
  const uninstall = page.getByRole('button', { name: 'Uninstall com.demo.app', exact: true })
  await uninstall.waitFor()
  assert.equal(await uninstall.isEnabled(), true)
  leased = true
  await page.clock.fastForward(3500)
  await page.getByText(/no longer running and free/).waitFor()
  assert.equal(await uninstall.count(), 0)
  leased = false
  replaced = true
  await page.clock.fastForward(3500)
  await page.getByText('New app', { exact: true }).waitFor()
  assert.equal(await uninstall.count(), 0)
})

test('apps are reloaded when a lease starts and ends between two snapshots', async () => {
  let released = false
  const page = await openDashboard(route => route.fulfill({ json: route.request().url().endsWith('/state')
    ? { ...state, devices: [{ ...device, lease: null, last_lease_id: released ? 15 : 13 }] }
    : { apps: released ? [] : [{ id: 'com.demo.app', name: 'Demo', type: 'user', removable: true }] } }))
  await page.getByRole('button', { name: 'Apps', exact: true }).click()
  await page.getByText('Demo', { exact: true }).waitFor()
  released = true
  await page.clock.fastForward(3500)
  await page.getByText('No installed apps found.').waitFor()
  assert.equal(await page.getByRole('button', { name: 'Uninstall com.demo.app' }).count(), 0)
})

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
