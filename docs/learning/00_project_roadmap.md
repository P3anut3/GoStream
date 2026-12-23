# GoStream：项目主线与分阶段开发计划

本文用于跟踪系统模块、阶段进度和后续学习步骤。
设计基线日期：2026-10-29；盘点更新：2026-11-02。事实依据为当前仓库源码和验收记录；待开发项不代表已经完成。最新参考源码核对和优先级见 [差距与模块盘点](11_reference_gap_review.md)。

## 1. 我们到底在做什么

目标产品：一个能够注册登录、发布短视频、浏览播放、互动和关注的视频社区。
目标岗位：Go 后端开发实习。重点是能独立解释并实现请求处理、数据建模、事务、缓存和异步任务。
目标技术栈：参考 feedsystem_video_go，逐步具备 Gin、GORM、MySQL、Redis、RabbitMQ、JWT、YAML/env、API/Worker、SSE、Vue/TypeScript、Docker Compose、CI、健康检查和 pprof 的实际使用链路。

现在已经在正式开发项目。剩余问题是功能整合和技术栈演进，不是等待另起一个正式项目。
不推倒当前代码，不因为目录没有完全统一而重新开始。

## 2. 先看完整用户流程

```mermaid
flowchart LR
    A[游客进入首页] --> B[浏览最新视频]
    B --> C[打开详情并播放]
    C --> D[注册或登录]
    D --> E[上传视频及可选封面]
    E --> F[填写标题并发布]
    F --> G[首页刷新看到作品]
    F --> H[我的视频管理作品]
    C --> I[点赞与评论]
    I --> J[作者收到通知：通知页已实现，实时提醒后续实现]
    C --> K[关注作者：已实现]
    K --> L[关注流：已实现]
```

发布者与观看者是同一种用户在不同场景下的角色，不单独建立两套账号。
“上传成功”只表示文件和上传记录保存成功；“发布成功”才创建 videos 中的作品。
当前没有管理员审核；uploads.status 是文件生命周期状态，不能当成内容审核状态。

## 3. 目前到底完成了多少

| 能力 | 源码位置 | 当前状态 | 仍需做什么 |
| --- | --- | --- | --- |
| 注册、登录、当前用户 | internal/user、internal/auth | 已实现，已分层，有测试 | 后续补完整输入约束；当前退出只是清除页面 token |
| 视频/封面上传 | internal/video/handler.go、cover.go、storage.go、media_files.go、direct_upload.go，internal/objectstore | 已实现；2026-12-23 起 Compose 里放在对象存储，页面把分片直接传过去（M7 第五步），本机直接运行时还是放在磁盘上 | 旧文件用 cmd/copy-media 抄过去 |
| 发布、归属和事务 | internal/video/handler.go 的 Publish | 已实现上传归属检查、锁和状态更新 | 部分逻辑仍在 Handler，按发布功能演进时再提取 |
| 列表、详情、我的视频、作者删除 | internal/video/handler.go | API 和页面已有 | 删除作品不等于立即回收物理文件 |
| 最新 Feed | internal/feed、cmd/server/main.go、frontend/src/stores/library.ts | 后端、Vue 页面、自动测试和浏览器验收已完成；索引迁移及 EXPLAIN 已验证 | 时间线缓存 M3 已完成，单机实测见 14_feed_cache_benchmark.md（M6 第四步，只测了游客首页）；关注流已在 M2 完成 |
| 点赞、评论 | internal/video/like*、comment* | 分层、接口、页面、Feed 批量信息和双账号验收已完成；点赞数从 2026-12-22 起由 worker 重新数、写进 video_stats，页面读这张表（M7 第二步），点赞先存进 RabbitMQ、由 worker 批量写库（M7 第三步）；新增的点赞、评论与发件箱事件同一事务提交（M4 第一步），由 worker 发到 RabbitMQ（第二步）并写成作者的通知（第三步），作者在通知页查看（第四步），有新通知时页面实时收到提示（第五步） | 已赞列表、@ 提及 |
| 过期上传清理 | cmd/cleanup-uploads、upload_cleanup*、chunk_cleanup.go | 已有手动命令和测试；M5 第四步起也删除会话已经结束的分片目录，镜像里有这个命令 | 未自动调度，不重复重写 |
| 页面 | frontend/src、frontend/tests、web/dist 构建产物 | Vue/TS/Pinia/Router/Vite 迁移完成，Chromium 夹具与真实双账号测试通过 | 未做全面浏览器兼容性验收 |
| 关注关系 | internal/follow、scripts/migrations/006_follows.sql | 关注/取消/状态 API 已完成，含单元、HTTP、真实 MySQL 集成与端到端测试；详情页关注按钮与关注流（GET /feed/following、关注标签页）已通过夹具与真实浏览器验收 | 粉丝列表/计数可后续扩展 |
| 视频详情缓存 | internal/video/video_{repository,cache,local_cache,service}.go、cmd/server/main.go | Redis Cache-Aside、删除后失效（2026-12-19 起删除时写“不存在”标记当墓碑、回写用 SET NX；原来直接删缓存）、Redis 故障降级；go-cache 5 秒本地缓存、singleflight 合并回源、30 秒“不存在”标记、发布后清标记均已完成，miniredis、MySQL 端到端与真实 Redis 验证通过 | — |
| 最新流时间线 | internal/feed/timeline.go、service.go、internal/video/handler.go、cmd/server/main.go | Redis 时间线缓存最新 500 条（ZSET 存补零 ID 与毫秒发布时间、HASH 存公开字段、底部哨兵 end/more），发布/删除时用 Lua 脚本增量更新（2026-12-16 起；原来整条失效），1 分钟过期后读时 singleflight 重建，重建期间的发布和删除写回时合并，超出窗口或故障回源 MySQL；miniredis、与无缓存路径逐页对比的 MySQL 端到端、真实 Redis 与隔离 Compose 浏览器验收通过 | — |
| 关注流收件箱 | internal/feed 的 inbox.go、inboxes.go、fanout.go、inbox_repository.go，cmd/worker/feed_inbox.go，迁移 012、013 | 每个关注的作者只取最新几个的查询；关注超过 100 人的读者在 Redis 里有收件箱，worker 推送；粉丝超过 1 万的作者读的时候取；心跳判断推送有没有落后（M7 第四步） | — |
| 限流 | internal/ratelimit/limiter.go、middleware.go、cmd/server/main.go | 固定窗口计数（MULTI 里 INCR + EXPIRE NX + PTTL）；登录、注册按 IP，写操作按用户共用额度；超限 429 + Retry-After；Redis 故障降级为单机计数；miniredis、单机并发计数、路由限额与 Redis 停机测试、真实 Redis 与隔离 Compose 浏览器验收通过 | 滑动窗口或令牌桶、按账号限流、熔断 |
| 事件发件箱与投递员 | internal/outbox、internal/mq、cmd/worker、scripts/migrations/007_outbox_events.sql | 点赞、评论事件与业务数据同一事务写入 outbox_events，只存 ID；独立 worker 用 FOR UPDATE SKIP LOCKED 领取，RabbitMQ 确认后才标记，失败退避重试，已发送 7 天后分批删除；真实 MySQL、RabbitMQ 集成与隔离 Compose 验收通过 | — |
| 通知消费者 | internal/notification、internal/mq/consumer.go、cmd/worker、scripts/migrations/008_notifications.sql | worker 的第二个任务把通知队列里的事件写成 notifications，2026-12-22 起攒批写（一批最多 200 条，一次提交、一次确认；失败时退回一条一条）（唯一键按接收者和事件 ID 去重，视频删除时级联删除），数据库提交后 ACK；无效事件拒绝进死信，数据库错误原地退避重试、不退回队列；单元、真实 MySQL 与 RabbitMQ 集成、端到端和变异测试通过 | — |
| 通知列表与已读 | internal/notification/handler.go 等、scripts/migrations/009_notifications_unread_index.sql、frontend/src/views/NotificationsView.vue、stores/notifications.ts | GET /notifications（id 倒序游标、JOIN 带出展示字段）、未读数（(recipient_id, read_at) 覆盖索引，EXPLAIN 已验证）、单条已读（幂等，别人的和不存在的都 404）、全部已读（只到 up_to）；侧栏未读数与通知页（第五步起由推送提示刷新）；单元、真实 MySQL、HTTP 端到端、前端单元与夹具、真实浏览器和变异测试通过 | 删除通知、免打扰 |
| RabbitMQ、SSE | internal/mq、internal/notification 的 hub.go/stream.go/signal.go、compose.yaml 的 rabbitmq 与 worker 服务、frontend/src/api/stream.ts | amqp091-go 发布端与消费端已接入（发布确认、mandatory、仲裁队列、手动确认、死信队列）；SSE 已实现（M4 第五步）：worker 经 Redis 发布订阅提示 API，进程内 Hub 推给 GET /notifications/stream，前端用 fetch 读流，断开时退回轮询 | 跨标签页共用连接、HTTP/2、连接规模压测 |
| 配置/部署/观测 | internal/config、internal/health、Dockerfile、compose.yaml、.github/workflows/ci.yml | 配置、健康检查、镜像、SIGTERM、Compose 持久化及 Vue 部署完成；基础 CI 已在 GitHub Actions 运行通过 | pprof 待完成 |

“有源码/有测试”不等于当前浏览器进程正在运行最新版本。实际验收方式及覆盖边界见 [M0 验收记录](07_m0_acceptance.md)；没有进行压测。

## 4. 技术架构的方向

先保持一个模块化 Go 应用；API 和 Worker 是两个可独立运行的进程，不因此拆成多个业务微服务。

```mermaid
flowchart TD
    UI[Vue 页面：已实现] --> API[Gin API]
    API --> S[用户、视频、Feed、互动、关注 Service]
    S --> DB[(MySQL：业务事实)]
    S --> CACHE[(Redis：缓存、限流、短期状态)]
    API --> MEDIA[本地视频文件与 Range 访问]
    DB --> OUT[Outbox 投递员 cmd/worker：已实现]
    OUT --> MQ[RabbitMQ：已接入发布与消费]
    MQ --> W[Worker 消费者：写通知，已实现]
    W --> DB
    W --> CACHE
    W --> N[通知事件]
    N --> API
    API --> SSE[SSE 连接]
    SSE --> UI
```

推荐算法暂不实现。最新流是一种明确的排序策略，未来推荐流有自己的候选来源和游标；复用详情组装，不共用时间查询条件。

## 5. 模块边界

