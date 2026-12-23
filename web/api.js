import { useCallback, useEffect, useRef, useState } from 'react'

export async function api(path, body, signal) {
  const response = await fetch('/api/' + path, body === undefined ? { signal } : {
    method: 'POST', headers: { 'X-Devlease': '1', 'Content-Type': 'application/json' },
    body: JSON.stringify(body), signal,
  })
  const result = await response.json()
  if (!response.ok || result.status === 'failed') {
    throw new Error(result.error || result.result || response.statusText)
  }
  return result
}

// Only one read at a time. If an action finishes mid-read, discard that old snapshot
// and do one fresh read, even when several buttons completed together.
export function useRegistry() {
  const [state, setState] = useState(null)
  const [error, setError] = useState('')
  const refresh = useRef(null)
  useEffect(() => {
    let timer, loading = false, queued = false, stopped = false
    async function read() {
      clearTimeout(timer)
      if (stopped || document.hidden) return
      if (loading) { queued = true; return }
      loading = true
      try {
        const next = await api('state', undefined, AbortSignal.timeout(15000))
        if (!queued && !stopped) {
          // Keep the clock anchor with the snapshot, even while a row is filtered out.
          next.receivedAt = performance.now()
          setState(next)
          setError('')
        }
      } catch (e) {
        if (!queued && !stopped) setError(`Could not refresh the registry: ${e.message}`)
      } finally {
        loading = false
        if (!stopped && !document.hidden) timer = setTimeout(read, queued ? 0 : 3000)
        queued = false
      }
    }
    refresh.current = read
    document.addEventListener('visibilitychange', read)
    read()
    return () => {
      stopped = true
      document.removeEventListener('visibilitychange', read)
      clearTimeout(timer)
    }
  }, [])
  return { state, error, refresh: useCallback(() => refresh.current(), []) }
}

export function useActions(refresh) {
  const [busy, setBusy] = useState(new Set())
  const [notice, setNotice] = useState(null)
  const run = useCallback(async (key, action) => {
    setBusy(keys => new Set(keys).add(key))
    setNotice(null)
    try {
      const result = await action()
      if (result?.cleanup_pending) {
        setNotice({ failed: true, message: result.cleanup_error || 'Shutdown pending. The device is still reserved.' })
      } else if (result?.message) setNotice({ failed: false, message: result.message })
    } catch (e) {
      setNotice({ failed: true, message: e.message })
    } finally {
      setBusy(keys => {
        const next = new Set(keys)
        next.delete(key)
        return next
      })
      refresh()
    }
  }, [refresh])
  return { busy, run, ...notice, dismiss: () => setNotice(null) }
}
