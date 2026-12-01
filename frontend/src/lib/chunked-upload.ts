import SparkMD5 from 'spark-md5'
import { ApiError, type RequestOptions } from '../api/client'
import type { VideoUpload } from '../types'

// 分片上传（M5 第三步）：算出整个文件的 MD5 → 建上传会话 → 几片同时传还缺的分片 → 合并。
// 会话 ID 按用户记在 localStorage 里：刷新页面后重新选同一个文件，只传还缺的分片。
// 会话 ID 不是凭证：服务端每个接口都比对用户，别人拿到也用不了。

/** 服务端返回的上传会话（创建会话和查询进度时）。 */
export interface ChunkSession {
  session_id: string
  filename: string
  size: number
  chunk_size: number
  chunks: number
  md5: string
  received: number[]
  state: 'uploading' | 'merging' | 'completed'
  expires_at: string
}

export interface UploadProgress {
  phase: 'hashing' | 'uploading' | 'merging'
  loaded: number // 已经处理完的字节数
  total: number
}

type Store = Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>

export interface ChunkedUploadOptions {
  /** 带登录的请求，就是 session.call(path, options, 'required')。 */
  call: <T>(path: string, options?: RequestOptions) => Promise<T>
  userId: number
  signal: AbortSignal
  onProgress?: (progress: UploadProgress) => void
  /** 会话建好或找回来以后告诉调用方：取消上传时要用它的 ID。 */
  onSession?: (id: string) => void
  /** 同时传几片，默认 3。 */
  parallel?: number
  /** 记会话的地方，默认 localStorage；null 表示不记，刷新后不能续传。 */
  storage?: Store | null
  /** 等一会儿再试；测试里换成不真正等待的。 */
  wait?: (ms: number, signal: AbortSignal) => Promise<void>
}

const READ_SIZE = 5 * 1024 * 1024 // 算整个文件的 MD5 时每次读 5 MiB
const CHUNK_RETRIES = 3 // 一片最多重试 3 次
const MERGE_WAIT = 2000 // 合并没成，隔 2 秒查一次进度再决定
const COMPLETE_ATTEMPTS = 90 // 合并最多试 90 次：足够等一个崩溃的合并锁过期（2 分钟）
const RETRYABLE = [0, 429, 503] // 网络错误、请求太频繁、服务暂时不可用：等一会儿可以再试
const GONE = [400, 404, 415] // 会话没了（过期、被取消，或者文件没通过校验被删掉）：下次从头传
const SESSION_ID = /^[0-9a-f]{32}$/

interface SavedUpload { id: string; md5: string; expires: number }

// 浏览器拿不到文件的路径：文件名、大小、修改时间都一样，就当作同一个文件。
// 万一内容不一样，合并时整个文件的 MD5 对不上，服务端会删掉这个会话。
export const fileKey = (file: File) => `${file.name}|${file.size}|${file.lastModified}`
const storageKey = (userId: number) => `gostream:chunked-uploads:v1:${userId}`

function defaultStorage(): Store | null {
  try { return globalThis.localStorage ?? null } catch { return null }
}

// savedUploads 读出这个用户记下的会话，顺手丢掉过期的和不像会话 ID 的；读不出来就当没有。
function savedUploads(storage: Store | null, userId: number): Record<string, SavedUpload> {
  try {
    const all = JSON.parse(storage?.getItem(storageKey(userId)) || '{}') as Record<string, SavedUpload>
    return Object.fromEntries(Object.entries(all).filter(([, saved]) => typeof saved?.id === 'string' && SESSION_ID.test(saved.id) &&
      typeof saved.md5 === 'string' && typeof saved.expires === 'number' && saved.expires > Date.now()))
  } catch { return {} }
}

function saveUploads(storage: Store | null, userId: number, uploads: Record<string, SavedUpload>) {
  try {
    if (Object.keys(uploads).length) storage?.setItem(storageKey(userId), JSON.stringify(uploads))
    else storage?.removeItem(storageKey(userId))
  } catch { /* 存不下（比如无痕模式）只是刷新后不能续传 */ }
}

