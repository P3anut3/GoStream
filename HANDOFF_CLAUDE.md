# GoStream 开发与教学交接（给 Claude）

交接日期：2026-11-02。请先阅读本文件，再核对实际源码。本文件区分已实现、已验证与后续设计，不要把计划当成现状。

## 1. 先明确项目和协作方式

实际项目根目录：`D:\code\Golang\GoStream`。

聊天工具可能默认打开 `D:\code\Golang\Titok`，但后续开发应进入 GoStream，不要在 Titok 新建一份项目。

用户目标是准备 Go 后端开发实习面试，正在边学习边开发短视频社区。已经会一些 Go 基础和 Gin，但对接口、依赖注入、分层、JWT、事务和工程组件仍需要具体调用链讲解。

必须延续的协作约定：

- 后端业务默认由用户练习实现。你给出真实文件位置、一小段任务、必要代码和讲解，再检查他的修改；不要未经要求把整个后端模块写完。
- 前端、测试、测试修复、构建、部署和通用工具由导师直接完成并执行。不要把测试脚本的问题交给用户排查。
- 用户明确说“你直接实现/替我修改”时，可以接手对应业务范围；这不等于后续全部业务都交给导师。
- 每次推进一个有实际流程的功能，解释输入、输出、权限、数据流和失败行为。不要反复只改目录、重复分层，或一次加入全部组件。
- 当前已经是正式项目，不要重新起一个“正式版”、推倒重写或复制整个参考工程。
- 用中文，适合初学者，重要决策说明动机和取舍；保留用户自主理解和编写代码的空间。

用户最后要求：生成交接文档，转由 Claude 继续。上一轮前端迁移已完成；下一项业务是 M2 关注关系与关注流。

## 2. 项目主线与参考基线

最早参考过 TikGok，但用户后来明确希望技术栈对齐：

https://github.com/LeoninCS/feedsystem_video_go

已核对的参考提交：`7c1c27d179bf22246931d249267a57df8b5cca4b`。若继续比较新版本，应重新查阅源码并标明版本，不从 README 宣传推断实现。

用户重视技术栈实际使用，功能不要求完全一样。目标覆盖 Gin、GORM、MySQL、JWT/bcrypt、YAML/env、Redis/go-redis、go-cache/singleflight、RabbitMQ/amqp091-go、API/Worker、Outbox、SSE、Vue/TS/Pinia/Router/Vite、分片上传/spark-md5、Compose、CI 和 pprof。

当前保持模块化单体。未来 API 与 Worker 可以是独立进程，不等于拆成业务微服务。不要重新引入最初 TikGok 的 Hertz、Kitex、注册发现等，除非用户另有要求。转码集群也不属于当前主线。对象存储原来也不做，2026-12-23 的 M7 第五步用上了：几个 API 实例要用同一份文件，放在某一个实例的磁盘上不行。

## 3. 接手先读这些文件

按顺序阅读，不需要先逐行扫描全部业务：

1. `docs/learning/00_project_roadmap.md`：统一里程碑和教学分工。
2. `docs/learning/11_reference_gap_review.md`：参考栈差距与真实边界。
3. `docs/learning/13_vue_migration.md`：最新前端、部署和验收记录。
4. `README.md`（首页、快速启动，后半部分是开发参考：本机运行、配置、HTTP 接口、测试、文件导航）、`frontend/README.md`：启动与复现命令；整体结构先看 `docs/learning/17_architecture.md`。
5. `cmd/server/main.go`：配置、依赖装配、实际路由和退出信号；`cmd/worker/main.go`：后台 worker（发件箱投递员，通知、计数、点赞、收件箱四个消费者）的配置、装配和退出信号。
6. `scripts/schema.sql`、`scripts/migrations/`：十张现有表及 001～013 迁移。
7. 改 Feed 或关注流前读 `internal/feed/{entity,cursor,service,repository,handler}.go`。

其他记录：07 为 M0 验收，08 配置，09 健康检查，10 Docker，12 Compose，14 Feed 首页缓存测量（M6 第四步的方法、结果和发现），15 故障演练（M6 第五步的方法、结果和发现，第 10、11 节是加固第一、二步的前后对比），16 开发记录（M1～M6 和加固逐步的记录，原来在 README 里），17 架构说明，18 演示流程，19 项目经历与面试准备（M6 第六步），20 热点视频测量（2026-12-15：读时现数、写的上限、一分钟 10 万个赞、通知积压），21 容量测量（2026-12-15：单接口逐级加压、混合负载，以及关注流被 MySQL `time_zone=SYSTEM` 拖垮的排查），22 容量测量新手版（2026-12-16：QPS、p99 等名词，数字怎么看，面试口语稿；用户看不懂 21 号文档时要的），23 时间线增量更新，24～28 高流量改造的五步（通知批量写、点赞计数表、点赞先进队列、关注流、多个 API 实例）。较早文档记录的是当时实现；最新现状以源码和 00/11/13 为准。

## 4. 已完成的模块

