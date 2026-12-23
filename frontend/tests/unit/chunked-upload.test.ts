import { afterEach, describe, expect, it, vi } from 'vitest'
import { createHash } from 'node:crypto'
import { ApiError, type RequestOptions } from '../../src/api/client'
import { cancelChunkedUpload, fileKey, hashFile, sleep, uploadInChunks, type ChunkSession, type UploadProgress } from '../../src/lib/chunked-upload'

const md5 = (data: Uint8Array) => createHash('md5').update(data).digest('hex')
const bytes = (size: number): Uint8Array<ArrayBuffer> => {
  const data = new Uint8Array(new ArrayBuffer(size))
  for (let i = 0; i < size; i++) data[i] = i % 251
  return data
}
const idOf = (n: number) => n.toString(16).padStart(32, '0')
const storageKey = 'gostream:chunked-uploads:v1:7'

class MemoryStorage {
  items = new Map<string, string>()
  getItem(key: string) { return this.items.get(key) ?? null }
  setItem(key: string, value: string) { this.items.set(key, value) }
  removeItem(key: string) { this.items.delete(key) }
  saved() { return JSON.parse(this.items.get(storageKey) ?? '{}') }
}

// fakeServer answers the chunked upload API like the Go handlers do, for chunks of chunkSize bytes.
// fail queues errors for the calls whose "METHOD path" starts with match; block makes chunk uploads
// wait until their request is cancelled, as fetch does.
function fakeServer(chunkSize = 4) {
  const sessions = new Map<string, { info: ChunkSession; chunks: Map<number, Uint8Array> }>()
  const failures: { match: string; errors: ApiError[] }[] = []
  const server = {
    calls: [] as string[], sessions, inFlight: 0, maxInFlight: 0, block: false,
    // direct sends the chunks to a storage: the API only hands out addresses, and storageAnswers holds the
    // answers of the storage that are not 200 (0 for a connection that breaks).
    direct: false, addresses: 0, puts: [] as { url: string; headers: Headers; credentials?: string }[], storageAnswers: [] as number[],
    chunkSignals: [] as AbortSignal[],
    onPut: undefined as ((stored: { info: ChunkSession; chunks: Map<number, Uint8Array> }) => void) | undefined,
    fail(match: string, ...errors: ApiError[]) { failures.push({ match, errors }) },
    // add stores a session with some chunks of data already received.
    add(data: Uint8Array, received: number[], n = 100): ChunkSession {
      const info: ChunkSession = { session_id: idOf(n), filename: 'demo.mp4', size: data.length, chunk_size: chunkSize,
        chunks: Math.ceil(data.length / chunkSize), md5: md5(data), received: [...received], state: 'uploading',
        expires_at: new Date(Date.now() + 86_400_000).toISOString(), ...(server.direct ? { direct: true } : {}) }
      sessions.set(info.session_id, { info, chunks: new Map(received.map(i => [i, data.slice(i * chunkSize, (i + 1) * chunkSize)])) })
      return info
    },
    // store is what fetch does in direct mode: the storage checks the address and the MD5 of the chunk.
    async store(url: string, init: RequestInit): Promise<Response> {
      server.puts.push({ url, headers: new Headers(init.headers), credentials: init.credentials })
      init.signal?.throwIfAborted()
      const [, id, index] = url.match(/^\/bucket\/([0-9a-f]{32})\/(\d+)\?signature=\d+$/)!
      if (server.block) await new Promise((_, reject) => init.signal!.addEventListener('abort', () => reject(init.signal!.reason)))
      const answer = server.storageAnswers.shift()
      if (answer === 0) throw new TypeError('Failed to fetch')
      if (answer) return new Response('<Error/>', { status: answer })
      const stored = sessions.get(id)!, data = new Uint8Array(init.body as ArrayBuffer)
      if (Buffer.from(md5(data), 'hex').toString('base64') !== new Headers(init.headers).get('Content-MD5')) return new Response('<Error/>', { status: 400 })
      stored.chunks.set(Number(index), data)
      if (!stored.info.received.includes(Number(index))) stored.info.received = [...stored.info.received, Number(index)].sort((a, b) => a - b)
      return new Response(null, { status: 200 })
    },
    joined(id: string) {
      const stored = sessions.get(id)!
      return Uint8Array.from([...stored.chunks.entries()].sort(([a], [b]) => a - b).flatMap(([, chunk]) => [...chunk]))
    },
    async call<T>(path: string, options: RequestOptions = {}): Promise<T> {
      const method = options.method || 'GET', key = `${method} ${path}`
      server.calls.push(key)
      options.signal?.throwIfAborted()
      const failure = failures.find(f => key.startsWith(f.match) && f.errors.length)
      if (failure) throw failure.errors.shift()
      if (key === 'POST /uploads/sessions') {
        const body = options.body as { filename: string; size: number; md5: string }
        const info = server.add(new Uint8Array(0), [], sessions.size + 1)
        Object.assign(info, { filename: body.filename, size: body.size, md5: body.md5, chunks: Math.ceil(body.size / chunkSize) })
        return structuredClone(info) as T
      }
      const match = path.match(/^\/uploads\/sessions\/([0-9a-f]{32})(?:\/chunks\/(\d+)|\/(complete)|\/parts\/(\d+))?$/)
      const stored = match ? sessions.get(match[1]) : undefined
      if (!match || !stored) throw new ApiError('上传会话不存在或已过期', 404)
      const { info } = stored
      if (match[4] !== undefined) {
        if (info.state !== 'uploading') throw new ApiError('这个上传已经开始合并或已经完成，不能再改动', 409)
        return { url: `/bucket/${info.session_id}/${match[4]}?signature=${++server.addresses}`, content_md5: Buffer.from((options.body as { md5: string }).md5, 'hex').toString('base64') } as T
      }
      if (match[2] !== undefined) {
        const index = Number(match[2])
        server.chunkSignals.push(options.signal!)
        server.inFlight++; server.maxInFlight = Math.max(server.maxInFlight, server.inFlight)
        try {
          if (server.block) await new Promise((_, reject) => options.signal!.addEventListener('abort', () => reject(options.signal!.reason)))
          await new Promise(resolve => setTimeout(resolve, 1))
          server.onPut?.(stored)
          if (info.state !== 'uploading') throw new ApiError('这个上传已经开始合并或已经完成，不能再改动', 409)
          const data = new Uint8Array(options.body as ArrayBuffer)
          if (md5(data) !== options.headers?.['X-Chunk-MD5']) throw new ApiError('分片内容和 X-Chunk-MD5 对不上，请重传这一片', 400)
          stored.chunks.set(index, data)
          if (!info.received.includes(index)) info.received = [...info.received, index].sort((a, b) => a - b)
          return null as T
        } finally { server.inFlight-- }
      }
      if (match[3]) {
        if (info.received.length !== info.chunks) throw new ApiError('还有分片没传完，传完再合并', 409)
        if (md5(server.joined(info.session_id)) !== info.md5) { sessions.delete(info.session_id); throw new ApiError('合并出来的文件和创建上传时给的大小或 MD5 对不上，请重新上传', 400) }
        info.state = 'completed'
        return { filename: info.filename, saved_name: `${info.session_id}.mp4`, size: info.size, play_url: `/media/videos/${info.session_id}.mp4` } as T
      }
      if (method === 'DELETE') { sessions.delete(info.session_id); return null as T }
      return structuredClone(info) as T
    },
  }
  return server
}

