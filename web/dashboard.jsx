import { memo, useEffect, useState } from 'react'
import { createRoot } from 'react-dom/client'
import {
  Activity, ArrowRight, Check, Clock3, Copy, Database, HardDrive, History,
  Inbox, Layers, ListOrdered, LoaderCircle, MemoryStick, MonitorSmartphone, Moon, RefreshCw,
  Search, SlidersHorizontal, Smartphone, Sun, Tablet, X,
} from 'lucide-react'
import { api, useActions, useRegistry } from './api'
import { Card, CardDescription, CardHeader, CardTitle, Table, TableBody, TableCell, TableHead,
  TableHeader, TableRow, TypographyH1, TypographyMuted } from './ui'

const clock = new Intl.DateTimeFormat(undefined, { timeStyle: 'medium' })
const dateTime = new Intl.DateTimeFormat(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit' })
const when = stamp => stamp ? dateTime.format(stamp * 1000) : '—'
const platform = kind => kind === 'ios' ? 'iOS' : 'Android'
const gb = bytes => bytes == null ? '—' : (bytes / 1e9).toFixed(1)
const mb = bytes => bytes == null ? '—' : `${Math.round(bytes / 1048576).toLocaleString()} MB`
const pct = (part, total) => total ? Math.min(100, Math.max(0, Math.round(100 * part / total))) : 0
const panels = [
  ['Devices', MonitorSmartphone], ['Queue', ListOrdered], ['Requests', Inbox],
  ['History', History], ['Caches', Database],
]

function Header({ state, error }) {
  const [dark, setDark] = useState(() => matchMedia('(prefers-color-scheme: dark)').matches)
  useEffect(() => { document.documentElement.classList.toggle('dark', dark) }, [dark])
  return <header className="border-b bg-card">
    <div className="wrap flex h-16 items-center gap-3">
      <span className="logo"><Layers size={21} strokeWidth={2.25} /></span>
      <strong className="text-xl font-semibold tracking-tight">devlease</strong>
      <div className="ml-auto flex items-center gap-3 text-xs text-muted-foreground">
        <span className={`badge ${error ? 'bad' : state ? 'ok' : ''}`}><i />{error ? 'Offline' : state ? 'Live' : 'Connecting'}</span>
        <span className="hidden tabular-nums sm:inline">{state && `Updated ${clock.format(state.now * 1000)}`}</span>
        <button className="icon-btn" aria-label={`Switch to ${dark ? 'light' : 'dark'} mode`} onClick={() => setDark(!dark)}>
          {dark ? <Sun /> : <Moon />}
        </button>
      </div>
    </div>
  </header>
}

function Metric({ icon: Icon, tone, name, value, unit, percent, children }) {
  return <Card className="metric">
    <div className="flex items-center justify-between gap-1 text-sm font-medium text-muted-foreground">
      {name}<span className={`metric-icon ${tone}`}><Icon size={17} /></span>
    </div>
    <div className="value">{value} <span>{unit}</span></div>
    <div className="mt-auto text-xs text-muted-foreground">
      {percent != null && <div className={`meter ${tone}`}><div style={{ width: `${percent}%` }} /></div>}
      {children}
    </div>
  </Card>
}

function Summary({ state }) {
  const { memory: ram, devices, device_memory, top } = state
  const available = devices.filter(d => !d.lease).length
  const resident = Object.values(device_memory).reduce((total, size) => total + size, 0)
  const used = pct(ram.used, ram.total)
  const free = pct(ram.disk_free, ram.disk_total)
  return <div className="grid grid-cols-2 gap-3 lg:grid-cols-4 lg:gap-4">
    <Metric name="Free devices" icon={MonitorSmartphone} tone="violet" value={available} unit={`/ ${devices.length}`}>
      <div className="flex gap-1 mb-2" aria-hidden="true">{devices.map((d, i) => <i key={d.id} className={`h-1.5 flex-1 rounded-full ${i < available ? 'bg-primary' : 'bg-muted'}`} />)}</div>
      {devices.length - available} reserved · {state.waiters.length} waiting
    </Metric>
    <Metric name="Memory in use" icon={MemoryStick} tone="blue" value={ram.total ? gb(ram.used) : '—'} unit="GB" percent={used}>
      {ram.total ? `${used}% of ${gb(ram.total)} GB` : 'Memory unavailable'}
    </Metric>
    <Metric name="Disk free" icon={HardDrive} tone="teal" value={gb(ram.disk_free)} unit="GB" percent={free}>
      {free}% of {gb(ram.disk_total)} GB
    </Metric>
    <Metric name="Device memory" icon={Activity} tone="amber" value={Math.round(resident / 1048576).toLocaleString()} unit="MB">
      <p>Simulators &amp; emulators</p>
      <button className="link mt-1" popoverTarget="processes">Top processes <ArrowRight size={14} /></button>
    </Metric>
    <div id="processes" popover="auto" className="popup">
      <Card><CardHeader><div><CardTitle>Largest processes</CardTitle><CardDescription>Resident memory on this machine, grouped by name.</CardDescription></div>
        <button className="icon-btn" aria-label="Close" popoverTarget="processes" popoverTargetAction="hide"><X /></button></CardHeader>
        <ul className="divide-y border-t px-5">{top.slice(0, 5).map(p => <li key={p.name} className="flex justify-between gap-4 py-3"><span className="wrap-anywhere">{p.name}</span><b className="shrink-0 font-medium">{mb(p.rss)}</b></li>)}
          {!top.length && <li className="py-4">Process metrics unavailable.</li>}</ul>
      </Card>
    </div>
  </div>
}

function Records({ name, headings, empty, children, className }) {
  return <Table aria-label={name} className={className}>
    <TableHeader><TableRow>{headings.map(h => <TableHead key={h}>{h}</TableHead>)}</TableRow></TableHeader>
    <TableBody>{children.length ? children : <TableRow><TableCell colSpan={headings.length} className="py-10 text-center text-muted-foreground">{empty}</TableCell></TableRow>}</TableBody>
  </Table>
}

function CopySerial({ serial }) {
  const [copied, setCopied] = useState(false)
  useEffect(() => {
    if (!copied) return
    const timer = setTimeout(() => setCopied(false), 1500)
    return () => clearTimeout(timer)
  }, [copied])
  async function copy() {
    try { await navigator.clipboard.writeText(serial); setCopied(true) }
    catch { window.prompt('Copy the serial or ID:', serial) }
  }
  return <button className="serial" title={serial} aria-label={`Copy ${serial}`} onClick={copy}>
    <code>{serial}</code>{copied ? <Check size={13} className="text-emerald-600" /> : <Copy size={12} />}
  </button>
}

function TimeLeft({ deadline }) {
  const [now, setNow] = useState(() => performance.now())
  useEffect(() => {
    const timer = setInterval(() => setNow(performance.now()), 1000)
    return () => clearInterval(timer)
  }, [])
  const seconds = Math.ceil((deadline - now) / 1000)
  return seconds > 0 ? <span className="inline-flex items-center gap-1.5 whitespace-nowrap tabular-nums"><Clock3 size={14} />{Math.floor(seconds / 60)}m {seconds % 60}s</span> : 'Expired'
}

const DeviceRow = memo(function DeviceRow({ name, kind, profile, os, serial, memory, leaseId, holder, note, deadline, pending, error, busy, run }) {
  const Icon = profile === 'tablet' ? Tablet : Smartphone
  return <TableRow>
    <TableCell className="identity"><div className="flex items-center gap-3">
      <span className={`device-icon ${kind === 'ios' ? 'blue' : 'teal'}`}><Icon size={19} /></span>
      <div className="min-w-0"><div className="font-medium wrap-anywhere">{name}</div><CopySerial serial={serial} /></div>
    </div></TableCell>
    <TableCell className="platform">{platform(kind)} {os}</TableCell>
    <TableCell className="status"><span className={`badge ${pending ? 'bad' : leaseId ? 'held' : 'ok'}`}><i />{pending ? 'Cleanup pending' : leaseId ? 'Leased' : 'Free'}</span></TableCell>
    <TableCell className="holder wrap-anywhere">{holder || '—'}{note && <p className="text-xs text-muted-foreground">{note}</p>}
      {error && <p className="text-xs text-destructive">{error}</p>}</TableCell>
    <TableCell className="ram whitespace-nowrap tabular-nums">{mb(memory)}</TableCell>
    <TableCell className="remaining">{leaseId && !pending ? <TimeLeft key={leaseId} deadline={deadline} /> : '—'}</TableCell>
    <TableCell className="action">{leaseId && <button key={leaseId} className="btn small" disabled={busy}
      onClick={() => run(`lease-${leaseId}`, () => api(`leases/${leaseId}/release`, {}))}>
      {busy && <LoaderCircle className="animate-spin" />}{pending ? 'Retry' : 'Release'}
    </button>}</TableCell>
  </TableRow>
})

function Devices({ state, actions }) {
  const [query, setQuery] = useState('')
  const [filter, setFilter] = useState('all')
  const search = query.trim().toLowerCase()
  const { devices, device_memory, limits } = state
  const matches = devices.filter(d => (filter === 'all' || d.kind === filter) && (!search ||
    [d.name, d.native_id, d.serial, d.lease?.holder, d.lease?.note].some(text => text?.toLowerCase().includes(search))))
  return <Card>
    <CardHeader>
      <label className="search"><Search size={16} /><input type="search" placeholder="Search devices or holders…" aria-label="Search devices or holders" value={query} onChange={e => setQuery(e.target.value)} /></label>
      <div className="filters" role="group" aria-label="Platform">{['all', 'ios', 'android'].map(kind =>
        <button key={kind} aria-pressed={kind === filter} onClick={() => setFilter(kind)}>{kind === 'all' ? 'All' : platform(kind)}</button>)}</div>
    </CardHeader>
    <Records name="Devices" className="devices" headings={['Device', 'Platform', 'Status', 'Holder / task', 'Memory', 'Time left', 'Action']}
      empty={devices.length ? 'No matching devices. Try a different name or platform.' : 'No devices found. Rescan to discover installed simulators and emulators.'}>
      {matches.map(d => <DeviceRow key={d.id} name={d.name} kind={d.kind} profile={d.profile} os={d.os} serial={d.serial}
        memory={device_memory[d.native_id] ?? device_memory[d.name]} leaseId={d.lease?.id} holder={d.lease?.holder}
        note={d.lease?.note} deadline={d.lease && state.receivedAt + (d.lease.expires_at - state.now) * 1000} pending={d.lease?.cleanup_pending}
        error={d.lease?.cleanup_error} busy={actions.busy.has(`lease-${d.lease?.id}`)} run={actions.run} />)}
    </Records>
    <footer className="flex flex-wrap items-center justify-between gap-2 border-t px-5 py-3 text-xs text-muted-foreground">
      <span>{matches.length} of {devices.length} devices</span>
      <span className="flex items-center gap-2"><SlidersHorizontal size={14} />Limits: {limits.limit_ios} iOS · {limits.limit_android} Android · {Math.round(limits.max_ttl / 60)} min per lease</span>
    </footer>
  </Card>
}

function ActivityTable({ panel, state, actions }) {
  if (panel === 'Queue') return <Card>
    <CardHeader><div><CardTitle>Waiting for a device</CardTitle>
      <CardDescription>Queued commands wait for a matching device and an available lease slot.</CardDescription></div></CardHeader>
    <Records name="Queue" headings={['Platform', 'Requested device', 'Holder', 'Waiting since', 'Task']} empty="No one is waiting for a device.">
      {state.waiters.map(w => <TableRow key={w.id}>
        <TableCell>{platform(w.kind)}</TableCell><TableCell>{[w.profile, w.os, w.device].filter(Boolean).join(' ') || 'Any'}</TableCell>
        <TableCell>{w.holder}</TableCell><TableCell>{when(w.since)}</TableCell><TableCell>{w.note || '—'}</TableCell>
      </TableRow>)}
    </Records>
  </Card>
  if (panel === 'History') return <Card>
    <CardHeader><div><CardTitle>Recent leases</CardTitle>
      <CardDescription>The last 20 completed leases. Start and end times are local.</CardDescription></div></CardHeader>
    <Records name="History" headings={['Device', 'Holder', 'Task', 'Started', 'Ended', 'Reason']} empty="No completed leases yet.">
      {state.history.map(h => <TableRow key={h.id}>
        <TableCell>{h.name}</TableCell><TableCell>{h.holder}</TableCell><TableCell>{h.note || '—'}</TableCell>
        <TableCell>{when(h.acquired_at)}</TableCell><TableCell>{when(h.released_at)}</TableCell><TableCell>{h.end_reason || '—'}</TableCell>
      </TableRow>)}
    </Records>
  </Card>
  return <Card>
    <CardHeader><div><CardTitle>Device requests</CardTitle>
      <CardDescription>Approve a request to create a device, or reject it to keep the current pool.</CardDescription></div></CardHeader>
    <Records name="Requests" headings={['Request', 'Device', 'Profile / OS', 'Reason', 'Status', 'Action']} empty="No device requests.">
      {state.requests.map(r => {
        const key = `request-${r.id}`
        return <TableRow key={r.id}>
          <TableCell>#{r.id}</TableCell><TableCell>{r.name}<TypographyMuted>{platform(r.kind)}</TypographyMuted></TableCell>
          <TableCell>{r.profile} / {r.os}</TableCell><TableCell>{r.reason}</TableCell>
          <TableCell><span className={`badge ${r.status === 'failed' ? 'bad' : r.status === 'pending' ? 'held' : ''}`}>{r.status}</span>
            {r.result && r.result !== 'ok' && <TypographyMuted>{r.result}</TypographyMuted>}</TableCell>
          <TableCell>{r.status === 'pending' && <div className="flex gap-2">{['Approve', 'Reject'].map(label =>
            <button key={label} className="btn small" disabled={actions.busy.has(key)}
              onClick={() => actions.run(key, () => api(`requests/${r.id}/${label.toLowerCase()}`, {}))}>{label}</button>)}</div>}</TableCell>
        </TableRow>
      })}
    </Records>
  </Card>
}

function Caches({ active }) {
  const [list, setList] = useState(null)
  const [busy, setBusy] = useState('')
  const [error, setError] = useState('')
  async function load(fresh, item) {
    setBusy(item?.key ?? 'recount')
    setError('')
    try {
      if (item) {
        const path = `caches/${encodeURIComponent(item.key)}/clean`
        let result = await api(path, {})
        if (result.status === 'busy') {
          if (!confirm(`Running now: ${result.processes.join(', ')}. Clean ${item.label} anyway?`)) return
          result = await api(path, { force: true })
        }
        if (result.status !== 'ok') throw new Error(result.error || result.status)
        if (result.errors) setError(`${result.errors} entries could not be removed.`)
      }
      setList(await api(fresh ? 'caches?refresh=1' : 'caches'))
    } catch (e) {
      setError(e.message)
    } finally {
      setBusy('')
    }
  }
  useEffect(() => {
    if (active && !list && !busy && !error) load(false)
  }, [active, list, busy, error])
  if (!active) return null
  return <Card>
    <CardHeader>
      <div><CardTitle>Local caches</CardTitle><CardDescription>Cleaning frees disk space. The next build may take longer.</CardDescription></div>
      <button className="btn" disabled={!!busy} onClick={() => load(true)}>
        <RefreshCw className={busy === 'recount' ? 'animate-spin' : ''} />Recount sizes
      </button>
    </CardHeader>
    {error && <div className="notice" role="alert">{error}</div>}
    <Records name="Caches" headings={['Cache', 'Size', 'Description', 'Action']} empty={busy ? 'Calculating sizes…' : 'No cache data available.'}>
      {(list ?? []).map(c => <TableRow key={c.key}>
        <TableCell>{c.label}</TableCell><TableCell>{c.size == null ? '—' : `${gb(c.size)} GB`}</TableCell><TableCell>{c.note}</TableCell>
        <TableCell><button className="btn small" disabled={!!busy} onClick={() => load(false, c)}>
          {busy === c.key ? 'Cleaning…' : 'Clean'}</button></TableCell>
      </TableRow>)}
    </Records>
  </Card>
}

function Dashboard() {
  const { state, error, refresh } = useRegistry()
  const actions = useActions(refresh)
  const [panel, setPanel] = useState('Devices')
  const syncing = actions.busy.has('sync')
  const counts = state && { Devices: state.devices.length, Queue: state.waiters.length, Requests: state.requests.filter(r => r.status === 'pending').length }
  return <>
    <Header state={state} error={error} />
    <main className="wrap pb-12">
      <div className="flex flex-wrap items-center justify-between gap-4 py-7 sm:py-8">
        <div className="space-y-1.5"><TypographyH1>Device pool</TypographyH1>
          <TypographyMuted>Manage iOS simulators and Android emulators shared by agents on this machine.</TypographyMuted></div>
        <button className="btn primary" disabled={syncing} onClick={() => actions.run('sync', () => api('sync', {}))}>
          <RefreshCw className={syncing ? 'animate-spin' : ''} />{syncing ? 'Scanning…' : 'Rescan devices'}
        </button>
      </div>
      {error && <div className="notice" role="alert">{error} {state && 'Showing the last known state.'}<button onClick={refresh}>Retry</button></div>}
      {actions.message && <div className="notice" role="alert">{actions.message}<button aria-label="Dismiss" onClick={actions.dismiss}><X size={16} /></button></div>}
      {!state && !error && <p role="status" className="flex items-center gap-2"><LoaderCircle className="animate-spin" />Loading devices…</p>}
      {state && <>
        <Summary state={state} />
        <nav className="panels" aria-label="Registry views">{panels.map(([name, Icon]) =>
          <button key={name} aria-current={panel === name ? 'page' : undefined} onClick={() => setPanel(name)}>
            <Icon size={16} />{name}{counts[name] > 0 && <span>{counts[name]}</span>}
          </button>)}</nav>
        <div hidden={panel !== 'Devices'}><Devices state={state} actions={actions} /></div>
        <Caches active={panel === 'Caches'} />
        {panel !== 'Caches' && panel !== 'Devices' && <ActivityTable panel={panel} state={state} actions={actions} />}
      </>}
    </main>
  </>
}

createRoot(document.getElementById('root')).render(<Dashboard />)