| 模块 | 当前能力 | 源码及边界 |
| --- | --- | --- |
| 用户与认证 | 注册、登录、当前用户、bcrypt、HS256 JWT、Bearer 中间件、refresh token 刷新与退出 | `internal/user`、`internal/auth`；用户模块已分层；access token 15 分钟并带会话 ID；refresh token 在 HttpOnly Cookie 里，7 天滑动过期，每次刷新都轮换，重复使用会注销会话；中间件每个请求确认会话还在 |
| 上传 | MP4 最大 100 MiB；JPEG/PNG 封面最大 5 MiB；校验、随机名、保存与上传记录；配置了对象存储时（Compose 里就是）文件和分片都在存储里，页面把分片直接传过去，见下面“多个 API 实例”；没配置时在本机磁盘上，下面说的是这种；分片上传（M5 第一至三步：`POST /uploads/sessions` 创建、`GET /uploads/sessions/:id` 查进度、`PUT /uploads/sessions/:id/chunks/:index` 上传一片、`DELETE /uploads/sessions/:id` 取消、`POST /uploads/sessions/:id/complete` 合并；发布页用 spark-md5 分片上传，可续传、可取消） | `internal/video/handler.go`、`cover.go`、`storage.go`；`chunk*.go`：会话存在 Redis（5 MiB 分片、最大 1 GiB、固定 24 小时、每人 3 个没传完的，Lua 脚本原子地检查上限再创建，别人的会话 404）；分片存在 `storage.chunk_dir`（Compose 里是 uploads 卷的 `chunks/`），先写临时文件、校验长度和 MD5 后改名，先写文件后记位图，取消先删 Redis 再删目录，分片每人每分钟 300 片；合并用带令牌、2 分钟过期的 Lua 锁（uploading → merging → completed），在会话目录里拼接并校验文件头、片长和整个文件的 MD5，先写 uploads pending（`upload_repository.go` 的 `AddMergedVideo`，1062 算成功）、再改名成 `{会话ID}.mp4` 进视频目录、最后标完成；前端 `frontend/src/lib/chunked-upload.ts`；取消、过期或合并后没删掉的分片目录由清理命令删除（M5 第四步，`chunk_cleanup.go`）；不是对象存储 |
| 发布 | 校验视频/封面归属，事务与行锁，创建作品并更新上传状态 | `internal/video/handler.go`、`upload_repository.go`；当前没有管理员审核 |
| 作品管理 | 公共列表、详情、我的视频、仅作者删除 | 部分仍直接在 Handler 使用 GORM，不宣称全项目已统一分层 |
| 最新 Feed | created_at DESC、id DESC；签名组合游标；limit+1；批量作者/点赞信息；最新流先读 Redis 时间线 | `internal/feed`；时间线缓存最新 500 条（ZSET 存顺序、HASH 存公开字段），发布/删除时用 Lua 脚本增量更新（发布事务里读回 MySQL 生成的发布时间；更新失败退回整条删除），1 分钟过期后读时重建；重建期间的发布记进 `recent`、删除记进 `removed`（各留 10 秒），重建写回时合并、剔除，已有完整时间线时不覆盖（2026-12-16，模拟面试发现的问题，timeline.go、service.go 由 AI 助手按用户要求直接写入）；超出窗口或故障回源 MySQL；关注流见下面“关注流推拉结合”；无推荐模型 |
| 点赞 | 点赞/取消幂等、当前用户状态与总数；先存进 RabbitMQ 就回复 204，worker 攒一批写 MySQL，RabbitMQ 用不了时 API 直接写（M7 第三步，见下面“点赞先进队列”） | `internal/video/like*`；Handler → Service → Repository |
| 评论 | 创建、分页、仅评论作者删除、Unicode 内容校验 | `internal/video/comment*`；已分层，同步 MySQL 写入 |
| 事件发件箱 | 点赞、评论与 `like.created`/`comment.created` 事件在同一事务写入 `outbox_events`；没有变化的点赞、不存在的视频不写事件，给自己点赞和取消点赞写 `like.changed` | `internal/outbox`（`Add` 写一条，`AddBatch` 一条 INSERT 写一批）、`007_outbox_events.sql`；投递员发送成功后才填 `published_at` |
| 发件箱投递 worker | 独立进程每秒用 `FOR UPDATE SKIP LOCKED`（读已提交）领一批事件，发到 RabbitMQ topic 交换机 `gostream.events`，确认收到且未被退回才标记；失败退避 1→30 秒；每小时删除发出满 7 天的事件 | `cmd/worker`、`internal/outbox/relay.go`、`internal/mq`；Compose worker 服务 |
| 通知消费者 | worker 的第二个任务从 `gostream.notifications` 取消息写成作者的通知，数据库提交后才 ACK；唯一键 `(recipient_id, event_id)` 去重，视频已删的事件不写；无效事件拒绝进死信，数据库错误原地退避重试、不退回队列；攒批处理见下面“通知批量写”一行 | `internal/notification`、`internal/mq/consumer.go`、`008_notifications.sql`；写好通知后经 Redis 提示 API（第五步） |
| 通知列表与已读 | `GET /notifications`（id 倒序、游标翻页、JOIN 带出用户名/标题/评论）、未读数、单条已读（幂等，别人的和不存在的都 404）、全部已读（只到 `up_to`）；侧栏未读数和通知页 | `internal/notification/handler.go` 等、`009_notifications_unread_index.sql`（未读数的覆盖索引）、`frontend/src/views/NotificationsView.vue`、`stores/notifications.ts`；没有删除和免打扰 |
| 实时提醒 | `GET /notifications/stream`（SSE，浏览器用带 Authorization 的 fetch 读取）；worker 写好通知后发布到 Redis 频道 `gostream:notifications:v1`，API 的 Hub 按用户转给推送连接（容量 1 的 channel 合并提示，每人 5 条）；25 秒心跳复查会话、活到 token 过期、10 秒写超时、关闭时 `RegisterOnShutdown(hub.Close)`；前端推送连着时不轮询，断开、在后台或没有推送时 60 秒轮询并退避重连 | `internal/notification/{hub,stream,signal,retry}.go`、`cmd/server/main.go`（`newHub`、`newServer`）、`cmd/worker`（`newSignals`）、`frontend/src/api/stream.ts`；提示可以丢，数据库是事实；worker 发不出去的提示由 `retry.go` 的补发器记下、Redis 恢复后补发（加固第二步的后一半）；没有 HTTP/2 和跨标签页共用连接 |
| 关注关系 | 关注/取消/状态；有向、幂等、禁止自关注、目标不存在 404 | `internal/follow`、`006_follows.sql`；已分层；关注按钮与关注流（GET /feed/following、关注标签页）已完成 |
| 视频详情缓存 | GET /videos/:id 两级缓存：进程内 go-cache 5 秒 + Redis Cache-Aside；未命中经 singleflight 合并回源；不存在的 ID 写 30 秒标记；删除后失效、发布后清标记；Redis 故障降级 MySQL | `internal/video/video_{repository,cache,local_cache,service}.go`；Redis TTL 10 分钟加抖动；singleflight 只合并单进程内的回源；发布、删除时经 Redis 频道 `gostream:videos:changed:v1` 通知每个实例清掉本地的那一份，通知丢了才会陈旧，最多 5 秒 |
| 限流 | 登录、注册按客户端 IP，写操作按登录用户，固定窗口计数；超限返回 429 + Retry-After；Redis 故障或未配置时改用单机计数 | `internal/ratelimit`；登录每分钟 10 次、注册每小时 10 个、发布/上传/评论/点赞/关注/删除共用每分钟 60 次；读接口未限流，没有按账号限流 |
| 上传清理 | pending/published/deleting 生命周期；24 小时未发布上传的手工预览/执行清理；会话已经结束的分片目录（M5 第四步） | `cmd/cleanup-uploads`、`upload_cleanup*`、`chunk_cleanup.go`；行锁协调发布与清理、失败重试；分片目录以 Redis 里的会话为准（不存在或 completed 才删，10 分钟宽限期，没配 Redis 或 Redis 出错时不删）；镜像里有 `/app/gostream-cleanup-uploads`，Compose 里 exec 进 api 容器运行；用对象存储时删的是存储里的文件和没有结束的分片上传（`direct_cleanup.go`），规则一样；无自动定时调度 |
| 配置与健康 | YAML+env 覆盖与校验；`/healthz` 进程活着，`/readyz` 接不接新请求（停机时 503，不查 MySQL，网关看它），`/healthz/mysql` 连不连得上 MySQL（最长 1 秒，给人看）；SIGINT/SIGTERM 先让 `/readyz` 失败、等网关发现，再关端口、等请求做完 | `internal/config`、`internal/health`、`cmd/server/instance.go` 的 `drain` |
| 请求 ID 与日志 | 每个请求一个 ID（沿用合法的 `X-Request-ID` 或生成，写回响应头、放进 context）；API 和 worker 用 `log/slog` 输出一行一条的 JSON，请求路径上的 65 处日志带 `request_id`；每个请求一行访问日志（5xx 为 ERROR，成功的健康探测不记，不记请求头和查询串）；panic 变成 500 并记调用栈（M6 第二步）；客户端断开造成的 5xx 记成 499、WARN，请求路径上的 ERROR 日志降成 WARN，都带 `client_closed`（加固第一步） | `internal/observe`（`requestid.go`、`handler.go`、`accesslog.go`、`recovery.go` 由用户编写，`logger.go` 是 JSON 日志器）；`GOSTREAM_LOG_LEVEL`；后台的 `log.Printf` 也输出 JSON，但都是 INFO、没有请求 ID；没有跨进程追踪 |
| 指标与 pprof | Prometheus 格式的 `gostream_http_requests_total{method,route,status}`、`gostream_http_request_duration_seconds{method,route}`（0.5 毫秒到 10 秒，第三步 14 个桶，第四步的后续改成 21 个：1～2.5 毫秒每 0.25 毫秒一格）、`gostream_http_requests_in_flight`，加 Go 运行时和进程指标；route 用路由模板（没匹配的记 `unmatched`），非标准方法记 `OTHER`；调试端口提供 `/metrics` 和 `/debug/pprof`，默认关闭（M6 第三步） | `internal/observe` 的 `metrics.go`、`debug.go`（用户编写）和 `registry.go`；client_golang v1.25.0；`GOSTREAM_DEBUG_ADDR`；调试端口用自己的 ServeMux（不碰 `DefaultServeMux`），没有鉴权，只能开在本机或受信任网络；还没有 Prometheus 服务器，worker 没有指标 |
| Feed 缓存测量 | 时间线计数器 `gostream_feed_timeline_reads_total{result}`（hit、rebuilt、fallback、error）和 `gostream_feed_timeline_rebuilds_total{result}`（ok、error，singleflight 里每次真正重建只记一次）；一次性 Compose 项目里实测不开缓存、命中、未命中、并发冷启动和闭环吞吐（M6 第四步） | `internal/feed/service.go`（`TimelineMetrics` 接口，传 nil 不记）、`internal/observe/timeline_metrics.go`；`cmd/feedbench`（`seed` 造数据、`run` 跑场景出报告）、`scripts/feed-benchmark.sh`、`compose.bench.yaml`；报告在 `bench-results/`（Git 忽略）；结果和分析见 `docs/learning/14_feed_cache_benchmark.md`。发现的问题：连接池用 `database/sql` 默认值（2 个空闲连接），32 个并发时不停新建连接，TIME_WAIT 占满 28232 个本地端口后 2.3%～2.6% 的请求 500（已在下一行修掉）；每条参数化查询是三个命令、等两次回复（Close 不等回复；当时写成“三次往返”不准确）、耗时直方图 1～10 毫秒的桶太粗，这两项在后面一步改掉（DSN 加 `interpolateParams=true`、21 个桶） |
| 热点视频测量 | 一个视频的赞从 0 涨到 10 万时读得多慢、同一个视频每秒能写进多少个赞、一分钟 10 万个赞的回放、一个 worker 追上 10 万条通知要多久（2026-12-15，没改业务代码） | `cmd/feedbench` 的 `hot`（`hot.go` 编排和 `observe`、`hot_data.go` 粉丝和热点视频、建会话签 token、`hot_load.go` 每个下标只发一次的闭环和带时刻的开环、`hot_mysql.go` 每条语句的扫描行数和 CPU（要先打开 `events_statements_cpu`）、行锁等待、redo 和 binlog 的落盘、`hot_replay.go`、`hot_report.go`、`cpu.go` 对齐宿主机的 docker stats）和 `drain`（`drain.go`，超时按速度推算并标明）；`scripts/hot-benchmark.sh`（`HOT_DRAIN=0`、`HOT_DRAIN_TIMEOUT`）；结果见 `docs/learning/20_hot_video_benchmark.md`。发现的、还没改的：点赞数读时现数，10 万个赞时首页 32 并发吞吐少 94%；写的上限约每秒 2250 个赞（连接池 50 ÷ 每个事务约 22 毫秒，主要在等提交落盘，行锁等待 0）；worker 一条条提交，每秒约 83 条通知 |
| 容量测量 | 一次压一个接口（首页、关注流、视频详情、点赞），开环逐级加压到第一个撑不住的一级，算出满足 p99 ≤ 20、100 毫秒的最大 QPS；十种请求按读多写少的比例混在一起逐级加压，读写分开算延迟目标，每级记下通知积压（2026-12-15，没改业务代码；第二天按结果改了 MySQL 时区，见下一行） | `cmd/feedbench` 的 `ramp`、`mix`（`capacity.go` 访客、关注、评论和登录、逐级的 `runStep`、“撑不住”和“满足”的规则，`ramp.go`，`mix.go`，`capacity_report.go`）；`scripts/capacity-benchmark.sh`（`CAPACITY_RAMP_ARGS`、`CAPACITY_MIX_ARGS`、`CAPACITY_SKIP_RAMP`/`_MIX`，最后读 API 的请求计数器汇总非 2xx）；`scripts/timezone-experiment.sh`（1～32 个 mysql 客户端直接跑关注流的查询和两个对照，`time_zone` 是 SYSTEM 和 '+08:00'）；`COMPOSE_MYSQL_TIME_ZONE`（在 `compose.yaml` 里，默认 +08:00，设成 SYSTEM 复现改之前）；结果见 `docs/learning/21_capacity_benchmark.md`。发现的问题：MySQL 用默认的 `time_zone=SYSTEM`（Compose 里 `TZ=Asia/Shanghai`），关注流按 TIMESTAMP 排约 1000 行，每行调 glibc 的 `localtime_r` 抢一把进程共用的锁，每秒 750 个就崩、混合负载每秒 5000 个就崩；换成 '+08:00' 以后关注流 3000/s 仍在 20 毫秒内、混合负载 12000/s 没崩（2026-12-16 已改，见下一行）。还没改的：关注流的写法（每次读出关注的作者的全部视频排序）、worker 在混合负载每秒 2000 个时开始积压通知 |
| MySQL 时区 | MySQL 用固定时区 `+08:00`，和 `TZ=Asia/Shanghai` 是同一个时间，TIMESTAMP 读出来和原来一样；原来的默认值 SYSTEM 每次换算都调 glibc 的 `localtime_r`、抢进程锁（2026-12-16，容量测量的修复，用户选的方案） | `compose.yaml` 的 mysql `command: ["--default-time-zone=${COMPOSE_MYSQL_TIME_ZONE:-+08:00}"]`（`compose.bench.yaml` 跟着走）；Compose 验收检查全局和会话时区都是 +08:00、同一个本地时间在两种设置下是同一时刻（默认值改回 SYSTEM 时这一项失败）；gostream-dev 只重建了 mysql 容器（数据卷保留），前后 8 张表的行数、视频和通知的时间、`GET /feed` 的 JSON 都一样；CI 的 integration 任务和 `scripts/integration-test.sh` 的一次性 MySQL 没改（还是 SYSTEM，测试不依赖时区）；不用 Compose 自己跑 MySQL 时也要设（README 的本机运行一节） |
| 通知批量写 | worker 的消费者攒批：一批最多 200 条、从第一条起最多等 20 毫秒，一条 INSERT 写完、提交一次、`Ack(multiple)` 一次；有消息还原不了或整批失败时对半拆开再试（只有坏的进死信队列，数据库断开时拆到第一条原地重试，恢复后剩下的仍成批处理；做第二步时由“退回一条一条”改来）；一批里每个接收者只提示一次；投递员每批 500 条（2026-12-22，M7 第一步，用户说“你直接改”） | `internal/mq/consumer.go`（`BatchHandler`、`collect`、`handleBatch`、`tryBatch`，prefetch 默认两批）、`internal/notification` 的 `HandleEvents` 和 `CreateBatch`、`cmd/worker/main.go` 的 `handleEvents`、`internal/outbox/relay.go`；数字和取舍见 `docs/learning/24_notification_batches.md` |
| 点赞计数表 | 点赞数由 worker 重新数出来、写进 `video_stats`（010 迁移），首页、关注流、详情页按主键读，不再 `COUNT(*)`；`like.created` 进通知和计数两个队列，取消点赞和给自己点赞写 `like.changed`、只进计数队列 `gostream.like-counts`；消费者攒 1 秒、最多 2000 条，去重以后每个视频只数一遍；启动时和每小时对账；页面点赞后自己加减 1（2026-12-22，M7 第二步，用户说“全部你直接改”） | `internal/video/like_counts.go`（`Recount`：读已提交事务里先锁计数表的行，再用普通 SELECT 数，再写回；`Reconcile` 对账）、`cmd/worker/like_counts.go`、`internal/mq/topology.go`、`Consumer.Queue`；上线顺序是迁移 → worker → API；点赞数晚一两秒，测试里没有 worker 时要自己调 `Reconcile` 或 `Recount`；数字和取舍见 `docs/learning/25_like_counts.md` |
| 点赞先进队列 | API 把 `LikeOp{UserID, VideoID, Liked, Version}` 发进仲裁队列 `gostream.likes`，RabbitMQ 确认就回复 204；worker 攒一批（最多 500、等 5 毫秒），一个事务写 `video_likes` 和发件箱事件。没连着、1 秒内没确认、被退回，都改为 API 直接写，用的是同一个 `SaveLikes`、同一个 Version。`video_likes` 每行记最后一次操作的时间 `version`（微秒）和结果 `liked`，更旧的和一样的跳过，取消点赞不删行，所以**读点赞的地方都要带 `liked = 1`**（2026-12-22，M7 第三步，用户说“按方案做”） | `internal/video/like_op.go`、`like_repository.go`（`SaveLikes`：读已提交，先锁视频再锁点赞；插入时输给别人就回滚重来，重来先占行）、`like_service.go`（先查视频在不在，最多等 300 毫秒，查不出来照样收）、`internal/mq/sender.go`（连接由后台 `Run` 维护，`Send` 从不自己连；一次超时就换掉整条连接）、`cmd/server/like_queue.go`、`cmd/worker/likes.go`、011 迁移；指标 `gostream_likes_accepted_total{path}`、`gostream_like_queue_connected`；API 不配 `GOSTREAM_AMQP_URL` 时一直直接写，测试多传 nil 队列；上线顺序是迁移 → worker → API；数字和取舍见 `docs/learning/26_like_queue.md` |
| 关注流推拉结合 | 第一部分：索引 `(author_id, created_at)` 换掉 `(author_id)`（012 迁移），`ListFollowing` 用 `JOIN LATERAL` 让每个作者只取最新的 limit+1 个；里面的 `author_id DESC` 不能删，删了 MySQL 又会全部读出来排序。第二部分：关注超过 100 人的读者在 Redis 里有收件箱 `gostream:feed:inbox:v1:{uid}`（ZSET，最新 100 个视频的补零 ID 和毫秒发布时间，底部标记 `end`、`more`、`building:令牌`，24 小时过期、读和推都不延长）；发布和关注在同一个事务里写 `video.published`、`follow.created`，worker 从第四个队列 `gostream.feed-inbox` 一个一个地处理；粉丝超过 1 万的作者记进 `big_authors`（013 迁移）、不推，读的时候取；投递员每 2 秒往同一个队列发一条 `relay.heartbeat`，消费者处理到它才写 `gostream:feed:push:alive`，标记没了 API 就改查 MySQL（2026-12-22，M7 第四步，用户说“两部分都做”） | `internal/feed/inbox.go`（四段 Lua 脚本）、`inboxes.go`（一页从哪里来、后台建，同时最多 4 个）、`fanout.go`（worker 的处理）、`inbox_repository.go`、`internal/outbox/relay.go` 的 `Heartbeat`、`internal/mq/topology.go`（single active consumer）、`cmd/worker/feed_inbox.go`；**顺序不能乱**：消费者收到停止信号以后不能再处理后面的消息，`MarkAlive` 写的是绝对过期时间；指标 `gostream_feed_following_pages_total{source}`、`gostream_feed_inbox_builds_total{result}`；没配 Redis 时不调用 `feed.Service` 的 `UseInboxes`，都从 MySQL 查；上线顺序是迁移 → worker → API；清空过这个队列，或者新旧 API 同时跑过，要把收件箱全部删掉重建；数字和取舍见 `docs/learning/27_following_feed.md` |
| 多个 API 实例 | 两个一样的 API 实例在 HAProxy 后面；视频、封面、分片在对象存储（SeaweedFS，S3 协议）里，页面拿 API 签的地址直接传；`go run ./cmd/rollout` 一次换一个实例，新的过了四关才停旧的，没过就撤回，`-rollback` 退回上一个版本（2026-12-23，M7 第五步，用户说“最终你自己决定应该使用哪种更有含金量，面试上更能有讲的地方的方法然后修改我们的项目吧”，选型和业务代码都是 AI 助手做的） | `gateway/haproxy.cfg`；`cmd/server/instance.go`（一个实例自己身上的东西、停机）、`internal/video/video_notices.go`、`internal/httpx/assets.go`（各个版本的页面文件存在 Redis，留 30 天）、`internal/objectstore`、`internal/video/{direct_upload,direct_cleanup,media_files}.go`、`internal/gateway`、`cmd/rollout`、`cmd/copy-media`；**几条不能改丢的**：`/readyz` 不查 MySQL；网关等回答的时限（12 秒）要比 API 自己的（10 秒）长（这类互相有关的数字由 `cmd/server/deployment_test.go` 比对）；POST 发出去以后不重试；`option abortonclose`（不写的话，关掉的推送连接实例不知道）和 `option http-no-delay`（不写的话，每条提示晚 200 毫秒）；每个实例的连接池 40，发布时 3 个实例加 worker 是 130，不能超过 MySQL 的 151；改表要分几次发布，新旧版本都能用；发布先换 worker 再换 API，退回反过来；正在运行的镜像要有自己的标签 `:running`（构建新镜像会拿走 `dev`，旧镜像要是只有这一个标签，Docker 当场就删掉它，哪怕还有容器在用，就退不回去了）；网关、MySQL、Redis、RabbitMQ、对象存储都只有一个；数字和取舍见 `docs/learning/28_multiple_instances.md` |
| 数据库连接池 | `database.Pool{MaxOpen, MaxIdle, MaxLifetime, MaxIdleTime}`，`OpenDB(dsn, pool)` 在第一次 Ping 前设好，零值沿用 `database/sql` 默认值；API 和清理命令按 `config.yaml` 的 `database` 一节（50/50/3m/1m，`GOSTREAM_DB_*` 覆盖），worker 固定 10/10/3m/1m；调试端口导出 `go_sql_*{db_name="gostream"}`（M6 第四步的后续） | `internal/database/mysql.go`、`gorm.go`（用户编写）；`internal/config` 的 `DatabaseConfig` 和 `defaultDatabase()`；`cmd/server` 的 `databasePool`、`newAppMetrics(reg, db)`；同一镜像前后对比：32 并发吞吐 2983/3748 → 7290/8521 请求/秒，失败 5%～7% → 0，MySQL 新连接 252617 → 322，同时连着最多 53 → 84；测试调用传 `database.Pool{}`（和原来一样） |
| 查询参数与细桶 | DSN 加 `interpolateParams=true`：带参数的查询由驱动转义后拼进 SQL，一个命令、等一次回复（原来 Prepare、Execute、Close 三个命令、等两次回复）；耗时直方图 21 个桶（M6 第四步的后续） | `compose.yaml` 的 api 和 worker DSN 用 `COMPOSE_MYSQL_INTERPOLATE_PARAMS` 控制（默认 true，测量时设 false 对比）；CI、`scripts/integration-test.sh`、容器测试的 DSN 也打开；结果走文本协议，`Scan` 都要扫进有类型的变量；同一镜像前后对比：32 并发吞吐 7781/9558 → 11077/12446，每请求 MySQL 时间少 35%～39%；打开以后每秒 200 个时缓存命中比不开缓存慢约 0.1 毫秒（命中路径 2 次 Redis + 2 次 MySQL 往返），32 并发时命中仍多 12%；`internal/observe/metrics.go` 的桶由用户让我直接改 |
| 故障演练 | 一次性 Compose 项目里依次停掉、卡住 Redis，停掉 RabbitMQ，SIGKILL worker，锁住首页要读的表，开 20 条推送连接再断开；期间持续发请求，检查降级、恢复和数据不丢不重，观察耗时、日志和指标（M6 第五步） | `cmd/faultdrill`（在宿主机上运行，用 `docker compose` 注入故障，经 127.0.0.1 的端口访问 API、调试端口和 MySQL；只接受 `gostream-drill-` 开头的项目）、`scripts/fault-drill.sh`；报告在 `drill-results/`（Git 忽略）；结果和发现见 `docs/learning/15_fault_drills.md`。发现的问题（客户端放弃的请求记成 500 和 ERROR、查询没有超时且取消后仍在 MySQL 里等锁、Redis 卡住时通知提示丢失、Redis 故障没有熔断、RabbitMQ 恢复后最坏多等约 30 秒）第五步只记录；前两项在加固第一步修好（见“超时与客户端取消”一行），没有熔断这一项在加固第二步修好（见“Redis 熔断”一行），提示丢失在加固第二步的后一半修好（见“补发提示”一行），其余还没修 |
| 交付材料 | README 改成首页加开发参考，逐步的记录搬进开发记录；架构说明（Mermaid 组件图、四张时序图、部署、表关系、设计取舍）、演示流程（带截图）、项目经历与面试准备；演示的自动彩排（M6 第六步） | `README.md`、`docs/learning/16_development_log.md`～`19_project_experience.md`；`scripts/demo-screenshots.sh` 加 `frontend/scripts/demo-screenshots.mjs`（Playwright，两个账号，一次性 Compose 项目），截图在 `docs/learning/images/demo-*.png`。项目经历文档写明了分工：业务代码用户写（例外：限流、上传分片和取消、时间线指标、补发器是用户看过完整代码以后让 AI 助手直接写入的），测试、前端、部署、CI、压测和演练工具由 AI 助手写、用户审查 |
| 超时与客户端取消 | 普通请求 10 秒截止时间（推送连接、上传、上传分片、合并和 `/media/` 跳过）；客户端断开造成的 5xx 在访问日志和指标里记成 499、日志降成 WARN 并带 `client_closed`，截止时间到了仍是 500；API 和 worker 的 MySQL 会话 `lock_wait_timeout=5`（加固第一步） | `internal/httpx/timeout.go`，`internal/observe` 的 `accesslog.go`（`ClientClosed`、`StatusClientClosedRequest`）、`metrics.go`、`handler.go`（用户编写）；`cmd/server/main.go` 的 `requestTimeout`、`longRequests`、中间件顺序；`compose.yaml` 和 `.env.example` 的 DSN；锁表演练前后对比：放弃的 32 个请求 500 → 499，愿意等的请求 15 秒 200 → 5 秒 500（错误 1205），MySQL 里等锁的连接最多 33 个、解锁才清零 → 最多 21 个、解锁前清零（`docs/learning/15_fault_drills.md` 第 10 节）；`lock_wait_timeout` 只管表锁，MySQL 仍察觉不到客户端断开 |
| Redis 熔断 | API 和 worker 的 Redis 客户端装熔断器（go-redis 的 Hook，命令、管道和 MULTI 都先问它）：连续 5 次调用失败打开，5 秒内的调用直接返回 `breaker.ErrOpen`、各功能照常降级，之后放一个调用试探，成功关闭、失败再打开；Redis 回了错误（含 `redis.Nil`）算成功，`context.Canceled` 不计，调用中途用完截止时间算失败；新连接的初始化命令（HELLO、AUTH、SELECT、CLIENT）直接放行（加固第二步） | `internal/breaker/breaker.go`、`redis.go`（用户编写）；`cmd/server/redis_breaker.go`（参数、日志、三个指标 `gostream_redis_breaker_state{state}`、`_rejected_total`、`_transitions_total{to}`）、`openRedis(cfg, reg)`；worker 的 `newSignals`（只有日志）；Redis 演练前后对比：卡住 30 秒时首页中位数 303 ms → 2.1 ms，等过超时的背景请求 478/540 → 15/540，登录 503 从 1.24 s 到 41 ms；Redis 回来后 2.5～3.3 秒熔断关闭（`docs/learning/15_fault_drills.md` 第 11 节）；只按连续失败跳闸，被拒绝的调用照样各记一行 WARN |
| 补发提示 | worker 发提示时外面包一层补发器：发不出去（超时、连不上、熔断拒绝）就记下接收者（`map[uint64]struct{}`，同一个人只记一次，最多 1 万人，满了记 WARN），每秒补发一轮：先从集合里删掉再发，每次最多等 1 秒，第一次失败就放回、结束这一轮，发的时候不拿锁；熔断打开时补发直接被拒，冷却到了补发就是试探（加固第二步的后一半） | `internal/notification/retry.go`（`Publisher`、`Retrier`、`NewRetrier`、`Publish`、`Run`、`Pending`，小写的 `retry` 测试直接调用；按分工该用户写，这次用户让我直接写入参考实现）；worker 的 `newSignals(ctx, cfg)`（`signalRetryInterval` 1 秒、`signalRetryLimit` 1 万；关闭时先停 `Run` 再关客户端）；演练 2 新检查（Redis 解冻后 10 秒内作者收到提示）、演练 1、2 新观察（worker 补发了几轮几个）；前后对比：解冻后作者的提示 0 次 → 0.1 秒后收到（赶巧，按设计最晚约 6 秒；第 12 节）；只记在内存里，API 的订阅连接卡住时不会自己重连 |
| 前端 | Vue/TS/Pinia/Router/Vite；注册登录、发布播放、Feed、我的作品、点赞评论、作者删除 | `frontend/src`；迁移及真实浏览器验收已完成 |
| 容器 | 多阶段前后端构建、非 root、五服务 Compose（api、worker、mysql、redis、rabbitmq）、命名卷、健康依赖；MySQL 用固定时区 +08:00（2026-12-16） | `Dockerfile`、`compose.yaml`；镜像里有 `gostream` 和 `gostream-worker` 两个程序，worker 服务用自己的 entrypoint；环境和持久化已验收 |
| CI | 四个任务：backend（Go 格式/vet/race/构建）、frontend（测试/类型检查/构建/Chromium 夹具测试）、integration（一次性 MySQL 和 RabbitMQ 服务容器上的全部 Go 测试，M6 第一步）、compose（镜像、容器和整套 Compose 加真实浏览器，只在 main 和手动触发时，M6 第一步） | `.github/workflows/ci.yml`；2026-11-02 GitHub Actions 首次运行（#1，cdf4a69）通过 |

