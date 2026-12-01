import { afterEach, describe, expect, it, vi } from 'vitest'
import { ApiError, request } from '../../src/api/client'
afterEach(() => vi.unstubAllGlobals())
describe('HTTP contract', () => {
  it('sends JSON and an existing bearer credential', async () => {
    const fetch = vi.fn().mockResolvedValue(new Response('{"id":1}', { status: 201 }))
    vi.stubGlobal('fetch', fetch)
    expect(await request('/users', { method: 'POST', body: { username: 'test' }, token: 'issued-token' })).toEqual({ id: 1 })
    const options = fetch.mock.calls[0][1]
    expect(options.headers.get('Authorization')).toBe('Bearer issued-token')
    expect(options.headers.get('Content-Type')).toBe('application/json')
    expect(JSON.parse(options.body)).toEqual({ username: 'test' })
  })
  it('lets the browser generate multipart boundaries and accepts 204', async () => {
    const fetch = vi.fn().mockResolvedValue(new Response(null, { status: 204 }))
    vi.stubGlobal('fetch', fetch)
    const body = new FormData(); body.append('file', new Blob(['fixture']), 'fixture.mp4')
    expect(await request('/uploads/videos', { method: 'POST', body })).toBeNull()
    expect(fetch.mock.calls[0][1].headers.has('Content-Type')).toBe(false)
    expect(fetch.mock.calls[0][1].body).toBe(body)
  })
  it('sends chunk bytes as they are, with extra headers, and reads Retry-After', async () => {
    const fetch = vi.fn().mockResolvedValueOnce(new Response(null, { status: 204 }))
      .mockResolvedValueOnce(new Response('{"error":"请求太频繁，请 7 秒后再试"}', { status: 429, headers: { 'Retry-After': '7' } }))
    vi.stubGlobal('fetch', fetch)
    const body = new Uint8Array([1, 2, 3]).buffer
    expect(await request('/uploads/sessions/a/chunks/0', { method: 'PUT', body, headers: { 'X-Chunk-MD5': 'abc' }, token: 'issued-token' })).toBeNull()
    const options = fetch.mock.calls[0][1]
    expect(options.body).toBe(body)
    expect(options.headers.get('Content-Type')).toBe('application/octet-stream')
    expect(options.headers.get('X-Chunk-MD5')).toBe('abc')
    expect(options.headers.get('Authorization')).toBe('Bearer issued-token')
    const blob = new Blob(['x'])
    await expect(request('/uploads/sessions/a/chunks/0', { method: 'PUT', body: blob })).rejects.toMatchObject({ status: 429, retryAfter: 7, message: '请求太频繁，请 7 秒后再试' })
    expect(fetch.mock.calls[1][1].body).toBe(blob)
  })
  it('preserves business error codes and hides non-JSON server failures', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(new Response('{"code":"INVALID_CURSOR","error":"请刷新"}', { status: 400 })).mockResolvedValueOnce(new Response('internal SQL detail', { status: 500 })))
    await expect(request('/feed')).rejects.toMatchObject({ status: 400, code: 'INVALID_CURSOR', message: '请刷新' })
    await expect(request('/feed')).rejects.toMatchObject({ message: '请求失败（500）' })
  })
  it('rejects malformed successful JSON and network failures', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(new Response('<html>wrong</html>')).mockRejectedValueOnce(new Error('network')))
    await expect(request('/feed')).rejects.toBeInstanceOf(ApiError)
    await expect(request('/feed')).rejects.toMatchObject({ status: 0 })
  })
})