// run uploads file through server, recording the waits and the progress.
function setup(server: ReturnType<typeof fakeServer>, storage: MemoryStorage | null = new MemoryStorage()) {
  const waits: number[] = [], progress: UploadProgress[] = [], controller = new AbortController()
  let afterWait: (() => void) | undefined
  const options = {
    call: server.call, userId: 7, signal: controller.signal, storage,
    onProgress: (value: UploadProgress) => { progress.push(value) },
    wait: async (ms: number, signal: AbortSignal) => { waits.push(ms); signal.throwIfAborted(); afterWait?.() },
  }
  return { options, waits, progress, controller, storage, setAfterWait: (hook: () => void) => { afterWait = hook } }
}

const demo = (data: Uint8Array<ArrayBuffer>) => new File([data], 'demo.mp4', { type: 'video/mp4', lastModified: 1_000 })

describe('chunked upload', () => {
  it('hashes the file, uploads its chunks three at a time and merges them', async () => {
    const server = fakeServer(), data = bytes(38), file = demo(data)
    const { options, progress, storage } = setup(server)
    let savedDuringUpload: unknown
    const merged = await uploadInChunks(file, { ...options, onSession: () => { savedDuringUpload = storage!.saved()[fileKey(file)] } })
    const id = idOf(1)
    expect(merged).toEqual({ filename: 'demo.mp4', saved_name: `${id}.mp4`, size: 38, play_url: `/media/videos/${id}.mp4` })
    // The session gets the file's MD5; every chunk is sent once, and they add up to the file.
    expect(server.calls[0]).toBe('POST /uploads/sessions')
    expect(server.sessions.get(id)!.info.md5).toBe(md5(data))
    expect(server.calls.filter(call => call.startsWith('PUT')).sort()).toEqual([...Array(10).keys()].map(i => `PUT /uploads/sessions/${id}/chunks/${i}`).sort())
    expect(server.calls.at(-1)).toBe(`POST /uploads/sessions/${id}/complete`)
    expect(server.joined(id)).toEqual(data)
    expect(server.maxInFlight).toBe(3)
    // The progress goes from hashing through uploading to merging, never backwards within a phase.
    expect(progress[0].phase).toBe('hashing')
    const uploading = progress.filter(p => p.phase === 'uploading').map(p => p.loaded)
    expect(uploading[0]).toBe(0); expect(uploading.at(-1)).toBe(38); expect(uploading).toEqual([...uploading].sort((a, b) => a - b))
    expect(progress.at(-1)).toEqual({ phase: 'merging', loaded: 38, total: 38 })
    // The session was remembered while uploading and forgotten once merged.
    expect(savedDuringUpload).toMatchObject({ id, md5: md5(data) })
    expect(storage!.items.has(storageKey)).toBe(false)
  })

  it('resumes from the chunks the server already has, without hashing the file again', async () => {
    const server = fakeServer(), data = bytes(38), file = demo(data)
    const session = server.add(data, [0, 1, 2, 5])
    const { options, progress, storage } = setup(server)
    storage!.setItem(storageKey, JSON.stringify({ [fileKey(file)]: { id: session.session_id, md5: md5(data), expires: Date.now() + 60_000 } }))
    await uploadInChunks(file, options)
    expect(server.calls[0]).toBe(`GET /uploads/sessions/${session.session_id}`)
    expect(server.calls).not.toContain('POST /uploads/sessions')
    expect(progress.some(p => p.phase === 'hashing')).toBe(false)
    expect(server.calls.filter(call => call.startsWith('PUT')).map(call => Number(call.split('/').at(-1))).sort((a, b) => a - b)).toEqual([3, 4, 6, 7, 8, 9])
    expect(progress.find(p => p.phase === 'uploading')!.loaded).toBe(16)
    expect(server.joined(session.session_id)).toEqual(data)
  })

  it('starts over when the saved upload is gone, expired, of another file, or not a session at all', async () => {
    const data = bytes(10), file = demo(data), later = Date.now() + 60_000
    const sameSize = bytes(10).map(value => value ^ 1)
    for (const { name, onServer, saved } of [
      { name: 'gone from the server', onServer: null, saved: { id: idOf(404), md5: md5(data), expires: later } },
      { name: 'another file of the same size', onServer: sameSize, saved: { id: idOf(100), md5: md5(data), expires: later } },
      { name: 'a file of another size', onServer: bytes(11), saved: { id: idOf(100), md5: md5(bytes(11)), expires: later } },
      { name: 'expired', onServer: data, saved: { id: idOf(100), md5: md5(data), expires: Date.now() - 1 } },
      { name: 'not a session ID', onServer: data, saved: { id: '../../videos/1', md5: md5(data), expires: later } },
    ]) {
      const server = fakeServer()
      if (onServer) server.add(onServer, [0])
      const { options, storage } = setup(server)
      storage!.setItem(storageKey, JSON.stringify({ [fileKey(file)]: saved }))
      await uploadInChunks(file, options)
      expect(server.calls.filter(call => call === 'POST /uploads/sessions'), name).toHaveLength(1)
      expect(server.calls.some(call => call.includes('videos/1')), name).toBe(false)
      expect(storage!.items.has(storageKey), name).toBe(false)
    }
  })

  it('forgets a saved upload that is gone, even when starting a new one fails', async () => {
    const server = fakeServer(), file = demo(bytes(10))
    server.fail('POST /uploads/sessions', new ApiError('没传完的上传太多了，请先传完或取消一个', 429))
    const { options, storage } = setup(server)
    storage!.setItem(storageKey, JSON.stringify({ [fileKey(file)]: { id: idOf(404), md5: md5(bytes(10)), expires: Date.now() + 60_000 } }))
    await expect(uploadInChunks(file, options)).rejects.toMatchObject({ status: 429 })
    expect(storage!.items.has(storageKey)).toBe(false)
  })

  it('falls back without forgetting the saved upload while the server cannot answer', async () => {
    const server = fakeServer(), data = bytes(10), file = demo(data)
    const session = server.add(data, [0])
    server.fail(`GET /uploads/sessions/${session.session_id}`, new ApiError('上传服务暂时不可用，请稍后再试', 503))
    server.fail('POST /uploads/sessions', new ApiError('上传服务暂时不可用，请稍后再试', 503))
    const { options, storage } = setup(server)
    storage!.setItem(storageKey, JSON.stringify({ [fileKey(file)]: { id: session.session_id, md5: md5(data), expires: Date.now() + 60_000 } }))
    expect(await uploadInChunks(file, options)).toBeNull()
    expect(storage!.saved()[fileKey(file)]).toMatchObject({ id: session.session_id })
  })

  it('stops sending chunks once another tab has sent them all and started merging', async () => {
    const server = fakeServer(), data = bytes(38)
    server.onPut = stored => {
      if (stored.info.state !== 'uploading') return
      for (let index = 0; index < stored.info.chunks; index++) stored.chunks.set(index, data.slice(index * 4, index * 4 + 4))
      stored.info.received = [...Array(stored.info.chunks).keys()]
      stored.info.state = 'merging'
    }
    const { options } = setup(server)
    expect(await uploadInChunks(demo(data), options)).toMatchObject({ saved_name: `${idOf(1)}.mp4` })
    expect(server.calls.filter(call => call.startsWith('PUT')).length).toBeLessThanOrEqual(3)
  })

  it('gives way to the plain upload when the server has no chunked uploads or cannot take them now', async () => {
    for (const status of [404, 503]) {
      const server = fakeServer()
      server.fail('POST /uploads/sessions', new ApiError('不可用', status))
      expect(await uploadInChunks(demo(bytes(10)), setup(server).options)).toBeNull()
    }
    const server = fakeServer()
    server.fail('POST /uploads/sessions', new ApiError('没传完的上传太多了，请先传完或取消一个', 429))
    await expect(uploadInChunks(demo(bytes(10)), setup(server).options)).rejects.toMatchObject({ status: 429, message: '没传完的上传太多了，请先传完或取消一个' })
  })

  it('retries a chunk after network errors, 503 and 429, waiting longer each time', async () => {
    const server = fakeServer(), data = bytes(10)
    server.fail(`PUT /uploads/sessions/${idOf(1)}/chunks/1`, new ApiError('无法连接服务', 0), new ApiError('上传服务暂时不可用', 503), new ApiError('请求太频繁，请 7 秒后再试', 429, '', 7))
    const { options, waits } = setup(server)
    await uploadInChunks(demo(data), { ...options, parallel: 1 })
    expect(waits).toEqual([1000, 2000, 7000])
    expect(server.joined(idOf(1))).toEqual(data)
  })

  it('stops at a chunk that keeps failing and cancels the chunks still being sent', async () => {
    const server = fakeServer()
    const failing = new ApiError('上传服务暂时不可用', 503)
    server.fail(`PUT /uploads/sessions/${idOf(1)}/chunks/0`, failing, failing, failing, failing)
    const { options, waits, storage } = setup(server)
    await expect(uploadInChunks(demo(bytes(38)), options)).rejects.toBe(failing)
    expect(waits).toEqual([1000, 2000, 4000])
    expect(server.calls.some(call => call.endsWith('/complete'))).toBe(false)
    expect(server.chunkSignals.every(signal => signal.aborted)).toBe(true)
    // The session may come back: it is remembered for the next try.
    expect(storage!.saved()[fileKey(demo(bytes(38)))]).toMatchObject({ id: idOf(1) })
  })

  it('stops at once at a chunk the server refuses, and starts over next time', async () => {
    const server = fakeServer()
    server.fail(`PUT /uploads/sessions/${idOf(1)}/chunks/2`, new ApiError('分片内容和 X-Chunk-MD5 对不上，请重传这一片', 400))
    const { options, waits, storage } = setup(server)
    await expect(uploadInChunks(demo(bytes(38)), options)).rejects.toMatchObject({ status: 400 })
    expect(waits).toEqual([])
    expect(storage!.items.has(storageKey)).toBe(false)
  })

  it('waits while another request merges, and fills in chunks the server is missing', async () => {
    const server = fakeServer(), data = bytes(10)
    const id = idOf(1)
    // The first answer: someone else is merging. The progress then shows chunk 2 missing again.
    server.fail(`POST /uploads/sessions/${id}/complete`, new ApiError('正在合并，请稍后再试', 409))
    const { options, waits, setAfterWait } = setup(server)
    setAfterWait(() => {
      const stored = server.sessions.get(id)!
      stored.info.received = [0, 1]
      stored.chunks.delete(2)
    })
    const merged = await uploadInChunks(demo(data), options)
    expect(merged?.saved_name).toBe(`${id}.mp4`)
    expect(waits).toEqual([2000])
    expect(server.calls.filter(call => call === `PUT /uploads/sessions/${id}/chunks/2`)).toHaveLength(2)
    expect(server.calls.filter(call => call === `GET /uploads/sessions/${id}`)).toHaveLength(1)
  })

  it('goes straight to merging an upload that another tab finished or started merging', async () => {
    const server = fakeServer(), data = bytes(10), file = demo(data)
    const session = server.add(data, [0, 1, 2])
    server.sessions.get(session.session_id)!.info.state = 'merging'
    server.fail(`POST /uploads/sessions/${session.session_id}/complete`, new ApiError('正在合并，请稍后再试', 409))
    const { options, storage, setAfterWait, waits } = setup(server)
    storage!.setItem(storageKey, JSON.stringify({ [fileKey(file)]: { id: session.session_id, md5: md5(data), expires: Date.now() + 60_000 } }))
    setAfterWait(() => { server.sessions.get(session.session_id)!.info.state = 'uploading' })
    expect(await uploadInChunks(file, options)).toMatchObject({ saved_name: `${session.session_id}.mp4` })
    expect(server.calls.some(call => call.startsWith('PUT'))).toBe(false)
    expect(waits).toEqual([2000])
  })

  it('gives up on an upload the server deleted or refused, and forgets it', async () => {
    for (const status of [400, 404, 415]) {
      const server = fakeServer()
      server.fail(`POST /uploads/sessions/${idOf(1)}/complete`, new ApiError('上传已经失效', status))
      const { options, storage } = setup(server)
      await expect(uploadInChunks(demo(bytes(10)), options)).rejects.toMatchObject({ status })
      expect(storage!.items.has(storageKey)).toBe(false)
    }
  })

  it('keeps asking while merging fails for a while, but not forever', async () => {
    const server = fakeServer()
    const unavailable = new ApiError('上传服务暂时不可用', 503)
    server.fail(`POST /uploads/sessions/${idOf(1)}/complete`, ...Array(90).fill(unavailable))
    const { options, waits } = setup(server)
    await expect(uploadInChunks(demo(bytes(10)), options)).rejects.toBe(unavailable)
    expect(waits).toHaveLength(89)
  })

  it('cancelling stops every request; cancelChunkedUpload deletes the session and the record', async () => {
    const server = fakeServer(), file = demo(bytes(38))
    server.block = true
    const { options, controller, storage } = setup(server)
    let id = ''
    const upload = uploadInChunks(file, { ...options, onSession: value => { id = value } })
    await expect.poll(() => server.inFlight).toBe(3)
    controller.abort()
    await expect(upload).rejects.toMatchObject({ name: 'AbortError' })
    expect(server.chunkSignals.every(signal => signal.aborted)).toBe(true)
    await cancelChunkedUpload(id, file, { call: server.call, userId: 7, storage })
    expect(server.calls.at(-1)).toBe(`DELETE /uploads/sessions/${id}`)
    expect(server.sessions.has(id)).toBe(false)
    expect(storage!.items.has(storageKey)).toBe(false)
    // Cancelling again finds nothing to delete, which is fine.
    await cancelChunkedUpload(id, file, { call: server.call, userId: 7, storage })
  })

  it('uploads without a usable storage, only it cannot resume', async () => {
    const broken = { getItem() { throw new Error('denied') }, setItem() { throw new Error('denied') }, removeItem() { throw new Error('denied') } }
    const server = fakeServer()
    const { options } = setup(server)
    expect(await uploadInChunks(demo(bytes(10)), { ...options, storage: broken })).toMatchObject({ saved_name: `${idOf(1)}.mp4` })
    expect(await uploadInChunks(demo(bytes(10)), { ...options, storage: null })).toMatchObject({ saved_name: `${idOf(2)}.mp4` })
  })
})