现有表只有：`users`、`videos`、`uploads`、`video_likes`、`video_comments`、`follows`、`outbox_events`、`notifications`。

重要边界：

- Redis 已通过 go-redis v9 用于视频详情缓存（Cache-Aside、删除后失效、故障降级），前面还有 go-cache 进程内缓存，回源经 singleflight 合并；最新流有 Redis 时间线；限流计数也放在 Redis（故障时降级为单机计数）；登录会话存在 Redis（故障时已登录的请求按签名放行，登录和刷新返回 503）；关注多的读者的关注流在 Redis 里有收件箱。RabbitMQ 已通过 amqp091-go 接入发件箱投递（发布确认、mandatory、持久化 quorum 队列和死信队列）和通知消费（手动确认、拒绝进死信、原地重试）。worker 写好通知后经 Redis 发布订阅提示 API，API 再推给浏览器的推送连接。分片上传的会话也存在 Redis（没有配置 Redis 时不注册这些路由，Redis 出错时返回 503）。
- M4 已完成：outbox_events、发件箱投递员、通知消费者、通知列表与已读和 SSE 实时提醒（第一至五步），作者打开页面时能实时收到提示，在通知页看到并标记通知。
- M5 已完成：第一步分片上传会话（创建、查询进度）、第二步上传分片与取消、第三步合并与页面上的分片上传（spark-md5、3 片并发、续传、取消、没有分片上传时退回普通上传）、第四步遗留分片清理（`cmd/cleanup-uploads` 删除会话已经结束的分片目录），都没有数据库迁移；第二步加了配置 `storage.chunk_dir`（`GOSTREAM_CHUNK_DIR`，不能为空），合并时要和视频目录在同一个文件系统上。Windows 上同一片并发改名会失败，相关测试只在 Linux 跑。第三步的六个业务文件由用户编写，审查后按清单修正（4 处编译错误、5 处行为问题）；第四步的 `chunk_cleanup.go` 也由用户编写，审查后修正（2 处编译错误、`path.Join` 换成 `filepath.Join`、格式和错别字）。清理命令的端到端测试改为有 `GOSTREAM_TEST_MYSQL_DSN` 就运行（原来只认 `.env`，Windows MySQL 停用后一直跳过，里面“5 张表”的检查也已过时）。
- 删除作品会删除作品记录，当前不会立即删除物理视频文件；不要把这个既定行为当成前端迁移遗漏。
- 已发布文件不属于“过期未发布上传”的清理范围；pending 是上传生命周期，不是审核状态。
- 媒体公开可读；未发布文件知道地址也能访问。前端隐藏按钮不等于后端授权。
- 退出会删除服务端会话，已签发的 access token 立刻失效；但 Redis 故障期间中间件只按签名放行，已退出的 token 最多还能用 15 分钟。Redis 故障时退出本身返回 503、不清 Cookie，页面提示稍后再试（2026-12-21 起；之前删不掉只记警告、照样 204，会话留下来，恢复后旧 token 能用、留着的 refresh token 能一直刷新）。
- 性能数据只有单机 Docker Desktop 上的两次测量：M6 第四步和它的两个后续（连接池参数、`interpolateParams`，都是同一镜像前后对比）的 Feed 首页测量（`docs/learning/14_feed_cache_benchmark.md`），以及 2026-12-15 的热点视频测量（`docs/learning/20_hot_video_benchmark.md`；写和通知的数字主要由这台机器的落盘速度决定，换机器会变）和容量测量（`docs/learning/21_capacity_benchmark.md`；关注流和混合负载的数字取决于 MySQL 的 `time_zone`：第 3 节是 SYSTEM 时的数字，2026-12-16 起 Compose 用 +08:00，见第 4 节），没有生产规模数据；引用数字时带上环境和条件，不要杜撰 QPS、性能提升百分比或上线成绩。
- 故障行为有 M6 第五步的单机演练（`docs/learning/15_fault_drills.md`，每个演练跑一次）：Redis 停掉或卡住时读请求降级、登录和分片上传返回 503、点赞照常；RabbitMQ 停 60 秒、worker 被 SIGKILL 都不丢不重。演练发现的前两个问题（客户端放弃的请求被记成 500 和 ERROR；查询没有超时，取消后 MySQL 里的查询还在等锁）在加固第一步修好；Redis 故障时没有熔断在加固第二步修好（API 和 worker 的 Redis 客户端都装了熔断器），2026-12-10 复测 6 个演练 62 项检查全部通过；Redis 卡住期间的通知页面收不到提示在加固第二步的后一半修好（worker 记下发不出去的提示，Redis 恢复后补发），2026-12-12 复测 6 个演练 63 项检查全部通过。点赞先进队列以后（M7 第三步，2026-12-22）多了 RabbitMQ 卡住、MySQL 卡住两个演练，8 个演练 95 项检查全部通过（第 13 节）。关注流加了收件箱以后（M7 第四步，2026-12-22），Redis、RabbitMQ、worker 的五个演练各加 6 项关注流的检查，8 个演练 125 项全部通过（第 14 节）。改成两个实例以后（M7 第五步，2026-12-23）多了五个演练（实例被杀、实例卡住、发布再退回、发布坏的版本、存储停掉），13 个演练 178 项检查全部通过（第 15 节）。还没修的：RabbitMQ 恢复后最坏多等约 30 秒；行锁和慢查询在 MySQL 那边没有超时；熔断按连续失败跳闸，Redis 回来后要到下一次试探成功（几秒）才重新用上；要补发的提示只记在 worker 的内存里，API 订阅提示的连接卡住时不会自己重连。