function remember(storage: Store | null, userId: number, file: File, session: ChunkSession) {
  const uploads = savedUploads(storage, userId)
  uploads[fileKey(file)] = { id: session.session_id, md5: session.md5, expires: Date.parse(session.expires_at) || 0 }
  saveUploads(storage, userId, uploads)
}

function forget(storage: Store | null, userId: number, file: File) {
  const uploads = savedUploads(storage, userId)
  delete uploads[fileKey(file)]
  saveUploads(storage, userId, uploads)
}

// sleep 等 ms 毫秒；signal 取消时马上结束，抛出取消的原因。
export function sleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) { reject(signal.reason); return }
    const onAbort = () => { clearTimeout(timer); reject(signal.reason) }
    const timer = setTimeout(() => { signal.removeEventListener('abort', onAbort); resolve() }, ms)
    signal.addEventListener('abort', onAbort, { once: true })
  })
}

// hashFile 一块一块地读文件、算 MD5：一次只占 5 MiB 内存，每读一块都让出一次主线程，页面不会卡住不动。
export async function hashFile(file: Blob, signal: AbortSignal, onProgress: (progress: UploadProgress) => void = () => {}): Promise<string> {
  const md5 = new SparkMD5.ArrayBuffer()
  for (let offset = 0; offset < file.size; offset += READ_SIZE) {
    signal.throwIfAborted()
    md5.append(await file.slice(offset, offset + READ_SIZE).arrayBuffer())
    onProgress({ phase: 'hashing', loaded: Math.min(offset + READ_SIZE, file.size), total: file.size })
  }
  signal.throwIfAborted()
  return md5.end()
}

// uploadInChunks 分片上传 file，返回合并好的视频，和普通上传返回的一样。
// 服务端没有分片上传（没配 Redis 时是 404）或者暂时用不了（503）时返回 null，由调用方改用普通上传。
export async function uploadInChunks(file: File, options: ChunkedUploadOptions): Promise<VideoUpload | null> {
  const { call, signal, userId } = options
  const storage = options.storage === undefined ? defaultStorage() : options.storage
  const report = options.onProgress ?? (() => {})
  let session = await resume(file, options, storage)
  if (!session) {
    const md5 = await hashFile(file, signal, report)
    try {
      session = await call<ChunkSession>('/uploads/sessions', { method: 'POST', body: { filename: file.name, size: file.size, md5 }, signal })
    } catch (error) {
      if (error instanceof ApiError && (error.status === 404 || error.status === 503)) return null
      throw error
    }
    signal.throwIfAborted()
    remember(storage, userId, file, session)
  }
  options.onSession?.(session.session_id)
  try {
    const merged = await finish(file, session, options, report)
    forget(storage, userId, file)
    return merged
  } catch (error) {
    if (error instanceof ApiError && GONE.includes(error.status)) forget(storage, userId, file)
    throw error
  }
}

// resume 找回这个文件之前没传完的会话：没记过、过期了或者对不上时返回 null。服务端暂时用不了（503）
// 也返回 null，但不忘掉记录：接下来建会话会再试一次，还是不行就改用普通上传。
async function resume(file: File, options: ChunkedUploadOptions, storage: Store | null): Promise<ChunkSession | null> {
  const saved = savedUploads(storage, options.userId)[fileKey(file)]
  if (!saved) return null
  try {
    const session = await options.call<ChunkSession>(`/uploads/sessions/${saved.id}`, { signal: options.signal })
    if (session.size === file.size && session.md5 === saved.md5) return session
  } catch (error) {
    if (error instanceof ApiError && error.status === 503) return null
    if (!(error instanceof ApiError) || error.status !== 404) throw error
  }
  forget(storage, options.userId, file)
  return null
}