| 模块 | 用户看见的功能 | 后端主要职责 | 当前/计划 |
| --- | --- | --- | --- |
| 用户与认证 | 注册、登录、我的账号 | 密码哈希、身份验证、token | 已有，逐步补边界 |
| 上传与媒体 | 选择文件、上传、播放 | 类型/大小校验、文件保存、归属、上传生命周期 | 已有；分片上传与续传已加入（M5 第一至三步），遗留分片由清理命令删除（第四步） |
| 视频作品 | 发布、详情、我的作品、删除 | 作品记录、发布事务、写权限 | 已有 |
| Feed | 首页加载更多、刷新 | 内容顺序、分页、批量组装、以后缓存/降级 | 后端及页面已有并验收 |
| 互动 | 点赞、评论、删除本人评论 | 唯一约束、幂等、内容校验、计数 | 已有 |
| 关注 | 关注/取消、关注流 | 有向关系、自关注检查、按关系筛选 | 已实现：关系 API、关注按钮、关注流 |
| 通知 | 收到点赞/评论/关注提醒 | 事件处理、持久化、未读、SSE | 已实现：点赞、评论事件写成通知，通知列表、未读数、已读和 SSE 实时提示；关注提醒未做 |
| 行为与推荐扩展 | 曝光、播放等 | 事件定义、去重、推荐组件边界 | 延后，不训练模型 |
| 工程基础 | 环境启动、错误排查、部署 | 配置、依赖连接、观测、迁移、CI | 部分已有 |

每个模块的接口、表、依赖和失败行为见 [模块设计](04_module_design.md)。

## 6. 固定里程碑：一次只做一个

### M0：把当前产品接成完整流程（完成）

目标：从页面完成“登录 → 发布 → 首页看到 → 播放 → 互动 → 我的作品管理”。

| 任务 | 操作 | 完成证据 |
| --- | --- | --- |
| M0-1（完成） | 将公共视频列表接到 /feed；使用加载更多、刷新；我的视频保留原页码分页 | 自动回归通过；真实浏览器 6+1 条追加、末尾停止、刷新和个人分页切换通过 |
| M0-2（完成） | 增加 (created_at,id) 索引迁移、同步新库 schema | 隔离迁移/EXPLAIN 通过；用户已提供业务库执行成功及小表计划输出；无性能提升数值结论 |
| M0-3（代码和测试完成） | Feed 批量补充作者信息、点赞数和当前用户状态 | 普通测试、MySQL/HTTP 验证非空 3 次读取，游客/A/B 个人状态正确；真实浏览器验收并入 M0-4 |
| M0-4（核心流程完成） | 用账号 A/B 验收完整场景，保存操作步骤 | 真实 HTTP/MySQL、双账号页面发布/互动/个人状态及多批加载通过；删除确认由 HTTP 测试覆盖，见 07_m0_acceptance.md |
| M0-5（完成） | 整理本阶段改动、文档与提交 | 验收记录和复现方法已保存；2026-11-02 随阶段提交 cdf4a69 入库，不含密钥和上传文件 |

M0 不迁移 Vue，不接 MQ，不继续扩展游标加密形式，不改写全部旧 Handler。
优先 M0-1 是为了先让学习者能看见整个流程；索引仍在本里程碑内完成，不是永远推迟。

### M1：开发与展示环境统一（完成）

目标：参考技术栈开始真正进入项目，而不是只有依赖名称。

- 配置统一入口：YAML 保存非敏感默认项，env 覆盖；密码和签名密钥只来自环境或本地忽略文件。
- Compose 编排 API、MySQL、Redis、RabbitMQ，使用可配置端口避免与现有 MySQL 冲突；不自动迁移/覆盖现有本地业务库。
- 先增加存活检查和就绪检查、配置缺失时明确报错、优雅退出；先小范围，再接完整部署。
- 将现有界面迁到 Vue 3 + TypeScript + Pinia + Vue Router + Vite，页面功能不丢失；由导师承担前端实现。
- 整理可复现的阶段提交和远端，建立基础 CI（Go 检查、前端类型检查/构建）；M6 再扩展性能与故障验证。
- 验收：在新的隔离环境按 README 启动，完成 M0 场景；前端构建与类型检查通过。

Redis/MQ 在 Compose 中能启动，只算环境就绪，不算业务接入完成。

### M2：关注关系与关注流（完成）

目标：用户能关注作者，并只在关注流看到关注作者的作品。

- 设计 follows 表和唯一键；完成关注/取消/状态查询；增加关注流。
- 页面添加作者入口和关注流入口，不做复杂个人主页。
- 验收：A 关注 B 后可见 B 的视频；取消后新查询不可见；重复操作幂等；不能关注自己。
- 学习重点：关系表、联合唯一键、接口幂等、EXISTS/JOIN、鉴权与目标 ID 的不同来源。
- 进度（2026-11-03）：M2 完成。follows 表（006 迁移）、关注/取消/状态 API、详情页关注按钮、关注流 GET /feed/following 与视频库关注标签页均已实现；单元、HTTP、真实 MySQL 集成、端到端、Chromium 夹具与隔离 Compose 真实浏览器验收通过。

### M3：Redis 在真实读链路中发挥作用（完成）

目标：Feed 读性能与重复请求治理具有可验证的缓存方案。

- 先实现公开视频实体的 Cache-Aside：批量读取、未命中回源、写入缓存、发布/删除后的失效策略。
- 再实现最近时间线缓存，保持最新流的组合排序语义；更旧数据明确回源 MySQL。
- 加短时本地缓存和 singleflight；分别测命中、未命中、并发回源与失效后的行为，不宣称分布式 singleflight。
- 登录/写接口限流，明确 Redis 故障时的策略；个性化状态不能污染公共缓存。
- 明确 access/refresh 凭证、服务端撤销及过期规则，按需扩展认证状态。
- 验收：命中减少数据库访问；Redis 不可用时降级符合约定；删除作品不因旧缓存继续泄漏展示。
- 缓存一致性说明必须包含 TTL 与失效窗口，而不是“设置 Redis 后就强一致”。
- 进度（2026-11-04）：第一步完成。GET /videos/:id 使用 Redis Cache-Aside（key gostream:video:v1:{id}，TTL 10 分钟加 0～60 秒抖动），删除先删库再删缓存，Redis 故障降级到 MySQL；单元、miniredis、MySQL 端到端、gostream-dev 真实 Redis 与隔离 Compose 浏览器验收通过。下一步：本地缓存与 singleflight、空值缓存。
- 进度（2026-11-05）：第二步完成。Redis 前加 go-cache 5 秒本地缓存（多实例最多陈旧 5 秒）；singleflight 合并单进程内同一 ID 的并发回源，共享查询不随第一个调用方取消，并有 3 秒超时；MySQL 确认不存在时写 30 秒标记防穿透，发布事务提交后清除；Redis 客户端建连也不重试。单元、synctest 并发、MySQL 端到端（两个实例共享 Redis）、gostream-dev 真实 Redis 与隔离 Compose 浏览器验收通过。下一步：时间线缓存。
- 进度（2026-11-06）：第三步完成。最新流先读 Redis 时间线：有序集合按毫秒发布时间存补零到 20 位的视频 ID（同一毫秒按 ID 倒序，与 MySQL 组合排序一致），哈希存公开字段，只保存最新 500 条，底部哨兵区分“到底了”和“更早的回 MySQL”；续读取“同一毫秒且 ID 更小”加“更早”的两段，不用时间减 1；作者名与点赞信息仍每次查 MySQL。发布、删除后整条失效，读时 singleflight 重建（读 501 行），1 分钟过期兜底并发重建写回旧列表的窗口。单元、synctest 并发、与无缓存路径逐页对比的 MySQL 端到端、gostream-dev 真实 Redis（换镜像前后首页逐字节一致）与隔离 Compose 浏览器验收通过。下一步：限流。
- 进度（2026-11-10）：第四步完成。新增 internal/ratelimit：固定窗口计数在同一个 MULTI 里执行 INCR、EXPIRE … NX、PTTL，窗口从第一次请求开始，被拒绝的请求不延长窗口，也不会留下没有过期时间的计数器；登录每个 IP 每分钟 10 次、注册每个 IP 每小时 10 个、写操作每个用户每分钟共 60 次，超限返回 429 + Retry-After（向上取整）；Redis 故障时 FailoverLimiter 降级为 go-cache 单机计数，未配置 Redis 时只用单机计数；规则无效启动即 panic，写操作缺少用户 ID 返回 500。单元、单机并发计数、两种装配下的路由限额与 Redis 停机测试、gostream-dev 真实 Redis（第 11 次登录返回 429，计数器 TTL 59 秒，验证后已删除）与隔离 Compose 浏览器验收通过。下一步：认证刷新与撤销。
- 进度（2026-11-11）：第五步完成，M3 完成。access token 改为 15 分钟并带会话 ID（sid）；refresh token（会话ID.密钥）放在 HttpOnly、SameSite=Strict、Path=/auth 的 Cookie 里，Redis 哈希只存密钥的 SHA-256，7 天滑动过期；每次刷新用 Lua 脚本原子轮换，已换掉的旧 token 再出现就删除整个会话；鉴权中间件每个请求用 EXISTS 确认会话还在，退出后已签发的 access token 立刻失效；Redis 故障时中间件按签名放行（最多 15 分钟），登录和刷新返回 503；未配置 Redis 时会话存在本进程内存；刷新接口每个 IP 每分钟 30 次。前端刷新页面时用 Cookie 恢复登录，过期前 1 分钟自动刷新，401 时刷新并重发一次，同一时刻只发一个刷新请求，退出调用服务端接口。两种会话存储共用的单元测试（20 个并发刷新只成功 1 个）、中间件与 Handler 测试、两种装配下的 MySQL 端到端、前端单元与 UI 测试、gostream-dev 真实 Redis（只发不带账号和密码的请求，验证后删除刷新计数器）与隔离 Compose 浏览器验收（刷新页面保持登录、退出后旧 access token 立刻 401）通过。下一步：M4 异步事件、Worker 与通知。

### M4：异步事件、Worker 与通知

目标：用户互动成功后，作者可以收到通知，失败和重试有明确规则。