## 5. 当前目录与关键装配

```text
GoStream/
├── cmd/server/                 # Gin 入口、路由、HTTP/容器验收测试
├── cmd/cleanup-uploads/        # 手工清理命令及测试
├── cmd/copy-media/             # 把磁盘上已有的视频和封面抄进对象存储，换成对象存储时跑一次
├── cmd/rollout/                # 发布和退回：一次换一个实例
├── cmd/worker/                 # 后台 worker：发件箱投递员、四个消费者及端到端测试
├── cmd/feedbench/              # 性能测量：Feed 首页缓存（seed、run）、热点视频（hot、drain）、容量（ramp、mix）、边发布边读（churn）、关注流（following）和多个实例（scale、gateway、upload）；造数据、压测、读指标和 performance_schema、出报告
├── cmd/faultdrill/             # 故障演练：在宿主机上注入故障、持续发请求、检查恢复、出报告
├── internal/
│   ├── auth/                   # JWT、必选/可选身份中间件
│   ├── config/                 # config.yaml、Load、Validate
│   ├── database/               # MySQL 连接池、GORM
│   ├── user/                   # 用户 Handler/Service/Repository
│   ├── feed/                   # 最新流、关注流和收件箱、游标、批量元数据
│   ├── video/                  # 发布、上传、互动、清理
│   ├── follow/                 # 关注关系
│   ├── ratelimit/              # 固定窗口限流
│   ├── breaker/                # 熔断器状态机和 go-redis 的 Hook
│   ├── outbox/                 # 事件发件箱与投递员
│   ├── mq/                     # RabbitMQ 拓扑、带确认的发布器、消费者
│   ├── notification/           # 事件转成通知；通知列表、未读数、已读接口；推送和补发提示
│   ├── health/                 # Live、Gate（接不接新请求）、MySQL
│   ├── gateway/                # 读网关的状态：每个实例接不接请求、处理了多少、出错了多少
│   ├── objectstore/            # 对象存储的客户端（S3 协议）
│   ├── observe/                # 请求 ID、JSON 日志、访问日志、panic 恢复、HTTP 指标、调试端口路由
│   └── httpx/                  # 请求截止时间、请求体限制、媒体、Vue 产物路由、各个版本的页面文件
├── gateway/haproxy.cfg         # 网关的配置，每一段旁边写了原因
├── frontend/                   # 当前 Vue 源码、锁文件和测试
├── web/dist/                   # Vite 生成产物，Git 忽略
├── scripts/                    # 初始 schema、001～013 迁移、环境生成、集成测试、性能测量、故障演练、演示彩排
├── docs/learning/              # 学习与验收文档
├── compose.yaml
├── compose.bench.yaml          # 只给测量脚本：MySQL 健康检查改用 root；feed-benchmark.sh 还多起一个不配 Redis 的 API
├── Dockerfile
└── .github/workflows/ci.yml
```

`main()` 读取可选 `.env` → `observe.NewJSONLogger`（级别来自 `GOSTREAM_LOG_LEVEL`）并 `slog.SetDefault` → `config.Load("internal/config/config.yaml")` → 创建游标 Codec，按配置的连接池打开 GORM（`database.OpenGORM(dsn, databasePool(cfg.Database))`）→ `observe.NewRegistry()`（指标仓库）→ `openRedis(cfg.Redis, registry)`（配置了地址才创建客户端，装上 Redis 熔断器 `breaker.RedisHook`，熔断器的三个指标注册在仓库上）→ `newLikeQueue(cfg.AMQP, registry)`（配置了 `GOSTREAM_AMQP_URL` 才有，后台连 RabbitMQ；没配置时是无类型的 nil 接口）→ `newInstance` 和 `openObjects`（`instance.go`：接不接新请求的开关、推送连接的 Hub、进程内缓存和听通知，配置了 `GOSTREAM_S3_ENDPOINT` 才有的对象存储客户端）→ `newRouter` 装配（`gin.New()`，全局中间件依次为 `RequestID`、`AccessLog`、`Metrics`、`Recovery`、`Timeout`（`requestTimeout` 10 秒，`longRequest` 跳过长请求）、`BodyLimit`；最后一个参数是 `*appMetrics`，即 `newAppMetrics(registry, sqlDB)` 建的 HTTP 指标和最新流时间线指标，后者传给 `feed.NewService`，点赞走哪条路的计数传给 `video.NewLikeService`，同时把连接池的统计 `go_sql_*{db_name="gostream"}` 注册进仓库；测试多传 nil）→ HTTP Server，`GOSTREAM_DEBUG_ADDR` 非空时另开调试端口（`startDebugServer`：先 Listen，失败就退出）→ 捕获 os.Interrupt/syscall.SIGTERM，`drain`：先让 `/readyz` 回答 503，等 `GOSTREAM_DRAIN_DELAY`（Compose 里 3 秒），再关 HTTP（最多等 `GOSTREAM_SHUTDOWN_TIMEOUT`，Compose 里 60 秒），然后关调试端口，最后关点赞队列的连接。worker 启动时同样设置 JSON 日志器，没有调试端口。

用户、Feed、点赞、评论通过具体 Repository 实现接口注入 Service，再注入 Handler。视频发布等仍有 Handler 使用 DB 的代码。后续按业务演进提取，不要再开启一轮全项目统一分层。

Feed 的 `Service.ListLatestForViewer` 调 Repository 查询 limit+1 条，裁剪结果并批量 `LoadMetadata`，返回 ListResponse。非空正常链路批量查询，不逐条查作者/点赞。005 迁移已增加 `(created_at,id)` 索引；小表 EXPLAIN 可能选择全表扫描，这不等于索引无效。

## 6. 当前 HTTP 约定

| 方法 | 路径 | 身份 |
| --- | --- | --- |
| POST | /users、/login | 无 token；登录用用户名密码 |
| GET | /me、/me/videos | JWT |
| GET | /feed | 可选 JWT，提供时必须有效 |
| GET | /feed/following | JWT；只含已关注作者；游标与最新流互不通用 |
| GET | /videos、/videos/:id | 公开 |
| POST | /videos | JWT，发布元数据 |
| DELETE | /videos/:id | JWT，仅作者 |
| POST | /uploads/videos、/uploads/covers | JWT，multipart 字段名 file |
| GET/PUT/DELETE | /videos/:id/like | JWT |
| GET | /videos/:id/comments | 公开 |
| POST | /videos/:id/comments | JWT |
| DELETE | /comments/:id | JWT，仅评论作者 |
| GET/PUT/DELETE | /users/:id/follow | JWT；PUT 自关注 400、目标不存在 404；DELETE 一律 204 |
| GET/HEAD | /media/videos/:filename、/media/covers/:filename | 公开，支持 Range |
| GET | /healthz、/readyz、/healthz/mysql | 公开；/readyz 停机时 503，网关看它；/healthz/mysql 连不上 MySQL 时 503 |

JSON 错误通常为 `{ "error": "安全提示" }`；Feed 另有 code，如 INVALID_CURSOR。存储内部错误进服务端日志，不原样返回浏览器。204 没有 JSON 响应体。

每个响应都带 `X-Request-ID`：请求带了合法的 `X-Request-ID`（1～64 个字母、数字、`-`、`_`、`.`）就沿用，否则生成 32 位十六进制。服务端日志是一行一条的 JSON，请求路径上的日志和这个请求的访问日志带同一个 `request_id`；panic 返回 500 和 `{"error":"服务器内部错误"}`。`/metrics` 和 `/debug/pprof` 不在公开端口上（404），只在调试端口。普通请求的 context 有 10 秒截止时间（推送连接、上传、上传分片、合并和 `/media/` 没有），到点以后查询失败，一般返回 500；客户端断开造成的 5xx 只在访问日志和指标里记成 499，不会发给谁。

Feed 响应含 videos、next_cursor、has_more；前端原样回传 cursor。游标内部含版本、kind=latest、created_at、id，以独立密钥 HMAC 签名；它不代表用户身份或观看进度。刷新清空游标，退出页面不自动保存观看进度。

## 7. 前端交接：已经迁完，不要重写旧页面

- Vue 3.5.44、Pinia 3.0.4、Vue Router 4.6.4、TypeScript 5.9.3、Vite 8.3.5；精确版本与锁文件见 frontend。
- 参考项目用 rolldown-vite 别名；当前 Vite 8 原生使用 Rolldown，不为复制旧别名降级。
- `frontend/src/api/client.ts` 处理 fetch、JSON/FormData、204 和错误。
- `stores/session.ts` 保存登录身份、会话版本和登录窗口；`library.ts` 分开管理公共游标/个人页码；`publish.ts` 管草稿、上传缓存与发布顺序。
- 页面在 views，登录窗口、视频卡片和评论区在 components。
- token 与草稿只在页面内存，不写 localStorage/sessionStorage。刷新需要重新登录，前端不能持有 JWTSecret。
- 页面路由为 `/#/`、`/#/mine`、`/#/publish`、`/#/account`、`/#/videos/:id`。Hash 避免与后端 API 路径冲突，未知 API 保留真实 404。
- 上传顺序：视频 → 可选封面 → POST /videos。同次会话发布失败重试复用已成功上传结果；换文件清除对应缓存，换账号清空草稿。
- 会话版本和请求序号防止旧响应污染新账号/页面。改动时保留这些保障。
- `npm run build` 先类型检查，输出 `web/dist`。`httpx.RegisterWeb` 只提供 dist 首页、assets、默认封面。
- 旧 `web/index.html/app.js/style.css` 和 `scripts/web_*_test.cjs` 仅保留学习对照，不由当前路由/镜像使用。新功能改 frontend/src，新测试放 frontend/tests，不要改旧 web/app.js 或手改 dist。

## 8. 环境与启动（不要把秘密写入交接或日志）

Windows PowerShell，已使用 Go 1.27.1、Node 24.18.0/npm 11、MySQL 8.4.9、Docker Desktop/Compose。接手时重新检查工具是否可用，不自动升级工具链。

### 推荐：Compose

在项目根目录执行：

```powershell
Set-Location D:\code\Golang\GoStream
docker info
./scripts/init-compose-env.ps1
docker compose --env-file .env.compose up -d --build --wait --wait-timeout 180
docker compose --env-file .env.compose ps
```

`.env.compose` 已存在且 Git 忽略，脚本存在即保留，不覆盖密码。公开模板为 `.env.compose.example`。最终交接核查时四服务都是 running/healthy；这是当时状态，不保证以后 Docker 一直运行。现在是七个服务：网关、两个 API 实例、worker、MySQL、Redis、RabbitMQ、对象存储。脚本再运行一次会补上缺的密钥，已有的不动。

| 用途 | Windows 地址 | 容器网络内地址 |
| --- | --- | --- |
| 页面/API（网关） | http://127.0.0.1:19080/ | gateway:8080 → api:8080、storage:8333 |
| 网关的状态页 | http://127.0.0.1:18404/ | gateway:8404 |
| MySQL | 127.0.0.1:13307 | mysql:3306 |
| Redis | 127.0.0.1:16379 | redis:6379 |
| RabbitMQ AMQP | 127.0.0.1:15673 | rabbitmq:5672 |
| RabbitMQ 管理页 | http://127.0.0.1:15674/ | rabbitmq:15672 |
| API 调试端口（/metrics、pprof） | 127.0.0.1 上 16060～16069，每个实例一个 | api:6060 |
| 对象存储 | 不对外，只有网关和 API 连得到 | storage:8333 |

