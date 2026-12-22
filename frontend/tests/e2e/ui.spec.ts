import { test, expect, type Page, type Route } from '@playwright/test'
import { createHash } from 'node:crypto'
import { fileURLToPath } from 'node:url'

const video = (id: number, author = 1) => ({ id, author_id: author, title: `测试作品 ${id}`, play_url: '/media/videos/a.mp4', cover_url: '/cover.svg', created_at: '2026-10-17T12:00:00+08:00', author_name: '测试作者', like_count: 0, liked: false })
const ok = (route: Route, body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })
async function mockAPI(page: Page, override?: (route: Route, path: string, method: string) => Promise<boolean>) {
  // signedIn stands in for the server session behind the HttpOnly refresh cookie.
  let liked = false, following = false, comments: any[] = [], signedIn = false
  await page.route('**/*', async route => {
    const url = new URL(route.request().url()), path = url.pathname, method = route.request().method()
    if (override && await override(route, path, method)) return
    if (path === '/feed') return ok(route, { videos: [video(1)], next_cursor: '', has_more: false })
    if (path === '/feed/following') return ok(route, { videos: [], next_cursor: '', has_more: false })
    if (path === '/users' && method === 'POST') return ok(route, { id: 1, username: 'alice' }, 201)
    if (path === '/login') { signedIn = true; return ok(route, { id: 1, username: 'alice', token: 'test-issued-token' }) }
    if (path === '/auth/refresh') return signedIn ? ok(route, { id: 1, username: 'alice', token: 'test-issued-token' }) : ok(route, { error: '登录已过期，请重新登录' }, 401)
    if (path === '/auth/logout') { signedIn = false; return route.fulfill({ status: 204 }) }
    if (path === '/me') return ok(route, { id: 1, username: 'alice' })
    if (path === '/me/videos') return ok(route, { videos: [video(1)], page: 1, page_size: 6 })
    if (/^\/videos\/\d+$/.test(path) && method === 'GET') return ok(route, video(Number(path.split('/')[2])))
    if (/^\/videos\/\d+\/like$/.test(path)) {
      if (method === 'GET') return ok(route, { like_count: liked ? 1 : 0, liked })
      liked = method === 'PUT'; return route.fulfill({ status: 204 })
    }
    if (/^\/users\/\d+\/follow$/.test(path)) {
      if (method === 'GET') return ok(route, { following })
      following = method === 'PUT'; return route.fulfill({ status: 204 })
    }
    if (/^\/videos\/\d+\/comments$/.test(path)) {
      if (method === 'POST') { const body = route.request().postDataJSON(); comments = [{ id: 1, video_id: 1, user_id: 1, content: body.content, created_at: '2026-10-17' }, ...comments]; return ok(route, comments[0], 201) }
      return ok(route, { comments, page: 1, page_size: 5, video_id: 1 })
    }
    if (path === '/comments/1' && method === 'DELETE') { comments = []; return route.fulfill({ status: 204 }) }
    if (path === '/notifications/unread-count') return ok(route, { count: 0 })
    if (path === '/notifications') return ok(route, { notifications: [], next_cursor: '', has_more: false })
    // By default the server has no push, as without Redis: the page tries once and keeps polling.
    if (path === '/notifications/stream') return ok(route, { error: '404 page not found' }, 404)
    // Nor chunked uploads, also as without Redis: the page uploads the video in one request.
    if (path.startsWith('/uploads/sessions')) return ok(route, { error: '404 page not found' }, 404)
    await route.continue()
  })
}
async function login(page: Page) {
  await page.getByRole('button', { name: '登录 / 注册', exact: true }).click()
  await page.getByLabel('用户名', { exact: true }).fill('alice')
  await page.getByLabel('密码', { exact: true }).fill('test-password-123')
  await page.locator('.auth-modal button[type="submit"]').click()
  await expect(page.locator('#account-name')).toHaveText('alice')
}