- 保留点赞/评论的同步 MySQL 业务结果；不为使用 MQ 立即改成异步业务落库。（2026-12-22，M7 第三步：压测说明点赞直接写库是瓶颈，经用户同意，点赞改成先存进 RabbitMQ；评论没有改。）
- 业务变更与 outbox 事件在同一事务提交；Worker 发布 RabbitMQ 消息。
- 消费者按事件 ID 幂等地写通知；提交成功再 ACK，失败重试，毒消息隔离。
- 通知落库后通过受鉴权的 SSE 推送提示；断线后以通知列表补读，SSE 不承担唯一存储职责。
- 验收：MQ 停机不丢已提交事件，恢复后补发；重复投递不重复通知；非本人不能订阅别人的提醒。
- 计划（2026-11-12）：拆成五步——发件箱；投递员（cmd/worker，发件箱 → RabbitMQ）；消费者（幂等写通知、ACK、重试、死信）；通知列表接口与页面；SSE 提醒。只通知点赞和评论，自己的视频不通知。
- 进度（2026-11-12）：第一步完成。新表 outbox_events（007 迁移），id 即事件 ID，published_at 为 NULL 表示待发送；点赞、评论在 GORM 事务里先 INSERT … SELECT、再查作者、最后写 like.created / comment.created 事件（只存 ID），任何一步失败整体回滚；重复点赞、自己的视频、不存在的视频不产生事件。事务假驱动单元测试、真实 MySQL 集成（schema 与迁移一致、并发重复点赞只留一个事件、发件箱不可用时整体回滚）、gostream-dev 执行 007 并换新镜像、隔离 Compose 浏览器验收通过。下一步：投递员。
- 进度（2026-11-13）：第二步完成。新增独立进程 cmd/worker（Compose 的 worker 服务，复用 API 镜像，只需要 DSN 和 AMQP 地址）：投递员在读已提交事务里用 SELECT … FOR UPDATE SKIP LOCKED 按 id 领取最多 100 条待发事件，经 internal/mq 发到 topic 交换机 gostream.events（持久消息，message_id 为事件 ID，routing key 为事件类型），RabbitMQ 确认收到、且没有因无队列接收被退回时才写 published_at；失败等待 1、2、4… 秒（最多 30 秒），成功后恢复每秒一次，满批立即再领；每小时分批删除发出满 7 天的事件。仲裁队列 gostream.notifications 绑定 like.created、comment.created，最多投递 5 次，超过或被拒绝的进死信队列。投递是至少一次：确认后、标记前出错会重发，由消费者按事件 ID 去重。单元（synctest 虚拟时钟检查退避与清理）、真实 MySQL（SKIP LOCKED、只标记确认的事件、可重复读下新事件写入会被挡住而读已提交不会）与 RabbitMQ 集成、连不上 RabbitMQ 时事件留在发件箱且换回正确地址后全部送达的端到端、变异测试、gostream-dev 换新镜像并启动 worker（已有的 4 条事件已发出）、隔离 Compose 浏览器验收（第二个账号点赞后消息进入通知队列，重建后仍在）通过。下一步：消费者。
- 进度（2026-11-14）：第三步完成。新表 notifications（008 迁移）：唯一键 (recipient_id, event_id) 去重，视频删除时级联删除，删评论不撤回通知，created_at 存事件发生的时间，read_at 留给第四步。worker 的第二个任务从通知队列取消息：internal/notification 把事件转换成通知，用 INSERT … SELECT … FROM videos 写入（视频已删不写、1062 算重复投递、1452 算无效事件）；internal/mq 的消费者 prefetch 10、处理完再 ACK，无效事件拒绝进死信，数据库错误原地退避重试、不退回队列（退回一次就计一次投递）。实测 RabbitMQ 4.2：没确认就断开连接、带重新入队的拒绝都计一次投递，最多投递 6 次后进死信。单元（假驱动、假应答、synctest）、真实 MySQL、真实 RabbitMQ、worker 端到端、60 处变异、gostream-dev 执行 008 并换新镜像（排队一天半的 4 条消息变成作者 1 的 4 条通知，时间仍是当初点赞、评论的时间）、隔离 Compose 浏览器验收（worker 停止期间的评论在重启后变成通知）通过。下一步：通知列表接口与页面。
- 进度（2026-11-14）：第四步完成。接口 GET /notifications（id 倒序、普通 id 游标、多查一条判断下一页、一条 SQL 用 JOIN 带出用户名和标题、LEFT JOIN 带出评论内容）、GET /notifications/unread-count、PUT /notifications/:id/read（幂等，别人的和不存在的都 404）、PUT /notifications/read?up_to=（全部已读只到页面上最新那条）；接收者只取自 JWT，每条 SQL 都带 recipient_id。009 迁移给未读数加 (recipient_id, read_at) 覆盖索引，EXPLAIN 确认只读索引。前端侧栏“通知”带未读数（60 秒轮询），通知页可翻页、点开标记已读、全部已读；手机导航改成两行。四个业务文件由用户编写，测试抓到 5 处问题（参数多逗号、ParseInt、少 .Error、SQL 少空格、多包一层 data）后改正。单元、真实 MySQL 与 EXPLAIN、HTTP 端到端、前端单元与夹具、45 处变异、gostream-dev 执行 009 并换新镜像、隔离 Compose 真实浏览器验收（第二个账号点赞、评论后作者在通知页收到并标记已读）通过。下一步：SSE 实时提醒。
- 进度（2026-11-14）：第五步完成，M4 完成。GET /notifications/stream 要登录，返回 SSE（连上先写注释、有新通知写 event: notification、每 25 秒一行心跳）；浏览器用带 Authorization 的 fetch 读流，不用 EventSource，也不把 JWT 放进 URL。worker 写好通知后往 Redis 频道 gostream:notifications:v1 发布 {"recipient_id":N}（失败只记日志，照常 ACK）；每个 API 进程订阅后交给内存里的 Hub，Hub 往每条连接容量为 1 的 channel 里不等待地放提示（满了就合并），每人最多 5 条连接；重新订阅成功时给所有连接补发一个提示。连接最多活到 access token 过期，心跳时复查会话，每次写设 10 秒写超时，服务关闭时 RegisterOnShutdown 先关 Hub；没有 Redis 时不注册路由，前端只轮询。前端推送连着时不轮询，断开、页面在后台或 404 时每 60 秒查一次，退避重连（1→30 秒，乘 0.5～1 的随机数），401 只换一次 token，60 秒静默就重连；通知页已经加载过列表时提示“有新通知，点击刷新”。中间件多把会话 ID 和 token 过期时间放进上下文。hub.go、stream.go 由用户编写，与参考实现一致，测试一次通过。单元（synctest 虚拟时间、miniredis）、真实 HTTP 服务器（有推送连接时 Shutdown 立即完成）、worker 端到端（MySQL + RabbitMQ + miniredis）、前端单元与夹具、Go 57 处变异（56 处被单元测试抓住，“不传会话存储”由 Compose 测试的删会话检查覆盖）、前端 32 处变异、gostream-dev 只重建 api 和 worker（无迁移，Redis 频道有 1 个订阅者）、隔离 Compose 真实浏览器验收（作者页面不刷新，第二个账号点赞、评论后未读数变成 2；删除会话后推送连接在下一次心跳结束）通过。下一阶段：M5 上传增强与恢复能力。

### M5：上传增强与恢复能力

目标：在已有普通上传之外，实现可恢复的大文件上传链路。