容器应用数据库账号和 RabbitMQ 默认账号为 gostream，真实密码只在本机配置。不要打印 `.env`、`.env.compose`、完整 DSN 或解析后的 `docker compose config`；校验用 `config --quiet`。

五个命名卷保存数据库、旧的媒体目录、Redis、RabbitMQ、对象存储。普通 `down` 保留，`down -v` 会删除数据，不当成日常重启。不要清理原停止状态的 redis 容器、redis-data 卷或 Windows MySQL。

Compose 与 Windows 原 MySQL 是两套数据：不会自动导入旧账号/作品，也不复用根目录 uploads。MySQL 初始化 schema 只在空卷首次运行；改 schema 后重启不能迁移旧库。密码环境变量也不会自动修改已有卷中的账号密码。

### 本机 Go + Vite

本机 Go 使用已有 `.env`，数据库地址为 Windows 的 127.0.0.1:13306。不要把这一 DSN 放入 API 容器；容器使用 mysql:3306。

```powershell
npm --prefix frontend ci
npm --prefix frontend run build
go run ./cmd/server
```

默认本机页面/API 为 http://127.0.0.1:8080/，实际取决于本机配置。开发热更新在 frontend 执行 npm run dev，访问 5173；默认代理 API 到 19080。本机 API 为 8080 时，执行 dev 前设置 `GOSTREAM_DEV_PROXY=http://127.0.0.1:8080`。

配置非敏感默认项在 internal/config/config.yaml；GOSTREAM_DSN、JWT_SECRET、GOSTREAM_FEED_CURSOR_SECRET 来自环境；HTTP/媒体目录也可由环境覆盖。Redis 可选：YAML `redis.addr` 默认为空，`GOSTREAM_REDIS_ADDR`、`GOSTREAM_REDIS_PASSWORD` 来自环境，Compose 中 API 使用 `redis:6379`。RabbitMQ 对 API 也可选：`GOSTREAM_AMQP_URL` 和 worker 是同一个变量，里面有密码，不能写进 YAML，写错启动失败；配了就要同时运行 worker，不然点赞一直留在队列里。JWT 与游标签名使用不同密钥。清理命令目前共用完整配置校验，也要求这两项密钥，虽清理本身不用 JWT。日志级别 `GOSTREAM_LOG_LEVEL` 可选（debug/info/warn/error，默认 info，写错启动失败），API 和 worker 都读；Compose 没有传它。调试端口 `GOSTREAM_DEBUG_ADDR` 可选（YAML `debug.addr` 默认空=关闭；本机用 127.0.0.1:6060；端口不能和 HTTP 相同），Compose 里设成 0.0.0.0:6060，每个实例映射到 127.0.0.1 上 16060～16069 里的一个（`COMPOSE_API_DEBUG_PORTS`，已有的 `.env.compose` 没写时用默认值）。对象存储 `GOSTREAM_S3_ENDPOINT` 可选（空=文件在本机磁盘），设了就要有 `GOSTREAM_S3_ACCESS_KEY`、`GOSTREAM_S3_SECRET_KEY`，密钥不能写进 YAML；网关后面还有 `GOSTREAM_TRUSTED_PROXIES`、`GOSTREAM_DRAIN_DELAY`、`GOSTREAM_SHUTDOWN_TIMEOUT` 三项，本机直接跑不用设。数据库连接池在 YAML `database` 一节（50/50/3m/1m，没写的项用 `defaultDatabase()` 的相同值），`GOSTREAM_DB_MAX_OPEN_CONNS`、`GOSTREAM_DB_MAX_IDLE_CONNS`、`GOSTREAM_DB_CONN_MAX_LIFETIME`、`GOSTREAM_DB_CONN_MAX_IDLE_TIME` 覆盖，写错启动失败；API 和清理命令读它，worker 固定 10/10/3m/1m；Compose 里每个 API 实例 40/40（`COMPOSE_API_DB_CONNS`），`compose.bench.yaml` 把宿主机的四个变量透传给测量用的 API，没设时就是 YAML 的 50/50。DSN 建议带 `interpolateParams=true`（`.env.example` 已带；`compose.yaml` 里由 `COMPOSE_MYSQL_INTERPOLATE_PARAMS` 控制，默认 true），测试 DSN（CI、`scripts/integration-test.sh`）也带。

## 9. 已验证结果及复现

以下是交接前上一轮实际结果，本次生成文档没有重新运行全部测试：

- Windows go test ./...、go vet ./...、两个入口构建与 gofmt 检查通过。
- Docker checks 目标在 Linux 实际通过 vet 和 go test -race ./...。Windows 当前 CGO_ENABLED=0，普通 Windows 测试不能声称 race 通过。
- Vitest 12 项通过；Chromium 6 项 API 响应夹具页面测试通过。
- 隔离 Compose 项目中真实 Chromium 双账号验收通过：注册自动登录、视频/封面上传、发布、实际 MP4 解码与播放时间推进、Range 206、点赞评论、本人评论删除、越权拒绝、公共和个人 6+1 分页、作者删除。
- API 容器测试通过：非 root、自定义媒体目录、上传发布、MySQL 停机 readyz 200→503→200、healthz 保持 200、数据保留、默认 SIGTERM 退出码 0。
- Compose 全部容器 down/up 后账号/JWT、作品、上传文件、Redis 值和 RabbitMQ 持久消息保留；随机测试项目资源最终清理。
- 最后开发环境检查首页与构建 JS 返回 200、readyz=ok。不能宣称全浏览器兼容或生产压测；GitHub CI 首次运行结果见第 10 节。

普通检查：

```powershell
go test ./...
go vet ./...
go build ./cmd/server ./cmd/cleanup-uploads ./cmd/worker
npm --prefix frontend test
npm --prefix frontend run build
Push-Location frontend
npx playwright install chromium
Pop-Location
npm --prefix frontend run test:e2e
```

需要 Linux race 验证时：`docker build --target checks -t gostream-checks:dev .`。

真实 Compose + 浏览器测试（先准备当前 API 镜像、其余五个镜像、npm 依赖和 Playwright Chromium）：

```powershell
docker build -t gostream-api:dev .
$env:GOSTREAM_COMPOSE_TEST='1'
$env:GOSTREAM_COMPOSE_BROWSER_TEST='1'
try {
    go test ./cmd/server -run '^TestComposeEnvironmentIntegration$' -count=1 -v -timeout=10m
} finally {
    Remove-Item Env:GOSTREAM_COMPOSE_TEST,Env:GOSTREAM_COMPOSE_BROWSER_TEST
}
```

容器停机恢复专项：设置 GOSTREAM_DOCKER_TEST=1，执行 `go test ./cmd/server -run '^TestContainerAPIIntegration$' -count=1 -v -timeout=10m`，随后清除开关。

Feed 首页缓存测量（M6 第四步）：先构建 `gostream-api:dev`，再在 Git Bash 里运行 `bash scripts/feed-benchmark.sh`。约 7 分钟，在随机名字的一次性 Compose 项目里造数据、测量，跑完连数据卷一起删掉，不碰 gostream-dev；报告和每秒的 TIME_WAIT 采样在 `bench-results/`（Git 忽略）。测量时机器不要做别的重活。2026-12-06 的正式报告是 `bench-results/feed-20261206-143855.md`，结果和分析见 `docs/learning/14_feed_cache_benchmark.md`。连接池修复的前后对比（2026-12-07，同一镜像 74fd5103054e）：旧设置 `bench-results/feed-20261207-031230.md`（运行前设 `GOSTREAM_DB_MAX_OPEN_CONNS=0 GOSTREAM_DB_MAX_IDLE_CONNS=2 GOSTREAM_DB_CONN_MAX_LIFETIME=0 GOSTREAM_DB_CONN_MAX_IDLE_TIME=0`），新默认值 `bench-results/feed-20261207-031916.md`，见同一文档第 10 节。`interpolateParams` 的前后对比（同一镜像 1516fb309942）：关 `bench-results/feed-20261207-050102.md`（运行前设 `COMPOSE_MYSQL_INTERPOLATE_PARAMS=false`），开 `bench-results/feed-20261207-050745.md`，见第 11 节。

热点视频测量（2026-12-15）：先构建 `gostream-api:dev`，再在 Git Bash 里运行 `bash scripts/hot-benchmark.sh`。约 25 分钟（通知那段最多 10 分钟，`HOT_DRAIN_TIMEOUT` 可改，`HOT_DRAIN=0` 不测），在随机名字的一次性 Compose 项目里加 10 万个粉丝和一个热点视频、测量，跑完连数据卷一起删掉，不碰 gostream-dev；参数传给 `feedbench hot`，小参数试跑见 `docs/learning/20_hot_video_benchmark.md` 第 8 节。正式报告是 `bench-results/hot-20261215-034738.md`（docker stats 读数在同名的 `-cpu.txt`），结果和分析见同一文档。测量时 gostream-dev 开着，它的 RabbitMQ 偶尔占 1 个多核，已写进局限。

容量测量（2026-12-15）：先构建 `gostream-api:dev`，再在 Git Bash 里运行 `bash scripts/capacity-benchmark.sh`。约 15 分钟，在随机名字的一次性 Compose 项目里加 1 万个访客（每人关注 20 个作者）和评论，先一次压一个接口（`feedbench ramp`），再启动 RabbitMQ 和 worker 压混合负载（`feedbench mix`），跑完连数据卷一起删掉，不碰 gostream-dev；参数放在 `CAPACITY_RAMP_ARGS`、`CAPACITY_MIX_ARGS`，小参数试跑见 `docs/learning/21_capacity_benchmark.md` 第 7 节。正式报告是两遍 `bench-results/capacity-20261215-124053.md`、`bench-results/capacity-20261215-125616.md`（这两份最后一节“访问日志里没有 4xx、5xx”不对：Docker 的 local 日志驱动只留最新的一部分，脚本后来改成读 API 的请求计数器），改时区以后的一遍是 `bench-results/capacity-20261215-131651.md`（当时运行前设 `COMPOSE_MYSQL_TIME_ZONE=+08:00`；2026-12-16 起这就是默认值，复现改之前要设 `COMPOSE_MYSQL_TIME_ZONE=SYSTEM`）。关注流和时区的实验：`bash scripts/timezone-experiment.sh`，约 5 分钟，报告 `bench-results/timezone-20261215-131224.md`。

边发布边读（2026-12-16）：先构建要测的 API 镜像，再在 Git Bash 里运行 `bash scripts/churn-benchmark.sh`（固定首页每秒读 2000 次，逐档加大发布）或 `CHURN_COMMAND=churn-limits bash scripts/churn-benchmark.sh`（固定发布速度逐级加大首页读、固定读速度逐级加大发布，到第一个撑不住的一级就停，约 18 分钟一遍）。一次性 Compose 项目只起 MySQL、Redis 和 API，`CHURN_IMAGE` 选 API 镜像（比较两个版本时用 `git archive <提交> | docker build -t <标签> -` 打旧版本，测完删掉；不要动 gostream-api:dev），`CHURN_ARGS` 传给 feedbench。单遍有偶发尖峰，比较两个版本要交替着各测几遍。报告在 `bench-results/churn-*.md`、`churn-limits-*.md`。

故障演练（M6 第五步）：先构建 `gostream-api:dev`，再在 Git Bash 里运行 `bash scripts/fault-drill.sh`（`-quick -drills redis-stop,mysql-lock` 只跑一部分、缩短时长）。约 6 分钟，在随机名字的一次性 Compose 项目里注入故障，跑完连数据卷一起删掉，不碰 gostream-dev；faultdrill 在宿主机上运行，拒绝不是 `gostream-drill-` 开头的项目。报告在 `drill-results/`（Git 忽略），有检查没通过时退出码 1。2026-12-07 的正式报告是 `drill-results/drill-20261207-063922.md`（6 个演练 53 项检查全部通过），结果和发现见 `docs/learning/15_fault_drills.md`。

加固第一步（超时与客户端取消）合并后：Windows 全量 483 个通过、4 个跳过，Linux 模拟 CI（-race）485 个通过、2 个跳过、没有数据竞争，22 处变异全部被抓住，前端 79 个单元测试和类型检查通过，镜像 00a7ce89ed84 的隔离 Compose 真实浏览器验收通过；gostream-dev 只重建了 api 和 worker（API 账号的 MySQL 会话 `lock_wait_timeout` 是 5）。锁表演练前后对比：修之前（旧镜像 1516fb309942）`drill-results/drill-20261207-114543.md`（只跑演练 5，7 项检查 3 项通过），修之后 `drill-results/drill-20261208-022800.md`（6 个演练 56 项检查全部通过），见 `docs/learning/15_fault_drills.md` 第 10 节。只跑锁表演练：`bash scripts/fault-drill.sh -drills mysql-lock`。同一天用新镜像重跑了演示彩排，`docs/learning/images/demo-*.png` 已更新（首页横幅的新文案）。