test('cursor append failure retains the first batch and retries the same cursor', async ({ page }) => {
  const cursors: string[] = []; let failed = false
  await mockAPI(page, async (route, path) => {
    if (path !== '/feed') return false
    const cursor = new URL(route.request().url()).searchParams.get('cursor') || ''; cursors.push(cursor)
    if (!cursor) await ok(route, { videos: [video(2)], next_cursor: 'opaque+/=', has_more: true })
    else if (!failed) { failed = true; await ok(route, { error: '暂时失败' }, 500) }
    else await ok(route, { videos: [video(1)], next_cursor: '', has_more: false })
    return true
  })
  await page.goto('/')
  await expect(page.locator('.video-card')).toHaveCount(1)
  await page.getByRole('button', { name: '加载更多', exact: true }).click()
  await expect(page.getByRole('alert')).toContainText('暂时失败')
  await expect(page.locator('.video-card')).toHaveCount(1)
  await page.getByRole('button', { name: '重试加载更多', exact: true }).click()
  await expect(page.locator('.video-card')).toHaveCount(2)
  await expect(page.getByRole('button', { name: '没有更多视频了' })).toBeDisabled()
  expect(cursors).toEqual(['', 'opaque+/=', 'opaque+/='])
  await page.getByRole('button', { name: '刷新列表' }).click()
  await expect(page.locator('.video-card')).toHaveCount(1)
})