describe('chunked upload straight to the storage', () => {
  afterEach(() => vi.unstubAllGlobals())
  function directServer() {
    const server = fakeServer()
    server.direct = true
    vi.stubGlobal('fetch', (url: string, init: RequestInit) => server.store(url, init))
    return server
  }
  const sent = (server: ReturnType<typeof fakeServer>) => server.puts.map(put => Number(put.url.match(/\/(\d+)\?/)![1])).sort((a, b) => a - b)

  it('asks for the address of every chunk and sends the chunk there, without the login', async () => {
    const server = directServer(), data = bytes(38)
    const merged = await uploadInChunks(demo(data), setup(server).options)
    expect(merged?.saved_name).toBe(`${idOf(1)}.mp4`)
    expect(server.joined(idOf(1))).toEqual(data)
    expect(sent(server)).toEqual([...Array(10).keys()])
    expect(server.calls.filter(call => call.includes('/parts/'))).toHaveLength(10)
    expect(server.calls.some(call => call.includes('/chunks/'))).toBe(false)
    expect(server.puts.every(put => !put.headers.has('Authorization') && put.credentials === 'omit')).toBe(true)
  })

  it('takes a new address for every retry, whatever the storage had against the last one', async () => {
    const server = directServer(), data = bytes(4)
    server.storageAnswers = [0, 403, 503]
    const { options, waits } = setup(server)
    await uploadInChunks(demo(data), options)
    expect(waits).toEqual([1000, 2000, 4000])
    expect(server.puts.map(put => put.url.split('=')[1])).toEqual(['1', '2', '3', '4'])
    expect(server.joined(idOf(1))).toEqual(data)
  })

  it('stops after three retries and keeps the upload for later', async () => {
    const server = directServer(), file = demo(bytes(4))
    server.storageAnswers = [503, 503, 503, 500]
    const { options, storage } = setup(server)
    await expect(uploadInChunks(file, options)).rejects.toMatchObject({ status: 503, message: '保存视频的服务没有收下这一片（500），请稍后再试' })
    expect(storage!.saved()[fileKey(file)]).toMatchObject({ id: idOf(1) })
    // The same without any answer.
    server.storageAnswers = [0, 0, 0, 0]
    await expect(uploadInChunks(demo(bytes(3)), setup(server).options)).rejects.toMatchObject({ status: 0, message: expect.stringContaining('无法连接服务') })
  })

  it('resumes with the missing chunks after it has checked that this is the same file', async () => {
    const data = bytes(38), file = demo(data), changed = bytes(38).map(value => value ^ 1)
    for (const { name, onServer, resumed } of [{ name: 'the same file', onServer: data, resumed: true }, { name: 'another file', onServer: changed, resumed: false }]) {
      const server = directServer()
      const session = server.add(onServer, [0, 1, 2, 5])
      const { options, storage, progress } = setup(server)
      storage!.setItem(storageKey, JSON.stringify({ [fileKey(file)]: { id: session.session_id, md5: md5(onServer), expires: Date.now() + 60_000 } }))
      await uploadInChunks(file, options)
      expect(progress[0].phase, name).toBe('hashing')
      expect(server.calls.includes('POST /uploads/sessions'), name).toBe(!resumed)
      expect(sent(server), name).toEqual(resumed ? [3, 4, 6, 7, 8, 9] : [...Array(10).keys()])
      expect(server.joined(resumed ? session.session_id : idOf(2)), name).toEqual(data)
    }
  })

  it('goes to the merge when it has begun, and stops at once when it is cancelled', async () => {
    let server = directServer()
    const session = server.add(bytes(10), [0, 1, 2])
    server.sessions.get(session.session_id)!.info.received = [0]
    server.fail(`POST /uploads/sessions/${session.session_id}/parts/`, new ApiError('已经开始合并', 409), new ApiError('已经开始合并', 409))
    const first = setup(server), file = demo(bytes(10))
    first.storage!.setItem(storageKey, JSON.stringify({ [fileKey(file)]: { id: session.session_id, md5: session.md5, expires: Date.now() + 60_000 } }))
    first.setAfterWait(() => { server.sessions.get(session.session_id)!.info.received = [0, 1, 2] })
    expect(await uploadInChunks(file, first.options)).toMatchObject({ saved_name: `${session.session_id}.mp4` })
    expect(server.puts).toHaveLength(0)

    server = directServer()
    server.block = true
    const { options, controller, waits } = setup(server)
    const upload = uploadInChunks(demo(bytes(38)), options)
    await expect.poll(() => server.puts.length).toBe(3)
    controller.abort()
    await expect(upload).rejects.toMatchObject({ name: 'AbortError' })
    expect(waits).toEqual([])
    expect(server.puts).toHaveLength(3)
  })
})

describe('hashFile', () => {
  it('reads a file in parts of 5 MiB and gets the same MD5', async () => {
    const data = bytes(12 * 1024 * 1024)
    const progress: number[] = []
    expect(await hashFile(new Blob([data]), new AbortController().signal, p => progress.push(p.loaded))).toBe(md5(data))
    expect(progress).toEqual([5 << 20, 10 << 20, 12 << 20])
    expect(await hashFile(new Blob([]), new AbortController().signal)).toBe(md5(new Uint8Array(0)))
  })
  it('stops when cancelled', async () => {
    const controller = new AbortController()
    controller.abort()
    await expect(hashFile(new Blob([bytes(10)]), controller.signal)).rejects.toMatchObject({ name: 'AbortError' })
  })
})

describe('sleep', () => {
  it('ends early when cancelled', async () => {
    const controller = new AbortController()
    const waiting = sleep(60_000, controller.signal)
    controller.abort()
    await expect(waiting).rejects.toMatchObject({ name: 'AbortError' })
    await expect(sleep(1, new AbortController().signal)).resolves.toBeUndefined()
  })
})
