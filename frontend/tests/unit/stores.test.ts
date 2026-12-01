import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest'
import { createHash } from 'node:crypto'
import { createPinia, setActivePinia } from 'pinia'
import { useSessionStore } from '../../src/stores/session'
import { useLibraryStore } from '../../src/stores/library'
import { usePublishStore } from '../../src/stores/publish'
import { validateFile, mediaURL } from '../../src/lib/media'

const login = (name = 'alice') => ({ id: name === 'alice' ? 1 : 2, username: name, token: name + '-credential' })
const item = (id: number) => ({ id, author_id: 1, title: `video ${id}`, play_url: '/media/videos/f.mp4', cover_url: '/cover.svg', created_at: '' })
const json = (value: unknown, status = 200) => new Response(JSON.stringify(value), { status })
const deferred = <T>() => { let resolve!: (value: T) => void; const promise = new Promise<T>(r => { resolve = r }); return { promise, resolve } }
beforeEach(() => { setActivePinia(createPinia()); vi.useFakeTimers() })
afterEach(() => { vi.unstubAllGlobals(); vi.useRealTimers() })

describe('session isolation', () => {
  it('clears the current invalid session, but not a later login', async () => {
    const session = useSessionStore(); session.setSession(login())
    const pending = deferred<Response>(); vi.stubGlobal('fetch', vi.fn().mockReturnValueOnce(pending.promise))
    const request = session.call('/me', {}, 'required')
    session.setSession(login('bob'))
    pending.resolve(json({ error: '失效' }, 401))
    await expect(request).rejects.toMatchObject({ status: 401 })
    expect(session.user?.username).toBe('bob')
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(json({ error: '失效' }, 401)))
    await expect(session.call('/me', {}, 'required')).rejects.toMatchObject({ status: 401 })
    expect(session.token).toBe(''); expect(session.user).toBeNull()
  })
})

describe('feed and personal pagination', () => {
  it('encodes the server cursor, deduplicates IDs, and does not load beyond the end', async () => {
    const fetch = vi.fn().mockResolvedValueOnce(json({ videos: [item(3), item(2)], next_cursor: 'opaque+/=', has_more: true })).mockResolvedValueOnce(json({ videos: [item(2), item(1)], next_cursor: '', has_more: false }))
    vi.stubGlobal('fetch', fetch)
    const library = useLibraryStore(); await library.reset('all'); await library.load(true); await library.load(true)
    expect(fetch.mock.calls[1][0]).toContain('cursor=opaque%2B%2F%3D')
    expect(library.videos.map(v => v.id)).toEqual([3, 2, 1]); expect(fetch).toHaveBeenCalledTimes(2)
  })
  it('keeps items and cursor after a failed append, retrying the same location', async () => {
    const fetch = vi.fn().mockResolvedValueOnce(json({ videos: [item(2)], next_cursor: 'cursor', has_more: true })).mockResolvedValueOnce(json({ error: '暂时失败' }, 500)).mockResolvedValueOnce(json({ videos: [item(1)], next_cursor: '', has_more: false }))
    vi.stubGlobal('fetch', fetch)
    const library = useLibraryStore(); await library.load(); await library.load(true)
    expect(library.videos).toHaveLength(1); expect(library.nextCursor).toBe('cursor')
    await library.load(true); expect(fetch.mock.calls[1][0]).toBe(fetch.mock.calls[2][0]); expect(library.videos).toHaveLength(2)
  })
  it('requires refresh on invalid cursor and ignores old responses after switching scope', async () => {
    const pending = deferred<Response>()
    const fetch = vi.fn().mockReturnValueOnce(pending.promise).mockResolvedValueOnce(json({ videos: [item(7)], page: 1, page_size: 6 }))
    vi.stubGlobal('fetch', fetch)
    const session = useSessionStore(); session.setSession(login())
    const library = useLibraryStore(); const old = library.load(); await library.reset('mine')
    pending.resolve(json({ videos: [item(9)], next_cursor: '', has_more: false })); await old
    expect(library.videos.map(v => v.id)).toEqual([7]); expect(fetch.mock.calls[1][0]).toBe('/me/videos?page=1&page_size=6')
    vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(json({ videos: [item(2)], next_cursor: 'old', has_more: true })).mockResolvedValueOnce(json({ code: 'INVALID_CURSOR', error: '请刷新' }, 400)))
    await library.reset('all'); await library.load(true); expect(library.cursorInvalid).toBe(true)
  })
  it('reads the following feed with the token and never sends its cursor to the latest feed', async () => {
    const session = useSessionStore(); session.setSession(login())
    const fetch = vi.fn()
      .mockResolvedValueOnce(json({ videos: [item(5)], next_cursor: 'following-cursor', has_more: true }))
      .mockResolvedValueOnce(json({ videos: [item(4)], next_cursor: '', has_more: false }))
      .mockResolvedValueOnce(json({ videos: [item(9)], next_cursor: 'latest-cursor', has_more: true }))
    vi.stubGlobal('fetch', fetch)
    const library = useLibraryStore(); await library.reset('following'); await library.load(true)
    expect(fetch.mock.calls[0][0]).toBe('/feed/following?limit=6')
    expect(fetch.mock.calls[1][0]).toBe('/feed/following?limit=6&cursor=following-cursor')
    expect(fetch.mock.calls[0][1].headers.get('Authorization')).toBe('Bearer alice-credential')
    expect(library.videos.map(v => v.id)).toEqual([5, 4])
    await library.reset('all')
    expect(fetch.mock.calls[2][0]).toBe('/feed?limit=6'); expect(library.videos.map(v => v.id)).toEqual([9])
  })
  it('asks for a login instead of requesting the following feed anonymously', async () => {
    const fetch = vi.fn(); vi.stubGlobal('fetch', fetch)
    const library = useLibraryStore(); await library.reset('following')
    expect(fetch).not.toHaveBeenCalled(); expect(library.error).toBe('请先登录')
  })
  it('does not expose a previous user’s personal response after login changes', async () => {
    const session = useSessionStore(); session.setSession(login())
    const pending = deferred<Response>(); vi.stubGlobal('fetch', vi.fn().mockReturnValueOnce(pending.promise))
    const library = useLibraryStore(); library.scope = 'mine'; const old = library.load()
    session.setSession(login('bob')); pending.resolve(json({ videos: [item(1)], page: 1, page_size: 6 })); await old
    expect(library.videos).toEqual([])
  })
})

