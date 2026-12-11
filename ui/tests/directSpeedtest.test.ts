import { afterEach, describe, expect, it, vi } from 'vitest'
import { measureDirectDownload } from '@/utils/directSpeedtest'

function mockStream(chunkCount: number, chunkBytes = 64 * 1024) {
  const chunk = new Uint8Array(chunkBytes)
  let readCount = 0
  return vi.spyOn(globalThis, 'fetch').mockResolvedValue({
    ok: true,
    status: 200,
    body: {
      getReader: () => ({
        read: async () =>
          readCount++ < chunkCount ? { done: false, value: chunk } : { done: true, value: undefined },
      }),
    },
  } as unknown as Response)
}

describe('measureDirectDownload', () => {
  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('returns mbps, ttfb and received bytes for a completed stream', async () => {
    const spy = mockStream(3)
    try {
      const progress: [number, number][] = []
      const res = await measureDirectDownload('https://node.example.com:19090/_yundu/st/ticket', {
        credentials: 'omit',
        onProgress: (received, mbps) => progress.push([received, mbps]),
      })
      expect(res.receivedBytes).toBe(3 * 64 * 1024)
      expect(res.ttfbMs).toBeGreaterThanOrEqual(1)
      expect(res.mbps).toBeGreaterThan(0)
      expect(progress.length).toBeGreaterThan(0)
      expect(progress[progress.length - 1][0]).toBe(3 * 64 * 1024)
      expect(spy).toHaveBeenCalledWith(
        'https://node.example.com:19090/_yundu/st/ticket',
        expect.objectContaining({ method: 'GET', credentials: 'omit', cache: 'no-store' }),
      )
    } finally {
      spy.mockRestore()
    }
  })

  it('rejects on HTTP error', async () => {
    const spy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValue({ ok: false, status: 403 } as unknown as Response)
    try {
      await expect(measureDirectDownload('https://node.example.com/x')).rejects.toThrow('HTTP 403')
    } finally {
      spy.mockRestore()
    }
  })

  it('rejects when the caller aborts before the stream finishes', async () => {
    const spy = vi.spyOn(globalThis, 'fetch').mockImplementation((_url, init) => {
      return new Promise((_resolve, reject) => {
        init?.signal?.addEventListener('abort', () =>
          reject(new DOMException('The operation was aborted', 'AbortError')),
        )
      })
    })
    try {
      const ctrl = new AbortController()
      const pending = measureDirectDownload('https://node.example.com/x', { signal: ctrl.signal })
      ctrl.abort('stopped')
      await expect(pending).rejects.toBeTruthy()
    } finally {
      spy.mockRestore()
    }
  })
})