- 分片会话由服务端创建并绑定用户，Redis 管会话短期状态，本地目录保存分片。
- 实现初始化、上传分片、查询进度、合并；前端用 spark-md5 计算摘要时，不把摘要当作权限凭证。
- 合并成功仍进入现有 uploads pending → Publish → published 流程。
- 覆盖重复分片、越权、超限、过期和中断重试；使用已有清理机制思想处理遗留分片。
- 不在本阶段引入参考栈没有明确要求的对象存储或转码集群。（对象存储后来在 M7 第五步用上了：几个 API 实例要用同一份文件。）
- 计划（2026-11-16）：拆成四步——上传会话（POST /uploads/sessions 创建、GET /uploads/sessions/:id 查进度）；上传分片（PUT /uploads/sessions/:id/chunks/:index，每片校验 MD5、先写临时文件再改名、重复上传同一片不出错）和取消（DELETE /uploads/sessions/:id）；合并（POST /uploads/sessions/:id/complete，按序拼接，校验大小、MD5 和 MP4 文件头，写 uploads pending，同时到达的合并只做一次）和前端（spark-md5、几片同时上传、进度、刷新后续传、取消）；遗留分片清理（接进 cleanup-uploads）。不做秒传：摘要不是凭证。
- 进度（2026-11-21）：第一步完成。POST /uploads/sessions 用文件名、大小和 MD5 创建上传会话，GET /uploads/sessions/:id 查询会话和已收到的分片（第一步还收不了分片，列表总是空的）。分片 5 MiB、文件最大 1 GiB（最多 205 片）、会话从创建起 24 小时后过期（不滑动）、每人最多 3 个没传完的上传，都由服务端决定。会话存在 Redis：哈希存会话字段，位图记收到的分片（第二步开始写，每个字节高位在前），每个用户一个有序集合（分数是过期时间）数没传完的会话；Lua 脚本一次完成“清掉过期的、数一数、没满才创建”，时间由 Go 传入。会话绑定创建者，别人的、不存在的和 ID 格式不对的都是同一个 404；参数错误 400、满了 429、Redis 出错 503（不外泄内部错误）；没有 Redis 时不注册路由；创建计入写操作额度，查询不限流、不让缓存。MD5 只用于合并后校验，不做秒传。四个业务文件由用户编写，与参考实现一致（只差一处注释空格）。单元测试（miniredis：5 个用户各 20 个并发请求都只成功 3 个、到期那一刻释放名额、位图位序）、Service 与 Handler、路由（401、没有 Redis 时 404、写操作额度）、一次性 Redis 8.10.3 探针（50 个并发请求只成功 3 个）、62 处变异全部被单元测试抓住、全量 276 个顶层测试（MySQL + RabbitMQ）、Linux race、gostream-dev 只重建 api 和 worker（无迁移，两条新路由不带凭证返回 401）、隔离 Compose 浏览器验收（真实 Redis 上第 4 个会话 429、另一个账号 404、容器重建后会话还在）通过。下一步：上传分片与取消。
- 进度（2026-11-21）：第二步完成。PUT /uploads/sessions/:id/chunks/:index 上传一片（请求体是原始字节，请求头 X-Chunk-MD5 是这一片的 MD5；204，重传同一片也是 204），DELETE /uploads/sessions/:id 取消上传（204）。分片存在新配置 storage.chunk_dir（默认 uploads/chunks，GOSTREAM_CHUNK_DIR，不能为空；Compose 里在 uploads 卷的 chunks/ 下）以会话 ID 命名的目录里：先写同目录的临时文件，用 MultiWriter 边写边算 MD5、LimitReader 最多读 size+1 字节，长度正好、摘要一致才改名成 i.part（原子替换）；先写文件、再用 Lua 在会话还是 uploading 时 SETBIT，位图用 EXPIREAT 和会话同时过期。取消先用 Lua 删会话、位图和名额，再删目录，删不掉只记日志。分片单独限流（每人每分钟 300 片），取消用写操作额度；400/404/409/503 的错误不外泄。Windows 上同一个文件并发改名会失败（实测 400 次 277 次拒绝访问），所以并发传同一片的测试只在 Linux 跑。用户说“你直接改”，五个业务文件由我按参考实现放入。单元测试（临时目录与 miniredis：只读 size+1 字节、写到一半时正式分片不变、先写文件后标记、拒绝都在读请求体之前、目录删不掉时取消仍成功）、经真实路由传完一个 3 片的文件、56 处变异全部被单元测试抓住、全量 295 个顶层测试（MySQL + RabbitMQ）、Linux race（含两个只在 Linux 跑的测试）、gostream-dev 只重建 api 和 worker（无迁移，四条分片路由不带凭证返回 401，卷的属主是 API 用户）、隔离 Compose 浏览器验收（真实的卷里传一片、摘要和片长不对时 400、取消后能再建会话、容器重建后分片和位图都还在、取消后目录被删）通过。下一步：合并与前端续传。
- 进度（2026-12-01）：第三步完成。POST /uploads/sessions/:id/complete 把分片按序合并成视频（200 的返回和普通上传一样；409 还缺分片或别人正在合并；400 大小或 MD5 不对、415 不是 MP4，两者删掉会话；404；503 放回 uploading；用写操作额度）。会话状态 uploading → merging → completed：Lua 抢锁（令牌 + 2 分钟过期，锁过期后下一次请求接手），完成和放开都要令牌对得上（fencing token）；合并最多 1 分钟、不随请求取消，收尾用不会结束的上下文。文件名由会话 ID 决定（{会话ID}.mp4），合并做两遍结果一样（uploads 唯一键 1062 算已经写过）；顺序是在会话目录里拼临时文件并校验文件头、片长和整个文件的 MD5 → 写 uploads pending → 改名进视频目录 → 标 completed 并空出名额 → 删分片目录。“都收到了”在 Go 里检查（位图只增不减）。前端：spark-md5 3.0.2 算摘要，3 片并发，重试和退避（429 按 Retry-After），localStorage 记会话 ID 以便刷新后续传，可以取消，服务端没有分片上传时 100 MiB 以内退回普通上传，上限改为 1 GiB。没有数据库迁移。六个业务文件由用户编写，审查发现 4 处编译错误（类型名、变量名拼写、:= 重复声明、多余的逗号）和 5 处行为问题（标记完成时传错了用户集合的键、409 分支写成 NotFound、合并后的 MD5 用错了错误、删会话没用收尾的上下文、建目录失败时包错了变量），用户说“你直接改”，按清单修正并保留用户的写法。参考实现：全量 322 个顶层测试（MySQL + RabbitMQ）、Linux gofmt/vet/race、变异 63/63、前端变异 42/42；合并后：全量 322 个顶层测试、Linux race、对用户代码的变异 64/64、前端 79 个单元测试和 14 个夹具浏览器测试、镜像 54a65f79aa68 → 6ff624a5c9f5、隔离 Compose 浏览器验收（87.4 秒：真实卷里合并两片、播放内容一致、发布成功、MD5 不对时 400；浏览器里发布页依次发出建会话、传分片、合并三个请求，合并出的视频能播放）、gostream-dev 只重建 api 和 worker（五条分片路由不带凭证 401，页面已是新版本，Redis 里没有上传键）。合并 1 GiB 本机约 1.3～1.8 秒（一次测量，不是性能结论）。下一步：遗留分片清理。
- 进度（2026-12-05）：第四步完成，M5 完成。清理命令 cmd/cleanup-uploads 也删除分片上传留下的目录（取消、过期或合并后没删掉的）：分片目录下只看名字是会话 ID 的目录（Lstat，不跟着符号链接走），10 分钟内有改动的不动，再用 RedisChunkStore.Get 查会话，不存在或 completed 才删，uploading、merging 和不认识的状态都不动；查会话出错就停下（已经确认的照删，命令以失败退出），没配 Redis 时跳过。会话结束后不会复活，所以不加锁。预览多列一类“残留分片目录”，--execute 在上传记录之后删分片目录，--limit 也限制这一类。internal/video/chunk_cleanup.go 由用户编写，审查后修正 2 处编译错误、把 path.Join 换成 filepath.Join，以及格式和错别字。镜像里多了 /app/gostream-cleanup-uploads，Compose 里 exec 进 api 容器运行。清理命令的端到端测试改为有一次性 MySQL 就运行，并加了带密码的 miniredis 和分片目录。没有数据库迁移。下一步：M6 工程交付与面试证据。

### M6：工程交付与面试证据

