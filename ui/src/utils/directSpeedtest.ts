// Browser-to-node direct speed test, adapted from the admin SpeedtestDrawer's
// direct mode (runDirectFetchRow). Downloads the test stream, measures TTFB
// and single-thread download speed with a warm-up window so TCP slow-start
// does not dominate the result. The result is shown locally only; nothing is
// reported back to the server.

export interface DirectSpeedtestResult {
  mbps: number
  ttfbMs: number
  receivedBytes: number
}

export interface DirectSpeedtestOptions {
  /** Fetch credentials. Master (same-origin) uses 'same-origin'; edge-node ticket URLs use 'omit'. */
  credentials?: RequestCredentials
  /** AbortSignal from the caller (e.g. a Stop button). Aborting rejects. */
  signal?: AbortSignal
  /** Read window cap. Defaults to 5000 ms, matching the admin drawer. */
  maxDurationMs?: number
  /** Called as chunks arrive with the running totals. */
  onProgress?: (receivedBytes: number, mbps: number) => void
}

export async function measureDirectDownload(
  streamUrl: string,
  opts: DirectSpeedtestOptions = {},
): Promise<DirectSpeedtestResult> {
  const maxDurationMs = opts.maxDurationMs ?? 5000
  const ctrl = new AbortController()
  const onCallerAbort = () => ctrl.abort(opts.signal?.reason ?? 'stopped')
  if (opts.signal) {
    if (opts.signal.aborted) ctrl.abort(opts.signal.reason)
    else opts.signal.addEventListener('abort', onCallerAbort, { once: true })
  }
  const timeoutId = window.setTimeout(() => ctrl.abort('duration_reached'), maxDurationMs + 2500)
  try {
    const startAt = performance.now()
    const resp = await fetch(streamUrl, {
      method: 'GET',
      cache: 'no-store',
      credentials: opts.credentials ?? 'omit',
      signal: ctrl.signal,
    })
    if (!resp.ok) throw new Error(`HTTP ${resp.status}`)
    const ttfbMs = Math.max(1, Math.round(performance.now() - startAt))
    if (!resp.body) throw new Error('浏览器不支持流式读取')
    const reader = resp.body.getReader()
    const streamStart = performance.now()
    let warmAt = 0
    let warmBytes = 0
    let received = 0
    let mbps = 0
    try {
      while (true) {
        const elapsed = performance.now() - streamStart
        if (elapsed >= maxDurationMs) {
          ctrl.abort('duration_reached')
          break
        }
        const { done, value } = await reader.read()
        if (done) break
        if (value) {
          received += value.byteLength
          const now = performance.now()
          if (warmAt === 0 && now - streamStart >= 700) {
            warmAt = now
            warmBytes = received
          }
          const measureMs = warmAt > 0 && now - warmAt >= 300 ? now - warmAt : Math.max(10, now - streamStart)
          const measureBytes = warmAt > 0 && now - warmAt >= 300 ? received - warmBytes : received
          mbps = Math.round(((measureBytes * 8) / (measureMs * 1000)) * 10) / 10
          opts.onProgress?.(received, mbps)
        }
      }
    } catch (err) {
      // A duration abort with bytes already received still yields a result;
      // anything else (including a caller Stop) rejects.
      if (received <= 0 || ctrl.signal.reason !== 'duration_reached') throw err
    }
    if (received <= 0 || ttfbMs <= 0) throw new Error('未收到测速数据字节')
    const endAt = performance.now()
    const totalElapsed = Math.max(10, endAt - (warmAt > 0 && endAt - warmAt >= 400 ? warmAt : streamStart))
    const countedBytes = warmAt > 0 && endAt - warmAt >= 400 ? received - warmBytes : received
    mbps = Math.round(((countedBytes * 8) / (totalElapsed * 1000)) * 10) / 10
    return { mbps, ttfbMs, receivedBytes: received }
  } finally {
    if (opts.signal) opts.signal.removeEventListener('abort', onCallerAbort)
    window.clearTimeout(timeoutId)
  }
}
