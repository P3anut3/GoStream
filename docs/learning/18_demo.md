# 演示流程

一个约 10 分钟的演示，用两个账号走完“发布 → 浏览 → 互动 → 作者实时收到通知”，再看指标，最后（可选）跑一次缩短版的故障演练。每一步写了怎么操作、能看到什么、可以讲哪个技术点。下面的截图和数字来自 `scripts/demo-screenshots.sh` 在一次性环境里的真实运行（2026-12-07），它用 Playwright 把第 2～5 步自动走一遍，任何一步不通就失败，所以这份文档和代码是对得上的。

## 准备（1 分钟）

按 README 的“快速启动”起好 Compose 环境，然后打开两个浏览器窗口：一个普通窗口给作者 alice，一个无痕窗口给粉丝 bob（两个窗口的 Cookie 互不影响）。都打开 `http://127.0.0.1:19080/`。

可以讲：一条 `docker compose up` 起七个服务（网关、两个 api 实例、worker、mysql、redis、rabbitmq、对象存储）；19080 是网关的端口，它把请求分给两个 api；API 和 worker 是同一个镜像的两个入口；api 等 MySQL、Redis 和对象存储健康以后才启动，网关每秒问它一次 `/readyz`；端口只开在 127.0.0.1。架构图见[架构说明](17_architecture.md)。

## 1. 作者发布视频（2 分钟）

alice 点右上角“登录 / 注册”，注册（注册后自动登录），点“发布视频”，选一个 MP4，填标题，点“上传并发布”。发布成功后回到视频库，新视频在最前面。

![作者在发布页选好文件、填好标题](images/demo-publish.png)

可以讲：

- 配了 Redis 时，页面走分片上传：先用 spark-md5 算整个文件的 MD5，建上传会话（服务端决定每片 5 MiB 和片数），3 片同时传；每一片先向 API 要一个带签名的地址，再直接传给对象存储，视频的内容不经过 API，签名里写死了片号、长度和 MD5；刷新页面后重新选同一个文件，只传缺的片；合并时拿带令牌、会过期的锁，同时到达的合并只做一次，合并后校验大小和 MP4 文件头。打开浏览器的开发者工具看网络请求，能看到 `POST …/parts/0` 后面跟着一个 `PUT /gostream-media/videos/…`。
- 想演示续传，就选一个几十 MB 的视频，上传到一半刷新页面，再选同一个文件。
- 发布时只接受本人上传过的文件：后端用文件名、当前用户和类型去查上传记录。

## 2. 粉丝浏览（1 分钟）

bob 注册，首页就是最新流，能看到 alice 的视频、作者名和点赞数；点标题进详情页，能播放。

![粉丝看到的首页：最新流](images/demo-feed.png)

可以讲：

- 最新流按 (created_at, id) 倒序，游标里带位置并用单独的密钥签名，客户端改不了；有联合索引，EXPLAIN 验证过。
- Redis 里缓存最新 500 条的顺序（有序集合）和公开字段（哈希），作者名和点赞数每次批量查 MySQL（一页两条查询，不是每条视频查一次）；点赞数是 worker 数好的一行，不现数。发布或删除作品时增量更新时间线，过期后重建，同时只重建一次（singleflight）。
- 详情页先查进程内缓存（5 秒），再查 Redis，都没有再查 MySQL；不存在的 ID 也缓存 30 秒。视频文件支持 Range 请求，所以能拖动进度条。

## 3. 粉丝点赞、评论、关注（2 分钟）

bob 在详情页点“点赞”，写一条评论发表，再点“关注”。

![粉丝点赞、评论、关注之后的详情页](images/demo-detail.png)

可以讲：

- 每个请求带 access token（15 分钟），中间件验证签名后，还在 Redis 里确认这个登录会话还在，所以退出登录立刻生效。
- 点赞、评论、关注这些写操作每个用户每分钟共 60 次，超过返回 429 和 `Retry-After`；计数放在 Redis 里供多个实例共用，Redis 出错时改用单机计数。
- 点赞先存进 RabbitMQ 的仲裁队列，存好就回复成功；worker 攒一批，把点赞和发件箱事件在同一个 MySQL 事务里提交，平时晚 0.1 秒左右。RabbitMQ 用不了时 API 自己直接写。重复点赞不产生事件，给自己的视频点赞不通知；关注不产生通知。

## 4. 作者不刷新就收到通知（2 分钟）

切回 alice 的窗口，不要刷新：侧栏“通知”旁边在 1 秒左右出现 1，评论之后变成 2。点“通知”，能看到谁赞了、谁评论了哪个视频。

![作者的页面：侧栏出现未读数 2](images/demo-unread.png)

![作者的通知页](images/demo-notifications.png)

可以讲：

- 这条链路是：发件箱 → worker 的投递员（每秒领一批，发到 RabbitMQ，等发布确认后才标记已发送）→ 通知队列 → worker 的消费者（写成通知，写好才确认）→ Redis 发布订阅 → 每个 API 实例里的 Hub（作者连在哪个实例上，就由哪个推）→ 作者开着的 SSE 连接 → 页面重新取未读数。
- 投递是“最少一次”：worker 崩溃、重连时可能重复投递，通知表的唯一键 (recipient_id, event_id) 让重复无害。故障演练里 RabbitMQ 停 60 秒、worker 被 SIGKILL，点赞事件和通知都是一一对应。
- 推送只是“有新东西”的提示，通知以 MySQL 为准；推送断了、页面在后台时退回每 60 秒查一次。截图里首页的点赞数还是 0：推送只更新通知，不刷新列表。
- 实测：四次自动彩排里（2026-12-07 三次，12-08 加固以后更新截图时一次），从粉丝点赞（或评论）到作者页面出现未读数，用了 0.83～1.34 秒；主要是投递员每秒轮询一次的等待。