- 扩展 M1 的基础 CI：Go 测试/vet、前端类型检查/构建、隔离环境集成测试；明确哪些测试依赖外部服务。
- 请求 ID 与结构化日志、关键耗时/失败率指标；pprof 只在受控调试入口开放。
- 选 Feed 命中/未命中场景测延迟、错误率、数据库查询次数；报告环境、数据量、并发和测量方法。
- 故障演练：Redis/MQ 中断、Worker 重启、请求取消、SSE 断开；留下真实结果和限制。
- 整理启动说明、架构图、演示流程和 Git 提交；只用已实现、已验证的事实写项目经历。
- 计划（2026-12-05）：拆成六步——测试分层与 CI；请求 ID 与结构化日志；指标与 pprof；Feed 缓存命中/未命中的性能测量；故障演练；交付材料。
- 进度（2026-12-05）：第一步完成。测试分四层（单元、一次性服务的集成测试、容器级验收、前端），README 的“测试与验证范围”写清每层依赖什么、靠哪个变量打开、本机和 CI 在哪里跑。10 个读 .env（指向已停用的 Windows MySQL）、一直被跳过的测试：8 个改用一次性 MySQL 上的临时库（新的 internal/testutil/mysqltest：随机库名、导入 schema.sql 的全部表、测完删除），迁移后全部通过，其中 TestFeedHTTPMySQLIntegration 改为经 API 注册登录拿到带会话的 token；2 个要人工配合的工具（要先手动起服务的点赞 HTTP 测试、手动浏览器环境）删除，删之前逐条核对了覆盖，并给 TestDeleteIntegration 补了“两人都点赞时总数为 2”。新增 scripts/integration-test.sh（本机起一次性 MySQL 和 RabbitMQ 跑测试、跑完删除）。CI 新增 integration 任务（MySQL、RabbitMQ 服务容器，全部 Go 测试 -race -p 1）和 compose 任务（只在 main 和手动触发：构建镜像，跑容器测试和整套 Compose 加真实浏览器）。没有业务代码改动。下一步：请求 ID 与结构化日志。
- 进度（2026-12-05）：第二步完成。新包 internal/observe：RequestID 中间件（沿用 1～64 个字母、数字、-_. 的 X-Request-ID，否则用 16 字节随机数生成 32 位十六进制；写回响应头，放进 context，key 是不导出的类型）、ContextHandler（slog Handler 装饰器，从 ctx 取出 ID 加 request_id 字段，WithAttrs/WithGroup 也包回去）、AccessLog（每个请求一行 msg=request：method、route、path、status、bytes、duration_ms、client_ip、user_id；5xx 为 ERROR，其余为 INFO；成功的 /healthz、/readyz 不记；不记请求头、查询串和请求体）、Recovery（panic 记 ERROR 带调用栈，返回 500；http.ErrAbortHandler 原样抛出）。这四个文件由用户编写，逻辑与参考实现一致，审查后把类型名改成 requestIDKey，修正了注释和标点。我写的部分：NewJSONLogger（GOSTREAM_LOG_LEVEL）；路由改用 gin.New()，中间件顺序 RequestID → AccessLog → Recovery → BodyLimit；API 和 worker 启动时 slog.SetDefault，剩下 19 处后台 log.Printf 也输出 JSON（INFO、没有请求 ID）；请求路径上 65 处 log.Printf 改成 slog.ErrorContext/WarnContext/InfoContext（返回 500 的记 ERROR，降级后还能继续的记 WARN）。没有数据库迁移，compose.yaml 不变。验证：Windows 全量（一次性 MySQL 和 RabbitMQ）362 个通过、4 个跳过；Linux 模拟 CI（gofmt、vet、编译、-race）364 个通过、2 个跳过、没有数据竞争；38 处变异在参考实现、用户代码和合并后的代码上全部被抓住；镜像 98998ed15d12；隔离 Compose 真实浏览器验收通过，新加的检查是带已知 X-Request-ID 的请求在 api 日志里有一行 JSON，且没有 /readyz 的记录；gostream-dev 只重建 api 和 worker：ID 原样带回、不合法的被替换、日志全是 JSON、成功的探测不记、client_ip 是 Docker 网关 172.18.0.1。下一步：指标与 pprof。
- 进度（2026-12-06）：第三步完成。用 Prometheus 官方 Go 客户端（client_golang v1.25.0）记录 HTTP 的 RED 指标：gostream_http_requests_total{method,route,status}、gostream_http_request_duration_seconds{method,route}（0.5 毫秒到 10 秒 14 个桶，低端分得细，第四步要分出缓存命中和未命中）、gostream_http_requests_in_flight，加上 Go 运行时和进程指标。标签值有限：route 用路由模板，没匹配到的记 unmatched；客户端能随便填的 method，非标准的记 OTHER；用户 ID、请求 ID 不进标签。中间件顺序 RequestID → AccessLog → Metrics → Recovery。新的调试端口（GOSTREAM_DEBUG_ADDR，YAML debug.addr 默认空=关闭）用自己的 ServeMux 提供 GET /metrics 和 /debug/pprof，不碰全局 DefaultServeMux（import net/http/pprof 会注册到它上面），公开端口上这两类路径是 404；先 Listen，端口被占用就启动失败；退出时最后关。metrics.go、debug.go 由用户编写，与参考实现逐字节一致；registry.go（自建仓库，不用全局默认仓库）、配置校验、main.go 装配、Compose（容器里 0.0.0.0:6060，只映射到 127.0.0.1:16060）、18 个新测试由我完成。设计更正：原以为 pprof 遇到超过写超时的 seconds 会返回 400，测试发现 Go 1.27 的 pprof 会自己延长这次响应的写截止时间，调试端口的写超时因此改成 30 秒，只限慢客户端。验证：Windows 全量（一次性 MySQL 和 RabbitMQ）380 个通过、4 个跳过；Linux 模拟 CI（gofmt、vet、编译、-race）382 个通过、2 个跳过、没有数据竞争；36 处变异在参考实现、用户代码和合并后的代码上全部被抓住；镜像 be970bf56a53；隔离 Compose 真实浏览器验收通过，新加的检查是调试端口只在 127.0.0.1 上、/metrics 里有请求计数和运行时指标、能取到 heap profile、公开端口上没有这两类路径；gostream-dev 只重建 api 和 worker：16060 上能读到指标，go tool pprof -top 能读 heap，19080 上 /metrics 和 /debug/pprof/ 是 404。还没有 Prometheus 服务器，worker 没有指标。下一步：Feed 缓存命中/未命中的性能测量。
- 进度（2026-12-06）：第四步完成。API 多了两个时间线计数器：gostream_feed_timeline_reads_total{result}（hit、rebuilt、fallback、error，每个请求记一次）和 gostream_feed_timeline_rebuilds_total{result}（ok、error，在 singleflight 的共享函数里记，每次真正重建只记一次）；接口 TimelineMetrics 定义在 feed 包，observe 包用 Prometheus 实现，传 nil 不记。service.go 的这部分用户写了接口、四种读取结果和每个请求的记录后，让我直接补完（重建计数、注释错别字），timeline_metrics.go 也由我写。新的压测程序 cmd/feedbench（seed 造固定数据，run 跑场景出 Markdown 报告）和脚本 scripts/feed-benchmark.sh（一次性 Compose 项目，多一个不配 Redis 的 api-nocache，feedbench 在同一网络的容器里运行，跑完全部删除）。方法：固定速率开环（延迟从计划时刻算起，避免协同遗漏）、未命中前删时间线、50 个同时未命中、32 并发闭环吞吐，每类 3 轮轮流执行取中位数；客户端精确分位数，服务端直方图前后相减估算；performance_schema 按账号和语句类型数语句、TOTAL_CONNECTIONS 数新建连接；失败按错误内容归类，吞吐只算成功的请求；每秒采样容器里的 TIME_WAIT，测完归类 API 日志里的错误。结果（单机 Docker Desktop，16 个 CPU；10000 个视频、30000 个点赞）：每秒 200 个请求时 p50 不开缓存 2.55 毫秒、命中 2.42 毫秒（MySQL 查询 3 条变 2 条），未命中 5.98 毫秒；50 个同时未命中只重建 1 次，p50 12.8 毫秒；32 并发每秒成功不开缓存 2970 个、命中 3676 个。发现：连接池用 database/sql 默认值（2 个空闲连接），高并发下每请求新建 0.56～0.67 个连接，TIME_WAIT 每轮 17～20 秒后占满 28232 个本地端口，2.3%～2.6% 的请求 500（cannot assign requested address），健康检查也失败过一次，MySQL 本身最多 53 个连接；每条参数化查询是 Prepare、Execute、Close 三个命令（当时写成“三次往返”，其实 Close 不等回复，是等两次回复）；耗时直方图 1～10 毫秒的桶太粗，命中和不开缓存的服务端 p50 都估成 1.75 毫秒。这些只记录、还没修。没有加 Prometheus 服务器，feedbench 直接抓 /metrics 相减。验证：Windows 全量 408 个通过、4 个跳过；Linux 模拟 CI（-race）410 个通过、2 个跳过、没有数据竞争；56 处变异全部抓住；镜像 2c4d3fc29372；隔离 Compose 真实浏览器验收通过；gostream-dev 只重建 api 和 worker。详见 14_feed_cache_benchmark.md。下一步：故障演练。测量发现的问题（连接池参数、interpolateParams、直方图的桶）修好后用同一个脚本重测，什么时候修由用户决定。
- 进度（2026-12-07）：第四步的后续完成，用户选了先修连接池。internal/database 的 Pool（MaxOpen、MaxIdle、MaxLifetime、MaxIdleTime）由用户编写，和参考实现逐字节一致：OpenDB(dsn, pool) 在第一次 Ping 前设好参数，零值沿用 database/sql 的默认值（所以 Pool{} 和原来一样，也不会误设 SetMaxIdleConns(0) 变成一个都不留），OpenGORM(dsn, pool) 传下去。我写的部分：config.yaml 的 database 一节（50、50、3m、1m，没写的项用代码里相同的默认值，四个 GOSTREAM_DB_* 覆盖，写错启动失败），API 和清理命令按配置、worker 固定 10、10、3m、1m，API 调试端口用 collectors.NewDBStatsCollector 导出 go_sql_*，feedbench 报告加“API 的连接池”表，compose.bench.yaml 透传四个变量，29 处测试调用传 Pool{}。依据：go-sql-driver/mysql 的 README 建议空闲数等于上限、最长使用时间小于 5 分钟。同一镜像 74fd5103054e 前后各测一次：32 并发吞吐（成功的请求/秒）不开缓存 2983 → 7290、缓存命中 3748 → 8521，失败 6.89%/5.55% → 0，p99 27.2/21.6 → 11.1/9.50 毫秒，每轮因空闲已满关掉的连接约 4.1 万/4.2 万 → 0，TIME_WAIT 最多 28242 → 56，MySQL 新连接 252617 → 322，50 个同时未命中的 p50 12.7 → 9.66 毫秒；每秒 200 个基本不变；代价是 MySQL 同时连着的最多 53 → 84。修好以后缓存命中比不开缓存每秒多成功 17%。测试流程上的发现：清理命令的端到端测试自己 go build，命令行上的 -overlay 传不到它，要用 GOFLAGS 传。验证：Windows 全量 428 个通过、4 个跳过；Linux 模拟 CI（-race）430 个通过、2 个跳过、没有数据竞争；46 处变异在参考实现、用户代码和合并后的代码上全部抓住；镜像 74fd5103054e；隔离 Compose 真实浏览器验收通过（新加的检查：连接上限 50）；gostream-dev 只重建 api 和 worker。还没做：interpolateParams=true、直方图细桶。下一步：故障演练（或者先做这两项小改动）。
- 进度（2026-12-07）：第四步的第二个后续完成，用户选了先收尾这两项。DSN 加 interpolateParams=true：带参数的查询由驱动转义后拼进 SQL，一个命令、等一次回复；原来是 Prepare、Execute、Close 三个命令、等两次回复（驱动的 stmt.Close 只发不读，第四步写的“三次往返”不准确，文档已更正）。compose.yaml 的 api 和 worker DSN 用 COMPOSE_MYSQL_INTERPOLATE_PARAMS 控制（默认 true），.env.example、CI 和 integration-test.sh 的测试 DSN、容器测试的 DSN 都打开，测试和线上一致。耗时直方图的桶从 14 个改成 21 个（1～2.5 毫秒每 0.25 毫秒一格），用户的 metrics.go 那一行由用户让我直接改。feedbench 的语句测试两种发法各跑一次，报告的语句说明讲两种发法、文本语句清单截断到 100 个字符，测量脚本报告头写明是否打开。没选 GORM PrepareStmt（每个连接在 MySQL 留预处理语句，全局上限 16382）。同一镜像 1516fb309942 前后各测一次：32 并发吞吐不开缓存 7781 → 11077、缓存命中 9558 → 12446（+42%、+30%），每秒 200 个 p50 2.48/2.34 → 1.82/1.91 毫秒，每请求 MySQL 时间少 35%～39%，每请求发给 MySQL 的命令 9/6 → 3/2；细桶以后服务端估算分得出命中和不开缓存。反直觉的结果：打开以后每秒 200 个时缓存命中比不开缓存慢约 0.1 毫秒（命中路径先 ZREVRANGE 再 HMGET 两次 Redis 往返，加两条 MySQL 查询；不开缓存是三条又快又便宜的 MySQL 查询），32 并发时命中仍多 12%：这个缓存的作用是给数据库减压。验证：开着 interpolateParams 的 Windows 全量 428 个通过、4 个跳过；Linux 模拟 CI（-race）430 个通过、2 个跳过、没有数据竞争；7 处变异全部抓住；镜像 1516fb309942；隔离 Compose 真实浏览器验收通过；gostream-dev 只重建 api 和 worker，一次 GET /feed 后 API 账号的 Prepare 没有增加。详见 14_feed_cache_benchmark.md 第 11 节。下一步：故障演练。
- 进度（2026-12-07）：第五步完成。新程序 cmd/faultdrill 和脚本 scripts/fault-drill.sh：在随机名字的一次性 Compose 项目里（五个服务，密码随机，端口只在 127.0.0.1 上随机分配，跑完连卷删除）依次停掉 Redis 30 秒、卡住（暂停进程）Redis 30 秒、停掉 RabbitMQ 60 秒、SIGKILL worker 10 秒后再启动、用 root 锁住首页要读的三张表 8 秒、开 20 条推送连接再断开。faultdrill 在宿主机上运行（注入故障要调 docker compose，不把 Docker 的 socket 挂进容器），只接受 gostream-drill- 开头的项目；演练期间开环发首页、详情、/me 请求，粉丝点赞，作者开着推送连接；按故障前、故障中、恢复中、恢复后统计结果和耗时，读 /metrics、MySQL（发件箱、通知、processlist）、RabbitMQ 队列和容器日志；每个演练分“检查”（不成立就失败）和“观察”。正式一次（单机 Docker Desktop）53 项检查全部通过：Redis 停掉或卡住时读请求改查 MySQL、全部 200，登录和开始分片上传 503，点赞照常；RabbitMQ 停 60 秒积压 61 条，启动后 9.6 秒全部写成通知；worker 被杀积压 31 条，启动后 1.5 秒追上；每个点赞事件正好一条通知；推送连接断开后请求数和 goroutine 回到原来。发现的问题（只记录，没修）：Redis 停掉时 p99 到 1 秒（服务名从 Docker 的 DNS 消失，解析要等满建连超时），卡住时每个用到 Redis 的请求慢 0.3～3 秒，没有熔断，worker 每条通知多等 1 秒；Redis 卡住期间的 14 条通知页面一条提示都没收到（订阅连接没断，不会重新订阅补发）；客户端放弃的 20 个请求被记成 500 和 ERROR；查询没有超时，取消后 MySQL 里的查询还在等锁（最多 21 个），连接池上限管不住；RabbitMQ 恢复后最坏多等约 30 秒（这次只等了 3.5 秒）；/readyz 只 ping MySQL。没有业务代码改动和数据库迁移，镜像不变；go.mod 里 prometheus/common 和 client_model 变成直接依赖（版本不变）。验证：faultdrill 的单元测试不需要 Docker，43 处变异全部抓住；Windows 全量 467 个通过、4 个跳过；Linux 模拟 CI（gofmt、vet、编译、-race）469 个通过、2 个跳过、没有数据竞争。详见 15_fault_drills.md。下一步：交付材料；演练发现的问题什么时候修由用户决定（修的业务代码由用户写，修完用同一个演练验证）。
- 进度（2026-12-07）：第六步完成，M6 的六步都已完成。先评估了演练发现的问题：都不丢数据，只有“查询没有超时、取消后 MySQL 里还在等锁”在线上值得优先修，现阶段触发要靠人为长时间锁表，所以先做交付材料，加固放到之后。README 改成首页（介绍、功能、Mermaid 架构图、技术栈、快速启动、演示截图、带条件的实测数据、测试、已知问题、文档导航）加开发参考，原来逐步的各节原样搬进 16_development_log.md；HTTP 接口表补上分片上传、通知和健康检查的路由，本机运行一节改掉过时的说法。新文档：17_architecture.md（组件、四张时序图、部署、表关系、设计取舍）、18_demo.md（两个账号、约 10 分钟、每步讲哪个技术点）、19_project_experience.md（分工的说明、简历条目、口头介绍、常见追问、不要说的话）。演示的自动彩排 scripts/demo-screenshots.sh（一次性 Compose 项目，Playwright 两个账号走一遍，截图存进 docs/learning/images）：三次运行从点赞到作者页面出现未读数 0.84～1.34 秒。检查：10 张 Mermaid 图用 mermaid 11 渲染无错误，82 个相对链接都存在，缩短版 Redis 演练 13 项通过，前端 79 个单元测试和类型检查通过。没有改业务代码、没有迁移，镜像不变。下一步由用户决定：做一步加固（请求和查询的超时、客户端取消的处理、Redis 卡住后补发提示、熔断，业务代码由用户写，用同一个演练验证），或者结束 M6。
- 进度（2026-12-08）：加固第一步（超时与客户端取消）完成，修演练发现的前两条。新中间件 internal/httpx/timeout.go：给请求的 context 设截止时间，结束时（panic 也一样）把原来的请求放回去，外层的访问日志和指标才看得到客户端连接的 context；cmd/server 给普通请求 10 秒，推送连接、上传、上传分片、合并和 /media/ 跳过；顺序是请求 ID → 访问日志 → 指标 → panic 恢复 → 截止时间 → 请求体限制。observe.ClientClosed 认出被客户端取消的 context（DeadlineExceeded 不算）：访问日志和指标把这时的 5xx 记成 499，访问日志降成 WARN；给日志加 request_id 的 Handler 把这类请求的 ERROR 降成 WARN，都带 client_closed。compose.yaml 里 api 和 worker 的 DSN、.env.example 加 lock_wait_timeout=5，驱动在每个连接上设成会话变量，等表锁最多 5 秒（错误 1205）。业务代码（timeout.go 和 accesslog.go、metrics.go、handler.go 的改动）由用户编写；装配、测试、配置、演练工具和文档由我完成。演练 5 改成锁 15 秒、32 个放弃得快的请求，检查从 4 项变成 7 项。前后对比：放弃的 32 个请求 500 → 499、ERROR → WARN；愿意等的请求 15 秒后 200 → 5 秒后 500；MySQL 里等锁的连接最多 33 个、解锁才清零 → 最多 21 个、解锁前 2.2 秒清零（MySQL 仍察觉不到客户端断开，只是每个等待最多 5 秒）；6 个演练 56 项检查全部通过，其余五个结论不变。顺带把首页横幅改成“大文件会分片上传，最大 1 GiB”，用新镜像重跑演示彩排、更新截图。验证：Windows 全量 483 个通过、4 个跳过；Linux 模拟 CI（-race）485 个通过、2 个跳过、没有数据竞争；22 处变异全部抓住；前端 79 个单元测试和类型检查通过；镜像 00a7ce89ed84 的隔离 Compose 真实浏览器验收通过；gostream-dev 只重建 api 和 worker。没有数据库迁移。还没修：Redis 卡住期间的提示、Redis 熔断、RabbitMQ 退避上限；行锁和慢查询在 MySQL 那边没有超时。详见 15_fault_drills.md 第 10 节。下一步由用户决定。
- 进度（2026-12-10）：加固第二步的前一半 Redis 熔断完成，修演练发现的“Redis 故障时没有熔断”。新包 internal/breaker：breaker.go 是状态机（关闭、打开、半开；Allow 放行时返回 done，带着轮次，状态变过的结果不算数；连续 Failures 次失败打开，冷却到期的下一次调用就是试探，半开只放一个；状态变化在锁里回调 OnChange），redis.go 是 go-redis 的 Hook（命令、管道和 MULTI 先问熔断器，被拒返回 ErrOpen；Redis 回了错误含 redis.Nil 算成功，context.Canceled 不计，其余算失败；context 已结束的调用和新连接的初始化命令 HELLO、AUTH、SELECT、CLIENT 不经过熔断器）。读 go-redis v9.23.0 源码发现初始化命令嵌套在普通命令里经过 Hook，不放行时半开的试探会被自己的 HELLO 挡掉、熔断器永远关不上，测试证实。两个文件由用户编写（redis.go 和参考实现相同，breaker.go 审查后改了注释的错别字和一个空行）；装配（cmd/server/redis_breaker.go：5 次、5 秒、日志、三个指标；worker 只有日志）、测试、演练工具、Compose 验收的熔断检查和文档由我完成。演练 1、2 改成 Redis 回来后先等熔断关闭再试登录，各加 3 项检查。前后对比：Redis 卡住 30 秒时游客首页中位数 303 → 2.1 毫秒，点赞 968 → 10 毫秒，登录拿到 503 从 1.24 秒到 41 毫秒，等过超时的背景请求 478 → 15 个（共 540 个）；停掉时等过超时的 100 → 23 个；Redis 回来后 2.5～3.3 秒熔断关闭；6 个演练 62 项检查全部通过。验证：Windows 全量 512 个通过、4 个跳过；Linux 模拟 CI（-race）514 个通过、2 个跳过、没有数据竞争；45 处变异全部抓住；镜像 f8c6c796c0c6 的隔离 Compose 真实浏览器验收通过；gostream-dev 只重建 api 和 worker。没有数据库迁移。还没做：Redis 卡住后补发提示（第二步的后一半）、RabbitMQ 退避上限。详见 15_fault_drills.md 第 11 节。
- 进度（2026-12-12）：加固第二步的后一半补发提示完成，修演练发现的“Redis 卡住期间的通知，页面收不到提示”。原因：停掉 Redis 时 API 的订阅连接会断，重新订阅以后提醒所有推送连接；卡住时这条连接不断（go-redis 的健康检查只写 PING、不等回复，收消息没有读超时），解冻以后不会重新订阅，worker 卡住期间发的提示又都失败了。新文件 internal/notification/retry.go：补发器 Retrier 包在 RedisSignals 外面，提示发不出去就记下接收者（map[uint64]struct{}，同一个人只记一次，最多 1 万人，满了记 WARN），每秒补发一轮：先从集合里删掉再发，每次最多等 1 秒，第一次失败就放回、结束这一轮，发的时候不拿锁；熔断打开时补发直接被拒，冷却到了补发就是试探，所以 Redis 恢复以后最多约一个冷却期加一秒补上。按分工 retry.go 该由用户写，这次用户看过设计和完整代码以后让我直接写入；worker 的装配（newSignals(ctx, cfg)，关闭时先停 Run 再关客户端）、测试、演练工具和文档由我完成。演练 2 加 1 项检查（解冻后 10 秒内作者收到提示），演练 1、2 各加 1 项观察（worker 补发了几轮几个）。前后对比（演练 2，修之前镜像 f8c6c796c0c6，修之后 e6f292cf7137）：卡住 30 秒、期间 14 个点赞，解冻以后作者的推送连接从 0 次提示变成 0.1 秒后收到（worker 在 +30.1 秒补发 1 个；这次赶巧，最晚约 6 秒）；6 个演练 63 项检查全部通过。验证：Windows 全量 520 个通过、4 个跳过；Linux 模拟 CI（-race）522 个通过、2 个跳过、没有数据竞争；34 处变异全部抓住；镜像 e6f292cf7137 的隔离 Compose 真实浏览器验收通过；gostream-dev 只重建 api 和 worker。没有数据库迁移。还没做：RabbitMQ 退避上限、API 订阅提示的连接卡住时主动重连。详见 15_fault_drills.md 第 12 节。
- 进度（2026-12-15）：热点视频测量完成。这一步不在 M6 原来的计划里，起因是模拟面试第 9 题（一个视频一分钟收到 10 万个赞）只能按代码推。cmd/feedbench 新增 hot（10 万个粉丝像登录接口一样建会话、签 token；读：热点视频的赞从 0 到 10 万，首页和详情页的固定速率和闭环；写：16、64、256 个并发点赞；一分钟 10 万个赞的回放；每轮记下每条语句扫描的行数和 CPU、行锁等待、redo 和 binlog 的落盘、连接池等待、容器 CPU）和 drain（启动 RabbitMQ 和 worker 以后计时通知积压，超时按速度推算并标明），新脚本 scripts/hot-benchmark.sh（一次性 Compose 项目，约 25 分钟）。结果（单机 Docker Desktop，16 个 CPU）：每请求扫描的行数等于"赞数 + 39"，10 万个赞时首页一个请求在 MySQL 里的 CPU 从 0.27 毫秒涨到 8.7 毫秒，32 并发吞吐从每秒 11495 个掉到 724 个；同一个视频的赞行锁等待 0 次，写的上限约每秒 2250 个（连接池 50 ÷ 每个事务约 22 毫秒，主要在等提交落盘），一分钟 10 万个赞全部成功，p99 49 毫秒；一个 worker 每秒约 83 条通知，10 万条约 20 分钟（推算）。参考项目 GCFeed 的做法（存计数、Redis 分片计数、MQ 异步落库）读代码做了对比。没有改业务代码，镜像不变。验证：37 处变异全部抓住；Windows 全量 536 个通过、4 个跳过；Linux 模拟 CI（-race）538 个通过、2 个跳过、没有数据竞争。详见 20_hot_video_benchmark.md。下一步由用户决定：点赞数改成计数、通知批量写和合并（业务代码由用户写，改完用同一个脚本前后对比），或者继续模拟面试。
- 进度（2026-12-15）：容量测量完成，起因是用户问“具体的 QPS 还没测”。cmd/feedbench 新增 ramp（1 万个访客每人关注 20 个作者，一次压一个接口：首页、关注流、视频详情、点赞；开环逐级加压，每级预热 3 秒、测 20 秒，p99 超过 1 秒、失败超过 1% 或每秒成功不到 95% 就停；算出满足 p99 ≤ 20、100 毫秒的最大 QPS；每级记下每请求的 MySQL 时间和扫描的行、连接池等待、goroutine、内存、GC 和 CPU）和 mix（启动 RabbitMQ 和 worker 以后十种请求按读 95%、写 5% 混在一起，读写分开算延迟目标，每级记下通知积压），新脚本 scripts/capacity-benchmark.sh（一次性 Compose 项目，约 15 分钟）和 scripts/timezone-experiment.sh。结果（单机，两遍）：p99 ≤ 100 毫秒时首页约 14000/s、视频详情测到 20000/s 还没到顶、点赞 1500/s（上限约 2300/s）、关注流 250～500/s（750/s 崩溃），混合负载（只看读）约 3000/s、5000/s 崩溃，worker 在混合负载 2000/s 时开始积压通知。关注流的排查：连接池缩到 8 更糟，只回表 11 行的写法照样崩，只数索引的对照线性扩展，原因是 MySQL 的 time_zone=SYSTEM 时按 TIMESTAMP 排序每行都调 glibc 的 localtime_r 抢进程锁；换成 '+08:00' 以后同样的 SQL 在 16 个并发时每秒 257 → 5963 次，关注流满足 20 毫秒的到 3000/s，混合负载（只看读）满足 100 毫秒的到 10000/s。顺带修了两处测量工具的问题：docker stats 的读数按“时间戳加 1 秒”对齐；报告里的错误汇总改成读 API 的请求计数器（Docker 的日志会轮转）。75 处变异全部抓住。详见 21_capacity_benchmark.md。
- 进度（2026-12-16）：按容量测量的结果修 MySQL 时区，用户选了“数据库设固定时区”。compose.yaml 的 mysql 加 `--default-time-zone=${COMPOSE_MYSQL_TIME_ZONE:-+08:00}`（和上海时间是同一个钟，读出来的时间不变；设 SYSTEM 可以换回去对比），compose.bench.yaml 跟着走；Compose 验收加了时区检查（默认值改回 SYSTEM 时失败）；gostream-dev 只重建 mysql 容器，前后表的行数、时间和 GET /feed 的 JSON 都一样。验证：Windows 全量 556 个通过、4 个跳过；Linux 模拟 CI（-race）558 个通过、2 个跳过、没有数据竞争；隔离 Compose 真实浏览器验收通过；镜像没有重建。还没改：关注流的写法（索引内排序的写法吞吐是现在的 2.3 倍，长远是时间线）、通知批量写；做不做由用户决定。
- 进度（2026-12-16）：首页时间线改成增量更新，起因是模拟面试第二轮第 2 题之后用户追问“发布频繁时会不会刚建就删”，用户说“你直接写”，所以 timeline.go、service.go 也由 AI 助手写入。发布事务里读回 MySQL 生成的发布时间；发布、删除时用 Lua 脚本加入或删掉这一个视频、修剪到 500 条，失败时退回整条删除；1 分钟过期保留。新加 feedbench churn（固定读速度、逐档加大发布）和 churn-limits（固定发布速度逐级加大首页读、固定读速度逐级加大发布），脚本 scripts/churn-benchmark.sh。两种做法交替各测三遍、按多数算：首页满足 p99 ≤ 100 毫秒的读，每秒发布 50、200 个时旧做法 12000/s，新做法 16000/s 以上（和不发布时一样）；每秒发布 800 个时两种做法都是 8000/s（MySQL 写入占满连接池）；发布的梯子上首页满足 100 毫秒，旧做法到每秒 400 个、新做法 1200 个，每秒 2000 个时都撑不住。测完逐页和 MySQL 比对抓到“过期重建和发布撞在一起会漏视频”的竞态（旧做法也有），改成重建期间的发布、删除先记进留 10 秒的名单，重建写回时用 Lua 脚本合并、剔除，已有完整时间线时不覆盖；修好后三遍 120 级比对全部一致。详见 23 号文档。