加固第二步（Redis 熔断）合并后：Windows 全量 512 个通过、4 个跳过，Linux 模拟 CI（-race）514 个通过、2 个跳过、没有数据竞争，45 处变异全部被抓住，镜像 f8c6c796c0c6 的隔离 Compose 真实浏览器验收通过（新增：API 的熔断器在、关闭、没有拒绝过调用）；gostream-dev 只重建了 api 和 worker（调试端口上熔断器是关闭的）。Redis 演练前后对比：修之前（旧镜像 00a7ce89ed84）`drill-results/drill-20261210-043521.md`（只跑演练 1、2，停止 14/16、卡住 12/15），修之后 `drill-results/drill-20261210-044056.md`（6 个演练 62 项检查全部通过），见 `docs/learning/15_fault_drills.md` 第 11 节。只跑两个 Redis 演练：`bash scripts/fault-drill.sh -drills redis-stop,redis-pause`。

加固第二步后一半（补发提示）合并后：Windows 全量 520 个通过、4 个跳过，Linux 模拟 CI（-race）522 个通过、2 个跳过、没有数据竞争，34 处变异全部被抓住（4 处死循环靠测试超时），镜像 e6f292cf7137 的隔离 Compose 真实浏览器验收通过；gostream-dev 只重建了 api 和 worker。Redis 演练前后对比：修之前（旧镜像 f8c6c796c0c6）`drill-results/drill-20261212-084313.md`（只跑演练 1、2，停止 16/16、卡住 15/16，没通过的是新检查“解冻后 10 秒内作者收到提示”），修之后 `drill-results/drill-20261212-085547.md`（6 个演练 63 项检查全部通过），见 `docs/learning/15_fault_drills.md` 第 12 节。

热点视频测量（2026-12-15）合并后：Windows 全量 536 个通过、4 个跳过，Linux 模拟 CI（-race）538 个通过、2 个跳过、没有数据竞争，37 处变异全部被抓住；没有改业务代码，镜像不变（e6f292cf7137），gostream-dev 没动。正式报告 `bench-results/hot-20261215-034738.md`，见 `docs/learning/20_hot_video_benchmark.md`。

首页时间线增量更新（2026-12-16）合并后：Windows 全量 585 个通过、4 个跳过，Linux 模拟 CI（-race）587 个通过、2 个跳过、没有数据竞争；时间线 26 处变异、竞态修补 28 处变异全部被抓住，新的 Lua 脚本另外在一次性真 Redis 8.10.3 上跑过（临时测试）；两种做法的极限各测三遍（报告 `bench-results/churn-limits-20261216-*.md`，结论见 `docs/learning/23_timeline_incremental_updates.md`）。压测用的三个镜像测完已删。2026-12-17 推送（12d1861）以后，gostream-dev 换上了新镜像 a5afc20f49e3，只重建了 api 和 worker（无迁移，compose.yaml 没改）：游客首页换前换后逐字节相同，第一次读由新的 Lua 重建脚本重建、第二次命中，没有 ERROR、WARN。

视频详情删除时的墓碑（2026-12-19）合并后：Windows 全量 588 个通过、4 个跳过，Linux 模拟 CI（-race）590 个通过、2 个跳过、没有数据竞争，6 处变异全部被抓住。2026-12-19 推送（dd6e409）、CI 通过以后，2026-12-20 gostream-dev 换上了新镜像 ec9b431b05d1，只重建了 api 和 worker（无迁移，compose.yaml 没改）：新的警告文字只在新二进制里有；游客首页换前换后逐字节相同；两个视频的详情第一次读由新的 SET NX 写进 Redis（过期时间 10～11 分钟），第二次由进程内缓存回答；没有 ERROR、WARN。删除时写墓碑这一步，要等有人在 19080 上删除作品才会走到。

退出登录在 Redis 出问题时返回 503（2026-12-21，b315b52）：`internal/user/handler.go` 的 `Logout` 删不掉会话时返回 503、不清 Cookie；前端 `stores/session.ts` 等服务端删掉会话才清本地状态，失败时保持登录并提示"退出失败：……"（用户说"改吧"，业务代码由 AI 助手写入）。改完后：Windows 全量 589 个通过、4 个跳过，Linux 模拟 CI（-race）591 个通过、2 个跳过、没有数据竞争；前端单元测试 80 个、e2e 15 个通过，类型检查和构建通过；变异 6 处（后端 4、前端 2）全部被抓住；在冻住的 Redis 上用真的退出接口和熔断器跑过（冻住时 503，解冻后再退 204、token 立刻 401）。推送、CI 通过以后，同日 gostream-dev 换上了新镜像 cb797a5e0890，只重建了 api 和 worker（无迁移，compose.yaml 没改）：换之前核对过，后端启动日志的新写法和前端"退出失败"的提示只在新镜像里有；换后两个服务没重启，健康检查、就绪检查 200，19080 上 `/metrics` 仍是 404，游客首页换前换后逐字节相同，页面脚本里有"退出失败"的提示，熔断关闭，没有 ERROR、WARN。删不掉会话返回 503 这条路要等 Redis 真出问题才会走到，没有为了验证去冻 dev 的 Redis，也没有在 dev 里建账号。

通知批量写（2026-12-22，M7 第一步）：Windows 全量 601 个通过、4 个跳过；Linux 模拟 CI（-race）603 个通过、2 个跳过、没有数据竞争；20 处变异全被抓住；10 万个赞的回放里通知 17.1 秒写完（改前约 20 分钟），混合负载每秒 12000 个请求时没写成的通知 276 条（改前 71631 条）；故障演练 63 项全部通过。测量和演练只换了 worker 的二进制，镜像没有重建，gostream-dev 没动。没有迁移，没有改 Compose。

点赞计数表（2026-12-22，M7 第二步）：Windows 全量 613 个通过、4 个跳过；Linux 模拟 CI（-race）615 个通过、2 个跳过、没有数据竞争；前端单元测试 80 个、e2e 16 个通过；整套 Compose 加真实浏览器的验收通过；33 处变异全被抓住；故障演练 65 项全部通过。热门视频 10 万个赞时，32 个并发刷首页每秒成功从 621 到 11553；普通流量下没有变快，也看不出明确的变慢。有 010 迁移，没有改 Compose；gostream-dev 还没迁移、没换镜像，`gostream-api:dev` 这个标签没动。

点赞先进队列（2026-12-22，M7 第三步）：Windows 全量 645 个通过、4 个跳过；Linux 模拟 CI（-race）647 个通过、2 个跳过、没有数据竞争；整套 Compose 加真实浏览器的验收通过；59 处变异全被抓住；8 个故障演练 95 项检查全部通过。同一个视频每秒收下的赞从约 1900 个到约 14500 个；一分钟 10 万个赞时首页 p99 从 214～814 毫秒到 3 毫秒；每秒 1667 个赞时 MySQL 卡住 5 秒，点赞从失败 22 个变成一个不受影响。有 011 迁移，`compose.yaml` 给 api 加了 `GOSTREAM_AMQP_URL`；gostream-dev 还没迁移、没换镜像，`gostream-api:dev` 这个标签没动。压测和演练怎么跑见 `docs/learning/26_like_queue.md` 第 13 节。

关注流推拉结合（2026-12-22，M7 第四步）：Windows 全量 700 个通过、4 个跳过；Linux 模拟 CI（-race）702 个通过、2 个跳过、没有数据竞争；整套 Compose 加真实浏览器的验收通过；141 处变异全被抓住；8 个故障演练 125 项检查全部通过。100 万个视频、64 个人同时刷，关注 200 人的读者每秒 150 → 4270（只改查询）→ 9691 页（加收件箱），关注 1000 人的 29 → 1156 → 9626 页；关注超过 100 人的读者看到新视频一般晚半秒左右。有 012、013 迁移，`compose.yaml` 没有改；gostream-dev 还没迁移、没换镜像，`gostream-api:dev` 这个标签没动。压测和演练怎么跑见 `docs/learning/27_following_feed.md` 第 14 节。

多个 API 实例（2026-12-23，M7 第五步）：Windows 全量 812 个通过、4 个跳过；Linux 模拟 CI（-race）814 个通过、2 个跳过、没有数据竞争；前端单元测试 87 个、端到端 16 个；整套 Compose（两个实例、网关、对象存储）加真实浏览器的验收通过；代码 165 处变异全被抓住，网关和 Compose 的配置 29 处抓住 28 处；13 个故障演练 178 项检查全部通过。每秒 800 个请求下连续发布三次，约 10 万个请求 0 个失败；1、2、3 个实例每秒能接约 2500、4000、7000 个请求（每个限 1 个 CPU）；传 1 GiB 视频时首页 p99 55 → 6 毫秒。 没有迁移；`compose.yaml` 多了网关、对象存储和第二个 API 实例，`.env.compose` 要再运行一次 `scripts/init-compose-env.ps1` 补上存储的密钥。gostream-dev 还没换：第一次升级要停几秒（原来的 API 占着 19080），步骤见 `docs/learning/28_multiple_instances.md` 第 13 节，之后发布都用 `go run ./cmd/rollout`。

容量测量（2026-12-15）和 MySQL 时区（2026-12-16）合并后：Windows 全量 556 个通过、4 个跳过，Linux 模拟 CI（-race）558 个通过、2 个跳过、没有数据竞争，75 处变异全部被抓住（7 处第一次的写法没编译过，改写后重跑），隔离 Compose 真实浏览器验收通过（新增：MySQL 的全局和会话时区都是 +08:00；默认值临时改回 SYSTEM 时这一项失败）；镜像不变（e6f292cf7137）；gostream-dev 只重建了 mysql 容器（`docker compose --env-file .env.compose up -d --wait mysql`，数据卷保留），前后 8 张表的行数、视频和通知的时间、`GET /feed` 的 JSON 都一样。

演示彩排（M6 第六步）：先构建 `gostream-api:dev`、`npm --prefix frontend ci`、在 `frontend` 里 `npx playwright install chromium`，再运行 `bash scripts/demo-screenshots.sh`。约 30～60 秒，在随机名字的一次性 Compose 项目里用 Playwright 让两个账号走一遍 `docs/learning/18_demo.md` 的第 1～4 步，任何一步不通就失败；会覆盖 `docs/learning/images/demo-*.png`（README 和演示文档用的截图），打印从点赞到作者页面出现未读数的时间和几行指标。

普通测试默认跳过外部依赖。MySQL、RabbitMQ、对象存储的集成测试由 GOSTREAM_TEST_MYSQL_DSN、GOSTREAM_TEST_AMQP_URL、GOSTREAM_TEST_S3_ENDPOINT（和两个密钥）打开，只连一次性服务：`scripts/integration-test.sh` 起容器跑完删掉，每个 MySQL 测试用 `internal/testutil/mysqltest` 建自己的临时库（全部表，测完删除），不读 .env、不碰项目库。M6 第一步起 CI 的 integration 任务每次 push 都在服务容器上跑全部 Go 测试（-race、-p 1），compose 任务在 main 和手动触发时构建镜像、跑容器和 Compose 验收（带真实浏览器）。M6 第二步（请求 ID 与结构化日志）合并后：Windows 全量 362 个通过、4 个跳过，Linux 模拟 CI（-race）364 个通过、2 个跳过，38 处变异全部被抓住，隔离 Compose 真实浏览器验收通过（新增日志检查），gostream-dev 只重建了 api 和 worker。M6 第三步（指标与 pprof）合并后：Windows 全量 380 个通过、4 个跳过，Linux 模拟 CI（-race）382 个通过、2 个跳过，36 处变异全部被抓住，隔离 Compose 真实浏览器验收通过（新增调试端口检查），gostream-dev 只重建了 api 和 worker（调试端口 127.0.0.1:16060）。Compose/容器测试使用随机临时项目、凭证、端口/网络和数据，不读本机业务凭证。

默认前端 Playwright 使用响应夹具，不证明真实 MySQL 成功。真实 live.spec.ts 由 Compose 测试传入临时地址和隔离标志，不应手工指向开发库跑造数。

测试视频为 frontend/tests/fixtures/playable.mp4，自行生成的移动色块，不含用户媒体。截图和 trace 在 frontend/test-results，已忽略。只覆盖 Chromium，不宣称所有格式/编码可播放。

## 10. Git 与远端（2026-11-02 已收尾）

交接之后已完成 M1 的工程收尾：

- 阶段提交 `cdf4a69 feat: migrate to Gin/GORM, add latest feed, config and Vue frontend` 收入了交接时全部已暂存、未暂存和未跟踪的成果（143 个文件）。提交前用本机 `.env`、`.env.compose` 的真实密钥值比对过全部入库文件，无命中。
- 远端 origin 是 GitHub 仓库 `P3anut3/GoStream`（当前 Private），main 已推送并跟踪 origin/main。
- GitHub Actions 首次运行（GoStream checks #1，提交 cdf4a69）的 backend、frontend 两个 job 均通过。CI 不包含需要真实 MySQL 或 Docker 的集成测试。

本机全局 git 配置了代理 `127.0.0.1:7890`，代理没开时访问 GitHub 会失败，可用 `git -c "http.proxy=" -c "https.proxy=" push` 临时直连。本机没有 gh CLI，仓库为 Private 时匿名 API 读不到 CI，结果需要用户在网页查看。

以后仍不能用 reset --hard、checkout --、clean 等丢弃用户未提交的成果，也不要把真实配置和上传媒体加入 Git。

本机 .env/.env.compose、node_modules、web/dist、上传目录和测试证据已忽略。不要因为忽略文件不在 Git，就随意重建或覆盖本机凭证。

## 11. M2 关注关系与关注流（已完成）

