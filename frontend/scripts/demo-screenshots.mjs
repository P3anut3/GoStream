// Walks the demo of docs/learning/18_demo.md in a real browser against a running GoStream, with two
// accounts in two browser contexts, and saves the screenshots used by README.md and the demo document.
// It also prints how long the author's page took to show each new notification. It writes data (two
// accounts, three videos, a like, a comment, a follow), so scripts/demo-screenshots.sh runs it on a
// disposable Compose project; never point it at the dev stack.
//
//   node frontend/scripts/demo-screenshots.mjs <base URL> <output directory>
import { chromium } from '@playwright/test'
import { mkdir } from 'node:fs/promises'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const [baseURL, outDir] = process.argv.slice(2)
if (!baseURL || !outDir) {
  console.error('usage: node frontend/scripts/demo-screenshots.mjs <base URL> <output directory>')
  process.exit(2)
}
const fixture = fileURLToPath(new URL('../tests/fixtures/playable.mp4', import.meta.url))
const password = `demo-${Math.random().toString(36).slice(2, 12)}`
const titles = ['城市夜景延时', '周末做饭记录', '第一次用分片上传']
await mkdir(outDir, { recursive: true })

const browser = await chromium.launch()
const errors = []
async function newPage() {
  const context = await browser.newContext({ baseURL, viewport: { width: 1280, height: 800 }, locale: 'zh-CN' })
  const page = await context.newPage()
  page.on('pageerror', error => errors.push(error.message))
  page.setDefaultTimeout(20000)
  return page
}
// A screenshot waits for the toast ("账号已创建" and so on, 4.5 seconds) to go away, with the mouse
// out of the way (cards lift when hovered).
async function shot(page, name, options = {}) {
  await page.mouse.move(0, 0)
  await page.locator('.toast').waitFor({ state: 'hidden', timeout: 8000 })
  await page.screenshot({ path: path.join(outDir, name), ...options })
}
const step = message => console.log(`${new Date().toISOString().slice(11, 19)} ${message}`)

async function register(page, username) {
  await page.goto('/')
  await page.getByRole('button', { name: '登录 / 注册', exact: true }).click()
  await page.getByRole('button', { name: '注册账号', exact: true }).click()
  await page.getByLabel('用户名', { exact: true }).fill(username)
  await page.getByLabel('密码', { exact: true }).fill(password)
  const [response] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === '/login' && r.request().method() === 'POST'),
    page.locator('.auth-modal button[type="submit"]').click(),
  ])
  if (response.status() !== 200) throw new Error(`login of ${username}: status ${response.status()}`)
  await page.locator('#account-name').filter({ hasText: username }).waitFor()
}

// Publishes one video through the publish page; with Redis the page uploads it in chunks.
async function publish(page, title, screenshot) {
  await page.goto('/#/publish')
  await page.locator('#video-file').setInputFiles(fixture)
  await page.getByLabel('视频标题', { exact: true }).fill(title)
  if (screenshot) await shot(page, screenshot)
  const [response] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === '/videos' && r.request().method() === 'POST'),
    page.getByRole('button', { name: '上传并发布', exact: true }).click(),
  ])
  if (response.status() !== 201) throw new Error(`publish "${title}": status ${response.status()}`)
  await page.locator('.card-title', { hasText: title }).waitFor()
}

// Waits until the author's sidebar shows count unread notifications and returns the milliseconds since start.
async function unreadShows(page, count, start) {
  await page.locator('#nav-notifications .nav-count').filter({ hasText: new RegExp(`^${count}$`) }).waitFor()
  return Date.now() - start
}

try {
  step('author: register and publish three videos')
  const author = await newPage()
  await register(author, 'alice')
  for (const [i, title] of titles.entries()) await publish(author, title, i === titles.length - 1 ? 'demo-publish.png' : undefined)
  await author.goto('/')
  await author.locator('#nav-notifications[data-live="yes"]').waitFor() // the push stream is open

  step('fan: register, look at the feed')
  const fan = await newPage()
  await register(fan, 'bob')
  await fan.locator('.video-card').nth(titles.length - 1).waitFor()
  await shot(fan, 'demo-feed.png')

  step('fan: like, comment and follow; the author page should update by itself')
  await fan.locator('.card-title', { hasText: titles[titles.length - 1] }).click()
  await fan.locator('#detail-player').waitFor()
  let start = Date.now()
  await fan.getByRole('button', { name: '♡ 点赞', exact: true }).click()
  const likeDelay = await unreadShows(author, 1, start)
  await fan.getByLabel('写下你的评论').fill('拍得真好，等下一支！')
  start = Date.now()
  await fan.getByRole('button', { name: '发表评论', exact: true }).click()
  const commentDelay = await unreadShows(author, 2, start)
  await fan.locator('.follow-button').click()
  await fan.locator('.follow-button', { hasText: '已关注' }).waitFor()
  await fan.locator('.comment-text').first().waitFor()
  await fan.evaluate(() => window.scrollTo(0, 0))
  await shot(fan, 'demo-detail.png', { fullPage: true })
  await shot(author, 'demo-unread.png')

  step('author: open the notifications')
  await author.locator('#nav-notifications').click()
  await author.locator('.notification-item').nth(1).waitFor()
  await shot(author, 'demo-notifications.png')

  console.log(`the author's page showed the like after ${likeDelay} ms and the comment after ${commentDelay} ms, without reloading`)
  if (errors.length) throw new Error(`page errors: ${errors.join('; ')}`)
  console.log(`screenshots in ${outDir}`)
} finally {
  await browser.close()
}