// finish 传完缺的分片再合并。合并返回 409（还缺分片，或者别的请求正在合并）或者暂时失败时，
// 等一会儿查一次进度再决定：缺分片就补上，正在合并就接着等。合并的进程崩了的话，
// 它的锁 2 分钟后过期，下一次合并请求会接手。
async function finish(file: File, session: ChunkSession, options: ChunkedUploadOptions, report: (progress: UploadProgress) => void): Promise<VideoUpload> {
  const { call, signal } = options
  const wait = options.wait ?? sleep
  const path = `/uploads/sessions/${session.session_id}`
  for (let attempt = 1; ; attempt++) {
    if (session.state === 'uploading') await uploadMissing(file, session, options, report)
    report({ phase: 'merging', loaded: file.size, total: file.size })
    try {
      return await call<VideoUpload>(`${path}/complete`, { method: 'POST', signal })
    } catch (error) {
      if (!(error instanceof ApiError) || ![409, ...RETRYABLE].includes(error.status) || attempt >= COMPLETE_ATTEMPTS) throw error
    }
    await wait(MERGE_WAIT, signal)
    session = await call<ChunkSession>(path, { signal })
  }
}

// uploadMissing 同时传 parallel 片还没收到的分片。每片先算这一片的 MD5，放进 X-Chunk-MD5，由服务端校验。
// 网络错误和 503 最多重试 3 次（等 1、2、4 秒），429 按服务端给的 Retry-After 等；别的错误马上停下，
// 同时取消正在传的其他分片。409 说明已经开始合并了（比如在另一个标签页），交给合并那一步。
async function uploadMissing(file: File, session: ChunkSession, options: ChunkedUploadOptions, report: (progress: UploadProgress) => void) {
  const { call, signal } = options
  const wait = options.wait ?? sleep
  const length = (index: number) => Math.min(session.chunk_size, session.size - index * session.chunk_size)
  const received = new Set(session.received)
  const queue = [...Array(session.chunks).keys()].filter(index => !received.has(index))
  let loaded = [...received].reduce((sum, index) => sum + length(index), 0)
  report({ phase: 'uploading', loaded, total: session.size })
  // stop 跟着外面的 signal 一起取消；一片失败时也用它取消其他正在传的分片。
  const stop = new AbortController()
  const abort = () => stop.abort(signal.reason)
  signal.addEventListener('abort', abort, { once: true })
  let merging = false
  // send 传第 index 片，返回 false 表示会话已经开始合并、不再收分片。
  const send = async (index: number): Promise<boolean> => {
    const start = index * session.chunk_size
    const body = await file.slice(start, start + length(index)).arrayBuffer()
    const headers = { 'X-Chunk-MD5': SparkMD5.ArrayBuffer.hash(body) }
    for (let retry = 0; ; retry++) {
      stop.signal.throwIfAborted()
      try {
        await call<void>(`/uploads/sessions/${session.session_id}/chunks/${index}`, { method: 'PUT', body, headers, signal: stop.signal })
        return true
      } catch (error) {
        if (error instanceof ApiError && error.status === 409) return false
        if (!(error instanceof ApiError) || !RETRYABLE.includes(error.status) || retry >= CHUNK_RETRIES) throw error
        await wait(error.retryAfter ? error.retryAfter * 1000 : 1000 * 2 ** retry, stop.signal)
      }
    }
  }
  const worker = async () => {
    for (let index = queue.shift(); index !== undefined && !merging; index = queue.shift()) {
      if (!await send(index)) { merging = true; return }
      loaded += length(index)
      report({ phase: 'uploading', loaded, total: session.size })
    }
  }
  try {
    await Promise.all(Array.from({ length: Math.min(options.parallel ?? 3, queue.length) }, () => worker().catch(error => {
      stop.abort(error)
      throw error
    })))
  } finally {
    signal.removeEventListener('abort', abort)
  }
}

// cancelChunkedUpload 取消服务端的上传会话，并忘掉本机的记录；会话已经没了（404）也算取消成功。
export async function cancelChunkedUpload(id: string, file: File, options: Pick<ChunkedUploadOptions, 'call' | 'userId' | 'storage'>): Promise<void> {
  forget(options.storage === undefined ? defaultStorage() : options.storage, options.userId, file)
  try {
    await options.call<void>(`/uploads/sessions/${id}`, { method: 'DELETE' })
  } catch (error) {
    if (!(error instanceof ApiError) || error.status !== 404) throw error
  }
}