// chunkSession is the server's answer to starting a chunked upload of a 10-byte file in chunks of 4 bytes.
const chunkSession = (id: string, md5 = '') => ({ session_id: id, filename: 'a.mp4', size: 10, chunk_size: 4, chunks: 3, md5, received: [], state: 'uploading', expires_at: '2099-01-01T00:00:00Z' })
const md5 = (text: string) => createHash('md5').update(text).digest('hex')
const noChunkedUploads = () => json({ error: '404 page not found' }, 404)

describe('publish workflow', () => {
  it('reuses successful uploads on publish retry and uses the authenticated identity', async () => {
    const session = useSessionStore(); session.setSession(login())
    // Without chunked uploads on the server (no Redis) the video goes in one request.
    const fetch = vi.fn().mockResolvedValueOnce(noChunkedUploads()).mockResolvedValueOnce(json({ play_url: '/media/videos/a.mp4' })).mockResolvedValueOnce(json({ cover_url: '/media/covers/a.png' })).mockResolvedValueOnce(json({ error: '暂时失败' }, 500)).mockResolvedValueOnce(json({ id: 1 }, 201))
    vi.stubGlobal('fetch', fetch)
    const draft = usePublishStore(); draft.title = '作品'; draft.choose(new File(['video'], 'a.mp4', { type: 'video/mp4' }), 'video'); draft.choose(new File(['image'], 'a.png', { type: 'image/png' }), 'cover')
    expect(await draft.publish()).toBe(false); expect(draft.uploaded?.play_url).toBe('/media/videos/a.mp4')
    expect(await draft.publish()).toBe(true)
    expect(fetch.mock.calls.map(c => c[0])).toEqual(['/uploads/sessions', '/uploads/videos', '/uploads/covers', '/videos', '/videos'])
    const body = JSON.parse(fetch.mock.calls[4][1].body)
    expect(body).toEqual({ title: '作品', play_url: '/media/videos/a.mp4', cover_url: '/media/covers/a.png' }); expect(body).not.toHaveProperty('author_id')
    expect(draft.file).toBeNull()
  })
  it('prevents duplicate requests while an upload is pending and clears account-bound drafts', async () => {
    const session = useSessionStore(); session.setSession(login())
    const pending = deferred<Response>(), fetch = vi.fn().mockReturnValueOnce(pending.promise)
    vi.stubGlobal('fetch', fetch)
    const draft = usePublishStore(); draft.title = '作品'; draft.choose(new File(['v'], 'a.mp4'), 'video')
    const first = draft.publish(); expect(await draft.publish()).toBe(false)
    await vi.waitFor(() => expect(fetch).toHaveBeenCalledTimes(1)) // starting the chunked upload
    // The answer arrives after the account changed: nothing more is sent for the old account.
    session.clear(); session.setSession(login('bob')); pending.resolve(json(chunkSession('a'.repeat(32)), 201))
    expect(await first).toBe(false); expect(draft.uploaded).toBeNull(); expect(draft.title).toBe(''); expect(fetch).toHaveBeenCalledTimes(1)
  })
  it('uploads the video in chunks with their MD5 and publishes the merged upload', async () => {
    const session = useSessionStore(); session.setSession(login())
    const id = '0'.repeat(31) + '1', merged = deferred<Response>()
    const chunks: Record<string, { text: string; digest: string | null }> = {}
    const fetch = vi.fn(async (path: string, init: RequestInit) => {
      if (path === '/uploads/sessions') return json(chunkSession(id, JSON.parse(init.body as string).md5), 201)
      const chunk = path.match(/\/chunks\/(\d+)$/)
      if (chunk) {
        chunks[chunk[1]] = { text: new TextDecoder().decode(init.body as ArrayBuffer), digest: (init.headers as Headers).get('X-Chunk-MD5') }
        return new Response(null, { status: 204 })
      }
      if (path === `/uploads/sessions/${id}/complete`) return merged.promise
      if (path === '/videos') return json({ id: 9 }, 201)
      return json({ error: 'unexpected' }, 500)
    })
    vi.stubGlobal('fetch', fetch)
    const draft = usePublishStore(); draft.title = '分片作品'; draft.choose(new File(['0123456789'], 'a.mp4', { type: 'video/mp4' }), 'video')
    const publishing = draft.publish()
    // While the server merges, the upload can no longer be cancelled.
    await vi.waitFor(() => expect(draft.progress?.phase).toBe('merging'))
    expect(draft.cancellable).toBe(false)
    merged.resolve(json({ filename: 'a.mp4', saved_name: `${id}.mp4`, size: 10, play_url: `/media/videos/${id}.mp4` }))
    expect(await publishing).toBe(true)
    expect(JSON.parse(fetch.mock.calls[0][1].body as string)).toEqual({ filename: 'a.mp4', size: 10, md5: md5('0123456789') })
    expect(chunks).toEqual({ 0: { text: '0123', digest: md5('0123') }, 1: { text: '4567', digest: md5('4567') }, 2: { text: '89', digest: md5('89') } })
    // The merged upload is published like a plain one, and every request carries the token.
    expect(JSON.parse(fetch.mock.calls.at(-1)![1].body as string)).toEqual({ title: '分片作品', play_url: `/media/videos/${id}.mp4`, cover_url: '/cover.svg' })
    expect(fetch.mock.calls.every(c => (c[1].headers as Headers).get('Authorization') === 'Bearer alice-credential')).toBe(true)
    expect(draft.progress).toBeNull(); expect(draft.file).toBeNull()
  })
  it('cancels a chunked upload: the chunks stop, the session is deleted and the file stays chosen', async () => {
    const session = useSessionStore(); session.setSession(login())
    const id = '0'.repeat(31) + '2', calls: string[] = []
    const fetch = vi.fn((path: string, init: RequestInit) => {
      calls.push(`${init.method} ${path}`)
      if (path === '/uploads/sessions') return Promise.resolve(json(chunkSession(id), 201))
      if (path.includes('/chunks/')) return new Promise<Response>((_, reject) => init.signal!.addEventListener('abort', () => reject(init.signal!.reason)))
      if (init.method === 'DELETE') return Promise.resolve(new Response(null, { status: 204 }))
      return Promise.resolve(json({ error: 'unexpected' }, 500))
    })
    vi.stubGlobal('fetch', fetch)
    const draft = usePublishStore(); draft.title = '作品'; draft.choose(new File(['0123456789'], 'a.mp4'), 'video')
    expect(draft.cancellable).toBe(false)
    const publishing = draft.publish()
    await vi.waitFor(() => expect(calls.filter(c => c.startsWith('PUT'))).toHaveLength(3))
    expect(draft.cancellable).toBe(true); expect(draft.progress?.phase).toBe('uploading')
    draft.cancel()
    expect(await publishing).toBe(false)
    expect(calls.at(-1)).toBe(`DELETE /uploads/sessions/${id}`)
    expect(draft.message).toBe('已取消上传'); expect(draft.file).not.toBeNull(); expect(draft.busy).toBe(false); expect(draft.progress).toBeNull()
  })
  it('says the upload can go on after a chunk failed, but not after the server dropped it', async () => {
    const session = useSessionStore(); session.setSession(login())
    const id = '0'.repeat(31) + '3'
    for (const { failing, status, error, resumable } of [
      { failing: '/chunks/', status: 500, error: '保存分片失败', resumable: true },
      { failing: '/complete', status: 400, error: '合并出来的文件和创建上传时给的大小或 MD5 对不上，请重新上传', resumable: false },
    ]) {
      vi.stubGlobal('fetch', vi.fn(async (path: string) => {
        if (path === '/uploads/sessions') return json(chunkSession(id), 201)
        if (path.includes(failing)) return json({ error }, status)
        if (path.includes('/chunks/')) return new Response(null, { status: 204 })
        return json({ error: 'unexpected' }, 500)
      }))
      const draft = usePublishStore(); draft.title = '作品'; draft.choose(new File(['0123456789'], 'a.mp4'), 'video')
      expect(await draft.publish()).toBe(false)
      expect(draft.message.startsWith(error)).toBe(true)
      expect(draft.message.includes('接着传')).toBe(resumable)
    }
  })
  it('falls back to one request only up to 100 MiB when the server has no chunked uploads', async () => {
    const session = useSessionStore(); session.setSession(login())
    const fetch = vi.fn().mockResolvedValue(noChunkedUploads())
    vi.stubGlobal('fetch', fetch)
    const draft = usePublishStore(); draft.title = '作品'
    const big = new File(['0123456789'], 'big.mp4', { type: 'video/mp4' })
    Object.defineProperty(big, 'size', { value: 100 * 1024 * 1024 + 1 })
    draft.choose(big, 'video'); expect(draft.file).toBe(big)
    expect(await draft.publish()).toBe(false)
    expect(draft.message).toContain('100 MiB')
    expect(fetch.mock.calls.map(c => c[0])).toEqual(['/uploads/sessions'])
  })
  it('validates files, Unicode title length, and local upload paths before sending', async () => {
    const fetch = vi.fn(); vi.stubGlobal('fetch', fetch)
    const session = useSessionStore(); session.setSession(login()); const draft = usePublishStore()
    draft.source = 'url'; draft.playURL = 'https://example.com/file.mp4'; draft.title = '作品'
    expect(await draft.publish()).toBe(false)
    draft.playURL = '/media/videos/a.mp4'; draft.title = '😀'.repeat(101)
    expect(await draft.publish()).toBe(false); expect(fetch).not.toHaveBeenCalled()
    expect(validateFile(new File(['x'], 'wrong.txt'), 'video')).toContain('MP4')
    expect(validateFile(new File([], 'empty.mp4'), 'video')).toContain('空')
    // Chunked uploads take videos up to 1 GiB.
    expect(validateFile({ name: 'a.mp4', type: 'video/mp4', size: 100 * 1024 * 1024 + 1 } as File, 'video')).toBe('')
    expect(validateFile({ name: 'a.mp4', type: 'video/mp4', size: 1024 * 1024 * 1024 } as File, 'video')).toBe('')
    expect(validateFile({ name: 'a.mp4', type: 'video/mp4', size: 1024 * 1024 * 1024 + 1 } as File, 'video')).toContain('1 GiB')
    expect(validateFile({ name: 'a.png', type: 'image/png', size: 5 * 1024 * 1024 + 1 } as File, 'cover')).toContain('5 MiB')
    expect(mediaURL('javascript:alert(1)')).toBe('')
  })
})
