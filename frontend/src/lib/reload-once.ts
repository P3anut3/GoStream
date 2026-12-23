// 发布了新版本以后，早就打开的页面还是旧版本。它要的脚本服务端都留着，万一还是没有拿到（比如 Redis 清空过），
// Vite 会发出 vite:preloadError：刷新一次，换成新版本的页面。刚刷新过还是不行，就不再刷，免得刷个不停。

const KEY = 'gostream:reloaded-at'
const AGAIN_AFTER = 60_000 // 离上次刷新不到 1 分钟就不再刷

export function reloadOnMissingScript(target: EventTarget, storage: Pick<Storage, 'getItem' | 'setItem'>, reload: () => void, now: () => number = Date.now) {
  target.addEventListener('vite:preloadError', event => {
    try {
      if (now() - Number(storage.getItem(KEY)) < AGAIN_AFTER) return
      storage.setItem(KEY, String(now()))
    } catch { return } // 记不下来就不刷新，因为没法保证只刷一次
    event.preventDefault() // 马上就刷新了，不用再报错
    reload()
  })
}