### M7：高流量改造（完成，2026-12-22～23）

- 起因：用户问“应该怎么改造，才能适配高访问量的软件”，要能让面试官深挖的亮点，一步一步迭代。
- 做法：按已有的测量找最短的板，一块一块换；每一步都用原来的压测脚本做前后对比。前三步的改法先写成原型在一次性容器里测过，再定顺序。
- 五步：
  1. 通知批量写（已完成）：消费者攒批，一次提交、一次确认。
  2. 点赞数改成计数表（已完成）：点赞、取消点赞都发事件，后台把有变化的视频重新数一遍、写进计数表；首页和详情不再每次 `COUNT(*)`。不能在点赞的事务里直接给计数加 1：原型里同一个视频从每秒 2214 个赞掉到 106 个，都在等同一行的锁。
  3. 点赞先进队列、后台批量写库（已完成）：存进 RabbitMQ 就回复，MySQL 出问题时点赞不受影响。这改变了 HANDOFF 第 12 节“点赞、评论保留同步 MySQL 成功语义”的约定（评论没有改），用户看过方案和代价以后同意。
  4. 关注流推拉结合（已完成）：先加 `(author_id, created_at)` 索引、改查询，再给关注多的读者做收件箱。
  5. 多个 API 实例加网关，滚动发布（已完成）：上传的文件先搬进对象存储，实例自己不留状态，才能随便加、随便换。
