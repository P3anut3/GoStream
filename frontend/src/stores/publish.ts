import { defineStore } from 'pinia'
import { computed, ref, shallowRef, watch } from 'vue'
import { useSessionStore } from './session'
import { MAX_PLAIN_VIDEO_SIZE, isUploadedVideoURL, validateFile } from '../lib/media'
import { cancelChunkedUpload, uploadInChunks, type UploadProgress } from '../lib/chunked-upload'
import { ApiError, errorMessage, type RequestOptions } from '../api/client'
import type { CoverUpload, VideoUpload } from '../types'

export const usePublishStore = defineStore('publish', () => {
  const session = useSessionStore()
  const title = ref(''), source = ref<'file' | 'url'>('file'), playURL = ref('')
  const file = shallowRef<File | null>(null), cover = shallowRef<File | null>(null)
  const uploaded = ref<VideoUpload | null>(null), uploadedCover = ref<CoverUpload | null>(null)
  const message = ref(''), busy = ref(false)
  // 分片上传的进度：算摘要、上传、合并；不在分片上传时是 null。
  const progress = ref<UploadProgress | null>(null)
  const cancelling = ref(false)
  // 合并已经开始以后就不能取消了：服务端的会话不再接受改动。
  const cancellable = computed(() => busy.value && !cancelling.value && !!progress.value && progress.value.phase !== 'merging')
  let controller: AbortController | null = null // 正在进行的上传；取消、退出登录时用它中断请求
  let chunked = '' // 正在分片上传的会话 ID
  function reset() {
    controller?.abort()
    title.value = ''; source.value = 'file'; playURL.value = ''; file.value = null; cover.value = null; uploaded.value = null; uploadedCover.value = null; message.value = ''; progress.value = null
  }
  watch(() => session.revision, reset, { flush: 'sync' })
  function choose(value: File | undefined, kind: 'video' | 'cover') {
    if (busy.value || !value) return
    const error = validateFile(value, kind)
    if (error) { message.value = error; return }
    message.value = ''
    if (kind === 'video') { file.value = value; uploaded.value = null } else { cover.value = value; uploadedCover.value = null }
  }
  function removeCover() { if (!busy.value) { cover.value = null; uploadedCover.value = null } }
  // 分片上传的每个请求都要登录；token 过期时 session.call 会换一次再发。
  const authed = <T>(path: string, options?: RequestOptions) => session.call<T>(path, options, 'required')
  // uploadVideo 先用分片上传；服务端没有分片上传（没配 Redis）或者暂时用不了时，100 MiB 以内的视频改用普通上传。
  async function uploadVideo(video: File, userId: number, signal: AbortSignal): Promise<VideoUpload> {
    const merged = await uploadInChunks(video, {
      call: authed, userId, signal,
      onProgress: value => { progress.value = value },
      onSession: id => { chunked = id },
    })
    if (merged) return merged
    progress.value = null
    if (video.size > MAX_PLAIN_VIDEO_SIZE) throw new Error('现在只能上传 100 MiB 以内的视频，请稍后再试')
    const data = new FormData(); data.append('file', video)
    return await session.call<VideoUpload>('/uploads/videos', { method: 'POST', body: data, signal }, 'required')
  }
  // cancel 取消正在进行的分片上传：先中断请求，publish 收尾时再删掉服务端的会话，空出名额。
  function cancel() {
    if (!cancellable.value) return
    cancelling.value = true
    controller?.abort()
  }
  async function publish(): Promise<boolean> {
    if (busy.value) return false
    message.value = ''
    const normalizedTitle = title.value.trim()
    if (!session.token || !session.user) { message.value = '请先登录后再发布'; return false }
    if (!normalizedTitle || [...normalizedTitle].length > 100) { message.value = '请输入 1～100 个字符的标题'; return false }
    if (source.value === 'file' && !file.value) { message.value = '请先选择视频文件'; return false }
    if (source.value === 'url' && !isUploadedVideoURL(playURL.value.trim())) { message.value = '请填写本人上传接口返回的 /media/videos/ 视频地址'; return false }
    const revision = session.revision, userId = session.user.id
    const checkSession = () => { if (revision !== session.revision) throw new Error('登录状态已变化，请重新登录后发布') }
    busy.value = true; session.publishing = true; cancelling.value = false
    controller = new AbortController(); chunked = ''
    const { signal } = controller
    try {
      let videoURL = playURL.value.trim(), coverURL = '/cover.svg'
      if (source.value === 'file') {
        if (!uploaded.value) {
          message.value = '正在上传视频，请稍候……'
          const result = await uploadVideo(file.value!, userId, signal)
          checkSession()
          if (!result?.play_url) throw new Error('上传响应缺少视频地址')
          uploaded.value = result; progress.value = null
        }
        videoURL = uploaded.value.play_url
      }
      if (cover.value) {
        if (!uploadedCover.value) {
          message.value = '正在上传封面，请稍候……'
          const data = new FormData(); data.append('file', cover.value)
          const result = await session.call<CoverUpload>('/uploads/covers', { method: 'POST', body: data, signal }, 'required')
          checkSession()
          if (!result?.cover_url) throw new Error('上传响应缺少封面地址')
          uploadedCover.value = result
        }
        coverURL = uploadedCover.value.cover_url
      }
      checkSession(); message.value = '正在发布视频信息……'
      await session.call('/videos', { method: 'POST', body: { title: normalizedTitle, play_url: videoURL, cover_url: coverURL } }, 'required')
      checkSession(); reset(); session.notify('视频已发布，去看看你的新片段吧'); return true
    } catch (cause) {
      progress.value = null
      if (cancelling.value && revision === session.revision) {
        // 用户点了取消：删掉服务端的会话和本机记录。还没建会话（正在算摘要）时什么也不用删。
        try {
          if (chunked) await cancelChunkedUpload(chunked, file.value!, { call: authed, userId })
          message.value = '已取消上传'
        } catch (error) { message.value = '取消上传失败：' + errorMessage(error) }
        return false
      }
      if (revision === session.revision) {
        let hint = uploaded.value || uploadedCover.value ? '。已上传文件会在本次登录中复用，可重试。' : ''
        // 会话还在时，已经收到的分片不会丢：再点一次，或者刷新后重新选同一个文件，都只补传缺的分片。
        if (!hint && chunked && !(cause instanceof ApiError && [400, 404, 415].includes(cause.status))) hint = '。已经传上去的分片会保留，重试或刷新后重新选同一个文件，都能接着传。'
        message.value = errorMessage(cause) + hint
      }
      return false
    } finally { busy.value = false; session.publishing = false; cancelling.value = false; controller = null; chunked = '' }
  }
  return { title, source, playURL, file, cover, uploaded, uploadedCover, message, busy, progress, cancellable, choose, removeCover, publish, cancel, reset }
})