## 5. 看指标（1 分钟）

指标在只对本机开放的调试端口上，每个 api 实例一个，在 16060～16069 里（`docker compose --env-file .env.compose ps api` 能看到是哪两个），各记各的数。用 PowerShell 时把 `curl` 换成 `curl.exe`：

```bash
curl -s http://127.0.0.1:16060/metrics
```

一次自动彩排之后，里面有这些行（节选）：

```text
gostream_feed_timeline_reads_total{result="hit"} 4
gostream_feed_timeline_reads_total{result="rebuilt"} 4
gostream_http_requests_total{method="GET",route="/feed",status="200"} 8
gostream_http_requests_total{method="POST",route="/uploads/sessions",status="201"} 3
gostream_http_requests_total{method="POST",route="/videos/:id/comments",status="201"} 1
gostream_http_requests_total{method="PUT",route="/videos/:id/like",status="204"} 1
```

可以讲：

- 请求数、耗时直方图、正在处理的请求数（RED 方法）；`route` 用路由模板（`/videos/:id/like`），不用实际路径，否则每个视频一条时间序列。
- 时间线重建了 4 次：第一次读取时建一次，之后每发布一个视频就整条失效、下一次读取时重建（发了 3 个）。
- pprof 也在这个端口，比如看内存：`go tool pprof -top http://127.0.0.1:16060/debug/pprof/heap`。公开端口（19080）上这两类路径都是 404。

## 6. 不停机发布（可选，2 分钟）

打开网关的状态页 `http://127.0.0.1:18404/`，能看到两个 api 实例各处理了多少请求。然后在项目根目录运行（会重新构建镜像，没有改代码也能跑；想看到真的换，随便改一行页面文字）：

```powershell
go run ./cmd/rollout
```

它跑的时候一直刷新 `http://127.0.0.1:19080/`，页面不会断。状态页上能看到：先多出第三个实例，它接了一会儿请求以后，旧的一个变成不接新请求，然后消失；再来一轮。退回上一个版本：

```powershell
go run ./cmd/rollout -rollback
```

可以讲：

- 停一个实例，要先让 `/readyz` 回答 503、端口不关，等网关发现，再关端口、等手上的请求做完；收到信号就关端口的话，网关还不知道，会接着发请求过来。
- 新实例过了四关才停旧的：说自己准备好了、直接问它几个地址都对、网关认它、接真实的请求没有出错。
- 几十秒里新旧两个版本同时在线，所以页面文件、表结构、队列里的消息，都要两个版本用得了。
- 数字见[多个 API 实例](28_multiple_instances.md)第 9 节。

## 7. 故障演练（可选，2～3 分钟）

跑一个缩短版的演练，它在另一个一次性项目里进行，不影响上面的演示数据：

```bash
bash scripts/fault-drill.sh -quick -drills redis-stop
```

报告会说明 Redis 停掉期间首页、详情、`/me` 仍然 200，登录和开始分片上传明确返回 503，点赞照常；API 的 Redis 熔断很快打开，Redis 回来几秒以后关闭；页面收到提示。可以接着讲完整演练的发现和修复：客户端放弃的请求被记成 500、查询没有超时，这两条在加固第一步修好，锁表演练前后对比（放弃的请求从 500 变成 499，MySQL 里等锁的连接从一直累积变成封顶、解锁前清零）；加固第二步加了 Redis 熔断（Redis 卡住 30 秒时首页中位数从 303 毫秒回到 2.1 毫秒），后一半让 worker 补发没发出去的提示（Redis 卡住期间的通知，作者的页面原来一次提示都收不到，现在解冻后 0.1 秒收到，这次赶巧，最晚约 6 秒）。详见[故障演练](15_fault_drills.md)第 9～12 节。想现场演示修复，可以只跑锁表演练（正常时长）：`bash scripts/fault-drill.sh -drills mysql-lock`。

## 自动彩排

演示前可以先自动走一遍第 1～4 步，顺便刷新上面的截图：

```bash
bash scripts/demo-screenshots.sh
```

它起一个随机名字的一次性 Compose 项目，用 Playwright 驱动 Chromium，两个账号各在自己的浏览器上下文里，发 3 个视频、点赞、评论、关注，检查作者的页面不刷新就出现未读数，截图存到 `docs/learning/images/demo-*.png`，最后打印几行指标；跑完连数据卷一起删掉，不碰开发环境。要先 `docker build -t gostream-api:dev .`、`npm --prefix frontend ci`，并装好 Playwright 的 Chromium（在 `frontend` 目录里运行 `npx playwright install chromium`）。本机一次约 30～60 秒。

## 演示时可能遇到的问题

- 作者页面没有出现未读数：看 worker 在不在跑（`docker compose --env-file .env.compose ps`），日志里有没有错误（`docker compose --env-file .env.compose logs worker`）。页面在后台时推送会断开，改成每 60 秒查一次，切回前台会马上重连。
- 上传被拒：只接受 MP4。分片上传最大 1 GiB（首页横幅上也这么写），没有 Redis 时的普通上传最大 100 MiB。
- 登录返回 429：同一个 IP 每分钟最多 10 次登录，等一分钟。
- 要从头再来：`docker compose --env-file .env.compose down -v` 会删掉全部数据卷（账号、视频、通知都没了），确认不要了再用。

演示时要说清楚的限制：只在单机上测量和演练过，没有生产流量；两个 api 实例在同一台机器上，网关和各个存储都只有一个；更多见[项目经历与面试准备](19_project_experience.md)。