进度（2026-11-03）：M2 已完成并提交。follows 表（006 迁移）、关注/取消/状态 API（PUT 204/400/404，DELETE 一律 204，GET 200/404）、详情页关注按钮、关注流 GET /feed/following（游标在签名内绑定流类型）和视频库关注标签页均已实现；单元、HTTP、真实 MySQL 集成、端到端、Vitest 14 项、Chromium 夹具 9 项和隔离 Compose 真实浏览器验收通过。用户的 Windows 库和 gostream-dev 数据卷还没有执行 006，须用户确认后再执行；gostream-api:dev 已按新代码重建，dev 栈下次重建 API 容器时会用到它。下一项是 M3。

M3 进度（2026-11-04）：第一步视频详情 Cache-Aside 已完成并提交（go-redis v9.23.0、miniredis v2.40.0）；gostream-dev 已执行 006，API 容器已换新镜像并连上 Redis。用户决定以后只用 Compose 开发环境，不再使用 Windows 本机 MySQL。

M3 第二步（2026-11-05）：视频详情两级缓存已完成。go-cache v2.1.0 进程内缓存 5 秒挡在 Redis 前面；singleflight（x/sync v0.24.0）用 DoChan 合并同一 ID 的并发回源，共享查询不随第一个调用方取消，另有 3 秒超时；MySQL 确认不存在时写 30 秒 `missing` 标记，发布事务提交后清除；Redis 客户端设 `DialerRetries: 1`（go-redis 默认建连重试 5 次）。三个业务文件由用户按参考实现编写。Windows 单元与一次性 MySQL 集成测试、Linux vet/race、gostream-dev 真实 Redis（本地命中不发 Redis GET，标记 TTL 29 秒）和隔离 Compose 真实浏览器验收通过。下一步：时间线缓存。

M3 第三步（2026-11-06）：最新流时间线已完成。`internal/feed/timeline.go` 的 RedisTimeline 用有序集合 `gostream:feed:latest:v1:ids`（成员补零到 20 位，分数为毫秒发布时间，底部哨兵 `end`/`more`）加哈希 `gostream:feed:latest:v1:videos`（公开字段 JSON）缓存最新 500 条，1 分钟过期；`feed.Service` 先问时间线，缺失时 singleflight 重建（读 MySQL 501 行），超出窗口或 Redis 故障回源 MySQL，作者名与点赞信息仍每次查 MySQL。`video` 包定义 `LatestFeed` 接口，在发布提交后、删除成功后调用 `InvalidateLatest` 让时间线整条失效，由 `main.go` 装配。没有做发布时增量 ZADD（`Video.CreatedAt` 由 MySQL 默认值填写），留作优化；2026-12-16 已做，见 `docs/learning/23_timeline_incremental_updates.md`。`timeline.go`、`service.go` 由用户按参考实现编写。Windows 单元与一次性 MySQL 集成测试（带/不带 Redis 两个路由逐页 JSON 一致）、Linux vet/race、gostream-dev 真实 Redis（换镜像前后首页逐字节一致，游标页走 Redis 且日志无降级）和隔离 Compose 真实浏览器验收通过。下一步：限流。

M3 第四步（2026-11-10）：限流已完成。`internal/ratelimit` 提供 `Rule`、`RedisLimiter`（MULTI 里 INCR + EXPIRE NX + PTTL 的固定窗口，key 为 `gostream:ratelimit:v1:{规则}:{ip:… 或 user:…}`）、`LocalLimiter`（go-cache 加锁计数）、`FailoverLimiter`（Redis 出错改用单机计数）和 Gin 中间件（`ByIP`、`ByUser`，超限 429 + 向上取整的 Retry-After，规则无效启动即 panic，缺少用户 ID 返回 500，限流器失败时放行）。`main.go` 给登录（每个 IP 每分钟 10 次）、注册（每个 IP 每小时 10 个）和全部写操作（排在 JWT 之后，每个用户每分钟共 60 次）挂上限流，读接口不限；没有 Redis 时只做单机计数。用户这一步让我直接写入参考实现。Windows 单元与一次性 MySQL 集成测试、Linux vet/race、gostream-dev 真实 Redis（第 11 次登录 429，计数器 `…:login:ip:172.18.0.1` 的 TTL 59 秒，验证后已删除恢复额度）和隔离 Compose 真实浏览器验收通过。已知局限：固定窗口交界处可能放过两倍请求；只按 IP 限登录；Redis 不可用时每个请求仍先尝试 Redis，未做熔断。下一步：认证刷新与撤销。

M3 第五步（2026-11-11）：认证刷新与撤销已完成，M3 完成。`internal/auth/jwt.go` 的 access token 改为 15 分钟、`Claims` 带 `sid`；`internal/auth/session.go` 定义 `SessionStore`（Create/Rotate/Exists/Delete），`RedisSessionStore` 用哈希 `gostream:auth:v1:session:{sid}`（user、refresh、previous 只存 SHA-256，7 天滑动过期），刷新由 Lua 脚本原子比对和轮换，旧 token 再出现就删整个会话；`MemorySessionStore`（go-cache 加锁）用于没有 Redis 的情况。中间件 `JWTAuth`/`OptionalJWTAuth` 多一个 `SessionChecker` 参数，每个请求 EXISTS，没有 sid 的旧 token 一律 401，查询出错时只按签名放行。`UserHandler` 新增 `Refresh`、`Logout` 和 Cookie `gostream_refresh`（HttpOnly、SameSite=Strict、Path=/auth，`Secure` 由 `GOSTREAM_SECURE_COOKIE` 决定）；`main.go` 装配会话存储、`/auth/refresh`（每个 IP 每分钟 30 次）和 `/auth/logout`。前端 `stores/session.ts` 负责恢复、定时刷新、401 重试一次和单飞刷新，路由守卫等待 `restore()`。四个业务文件由用户按参考实现编写。Windows 单元与一次性 MySQL 集成测试、Linux vet/race、前端单元与 UI 测试、gostream-dev 真实 Redis（只发不带账号和密码的请求，验证后删除刷新计数器）和隔离 Compose 真实浏览器验收通过。已知局限：两个标签页同一瞬间刷新会被当成重复使用；部署后旧 token 没有 sid，所有人要重新登录一次。下一步：M4 Outbox、RabbitMQ、Worker 与通知。

M4 第一步（2026-11-12）：事件发件箱已完成。新表 `outbox_events`（`id` 即事件 ID、`event_type`、`payload` JSON、`created_at`、`published_at` 为 NULL 表示待发送，索引 `(published_at, id)`），已有库执行 `007_outbox_events.sql`。`internal/outbox` 定义 `like.created`、`comment.created` 及只含 ID 的载荷（actor_id、author_id、video_id，评论另有 comment_id），`Add(tx, 类型, 内容)` 在调用方事务里写一行（载荷以字符串传入，避免 interpolateParams 下 JSON 列拒收二进制串）。`LikeVideo`、`CreateComment` 改为 GORM `Transaction`：`INSERT … SELECT` → 查作者（外键检查已锁住视频行）→ 不是自己的视频才写事件，任何失败整体回滚；重复点赞回滚且接口仍 204。四个业务文件由用户编写（`like_created` 常量写错被测试当场抓到后改正）。测试新增支持事务的假驱动（能发现不在事务连接上的 SQL）和 `TestOutboxMySQLIntegration`（schema 与 007 表结构一致、并发重复点赞只留一个事件、发件箱不可用时整体回滚）。gostream-dev 已经用户同意执行 007 并换新镜像；Windows 全量与一次性 MySQL、Linux vet/race、隔离 Compose 真实浏览器验收通过。下一步：M4 第二步投递员（cmd/worker：发件箱 → RabbitMQ）。

M4 第二步（2026-11-13）：发件箱投递员已完成。`internal/outbox/relay.go` 的 `Relay`（用户编写）：`RelayOnce` 在读已提交事务里 `SELECT … WHERE published_at IS NULL ORDER BY id LIMIT ? FOR UPDATE SKIP LOCKED`，交给 `Publisher` 接口发送，只给确认收到的事件 `UPDATE published_at = NOW()`（部分失败时已确认的照常提交）；`Run` 空闲每秒一轮、发满一批立即再领、失败退避 1→2→4…最多 30 秒、成功后重置、每小时 `DeletePublished`（发出满 7 天，每次 DELETE 最多 1000 行，删到不足 1000 行）。`internal/mq`：`DeclareTopology` 声明 topic 交换机 `gostream.events`、quorum 队列 `gostream.notifications`（绑定 like.created、comment.created，x-delivery-limit 5，死信到 fanout 交换机 `gostream.events.dead` → 队列 `gostream.notifications.dead`）；`Publisher` 开发布确认、mandatory 发布，被退回或超时的不算成功，出错后关通道下次重连，错误不含 URL。`cmd/worker` 只读 `GOSTREAM_DSN`、`GOSTREAM_AMQP_URL`（`config.LoadWorker`），收到 SIGTERM 退出；Dockerfile 多编译 `gostream-worker`，Compose 新增 worker 服务（同一镜像、自己的 entrypoint）。新依赖 amqp091-go v1.16.0。测试：假驱动 + `testing/synctest` 的投递员单元测试，真实 MySQL 的 SKIP LOCKED/读已提交/清理，真实 RabbitMQ 的消息属性/退回/重连/死信，MySQL + RabbitMQ 的 worker 端到端；实测默认可重复读会让投递员占着一批时新事件插入超时，读已提交不会。gostream-dev 已重建 api 并启动 worker，此前积压的 4 条事件已发出并进入通知队列；Windows 全量（带一次性 MySQL 和 RabbitMQ，`-p 1`）、Linux vet/race、隔离 Compose 真实浏览器验收（第二个账号点赞后消息进通知队列、worker SIGTERM 退出码 0、重建后消息仍在）通过。注意：管理接口“取消息再放回”也算一次投递，对 quorum 队列计入 5 次上限。下一步：M4 第三步消费者（写通知表、事件 ID 去重、ACK、死信）。

M4 第三步（2026-11-14）：通知消费者已完成。新表 `notifications`（`recipient_id`、`actor_id`、`event_id`、`event_type`、`video_id`、`comment_id` 只有评论有、`created_at` 为事件时间、`read_at` 为 NULL 表示未读；唯一键 `(recipient_id, event_id)`，索引 `(recipient_id, id)`；视频外键 `ON DELETE CASCADE`，`comment_id` 不加外键），已有库执行 `008_notifications.sql`。`internal/notification`（用户编写）：`FromEvent` 把事件解析成第一步的载荷结构，类型未知、解析失败、缺 ID 或时间、自己给自己都返回 `ErrInvalidEvent`；`GORMRepository.Create` 用 `INSERT … SELECT … FROM videos`，视频已删插入 0 行算完成、1062 算完成、1452 算无效；`Service.HandleEvent` 先转换再保存。`internal/mq/consumer.go`：每次连接声明拓扑、prefetch 10、手动确认；处理完才 ACK，`mq.ErrReject` 拒绝且不重新入队（进死信），其他错误把消息拿在手里原地退避重试（1→30 秒），停止时不应答；`message_id` 不是正整数的消息直接拒绝，`timestamp` 缺失或晚于现在一小时以上时用当前时间；断线或订阅被取消后重连。`cmd/worker` 用 `sync.WaitGroup.Go` 同时跑投递员和消费者，`handleEvent` 把 `notification.ErrInvalidEvent` 翻译成 `mq.ErrReject`。实测 RabbitMQ 4.2：消费者没确认就断开、带重新入队的拒绝都计一次投递，最多投递 6 次后以 `delivery_limit` 进死信。测试：FromEvent/Service/Repository（假驱动）单元测试，消费者用假的应答记录和 synctest；真实 MySQL（schema 与 008 一致、事件时间、重复和 8 个并发只留一条、删评论保留、删视频级联、用户不存在算无效）、真实 RabbitMQ（确认、拒绝进死信、原地重试、队列被删后重新声明订阅、prefetch、6 次投递后进死信）、MySQL + RabbitMQ 的 worker 端到端；60 处变异全部抓住。gostream-dev 已经用户同意执行 008 并换新镜像（api 和 worker），此前在队列里等了一天半的 4 条消息变成作者 1 的 4 条通知，通知时间等于当初点赞、评论的时间，通知队列清空、死信 0；Windows 全量（带一次性 MySQL 和 RabbitMQ）、Linux vet/race、隔离 Compose 真实浏览器验收（第二个账号点赞后作者有通知、worker 停止期间的评论在重建后变成通知）通过。下一步：M4 第四步通知列表接口与页面（未读数、标记已读）。

