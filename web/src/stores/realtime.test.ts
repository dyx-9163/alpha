import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'

const apiGetMock = vi.hoisted(() => vi.fn())

vi.mock('../api/client', () => ({
  apiGet: apiGetMock,
  apiPost: vi.fn(),
  asArray: <T>(value: unknown): T[] => Array.isArray(value) ? value as T[] : [],
  eventStreamUrl: () => '/api/v2/events'
}))

import { applyRealtimeStatusToAppInstance, type StatusSnapshot, useRealtimeStore } from './realtime'
import { applyRealtimeStatusToServer } from '../servers/realtimeStatus'
import type { ServerRecord } from '../servers/types'

const key = 'app.instance:instance-1'
const canonicalServer: ServerRecord = {
  id: 'server-9',
  name: 'Primary',
  host: '10.0.0.9',
  port: 22,
  username: 'root',
  authType: 'password',
  status: 'available',
  lastError: '',
  updatedAt: '2026-08-03T09:59:59Z'
}

describe('realtime status snapshots', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    apiGetMock.mockReset()
  })

  it('ignores a retired server’s status and metadata when replacement keeps the instance ID', () => {
    const instance = { id: 'instance-1', serverId: 'target', status: 'running', metadata: '{"endpoint":"new"}' }
    const stale = snapshot({ serverId: 'source', status: 'failed', payload: { details: { endpoint: 'old' } } })
    expect(applyRealtimeStatusToAppInstance(instance, stale)).toBe(instance)
  })

  it.each([
    ['target', 'target'],
    ['target', undefined],
    [undefined, 'target']
  ])('keeps real failures and legacy statuses for instance server %s and snapshot server %s', (serverId, snapshotServerId) => {
    const instance = { id: 'instance-1', serverId, status: 'running' }
    const failed = snapshot({ serverId: snapshotServerId, status: 'failed' })
    expect(applyRealtimeStatusToAppInstance(instance, failed).status).toBe('failed')
  })

  it('accepts a replacement server’s reset version and rejects a delayed response for its predecessor', async () => {
    const store = useRealtimeStore()
    const retired = snapshot({ serverId: 'source', status: 'failed', version: 74 })
    store.applyStatusSnapshot(retired)
    store.applyEvent({
      type: 'status.updated', resource: 'app.instance', resourceId: 'instance-1',
      serverId: 'target', status: 'running', version: 1, collectedAt: '2026-07-10T10:01:00Z'
    })
    apiGetMock.mockResolvedValueOnce({ items: [retired] })
    await store.loadStatusSnapshots()
    expect(store.appInstanceSnapshot('instance-1')).toMatchObject({ serverId: 'target', status: 'running', version: 1 })
  })

  it('retains the cache and success markers when loading fails', async () => {
    const store = useRealtimeStore()
    const cached = snapshot({ status: 'running', version: 2 })
    store.statusSnapshotsByKey = { [key]: cached }
    store.statusRevision = 7
    store.snapshotsLoadedAt = 123
    apiGetMock.mockRejectedValueOnce(new Error('network unavailable'))

    await expect(store.loadStatusSnapshots()).resolves.toBe(false)

    expect(store.statusSnapshotsByKey).toEqual({ [key]: cached })
    expect(store.statusRevision).toBe(7)
    expect(store.snapshotsLoadedAt).toBe(123)
  })

  it.each([
    ['null response', null],
    ['missing items', {}],
    ['null items', { items: null }],
    ['empty items', { items: [] }]
  ])('treats a successful %s as a non-destructive load', async (_name, response) => {
    const store = useRealtimeStore()
    const cached = snapshot({ status: 'running', version: 2 })
    store.statusSnapshotsByKey = { [key]: cached }
    const cacheBeforeLoad = store.statusSnapshotsByKey
    store.statusRevision = 7
    store.snapshotsLoadedAt = 123
    apiGetMock.mockResolvedValueOnce(response)

    await expect(store.loadStatusSnapshots()).resolves.toBe(true)

    expect(store.statusSnapshotsByKey).toBe(cacheBeforeLoad)
    expect(store.statusSnapshotsByKey).toEqual({ [key]: cached })
    expect(store.statusRevision).toBe(7)
    expect(store.snapshotsLoadedAt).toBeGreaterThan(123)
  })

  it('keeps a higher version even when an older GET snapshot has a later timestamp', async () => {
    const store = useRealtimeStore()
    store.applyStatusSnapshot(snapshot({ status: 'healthy', version: 3, collectedAt: '2026-07-10T10:00:00Z' }))
    apiGetMock.mockResolvedValueOnce({
      items: [snapshot({ status: 'stale', version: 2, collectedAt: '2026-07-10T11:00:00Z' })]
    })

    await expect(store.loadStatusSnapshots()).resolves.toBe(true)

    expect(store.statusSnapshotsByKey[key]?.status).toBe('healthy')
    expect(store.statusSnapshotsByKey[key]?.version).toBe(3)
  })

  it('uses collectedAt and updatedAt to reject out-of-order snapshots with the same version', async () => {
    const store = useRealtimeStore()
    store.applyStatusSnapshot(snapshot({
      status: 'newest',
      version: 4,
      collectedAt: '2026-07-10T11:00:00Z',
      updatedAt: '2026-07-10T11:00:01Z'
    }))
    store.applyStatusSnapshot(snapshot({
      status: 'older-collection',
      version: 4,
      collectedAt: '2026-07-10T10:59:59Z',
      updatedAt: '2026-07-10T11:00:02Z'
    }))
    store.applyStatusSnapshot(snapshot({
      status: 'older-update',
      version: 4,
      collectedAt: '2026-07-10T11:00:00Z',
      updatedAt: '2026-07-10T10:59:59Z'
    }))

    expect(store.statusSnapshotsByKey[key]?.status).toBe('newest')
    expect(store.statusRevision).toBe(1)
  })

  it('accepts a newer updatedAt when version and collectedAt are equal', () => {
    const store = useRealtimeStore()
    store.applyStatusSnapshot(snapshot({
      status: 'before-update',
      version: 5,
      collectedAt: '2026-07-10T11:00:00Z',
      updatedAt: '2026-07-10T11:00:01Z'
    }))
    store.applyStatusSnapshot(snapshot({
      status: 'after-update',
      version: 5,
      collectedAt: '2026-07-10T11:00:00Z',
      updatedAt: '2026-07-10T11:00:02Z'
    }))

    expect(store.statusSnapshotsByKey[key]?.status).toBe('after-update')
    expect(store.statusRevision).toBe(2)
  })

  it('does not substitute updatedAt for a missing collectedAt', () => {
    const store = useRealtimeStore()
    store.applyStatusSnapshot(snapshot({
      status: 'has-collection-time',
      version: 5,
      collectedAt: '2026-07-10T11:00:00Z',
      updatedAt: '2026-07-10T11:00:01Z'
    }))
    store.applyStatusSnapshot(snapshot({
      status: 'missing-collection-time',
      version: 5,
      collectedAt: undefined,
      updatedAt: '2026-07-10T12:00:00Z'
    }))

    expect(store.statusSnapshotsByKey[key]?.status).toBe('has-collection-time')
    expect(store.statusRevision).toBe(1)
  })

  it('prefers a present collectedAt over a missing or invalid collectedAt', () => {
    const store = useRealtimeStore()
    store.applyStatusSnapshot(snapshot({
      status: 'missing-collection-time',
      version: 5,
      collectedAt: undefined,
      updatedAt: '2026-07-10T12:00:00Z'
    }))
    store.applyStatusSnapshot(snapshot({
      status: 'invalid-collection-time',
      version: 5,
      collectedAt: 'not-a-timestamp',
      updatedAt: '2026-07-10T13:00:00Z'
    }))
    store.applyStatusSnapshot(snapshot({
      status: 'has-collection-time',
      version: 5,
      collectedAt: '2026-07-10T09:00:00Z',
      updatedAt: '2026-07-10T09:00:01Z'
    }))

    expect(store.statusSnapshotsByKey[key]?.status).toBe('has-collection-time')
    expect(store.statusRevision).toBe(3)
  })

  it('does not replace a snapshot with identical freshness', () => {
    const store = useRealtimeStore()
    store.applyStatusSnapshot(snapshot({ status: 'accepted' }))
    const accepted = store.statusSnapshotsByKey[key]

    store.applyStatusSnapshot(snapshot({ status: 'same-freshness' }))

    expect(store.statusSnapshotsByKey[key]).toBe(accepted)
    expect(store.statusSnapshotsByKey[key]?.status).toBe('accepted')
    expect(store.statusRevision).toBe(1)
  })

  it('treats non-finite versions as zero', () => {
    const store = useRealtimeStore()
    store.applyStatusSnapshot(snapshot({
      status: 'finite-version',
      version: 1,
      collectedAt: '2026-07-10T09:00:00Z'
    }))
    store.applyStatusSnapshot(snapshot({
      status: 'non-finite-version',
      version: Number.NaN,
      collectedAt: '2026-07-10T12:00:00Z'
    }))

    expect(store.statusSnapshotsByKey[key]?.status).toBe('finite-version')
    expect(store.statusRevision).toBe(1)
  })

  it('merges successful GET and SSE snapshots without dropping unrelated cache entries', async () => {
    const store = useRealtimeStore()
    const dockerKey = 'docker.summary:server-1'
    store.statusSnapshotsByKey = {
      [dockerKey]: {
        scope: 'docker.summary',
        resourceId: 'server-1',
        status: 'available',
        version: 1,
        collectedAt: '2026-07-10T09:00:00Z'
      }
    }
    apiGetMock.mockResolvedValueOnce({
      items: [snapshot({ status: 'starting', version: 1, collectedAt: '2026-07-10T10:00:00Z' })]
    })

    await expect(store.loadStatusSnapshots()).resolves.toBe(true)
    store.applyStatusSnapshot(snapshot({ status: 'running', version: 1, collectedAt: '2026-07-10T10:00:01Z' }))

    expect(store.statusSnapshotsByKey[dockerKey]?.status).toBe('available')
    expect(store.statusSnapshotsByKey[key]?.status).toBe('running')
    expect(store.statusSnapshots).toHaveLength(2)
    expect(store.snapshotsLoadedAt).toBeGreaterThan(0)
  })

  it('increments statusRevision once when one GET accepts multiple snapshots', async () => {
    const store = useRealtimeStore()
    apiGetMock.mockResolvedValueOnce({
      items: [
        snapshot({ status: 'running' }),
        {
          scope: 'docker.summary',
          resourceId: 'server-1',
          status: 'available',
          version: 3,
          collectedAt: '2026-07-10T12:00:00Z',
          updatedAt: '2026-07-10T12:00:01Z'
        }
      ]
    })

    await expect(store.loadStatusSnapshots()).resolves.toBe(true)

    expect(store.statusSnapshots).toHaveLength(2)
    expect(store.statusRevision).toBe(1)
  })

  it('builds a snapshot from the collector status event envelope', () => {
    const store = useRealtimeStore()

    store.applyEvent({
      id: 'event-1',
      type: 'status.docker.summary.updated',
      resource: 'docker.summary',
      resourceId: 'server-9',
      serverId: 'server-9',
      status: 'available',
      version: 12,
      collectedAt: '2026-07-10T12:00:00Z',
      createdAt: '2026-07-10T12:00:02Z',
      payload: {
        scope: 'docker.summary',
        resourceId: 'server-9',
        serverId: 'server-9',
        status: 'available',
        payload: { running: 3, stopped: 1 },
        lastError: '',
        version: 12,
        collectedAt: '2026-07-10T12:00:00Z',
        updatedAt: '2026-07-10T12:00:01Z',
        changed: true
      }
    })

    expect(store.dockerSummarySnapshot('server-9')).toEqual({
      scope: 'docker.summary',
      resourceId: 'server-9',
      serverId: 'server-9',
      status: 'available',
      payload: { running: 3, stopped: 1 },
      lastError: '',
      version: 12,
      collectedAt: '2026-07-10T12:00:00Z',
      updatedAt: '2026-07-10T12:00:01Z'
    })
    expect(store.statusRevision).toBe(1)
    expect(store.revision).toBe(1)
  })

  it('indexes a server status event by server id', () => {
    const store = useRealtimeStore()

    store.applyEvent({
      type: 'status.server.updated',
      resource: 'server',
      resourceId: 'server-9',
      serverId: 'server-9',
      status: 'failed',
      version: 4,
      collectedAt: '2026-08-03T10:00:00Z',
      payload: {
        scope: 'server', resourceId: 'server-9', serverId: 'server-9',
        status: 'failed', lastError: 'connection refused', version: 4,
        collectedAt: '2026-08-03T10:00:00Z', updatedAt: '2026-08-03T10:00:01Z',
        payload: { status: 'failed' }
      }
    })

    expect(store.serverSnapshot('server-9')?.status).toBe('failed')
  })

  it.each([
    ['status', { status: { state: 'failed' }, lastError: '' }],
    ['lastError', { status: 'failed', lastError: { message: 'connection refused' } }]
  ])('rejects a server SSE snapshot with non-string %s before it reaches a server row', (_field, malformed) => {
    const store = useRealtimeStore()

    store.applyEvent({
      type: 'status.server.updated',
      resource: 'server',
      resourceId: 'server-9',
      version: 4,
      collectedAt: '2026-08-03T10:00:00Z',
      payload: {
        scope: 'server',
        resourceId: 'server-9',
        version: 4,
        collectedAt: '2026-08-03T10:00:00Z',
        ...malformed
      }
    } as unknown as Parameters<typeof store.applyEvent>[0])

    expect(store.serverSnapshot('server-9')).toBeUndefined()
    expect(applyRealtimeStatusToServer(canonicalServer, store.serverSnapshot('server-9'))).toBe(canonicalServer)
  })

  it.each([
    ['status', { status: { state: 'failed' }, lastError: '' }],
    ['lastError', { status: 'failed', lastError: ['connection refused'] }]
  ])('rejects a server snapshot GET item with non-string %s before it reaches a server row', async (_field, malformed) => {
    const store = useRealtimeStore()
    apiGetMock.mockResolvedValueOnce({
      items: [{
        scope: 'server',
        resourceId: 'server-9',
        version: 4,
        collectedAt: '2026-08-03T10:00:00Z',
        ...malformed
      }]
    })

    await expect(store.loadStatusSnapshots()).resolves.toBe(true)

    expect(store.serverSnapshot('server-9')).toBeUndefined()
    expect(applyRealtimeStatusToServer(canonicalServer, store.serverSnapshot('server-9'))).toBe(canonicalServer)
  })

  it('coalesces realtime gaps and reloads persisted snapshots again after an in-flight recovery', async () => {
    const store = useRealtimeStore()
    store.status = 'connected'
    const first = deferred<{ items: StatusSnapshot[] }>()
    const followUp = deferred<{ items: StatusSnapshot[] }>()
    apiGetMock.mockReturnValueOnce(first.promise).mockReturnValueOnce(followUp.promise)

    store.applyEvent({ type: 'realtime.gap' })
    store.applyEvent({ type: 'realtime.gap' })
    store.applyEvent({ type: 'realtime.gap' })

    expect(apiGetMock).toHaveBeenCalledTimes(1)
    first.resolve({ items: [] })
    await vi.waitFor(() => expect(apiGetMock).toHaveBeenCalledTimes(2))
    followUp.resolve({
      items: [{
        scope: 'server',
        resourceId: 'server-9',
        status: 'failed',
        lastError: 'connection refused',
        version: 9,
        collectedAt: '2026-08-03T10:00:30Z'
      }]
    })
    await vi.waitFor(() => expect(store.serverSnapshot('server-9')?.version).toBe(9))

    expect(applyRealtimeStatusToServer(canonicalServer, store.serverSnapshot('server-9'))).toEqual({
      ...canonicalServer,
      status: 'failed',
      lastError: 'connection refused'
    })
  })

  it('retries a failed realtime gap recovery until the persisted server snapshot converges', async () => {
    vi.useFakeTimers()
    try {
      const store = useRealtimeStore()
      store.status = 'connected'
      apiGetMock
        .mockRejectedValueOnce(new Error('temporary snapshot failure'))
        .mockResolvedValueOnce({
          items: [{
            scope: 'server',
            resourceId: 'server-9',
            status: 'failed',
            lastError: 'connection refused',
            version: 10,
            collectedAt: '2026-08-03T10:00:45Z'
          }]
        })

      store.applyEvent({ type: 'realtime.gap' })
      await Promise.resolve()
      await Promise.resolve()

      expect(apiGetMock).toHaveBeenCalledTimes(1)
      expect(store.serverSnapshot('server-9')).toBeUndefined()

      await vi.runOnlyPendingTimersAsync()

      expect(apiGetMock).toHaveBeenCalledTimes(2)
      expect(applyRealtimeStatusToServer(canonicalServer, store.serverSnapshot('server-9'))).toEqual({
        ...canonicalServer,
        status: 'failed',
        lastError: 'connection refused'
      })
    } finally {
      vi.clearAllTimers()
      vi.useRealTimers()
    }
  })

  it('disconnect cancels a scheduled realtime gap recovery retry', async () => {
    vi.useFakeTimers()
    try {
      const store = useRealtimeStore()
      store.status = 'connected'
      apiGetMock.mockRejectedValueOnce(new Error('temporary snapshot failure'))

      store.applyEvent({ type: 'realtime.gap' })
      await Promise.resolve()
      await Promise.resolve()
      await Promise.resolve()
      await Promise.resolve()

      expect(vi.getTimerCount()).toBe(1)
      store.disconnect()
      expect(vi.getTimerCount()).toBe(0)

      await vi.runAllTimersAsync()

      expect(apiGetMock).toHaveBeenCalledTimes(1)
      expect(store.status).toBe('disconnected')
    } finally {
      vi.clearAllTimers()
      vi.useRealTimers()
    }
  })

  it('disconnect prevents an in-flight realtime gap recovery from mutating snapshots', async () => {
    const store = useRealtimeStore()
    store.status = 'connected'
    const pending = deferred<{ items: StatusSnapshot[] }>()
    apiGetMock.mockReturnValueOnce(pending.promise)

    store.applyEvent({ type: 'realtime.gap' })
    store.disconnect()
    pending.resolve({
      items: [{
        scope: 'server',
        resourceId: 'server-9',
        status: 'failed',
        lastError: 'connection refused',
        version: 10,
        collectedAt: '2026-08-03T10:00:45Z'
      }]
    })
    await Promise.resolve()
    await Promise.resolve()

    expect(store.serverSnapshot('server-9')).toBeUndefined()
    expect(store.status).toBe('disconnected')
  })

  it('does not let an older in-flight GET overwrite a newer SSE snapshot', async () => {
    const store = useRealtimeStore()
    const older = deferred<{ items: StatusSnapshot[] }>()
    apiGetMock.mockReturnValueOnce(older.promise)

    const load = store.loadStatusSnapshots()
    store.applyEvent({
      type: 'status.app.instance.updated',
      resource: 'app.instance',
      resourceId: 'instance-1',
      version: 9,
      collectedAt: '2026-07-10T12:00:00Z',
      payload: {
        scope: 'app.instance',
        resourceId: 'instance-1',
        status: 'newer-sse',
        payload: {},
        version: 9,
        collectedAt: '2026-07-10T12:00:00Z',
        updatedAt: '2026-07-10T12:00:01Z'
      }
    })
    older.resolve({
      items: [snapshot({ status: 'older-get', version: 8, collectedAt: '2026-07-10T12:01:00Z' })]
    })

    await expect(load).resolves.toBe(true)
    expect(store.statusSnapshotsByKey[key]?.status).toBe('newer-sse')
    expect(store.statusSnapshotsByKey[key]?.version).toBe(9)
    expect(store.statusRevision).toBe(1)
  })

  it('does not regress when concurrent loads resolve newest first', async () => {
    const store = useRealtimeStore()
    const older = deferred<{ items: StatusSnapshot[] }>()
    const newer = deferred<{ items: StatusSnapshot[] }>()
    apiGetMock.mockReturnValueOnce(older.promise).mockReturnValueOnce(newer.promise)

    const firstLoad = store.loadStatusSnapshots()
    const secondLoad = store.loadStatusSnapshots()
    newer.resolve({ items: [snapshot({ status: 'newer', version: 8, collectedAt: '2026-07-10T12:00:00Z' })] })
    await expect(secondLoad).resolves.toBe(true)
    older.resolve({ items: [snapshot({ status: 'older', version: 7, collectedAt: '2026-07-10T12:01:00Z' })] })
    await expect(firstLoad).resolves.toBe(true)

    expect(store.statusSnapshotsByKey[key]?.status).toBe('newer')
    expect(store.statusSnapshotsByKey[key]?.version).toBe(8)
  })
})

function snapshot(overrides: Partial<StatusSnapshot> = {}): StatusSnapshot {
  return {
    scope: 'app.instance',
    resourceId: 'instance-1',
    status: 'unknown',
    version: 1,
    collectedAt: '2026-07-10T10:00:00Z',
    updatedAt: '2026-07-10T10:00:01Z',
    ...overrides
  }
}

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((resolvePromise, rejectPromise) => {
    resolve = resolvePromise
    reject = rejectPromise
  })
  return { promise, resolve, reject }
}
