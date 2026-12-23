# GoStream Vue 工作台

Vue 3 + TypeScript + Pinia + Vue Router + Vite。API 继续使用项目根目录的 Gin 服务，不改变后端接口。需要 Node.js 24。

```powershell
npm ci
npm run dev
```

开发页面为 http://127.0.0.1:5173/，默认代理 API 到 http://127.0.0.1:19080/。后端直接在 8080 运行时，在执行 dev 的 PowerShell 设置 `$env:GOSTREAM_DEV_PROXY='http://127.0.0.1:8080'`。它只是本机开发配置，不包含任何数据库密码或 JWT 签名密钥。

```powershell
npm test
npm run build
npx playwright install chromium
npm run test:e2e
```

build 先执行 vue-tsc 类型检查，再生成 `../web/dist`。从仓库根目录启动 Go 后即可访问已构建页面，不需要同时运行 Vite。Dockerfile 会自动完成前端构建。

单元测试验证请求、会话隔离、Feed 分页、发布复用、分片上传（摘要、3 片并发、重试与退避、续传、合并时的 409、取消、退回普通上传）和通知（未读数轮询、游标续读、已读、推送的事件解析、重连退避和退回轮询）；默认 Playwright 测试使用 API 响应夹具，不代表真实后端成功。真实双账号浏览器验收通过根目录的隔离 Compose 测试运行：

```powershell
$env:GOSTREAM_COMPOSE_TEST='1'
$env:GOSTREAM_COMPOSE_BROWSER_TEST='1'
try {
    go test ./cmd/server -run '^TestComposeEnvironmentIntegration$' -count=1 -v -timeout=10m
} finally {
    Remove-Item Env:GOSTREAM_COMPOSE_TEST,Env:GOSTREAM_COMPOSE_BROWSER_TEST
}
```

这段命令应在仓库根目录运行，要求四个 Docker 镜像已准备、当前 API 镜像已重建，且 frontend 的 npm 依赖和 Playwright Chromium 已安装。它创建随机 Compose 项目、凭证、端口和卷，最终清理；不对开发库或原 Windows MySQL 造测试数据。

`tests/fixtures/playable.mp4` 是脚本 `scripts/create-test-video.mjs` 用浏览器录制的移动色块，供真实上传、MP4 解码、播放和 Range 验收使用，不来自用户媒体。默认 API 响应夹具和真实浏览器测试是两类证据。截图、失败 trace 输出到已忽略的 `test-results/`。

access token 和草稿只在页面内存；refresh token 在 HttpOnly Cookie 里，页面脚本读不到。localStorage 里只有分片上传的续传记录（会话 ID、文件的 MD5 和过期时间），它们不是凭证。打开或刷新页面时，路由守卫先等 `session.restore()` 用 Cookie 换一个新的 access token，所以刷新页面不用重新登录（草稿仍会丢失）；access token 过期前 1 分钟自动续期，请求收到 401 时先刷新一次再重发。页面不持有 JWTSecret。Hash 路由避免与 /videos 等后端 API 路径冲突。

通知（`src/stores/notifications.ts`、`src/api/stream.ts`、`src/views/NotificationsView.vue`）：登录后侧栏“通知”显示未读数，登录或恢复登录时查一次，并打开推送连接 `/notifications/stream`。EventSource 不能带 Authorization 头，所以用 fetch 读 SSE 响应体、自己切出事件。推送连着时不轮询，收到提示才查未读数；推送断开、页面切到后台或服务端没有推送（404）时每 60 秒查一次，断开后按 1、2、4…最多 30 秒（乘 0.5～1 的随机数）重连，60 秒什么都没收到也会重连，401 时换一次 token。查询失败时保留原来的数字，换账号时丢弃旧账号还没返回的结果。通知页已经加载过列表、推送又带来新通知时，顶部提示“有新通知，点击刷新”。通知页按游标加载更多；点一条先标记已读再打开视频；“全部已读”带上已加载的最新一条的 id（`up_to`），之后才到的通知仍是未读。用户名、标题和评论内容按文本显示。`vite preview` 也会沿用开发代理，把接口请求转发到 19080。

分片上传（`src/lib/chunked-upload.ts`、`src/stores/publish.ts`、`src/views/PublishView.vue`）：点“上传并发布”后，先用 spark-md5 每次读 5 MiB 算出整个文件的 MD5（进度条显示“正在计算文件摘要”），再建上传会话，同时传 3 片（每片先算自己的 MD5，放进请求头 `X-Chunk-MD5`），最后请服务端合并，之后和原来一样上传封面、发布。分片大小由服务端的会话决定。网络错误和 503 每片最多重试 3 次（等 1、2、4 秒），429 按 `Retry-After` 等；一片失败就取消其他正在传的分片。合并返回 409（还缺分片，或别的标签页正在合并）时，隔 2 秒查一次进度再决定，最多问 90 次，足够等一个崩溃的合并锁过期。会话 ID 按用户记在 localStorage 的 `gostream:chunked-uploads:v1:{用户 ID}` 里，以文件名、大小和修改时间区分文件：刷新页面后重新选同一个文件，先查进度，只传缺的分片。“取消上传”会中断请求、删掉服务端的会话和本机记录，合并开始后不能取消。建会话返回 404（服务端没配 Redis）或 503 时，100 MiB 以内的视频改用 `POST /uploads/videos` 一次传完。spark-md5 没有自带类型，`src/spark-md5.d.ts` 只声明了用到的两个方法。会话里 `direct` 是 `true` 时（服务端用对象存储，Compose 里就是），每一片先 `POST /uploads/sessions/{id}/parts/{n}` 要一个带签名的地址，再把这一片 `PUT` 到那个地址，内容不经过 API；请求头是 `Content-MD5`，由存储核对。这时续传以前先重新算一遍整个文件的 MD5，对得上才接着传：服务端不再核对整个文件，万一选的是另一个名字、大小、时间都一样的文件，不能接在后面。默认 Playwright 测试把分片接口当作不存在（404），所以没有专门模拟的测试不会把请求转发到 19080。