M4 第四步（2026-11-14）：通知列表与已读已完成。接口都要登录、接收者只取自 JWT：`GET /notifications?limit=&cursor=`（id 倒序，游标是上一页最后一条的 id，limit 默认 20 最大 50，Service 多查一条算 `has_more`，一条 SQL 用 JOIN users/videos、LEFT JOIN video_comments 带出 `actor_name`、`video_title`、`comment_content`，空列表返回 `[]`）、`GET /notifications/unread-count`、`PUT /notifications/:id/read`（`UPDATE … AND read_at IS NULL`，改到 0 行再用 `EXISTS` 区分已读过 204 和不存在/不是自己的 404）、`PUT /notifications/read?up_to=`（只标 id 不大于 up_to 的）；两个 PUT 计入写操作额度，两个 GET 带 private no-store。已有库执行 `009_notifications_unread_index.sql`（`(recipient_id, read_at)`；600 行时 EXPLAIN 为 ref + Using index，去掉后改用唯一键并回表）。四个业务文件（`notification.go` 的 Item/Page/错误、`repository.go`、`service.go`、新文件 `handler.go`）由用户编写，测试抓到 5 处问题后经用户同意由我改正：List 参数多一个逗号（编译期接口检查拦下）、`ParseInt` 改 `ParseUint`、`Scan(&items)` 少 `.Error`（vet 抓到）、拼 SQL 少前导空格、返回值多包一层 `data`。前端：侧栏“通知”带未读数（60 秒轮询、按用户 ID 丢弃旧结果）、通知页（未读高亮、刷新、加载更多、点开先标记已读再打开视频、全部已读带 up_to）、手机导航改两行、开发代理加 `/notifications`。测试：Service/Handler/Repository（假驱动支持查询）单元测试、真实 MySQL 列表与 EXPLAIN、HTTP 端到端（粉丝看不到也改不了作者的通知）、路由 401 与限流、前端单元/夹具/真实浏览器；45 处变异全部抓住（其中一处起初漏网，已加强测试）。gostream-dev 已经用户同意执行 009 并换新镜像（api 和 worker）；Windows 全量、Linux vet/race、前端检查、隔离 Compose 真实浏览器验收通过。注意：用 `vite preview` 看页面时请求会转发到 19080，页面加载会调用 `/auth/refresh` 并计入限流，事后要删 `gostream:ratelimit:v1:refresh:ip:*`。下一步：M4 第五步 SSE 实时提醒。

M4 第五步（2026-11-14）：SSE 实时提醒已完成，M4 完成。`GET /notifications/stream` 要登录，返回 `text/event-stream`（`private, no-store`、`X-Accel-Buffering: no`）：连上先写 `: connected`，有新通知写 `event: notification` + `data: {}`（没有内容，页面收到后查未读数），每 25 秒写 `: ping`。`internal/notification/hub.go`（用户编写）：`Hub` 是 `map[用户ID]map[*Subscription]struct{}` 加一把锁，每条连接一个容量 1 的 channel，`select … default` 不等待地放提示、满了就合并；每人最多 5 条（`ErrTooManyStreams` → 429），关闭后 `ErrHubClosed` → 503；`Close` 关掉所有 channel 并把 map 设成 nil，用户没有连接时整个删掉。`stream.go`（用户编写）：`SessionChecker` 接口定义在使用方；登记后 `defer sub.Close()`，用 `http.ResponseController` 每次写前设 10 秒写超时、写完 Flush；select 等浏览器断开、token 到期、提示（槽关闭就返回）、心跳（复查会话，Redis 出错时继续）。两个文件与参考实现逐字节一致，测试一次通过。我写的部分：`signal.go`（`RedisSignals.Publish`/`Listen`，用 `ChannelWithSubscriptions`，每次订阅成功调用 `PublishAll` 补发）；`auth` 新增同包的 `parseClaims`，中间件多放 `sessionID`、`tokenExpiresAt`（`ParseToken` 签名不变）；`cmd/server` 新增 `newHub`（有 Redis 才创建并开始监听）、`newServer`（`RegisterOnShutdown(hub.Close)`），`newRouter` 多一个 `hub` 参数（hub 为 nil 时不注册路由，前端得到 404 只轮询，23 处测试调用加 `nil`）；`cmd/worker` 的 `newSignals`（没有 Redis 时返回无类型 nil）和 `handleEvent(service, signals)`（写好通知后发提示，失败只记日志）；`WorkerConfig.Redis`；Compose 的 worker 加 Redis 变量和依赖。前端 `src/api/stream.ts`（SSE 解析，三种换行、跨段的 `\r\n`）和通知 store：推送连着时不轮询，断开、页面隐藏（HTTP/1.1 每站 6 个连接）或 404 时 60 秒轮询，退避 1→30 秒乘 0.5～1 随机、连上 30 秒后重置，401 只换一次 token，60 秒静默重连，`refreshCount` 合并并发请求，未读数变多且列表加载过时显示“有新通知，点击刷新”，侧栏 `data-live`。测试：Hub/Stream（synctest 虚拟时间）、Redis（miniredis：重启后重新订阅补发、空闲超过读超时仍能收到）、中间件上下文、worker（先存后发、失败不影响确认、无类型 nil）、真实 HTTP 服务器（收到自己的提示、收不到别人的、有推送连接时 Shutdown 立即完成）、worker 端到端（MySQL + RabbitMQ + miniredis）、前端单元与夹具、Compose（作者的推送连接收到点赞提示、删除会话后下一次心跳断开）、真实浏览器（作者页面不刷新，未读数变成 2）。变异：Go 57 处里 56 处被单元测试抓住，“不把会话存储传给 Stream handler”只有 Compose 的真实心跳能看出来；前端 32 处全部抓住；去掉 Hub 的锁被 `-race` 抓住。gostream-dev 只重建 api 和 worker（无迁移），Redis 频道有 1 个订阅者。Windows 全量（带一次性 MySQL 和 RabbitMQ）、Linux vet/race、前端检查、隔离 Compose 真实浏览器验收通过。注意：Bash 工具的 heredoc 里有中文会失败，含中文的脚本用 Write 写。下一步：M5 上传增强与恢复能力。

以下为原设计，已按此实现。后续里程碑仍按小步骤指导，不要一次写完 M3～M6。

### 第一节建议

先用 A 关注 B 的场景解释：操作人 A 来自 JWT，目标 B 来自 URL。关系是有向的，A 关注 B 不代表 B 关注 A。让用户解释为什么不能从请求体指定操作人，然后一起确认表字段和唯一约束。

建议新模块 internal/follow，沿用 Handler → Service → Repository。表建议含 follower_id、followee_id、created_at，联合唯一/主键防重复；是否补反向索引、外键等根据实际查询与删除策略决定。迁移当前到 005，新迁移预计 006，创建前重新检查目录，并同步新库 schema。不要自动对用户原数据库执行 DDL。

可以采用以下候选接口，先确定约定，再实现：

- PUT /users/:id/follow：关注；重复关注幂等。
- DELETE /users/:id/follow：取消关注；重复取消幂等。
- GET /users/:id/follow：查询当前用户与目标的关注状态。
- GET /feed/following：已登录用户的关注流。

状态码与“目标不存在时取消”的具体语义尚未定稿，应说明取舍后统一 Handler、Service 和测试。禁止关注自己；Service 校验，数据库唯一键保证并发防重；关注者身份仍由后端验证。

先完成关注/取消/状态的 API 和测试，再加作者关注按钮，最后实现关注流。第一版不必做复杂个人主页、推荐算法、粉丝通知或 MQ。

### 关注流的特别注意

- 只查询当前用户关注作者的作品，不能信任客户端提供的 viewer_id。
- 保留 created_at、id 的稳定排序与 limit+1，复用批量作者/点赞元数据，不增加逐条查询。
- 当前 CursorCodec 只接受 kind=latest，不能直接把它当通用 following 游标。扩展时明确流类型与调用上下文，保持最新流兼容并补测试；身份授权不能由游标签名替代。
- 说明关注关系变更时的读取语义；不要宣称跨页快照或永久无重复/无遗漏，而源码并无快照机制。
- 前端关注流与公共流分别管理分页位置，切换账号或取关后刷新，防止旧响应污染。

验收至少包括：A 关注 B 后能在关注流读到 B 作品；取消后新查询不可见；A/B 关系有向隔离；重复操作幂等；自关注拒绝；未登录和非法 ID 被拒绝；跨账号不能替别人建立关系。

## 12. 后续里程碑（不要提前同时做）

| 阶段 | 主线 |
| --- | --- |
| M1 | 已完成：Vue/容器与本地验收、阶段提交 cdf4a69、GitHub 远端与首次 CI |
| M2 | 已完成：关注关系与关注流 |
| M3 | 已完成：视频详情 Cache-Aside、本地缓存/singleflight、空值缓存、最新流时间线、限流、认证刷新与撤销 |
| M4 | 已完成：同事务 Outbox、投递员（独立 worker 发到 RabbitMQ）、通知消费者（幂等/ACK/原地重试/死信）、通知列表与已读（接口、侧栏未读数、通知页）、鉴权 SSE 实时提醒（Redis 发布订阅 + 进程内 Hub） |
| M5 | 已完成：第一步 Redis 上传会话（创建、查询进度）、第二步上传分片与取消、第三步合并与前端 spark-md5 分片上传（续传、取消）、第四步遗留分片清理（清理命令按 Redis 里的会话删除分片目录） |
| M6 | 六步都已完成：第一步测试分层与 CI、第二步请求 ID 与结构化日志、第三步指标与 pprof、第四步 Feed 首页缓存测量和它的两个后续（连接池参数；`interpolateParams` 和直方图细桶，都有前后对比）、第五步故障演练（发现的问题还没修）、第六步交付材料（README 首页、架构说明、演示流程和自动彩排、项目经历）已完成 |
| 加固 | 第一步已完成：请求截止时间、客户端断开记 499、MySQL 会话 `lock_wait_timeout=5`，锁表演练前后对比。第二步已完成：Redis 熔断（go-redis 的 Hook）和补发提示（worker 记下发不出去的提示，Redis 恢复后补发），都有 Redis 演练前后对比。后面做不做、先做哪个由用户决定：RabbitMQ 重试的退避上限、API 订阅提示的连接卡住时主动重连 |
| 热点 | 已完成测量（2026-12-15，`docs/learning/20_hot_video_benchmark.md`）：点赞数读时现数在热点下线性变慢，写的上限约每秒 2250 个赞，一个 worker 每秒约 83 条通知。通知批量写已做（M7 第一步），点赞数已改成计数表（M7 第二步），点赞已改成先进队列（M7 第三步）。还没改：同一个视频的赞合并成一条通知；改完用 `scripts/hot-benchmark.sh` 前后对比（`HOT_WORKER=1` 让 worker 在回放时同时跑） |
| M7 高流量改造 | 五步都完成了（2026-12-22～23，计划见 `docs/learning/00_project_roadmap.md` 的 M7）：通知批量写、点赞计数表、点赞先进队列、关注流推拉结合、多个 API 实例。010～013 迁移、新镜像、网关和对象存储还没用到 gostream-dev 上，执行前要用户同意。下一步是给用户详细讲解五步的实现（用户要求全部做完以后再讲） |
| 时间线 | 已完成（2026-12-16，模拟面试发现，`docs/learning/23_timeline_incremental_updates.md`）：发布、删除时 Lua 脚本增量更新，重建竞态用 recent/removed 名单在写回时合并；三遍按多数算，首页满足 p99 ≤ 100 毫秒的读，每秒发布 50、200 个时旧做法 12000/s、新做法 16000/s 以上，每秒发布 800 个时都是 8000/s（MySQL 写入占满连接池），发布到每秒 2000 个都撑不住。还没做：读写分开的连接池、作者名和点赞数缓存、发布削峰；提交由用户决定（`scripts/churn-benchmark.sh` 要 `--chmod=+x`） |
| 容量 | 已完成测量（2026-12-15，`docs/learning/21_capacity_benchmark.md`）：p99 ≤ 100 毫秒时首页约 14000/s、详情超过 20000/s、点赞 1500/s（上限约 2300/s）、关注流 250～500/s，混合负载（只看读）约 3000/s；关注流被 MySQL `time_zone=SYSTEM` 拖垮，换成 '+08:00' 后关注流 3000/s、混合负载（只看读）10000/s；2026-12-16 已把 Compose 里 MySQL 的时区改成 +08:00（不能用 +00:00）。通知批量写已做（M7 第一步），关注流的写法和收件箱已做（M7 第四步，用 `scripts/following-benchmark.sh` 前后对比）；这里的数字是改之前的，没有重测 |

已确定的异步方向：第一阶段保留点赞/评论的同步 MySQL 成功语义；事务中写待投递事件，再异步通知。不要为了“使用 MQ”直接把核心写入改成未知结果的异步落库。

2026-12-22 用户看过方案、实测数字和代价以后同意改掉其中关于点赞的部分（M7 第三步）：点赞存进 RabbitMQ 的仲裁队列、收到确认就算成功，由 worker 写进 MySQL；RabbitMQ 用不了时仍然直接写。结果不是“未知”的：没有确认就不回复成功，每次操作带时间，乱序和重复都不会写错。评论没有改，仍然同步写 MySQL。

## 13. 给 Claude 的开场执行清单

1. 确认工作目录是 GoStream，读本文件和 00/13 文档，查看 Git 工作区。
2. 用几句话向用户确认已完成的闭环与当前边界，不要求重新搭建已有模块。
3. 如要验证基线，先普通测试和前端构建；真实写入验收使用隔离环境。
4. 从 M2 的关系表和权限模型开始教，一次给出一个明确文件的小任务。
5. 用户完成业务后，由你补测试并实际执行，再完成对应页面接入。
6. 保持文档状态、源码和验证结论一致。失败先修本轮范围，不让主线再次陷入无限重构。

用户可以直接对你说：“请先读 HANDOFF_CLAUDE.md，再按原来的教学分工，从 M2 关注关系的表设计和权限来源开始带我做。前端和测试你负责，后端业务指导我自己写。”