- 不做：分库分表、微服务拆分、K8s。现在的瓶颈不在这些地方，做了也量不出好处。
- 进度（2026-12-22）：第一步通知批量写完成，用户说“你直接改”，业务代码也由 AI 助手写入。internal/mq/consumer.go 新增 BatchHandler、BatchSize（200）、BatchWait（20 毫秒），攒批后一次处理、一次 Ack(multiple)，失败时退回原来的一条一条；internal/notification 新增 HandleEvents 和 CreateBatch（一条 INSERT，撞上唯一键的跳过）；一批里每个接收者只提示一次；投递员每批从 100 条加到 500 条。同样 10 万条通知从约 20 分钟到 17.1 秒，混合负载每秒 12000 个请求时的通知积压从 71631 条到 276 条。详见 24 号文档。
- 进度（2026-12-22）：第二步点赞计数表完成，用户说“全部你直接改，等全部做完之后我们再开始详细讲解实现”，业务代码也由 AI 助手写入。新表 video_stats（010 迁移，顺便把已有的赞数一遍）；取消点赞、给自己点赞写新事件 like.changed；新队列 gostream.like-counts 的消费者攒 1 秒、最多 2000 条，每个视频重新数一遍（internal/video/like_counts.go 的 Recount：先锁计数表的行，再数，再写回，读已提交），worker 启动时和每小时对账；首页、关注流、详情页读这张表；页面点赞后自己加减 1。消费者一批失败时从退回一条一条改成对半拆开再试。热门视频 10 万个赞时，32 个并发刷首页每秒成功从 621 到 11553；一分钟 10 万个赞、worker 同时在跑时，首页 p50 从约 300 毫秒到 8～19 毫秒，失败从二十多个到 0，点赞数最多落后 1.4 秒。gostream-dev 还没有执行 010 迁移，也没有换镜像。详见 25 号文档。
- 进度（2026-12-22）：第三步点赞先进队列完成，用户看过方案、实测数字和代价以后说“按方案做”，业务代码由 AI 助手写入。API 把点赞、取消点赞和操作时间发进仲裁队列 gostream.likes，RabbitMQ 确认就回复 204；连不上、1 秒内没确认，就自己直接写 MySQL。worker 攒一批（最多 500、等 5 毫秒），一个事务写 video_likes 和发件箱事件（internal/video/like_repository.go 的 SaveLikes，API 直接写时也用它）。011 迁移给 video_likes 加 liked、version：每行记最后一次操作的时间，更旧的和重复的跳过，取消点赞不删行，所以乱序、重复、写了两遍都不会错。同一个视频每秒收下的赞从约 1900 个到约 14500 个；一分钟 10 万个赞时首页 p99 从 214～814 毫秒到 3 毫秒；每秒 1667 个赞时 MySQL 卡住 5 秒，点赞从失败 22 个、恢复后十几秒还要等三四秒，变成一个不受影响。故障演练新增 RabbitMQ 卡住和 MySQL 卡住。gostream-dev 还没有执行 010、011 迁移，也没有换镜像。详见 26 号文档。
- 进度（2026-12-22）：第四步关注流完成，用户看过方案、原型的数字和代价以后选了“两部分都做”，业务代码由 AI 助手写入。第一部分只改查询：索引换成 (author_id, created_at)（012 迁移），LATERAL 让每个作者只取最新的几个。第二部分推拉结合：发布和关注写新事件 video.published、follow.created，worker 的第四个消费者把视频推进关注超过 100 人的读者在 Redis 里的收件箱；粉丝超过 1 万的作者记进 big_authors（013 迁移），读的时候取；投递员的心跳和视频排在同一个队列里，10 秒没处理到就改查 MySQL。100 万个视频、64 个人同时刷，关注 200 人的读者每秒 150 → 4270 → 9691 页，关注 1000 人的 29 → 1156 → 9626 页；代价是关注多的读者看到新视频一般晚半秒左右。故障演练加了关注流的检查，8 个演练 125 项全部通过。gostream-dev 还没有执行 010～013 迁移，也没有换镜像。详见 27 号文档。
- 进度（2026-12-23）：第五步多个 API 实例完成，M7 完成。用户说“最终你自己决定应该使用哪种更有含金量，面试上更能有讲的地方的方法然后修改我们的项目吧”，选型和业务代码都是 AI 助手做的。两个 API 实例在 HAProxy 后面（选它不选 nginx：开源版的 nginx 没有主动的健康检查）；视频、封面、分片搬进对象存储 SeaweedFS，页面拿 API 签的地址直接传；停机先让 /readyz 失败、等网关发现再关端口；/readyz 不再查 MySQL；删除视频经 Redis 通知每个实例清缓存；各个版本的页面文件存在 Redis，新旧版本同时在线时都给得出来；cmd/rollout 一次换一个实例，有问题自动撤回。每秒 800 个请求下连续发布三次，约 10 万个请求 0 个失败；1、2、3 个实例每秒能接约 2500、4000、7000 个请求（每个限 1 个 CPU）。Windows 全量 812 个、Linux（-race）814 个测试通过，整套 Compose 加真实浏览器的验收通过，13 个故障演练 178 项检查全部通过。 gostream-dev 还没有换，步骤见 28 号文档第 13 节。