test('protected routes open login, personal pagination is independent, reload restores the session', async ({ page }) => {
  const paths: string[] = []
  await mockAPI(page, async (route, path) => {
    if (path === '/me/videos') {
      expect(route.request().headers().authorization).toBe('Bearer test-issued-token')
      paths.push(route.request().url()); await ok(route, { videos: [], page: 1, page_size: 6 }); return true
    }
    return false
  })
  await page.goto('/#/mine')
  await expect(page.getByRole('dialog')).toBeVisible()
  await page.getByLabel('用户名', { exact: true }).fill('alice'); await page.getByLabel('密码', { exact: true }).fill('test-password-123')
  await page.locator('.auth-modal button[type="submit"]').click()
  await expect(page).toHaveURL(/#\/mine$/)
  await expect(page.getByRole('heading', { name: '我的视频', exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: '上一页', exact: true })).toBeDisabled()
  expect(paths[0]).toContain('page=1&page_size=6'); expect(paths[0]).not.toContain('cursor')
  // Reloading restores the login through the refresh cookie, so the protected page stays open.
  await page.reload()
  await expect(page.locator('#account-name')).toHaveText('alice')
  await expect(page).toHaveURL(/#\/mine$/)
  await expect(page.getByRole('dialog')).toBeHidden()
  // The access token still lives only in memory.
  expect(await page.evaluate(() => ({ local: localStorage.length, session: sessionStorage.length }))).toEqual({ local: 0, session: 0 })
})

test('logging out ends the server session, so a reload stays signed out', async ({ page }) => {
  let logouts = 0
  await mockAPI(page, async (route, path) => {
    if (path === '/auth/logout') logouts++
    return false
  })
  await page.goto('/'); await login(page)
  await page.getByRole('button', { name: '退出', exact: true }).click()
  await expect(page.locator('#account-name')).toHaveText('访客模式')
  await expect(page.locator('.toast')).toHaveText('已退出登录')
  expect(logouts).toBe(1)
  await page.reload()
  await expect(page.locator('#account-name')).toHaveText('访客模式')
})

test('a logout the server cannot finish keeps the page signed in and says so', async ({ page }) => {
  let failing = true
  await mockAPI(page, async (route, path) => {
    if (path !== '/auth/logout' || !failing) return false
    await ok(route, { error: '登录服务暂时不可用，请稍后再试' }, 503); return true
  })
  await page.goto('/'); await login(page)
  await page.getByRole('button', { name: '退出', exact: true }).click()
  await expect(page.locator('.toast')).toHaveText('退出失败：登录服务暂时不可用，请稍后再试')
  await expect(page.locator('#account-name')).toHaveText('alice')
  // Once the server can delete the session again, the same button works.
  failing = false
  await page.getByRole('button', { name: '退出', exact: true }).click()
  await expect(page.locator('.toast')).toHaveText('已退出登录')
  await expect(page.locator('#account-name')).toHaveText('访客模式')
})

test('publish retries reuse uploaded video and cover; payload contains no author ID', async ({ page }) => {
  let uploads = 0, covers = 0, publishes = 0
  await mockAPI(page, async (route, path, method) => {
    if (path === '/uploads/videos') { uploads++; expect(route.request().headers()['content-type']).toContain('multipart/form-data; boundary='); await ok(route, { play_url: '/media/videos/a.mp4' }); return true }
    if (path === '/uploads/covers') { covers++; await ok(route, { cover_url: '/media/covers/a.png' }); return true }
    if (path === '/videos' && method === 'POST') {
      publishes++; expect(route.request().postDataJSON()).toEqual({ title: '我的 Vue 作品', play_url: '/media/videos/a.mp4', cover_url: '/media/covers/a.png' })
      await ok(route, publishes === 1 ? { error: '临时发布失败' } : { id: 2 }, publishes === 1 ? 500 : 201); return true
    }
    return false
  })
  await page.goto('/'); await login(page)
  await page.locator('.intro a[href="#/publish"]').click()
  await page.locator('#video-file').setInputFiles({ name: 'a.mp4', mimeType: 'video/mp4', buffer: Buffer.from('fixture') })
  await page.locator('#cover-file').setInputFiles({ name: 'a.png', mimeType: 'image/png', buffer: Buffer.from('fixture') })
  await page.getByLabel('视频标题', { exact: true }).fill('我的 Vue 作品')
  await page.getByRole('button', { name: '上传并发布', exact: true }).click()
  await expect(page.getByRole('status').filter({ hasText: '临时发布失败' })).toContainText('复用')
  await page.getByRole('button', { name: '上传并发布', exact: true }).click()
  await expect(page).toHaveURL(/#\/$/)
  expect({ uploads, covers, publishes }).toEqual({ uploads: 1, covers: 1, publishes: 2 })
})

test('chunked upload: every chunk carries its MD5, the page shows the merge, and the merged upload is published', async ({ page }) => {
  const id = 'c'.repeat(32), file = Buffer.from('0123456789abcdefghij')
  const md5 = (data: Buffer) => createHash('md5').update(data).digest('hex')
  const chunks: Record<string, string> = {}
  let started: unknown, plainUploads = 0, releaseMerge!: () => void
  const merging = new Promise<void>(resolve => { releaseMerge = resolve })
  await mockAPI(page, async (route, path, method) => {
    if (path === '/uploads/videos') plainUploads++
    if (path === '/uploads/sessions' && method === 'POST') {
      started = route.request().postDataJSON()
      // The server picks the chunk size: 6 bytes here, so the 20-byte file goes in four chunks.
      await ok(route, { session_id: id, filename: 'a.mp4', size: 20, chunk_size: 6, chunks: 4, md5: md5(file), received: [], state: 'uploading', expires_at: '2099-01-01T00:00:00Z' }, 201); return true
    }
    const chunk = path.match(/^\/uploads\/sessions\/c{32}\/chunks\/(\d+)$/)
    if (chunk && method === 'PUT') {
      const body = route.request().postDataBuffer()!
      expect(route.request().headers()['x-chunk-md5']).toBe(md5(body))
      expect(route.request().headers().authorization).toBe('Bearer test-issued-token')
      chunks[chunk[1]] = body.toString(); await route.fulfill({ status: 204 }); return true
    }
    if (path === `/uploads/sessions/${id}/complete` && method === 'POST') {
      await merging
      await ok(route, { filename: 'a.mp4', saved_name: `${id}.mp4`, size: 20, play_url: `/media/videos/${id}.mp4` }); return true
    }
    if (path === '/videos' && method === 'POST') {
      expect(route.request().postDataJSON()).toEqual({ title: '分片作品', play_url: `/media/videos/${id}.mp4`, cover_url: '/cover.svg' })
      await ok(route, { id: 3 }, 201); return true
    }
    return false
  })
  await page.goto('/'); await login(page)
  await page.locator('.intro a[href="#/publish"]').click()
  await expect(page.getByText('MP4 格式 · 最大 1 GiB', { exact: true })).toBeVisible()
  await page.locator('#video-file').setInputFiles({ name: 'a.mp4', mimeType: 'video/mp4', buffer: file })
  await page.getByLabel('视频标题', { exact: true }).fill('分片作品')
  await page.getByRole('button', { name: '上传并发布', exact: true }).click()
  // While the server merges, the page says so, and the upload can no longer be cancelled.
  await expect(page.locator('.upload-progress')).toContainText('正在合并')
  await expect(page.getByRole('button', { name: '取消上传', exact: true })).toHaveCount(0)
  releaseMerge()
  await expect(page).toHaveURL(/#\/$/)
  expect(started).toEqual({ filename: 'a.mp4', size: 20, md5: md5(file) })
  expect(['0', '1', '2', '3'].map(index => chunks[index]).join('')).toBe(file.toString())
  expect(plainUploads).toBe(0)
  // Merged and published: nothing is left to resume.
  expect(await page.evaluate(() => Object.keys(localStorage).filter(key => key.startsWith('gostream:chunked-uploads')))).toEqual([])
})

test('chunked upload resumes after a reload with only the missing chunks, and cancelling deletes it', async ({ page }) => {
  // A file on disk keeps its modification time when it is chosen again, as after a real reload.
  const fixture = fileURLToPath(new URL('../fixtures/playable.mp4', import.meta.url))
  const id = 'd'.repeat(32), received = new Set<number>(), puts: number[] = [], calls: string[] = []
  let answerFrom = 2, size = 0, digest = '' // chunks from answerFrom on never get an answer
  await mockAPI(page, async (route, path, method) => {
    if (path === '/videos' && method === 'POST') { await ok(route, { id: 4 }, 201); return true }
    if (!path.startsWith('/uploads/sessions')) return false
    calls.push(`${method} ${path.replace(id, ':id')}`)
    const session = () => ({ session_id: id, filename: 'playable.mp4', size, chunk_size: 1000, chunks: Math.ceil(size / 1000), md5: digest, received: [...received].sort(), state: 'uploading', expires_at: '2099-01-01T00:00:00Z' })
    if (path === '/uploads/sessions' && method === 'POST') { ({ size, md5: digest } = route.request().postDataJSON()); await ok(route, session(), 201); return true }
    if (path === `/uploads/sessions/${id}` && method === 'GET') { await ok(route, session()); return true }
    if (path === `/uploads/sessions/${id}` && method === 'DELETE') { await route.fulfill({ status: 204 }); return true }
    const chunk = path.match(/\/chunks\/(\d+)$/)
    if (chunk) {
      const index = Number(chunk[1]); puts.push(index)
      if (index >= answerFrom) return true // hangs, like a connection that broke off
      received.add(index); await route.fulfill({ status: 204 }); return true
    }
    if (path === `/uploads/sessions/${id}/complete`) { await ok(route, { filename: 'playable.mp4', saved_name: `${id}.mp4`, size, play_url: `/media/videos/${id}.mp4` }); return true }
    return false
  })
  const choose = async () => {
    await page.locator('#video-file').setInputFiles(fixture)
    await page.getByLabel('视频标题', { exact: true }).fill('续传作品')
    await page.getByRole('button', { name: '上传并发布', exact: true }).click()
  }
  await page.goto('/'); await login(page)
  await page.locator('.intro a[href="#/publish"]').click()
  await choose()
  await expect.poll(() => received.size).toBe(2)
  await expect(page.locator('.upload-progress')).toContainText('正在上传')
  expect(await page.evaluate(() => localStorage.getItem('gostream:chunked-uploads:v1:1'))).toContain(id)
  // The page goes away halfway; the session and its record stay.
  page.once('dialog', dialog => dialog.accept())
  await page.reload()
  await expect(page.locator('#account-name')).toHaveText('alice')
  answerFrom = Infinity; puts.length = 0
  await choose()
  await expect(page).toHaveURL(/#\/$/)
  expect(puts.sort()).toEqual([2, 3])
  expect(calls.filter(call => call === 'POST /uploads/sessions')).toHaveLength(1)
  expect(calls).toContain('GET /uploads/sessions/:id')
  expect(await page.evaluate(() => localStorage.getItem('gostream:chunked-uploads:v1:1'))).toBeNull()
  // A new upload of the same file, cancelled halfway: the session is deleted and nothing is left to resume.
  received.clear(); answerFrom = 0
  await page.locator('.intro a[href="#/publish"]').click()
  await choose()
  await page.getByRole('button', { name: '取消上传', exact: true }).click()
  await expect(page.locator('.publish-panel .form-message')).toHaveText('已取消上传')
  expect(calls.at(-1)).toBe('DELETE /uploads/sessions/:id')
  expect(await page.evaluate(() => localStorage.getItem('gostream:chunked-uploads:v1:1'))).toBeNull()
  await expect(page.getByRole('button', { name: '上传并发布', exact: true })).toBeEnabled()
})

test('detail uses escaped text and supports authenticated like/comment/delete', async ({ page }) => {
  await mockAPI(page, async (route, path, method) => {
    if (path === '/videos/1' && method === 'GET') { await ok(route, { ...video(1), title: '<img src=x onerror="window.injected=1">' }); return true }
    return false
  })
  await page.goto('/'); await login(page); await page.goto('/#/videos/1')
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('<img src=x onerror="window.injected=1">')
  expect(await page.evaluate(() => (window as any).injected)).toBeUndefined()
  await expect(page.locator('#detail-player')).toHaveAttribute('src', /\/media\/videos\/a.mp4/)
  await page.getByRole('button', { name: '♡ 点赞', exact: true }).click()
  await expect(page.getByRole('button', { name: '♥ 已点赞', exact: true })).toHaveAttribute('aria-pressed', 'true')
  await page.getByLabel('写下你的评论').fill('第一条评论 <script>不会执行</script>')
  await page.getByRole('button', { name: '发表评论', exact: true }).click()
  await expect(page.locator('.comment-text')).toHaveText('第一条评论 <script>不会执行</script>')
  page.once('dialog', dialog => dialog.accept())
  await page.getByRole('button', { name: '删除评论', exact: true }).click()
  await expect(page.locator('.comment-item')).toHaveCount(0)
  await page.getByRole('button', { name: '退出', exact: true }).click()
  await expect(page.getByRole('button', { name: '删除视频', exact: true })).toHaveCount(0)
  await expect(page.getByLabel('写下你的评论')).toBeDisabled()
})

test('a like shows at once although the server counts it a moment later', async ({ page }) => {
  // The worker writes the new total a second or two after the like; until then the server answers with the old one.
  let liked = false, reads = 0, broken = false
  await mockAPI(page, async (route, path, method) => {
    if (path !== '/videos/1/like') return false
    if (method === 'GET') { reads++; await ok(route, { like_count: 5, liked }) }
    else if (broken) await ok(route, { error: '点赞失败' }, 500)
    else { liked = method === 'PUT'; await route.fulfill({ status: 204 }) }
    return true
  })
  await page.goto('/'); await login(page); await page.goto('/#/videos/1')
  await expect(page.getByText('5 人点赞', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: '♡ 点赞', exact: true }).click()
  await expect(page.getByText('6 人点赞', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: '♥ 已点赞', exact: true }).click()
  await expect(page.getByText('5 人点赞', { exact: true })).toBeVisible()
  // A like that fails changes nothing on the page.
  broken = true
  await page.getByRole('button', { name: '♡ 点赞', exact: true }).click()
  await expect(page.getByText('点赞失败')).toBeVisible()
  await expect(page.getByText('5 人点赞', { exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: '♡ 点赞', exact: true })).toHaveAttribute('aria-pressed', 'false')
  expect(reads).toBe(1)
})

test('mobile navigation remains usable and invalid cursor requires refresh', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await mockAPI(page, async (route, path) => {
    if (path !== '/feed') return false
    const more = new URL(route.request().url()).searchParams.has('cursor')
    await ok(route, more ? { error: '游标无效，请刷新', code: 'INVALID_CURSOR' } : { videos: [video(1)], next_cursor: 'stale', has_more: true }, more ? 400 : 200); return true
  })
  await page.goto('/'); await page.getByRole('button', { name: '加载更多', exact: true }).click()
  await expect(page.getByRole('button', { name: '请刷新列表', exact: true })).toBeDisabled()
  await expect(page.locator('#nav-mine')).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
})

test('author follow button: guests log in first, state comes from the server, own videos hide it', async ({ page }) => {
  const calls: string[] = []
  let following = false
  await mockAPI(page, async (route, path, method) => {
    if (path === '/videos/2' && method === 'GET') { await ok(route, video(2, 2)); return true }
    if (path === '/users/2/follow') {
      calls.push(method)
      expect(route.request().headers().authorization).toBe('Bearer test-issued-token')
      if (method === 'GET') await ok(route, { following })
      else { following = method === 'PUT'; await route.fulfill({ status: 204 }) }
      return true
    }
    return false
  })
  await page.goto('/#/videos/2')
  await expect(page.getByText('登录后关注作者', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: '+ 关注', exact: true }).click()
  await expect(page.getByRole('dialog')).toBeVisible()
  expect(calls).toEqual([])
  await page.getByLabel('用户名', { exact: true }).fill('alice'); await page.getByLabel('密码', { exact: true }).fill('test-password-123')
  await page.locator('.auth-modal button[type="submit"]').click()
  const follow = page.locator('.follow-button')
  await expect(follow).toBeEnabled(); await expect(follow).toHaveText('+ 关注'); await expect(follow).toHaveAttribute('aria-pressed', 'false')
  await follow.click()
  await expect(follow).toHaveText('✓ 已关注'); await expect(follow).toHaveAttribute('aria-pressed', 'true'); await expect(follow).toBeEnabled()
  await follow.click()
  await expect(follow).toHaveAttribute('aria-pressed', 'false'); await expect(follow).toBeEnabled(); await expect(follow).toHaveText('+ 关注')
  // Every change is confirmed by a fresh GET instead of flipping the button locally.
  expect(calls).toEqual(['GET', 'PUT', 'GET', 'DELETE', 'GET'])
  await page.goto('/#/videos/1')
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('测试作品 1')
  await expect(page.locator('.follow-button')).toHaveCount(0)
})

test('follow status failure keeps the button disabled until a retry succeeds', async ({ page }) => {
  let attempts = 0
  await mockAPI(page, async (route, path, method) => {
    if (path === '/videos/2' && method === 'GET') { await ok(route, video(2, 2)); return true }
    if (path === '/users/2/follow' && method === 'GET') {
      attempts++; await ok(route, attempts === 1 ? { error: '查询关注状态失败' } : { following: true }, attempts === 1 ? 500 : 200); return true
    }
    return false
  })
  await page.goto('/'); await login(page); await page.goto('/#/videos/2')
  await expect(page.getByText('查询关注状态失败', { exact: true })).toBeVisible()
  await expect(page.locator('.follow-button')).toBeDisabled()
  await page.getByRole('button', { name: '重新读取关注状态', exact: true }).click()
  await expect(page.locator('.follow-button')).toHaveText('✓ 已关注')
  await expect(page.getByText('查询关注状态失败', { exact: true })).toHaveCount(0)
})

test('following tab requires login and pages with its own cursor, never sent to the latest feed', async ({ page }) => {
  const requests: string[] = []
  await mockAPI(page, async (route, path) => {
    const cursor = new URL(route.request().url()).searchParams.get('cursor') || ''
    if (path === '/feed/following') {
      expect(route.request().headers().authorization).toBe('Bearer test-issued-token')
      requests.push(`following:${cursor}`)
      await ok(route, cursor ? { videos: [video(3, 2)], next_cursor: '', has_more: false } : { videos: [video(4, 2)], next_cursor: 'following-cursor', has_more: true })
      return true
    }
    if (path === '/feed') requests.push(`latest:${cursor}`)
    return false
  })
  await page.goto('/#/following')
  await expect(page.getByRole('dialog')).toBeVisible()
  await page.getByLabel('用户名', { exact: true }).fill('alice'); await page.getByLabel('密码', { exact: true }).fill('test-password-123')
  await page.locator('.auth-modal button[type="submit"]').click()
  await expect(page).toHaveURL(/#\/following$/)
  await expect(page.getByRole('heading', { name: '关注', exact: true })).toBeVisible()
  await expect(page.locator('.video-card')).toHaveCount(1)
  await page.getByRole('button', { name: '加载更多', exact: true }).click()
  await expect(page.locator('.video-card')).toHaveCount(2)
  await expect(page.getByRole('button', { name: '没有更多视频了' })).toBeDisabled()
  await page.locator('#nav-library').click()
  await expect(page.getByRole('heading', { name: '视频库', exact: true })).toBeVisible()
  await expect(page.locator('.video-card')).toHaveCount(1)
  await page.locator('#nav-following').click()
  await expect(page.locator('.video-card')).toHaveCount(1)
  // The following cursor only goes back to /feed/following, and switching tabs restarts each feed.
  expect(requests.filter(r => r.startsWith('following:')).slice(-3)).toEqual(['following:', 'following:following-cursor', 'following:'])
  expect(requests.filter(r => r.startsWith('latest:')).every(r => r === 'latest:')).toBe(true)
})

test('401 clears expired identity and foreign video exposes no delete action', async ({ page }) => {
  await mockAPI(page, async (route, path, method) => {
    if (path === '/videos/2' && method === 'GET') { await ok(route, video(2, 2)); return true }
    if (path === '/videos/2/like') { await ok(route, { error: '登录凭证无效或已过期' }, 401); return true }
    return false
  })
  await page.goto('/'); await login(page); await page.goto('/#/videos/2')
  await expect(page.locator('#account-name')).toHaveText('访客模式')
  await expect(page.getByRole('button', { name: '删除视频', exact: true })).toHaveCount(0)
})

test('notifications: unread count, escaped list, opening marks read, mark all stops at the newest loaded, load more', async ({ page }) => {
  const notification = (id: number, type: string, extra: Record<string, unknown> = {}) => ({ id, type, actor_id: 2, actor_name: 'bob', video_id: 1, video_title: '测试作品 1', comment_id: null, comment_content: null, created_at: '2026-11-14T10:00:00+08:00', read: false, ...extra })
  let items = [
    notification(12, 'comment.created', { comment_id: 5, comment_content: '<img src=x onerror="window.injected=1">好看' }),
    notification(11, 'comment.created', { comment_id: 4 }), // the comment was deleted
    notification(10, 'like.created', { actor_name: '<b>carol</b>' }),
  ]
  const older = [notification(3, 'like.created', { read: true })]
  const requests: string[] = []
  await mockAPI(page, async (route, path, method) => {
    const url = new URL(route.request().url())
    if (path === '/notifications/unread-count') { await ok(route, { count: [...items, ...older].filter(n => !n.read).length }); return true }
    if (path === '/notifications' && method === 'GET') {
      expect(route.request().headers().authorization).toBe('Bearer test-issued-token')
      const cursor = url.searchParams.get('cursor') || ''
      requests.push(`list:${cursor}`)
      await ok(route, cursor === '10' ? { notifications: older, next_cursor: '', has_more: false } : { notifications: items, next_cursor: '10', has_more: true })
      return true
    }
    const one = path.match(/^\/notifications\/(\d+)\/read$/)
    if (one && method === 'PUT') {
      requests.push(`read:${one[1]}`); items = items.map(n => n.id === Number(one[1]) ? { ...n, read: true } : n)
      await route.fulfill({ status: 204 }); return true
    }
    if (path === '/notifications/read' && method === 'PUT') {
      const upTo = Number(url.searchParams.get('up_to')); requests.push(`all:${upTo}`)
      items = items.map(n => n.id <= upTo ? { ...n, read: true } : n)
      await route.fulfill({ status: 204 }); return true
    }
    return false
  })
  // Guests log in first and land on the page they asked for.
  await page.goto('/#/notifications')
  await expect(page.getByRole('dialog')).toBeVisible()
  await page.getByLabel('用户名', { exact: true }).fill('alice'); await page.getByLabel('密码', { exact: true }).fill('test-password-123')
  await page.locator('.auth-modal button[type="submit"]').click()
  await expect(page).toHaveURL(/#\/notifications$/)
  await expect(page.locator('#nav-notifications .nav-count')).toHaveText('3')
  const rows = page.locator('.notification-item')
  await expect(rows).toHaveCount(3)
  // User text stays text: no element is created from it and no script runs.
  await expect(rows.nth(0)).toContainText('bob 评论了你的视频《测试作品 1》')
  await expect(rows.nth(0)).toContainText('<img src=x onerror="window.injected=1">好看')
  await expect(rows.nth(1)).toContainText('评论已删除')
  await expect(rows.nth(2)).toContainText('<b>carol</b> 赞了你的视频《测试作品 1》')
  expect(await page.locator('.notification-list img, .notification-list b').count()).toBe(0)
  expect(await page.evaluate(() => (window as any).injected)).toBeUndefined()
  // Load more reads from the cursor.
  await page.getByRole('button', { name: '加载更多', exact: true }).click()
  await expect(rows).toHaveCount(4)
  await expect(page.getByRole('button', { name: '没有更多通知了' })).toBeDisabled()
  // Opening one marks it read and opens its video.
  await rows.nth(2).click()
  await expect(page).toHaveURL(/#\/videos\/1$/)
  await expect(page.locator('#nav-notifications .nav-count')).toHaveText('2')
  // A notification newer than the page arrives; marking all stops at the newest one loaded.
  await page.locator('#nav-notifications').click()
  await expect(rows).toHaveCount(3)
  items = [notification(13, 'like.created'), ...items]
  await page.getByRole('button', { name: '全部已读', exact: true }).click()
  await expect(page.locator('#nav-notifications .nav-count')).toHaveText('1')
  await expect(page.locator('.notification-item.unread')).toHaveCount(0)
  await expect(page.getByRole('button', { name: '全部已读', exact: true })).toBeDisabled()
  expect(requests).toEqual(['list:', 'list:10', 'read:10', 'list:', 'all:12'])
  // The refresh button brings in the new one, still unread.
  await page.getByRole('button', { name: '刷新通知' }).click()
  await expect(rows).toHaveCount(4)
  await expect(page.locator('.notification-item.unread')).toHaveCount(1)
})

test('notifications: a pushed hint updates the count at once and offers to refresh the list', async ({ page }) => {
  const notification = (id: number) => ({ id, type: 'like.created', actor_id: 2, actor_name: 'bob', video_id: 1, video_title: '测试作品 1', comment_id: null, comment_content: null, created_at: '2026-11-14T10:00:00+08:00', read: false })
  let items = [notification(1)]
  let release!: () => void
  const signaled = new Promise<void>(resolve => { release = resolve })
  const streams: string[] = []
  await mockAPI(page, async (route, path, method) => {
    if (path === '/notifications/unread-count') { await ok(route, { count: items.filter(n => !n.read).length }); return true }
    if (path === '/notifications' && method === 'GET') { await ok(route, { notifications: items, next_cursor: '', has_more: false }); return true }
    if (path === '/notifications/stream') {
      streams.push(route.request().headers().authorization)
      // The first stream answers once the test sends the signal; the page reconnects after it ends,
      // and that stream never answers, so no further hint can arrive.
      if (streams.length === 1) {
        await signaled
        await route.fulfill({ status: 200, headers: { 'Content-Type': 'text/event-stream', 'Cache-Control': 'private, no-store' }, body: ': connected\n\nevent: notification\ndata: {}\n\n' })
      }
      return true
    }
    return false
  })
  await page.goto('/')
  await login(page)
  await page.locator('#nav-notifications').click()
  const rows = page.locator('.notification-item')
  await expect(rows).toHaveCount(1)
  await expect(page.locator('#nav-notifications .nav-count')).toHaveText('1')
  await expect.poll(() => streams).toEqual(['Bearer test-issued-token'])
  // A like arrives: the signal on the open stream brings the new count long before the next poll,
  // and the page offers to refresh instead of moving the list under the reader.
  items = [notification(2), ...items]
  release()
  await expect(page.locator('#nav-notifications .nav-count')).toHaveText('2', { timeout: 5000 })
  await expect(page.locator('.notification-fresh')).toContainText('有新通知')
  await expect(rows).toHaveCount(1)
  await page.getByRole('button', { name: '点击刷新', exact: true }).click()
  await expect(rows).toHaveCount(2)
  await expect(page.locator('.notification-fresh')).toHaveCount(0)
})