## 7. 技术栈对齐清单

| 参考技术/能力 | GoStream 现状 | 进入阶段 | 实际用途 |
| --- | --- | --- | --- |
| Gin / GORM / MySQL / JWT / bcrypt | 已使用 | 当前 | API、数据、认证 |
| YAML / env | API/清理命令已接入加载、覆盖和校验 | M1 | 统一配置与部署覆盖 |
| Vue 3 / TS / Pinia / Router / Vite | 已迁移并通过真实浏览器验收，Vite 8 原生 Rolldown | M1 | 可维护的展示和验收客户端 |
| Docker Compose | 七个服务（M4 第二步加入 worker，M7 第五步加入网关和对象存储，API 跑两个实例）和持久化重建测试通过 | M1 | 隔离且可复现的环境 |
| go-redis / Redis | 视频详情 Cache-Aside、最新流时间线、限流计数、登录会话、新通知提示和分片上传会话（M5 第一步）已使用（go-redis v9），测试用 miniredis | M3 | 缓存、时间线、限流、会话、上传会话 |
| go-cache / singleflight | 视频详情已使用：go-cache 5 秒本地缓存，x/sync singleflight 合并单进程内的回源 | M3 | 短时本地缓存和进程内回源合并 |
| amqp091-go / RabbitMQ / Worker | cmd/worker 投递员用 amqp091-go 发布点赞、评论事件（M4 第二步），消费者把它们写成通知（第三步） | M4 | 可靠异步通知与后续事件处理 |
| SSE | GET /notifications/stream 已实现（M4 第五步）：fetch 带 Authorization 读流、Redis 发布订阅传提示、进程内 Hub、25 秒心跳复查会话、退避重连和退回轮询 | M4 | 通知即时提示与重连补读 |
| 分片上传 / spark-md5 | 服务端上传会话（M5 第一步：创建、查询进度）、上传分片与取消（第二步）、合并（第三步：带令牌和过期时间的 Lua 锁、先记录再放文件最后标完成）已实现；发布页用 spark-md5 3.0.2 算摘要，3 片并发、续传、取消（第三步）；会话已经结束的分片目录由清理命令删除（第四步） | M5 | 上传恢复与前端分片能力 |
| log/slog / 请求 ID | API 和 worker 输出一行一条的 JSON 日志；每个请求一个 ID（`X-Request-ID`），请求路径上的日志和访问日志带同一个 `request_id`；panic 变 500 并记调用栈（M6 第二步）；客户端断开的请求记 499、日志降成 WARN（加固第一步）；没有跨进程追踪 | M6 | 按请求追查问题 |
| CI / health / pprof | 健康检查已回归；GitHub Actions 有四个任务：Go 检查、前端检查、一次性 MySQL、RabbitMQ 和对象存储上的集成测试（M6 第一步，存储是 M7 第五步加的）、main 上的容器和 Compose 验收（M6 第一步）；Prometheus 指标（client_golang）和 pprof 在默认关闭、只对本机开放的调试端口上（M6 第三步），还没有 Prometheus 服务器 | M1/M6 | 可运行、可回归、可定位 |
| 性能测量 | Feed 首页缓存的实测（M6 第四步）：cmd/feedbench 开环固定速率、未命中、并发冷启动、闭环吞吐，performance_schema 数语句，一次性 Compose 项目里一条命令复现；测出连接池默认值的问题，修好后同一镜像前后对比（吞吐 2.3～2.4 倍、失败归零）；热点视频测量（2026-12-15，cmd/feedbench 的 hot、drain）：点赞数读时现数，10 万个赞时首页 32 并发吞吐少 94%，同一个视频每秒最多写进约 2250 个赞（连接池和提交落盘，行锁等待 0），一个 worker 每秒约 83 条通知；容量测量（2026-12-15，cmd/feedbench 的 ramp、mix）：每个接口满足 p99 ≤ 100 毫秒的最大 QPS（首页约 14000/s、详情超过 20000/s、点赞 1500/s、关注流 250～500/s），混合负载（只看读）约 3000/s；关注流被 MySQL 的 time_zone=SYSTEM 拖垮（每行 TIMESTAMP 换算抢 glibc localtime_r 的锁），换成 '+08:00' 以后关注流 3000/s、混合负载 10000/s，2026-12-16 已把 Compose 里 MySQL 的时区改成 +08:00；只有单机数据 | M6 | 用实测说明缓存收益、找出瓶颈并验证修复 |
| 故障演练 | cmd/faultdrill 在一次性 Compose 项目里停掉、卡住 Redis，停掉 RabbitMQ，SIGKILL worker，锁表，开关推送连接，期间持续发请求（M6 第五步）；降级、恢复、不丢不重都验证过；发现的问题里，取消记成 500、查询无超时在加固第一步修好（请求截止时间、499、`lock_wait_timeout`，锁表演练前后对比），没有熔断在加固第二步修好（Redis 熔断，Redis 演练前后对比），卡住时提示丢失在加固第二步的后一半修好（worker 补发提示，演练 2 前后对比）；单机，每次修之前、修之后各跑一次 | M6 | 用实测说明故障下的行为，找出要修的问题 |

对齐的是技术的有效使用与故障处理，不强制复制依赖补丁版本、全部接口或私聊/推荐模型。
参考依赖依据 backend/go.mod、frontend/package.json 和根目录 docker-compose.yml、.github/workflows/ci.yml。

## 8. 以后每次怎么学、怎么做

每次开工先说明：当前里程碑、当前任务、用户能看到什么、改动范围、完成标准。
固定步骤：

1. 用一个实际请求讲清输入、输出和数据流。
2. 先确定接口、表和权限；有并发时明确事务或唯一约束。
3. 给你一小块业务实现任务，说明在哪个文件、调用谁。
4. 导师编写并执行测试，反馈可核实的结果；失败只定位当前范围。
5. 接通页面或可操作的请求，验收成功与一个关键失败路径。
6. 记录本次完成项与剩余项，完成里程碑后统一整理提交。

你：业务规则、Service/Repository 的练习实现与解释。
导师：测试、前端、通用技术工具、配置装配和代码审查；你明确要求直接修改时再接手对应业务实现。
不要求你写完所有测试后才推进，也不让你一次复制整个系统。

## 9. 已完成任务卡：M0-1

用户目标：在首页浏览最新视频，点击“加载更多”继续，点击“刷新”看到最新发布作品。

- 已有：GET /feed、签名游标、后端各层和测试。
- 修改范围：web/app.js、web/index.html，必要的样式与前端回归测试。
- 公共流：维护 videos、nextCursor、hasMore、loading、error 和请求序号。
- 初次/刷新：清空旧游标，替换列表；加载更多：携带游标，追加列表。
- 我的作品：保持 GET /me/videos 的页码分页；两种模式的分页状态不能混用。
- 重复点击不能并行追加；刷新或切换模式后，旧响应不能污染新列表。
- 游标失效提示刷新；网络失败保留已有内容和可重试位置，不直接跳过一批。
- 发布成功后回到公共流并刷新；发布本身不改为由 Feed 执行。

完成标准：用户不用手动复制游标，就能在页面完成两批加载、末尾停止、刷新和切换我的视频。
M0-1 实施记录：公共页面已使用 /feed，新增加载更多、刷新重置、失败重试与请求序号隔离；发布成功返回公共流刷新；我的作品保留原分页。模拟 DOM/API 专项测试、原有发布/点赞/评论测试和 go test ./... 通过。

2026-11-01 已补真实浏览器验收：隔离环境 7 条作品验证 6+1 条追加、末尾停止、刷新、我的视频切换；页面上传发布和双账号互动另有独立记录。详见 07_m0_acceptance.md，不把模拟 DOM 测试当作完整浏览器验证。

M1 配置、健康检查、默认 SIGTERM、镜像、Compose 持久化和 Vue 技术栈迁移均已验收。Vue 真实双账号测试覆盖发布播放、互动、越权和 6+1 分页；2026-11-02 阶段提交 cdf4a69 已推送到 GitHub，CI 首次运行（GoStream checks #1）的 backend、frontend 均通过，M1 完成。M2 关注关系与关注流已完成；M3（缓存、限流、登录凭证的刷新与撤销）已完成。进度和边界见 [配置管理](08_config_management.md)、[健康检查](09_health_checks.md)、[容器第一步](10_container_basics.md)、[差距盘点](11_reference_gap_review.md)、[Compose 环境](12_compose_environment.md)、[Vue 迁移](13_vue_migration.md)。M4 已完成：发件箱、投递员、通知消费者、通知列表和 SSE 实时提醒（worker 用 amqp091-go 把点赞、评论事件发到 RabbitMQ，再写成作者的通知，经 Redis 提示 API 推给作者打开的页面，作者在通知页查看和标记已读）；Redis 已接入视频详情与最新流缓存、限流计数、登录会话和新通知提示。

## 10. 本轮依据与边界

- 本地：cmd/server/main.go、internal/user、internal/auth、internal/video、internal/feed、scripts/schema.sql、web/app.js。
- [参考后端依赖](https://github.com/LeoninCS/feedsystem_video_go/blob/main/backend/go.mod)
- [参考前端依赖](https://github.com/LeoninCS/feedsystem_video_go/blob/main/frontend/package.json)
- [参考项目](https://github.com/LeoninCS/feedsystem_video_go)

初版仅阅读源码和保存设计；此后按里程碑实施。最新实现和验收记录见 05/06/07 文档，不能把初版的只读范围当成后续全部工作的描述。
版本、性能结果、用户规模与上线状态均不从依赖名称推断。
