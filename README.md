# GoStream

GoStream 是一个短视频社区：注册登录、上传发布视频、浏览播放、点赞评论关注，作者实时收到通知。后端用 Go（Gin + GORM），配 MySQL、Redis、RabbitMQ 和一个独立的 worker 进程；前端是 Vue 3 + TypeScript；用 Docker Compose 一条命令起全套。这是一个学习和面试用的项目：每一步都有自动测试，性能和故障下的行为在单机上实测过，数字都写明了条件。

## 功能

| 方面 | 做了什么 |
| --- | --- |
| 账号 | 注册、登录；15 分钟的 access token（JWT）加放在 HttpOnly Cookie 里的 refresh token，每次刷新都换新的，旧 token 再被使用就注销整个会话；退出后已签发的 token 立刻失效 |
| 视频 | MP4 和封面上传（类型、大小、文件头校验）；大文件分片上传，页面把分片直接传给对象存储，内容不经过 API（每片校验 MD5、刷新页面后续传、同时到达的合并只做一次）；发布、详情、播放（支持 Range）、作者删除 |
| 浏览 | 最新流（签名游标分页，Redis 时间线缓存，发布、删除时增量更新，Redis 出错时回源 MySQL）；关注流（推拉结合：关注超过 100 人的读者在 Redis 里有收件箱，作者发布时由 worker 推进去，粉丝超过 1 万的作者改成读的时候取）；视频详情（进程内缓存加 Redis，singleflight 合并回源，缓存“不存在”） |
| 互动 | 点赞、评论、关注；点赞先存进 RabbitMQ 就回复，worker 攒一批写进 MySQL（RabbitMQ 用不了时 API 直接写）；点赞和评论与发件箱事件在同一个事务里提交，worker 投递到 RabbitMQ、写成作者的通知、经 Redis 告诉 API，作者的页面通过 SSE 实时更新未读数 |
| 防护 | 登录、注册、刷新和写操作限流（Redis 计数，Redis 出错时改用单机计数）；Redis 故障时读请求降级到 MySQL，登录、刷新、退出和分片上传明确返回 503 |
| 可用性 | 两个 API 实例在网关（HAProxy）后面，坏掉一个，请求自动换到另一个；发布时一次换一个实例，不停机，新版本有问题自动撤回 |
| 工程 | 每个请求一个 ID，JSON 日志；Prometheus 指标和 pprof 只开在本机的调试端口；四层测试和 GitHub Actions 的四个任务；Feed 缓存的性能测量脚本和故障演练脚本 |

## 架构

```mermaid
flowchart LR
    browser["浏览器<br/>Vue 3 页面"]
    gateway["网关<br/>HAProxy"]
    subgraph app["gostream-api 镜像"]
        api["API（Gin）× 2<br/>REST + SSE"]
        worker["worker<br/>写点赞、投递事件、写通知<br/>数点赞数、推收件箱"]
    end
    mysql[("MySQL 8.4<br/>业务表 + 发件箱")]
    redis[("Redis 8<br/>缓存、收件箱、会话<br/>限流、频道")]
    mq[("RabbitMQ 4.2<br/>点赞、通知、计数、收件箱队列<br/>死信队列")]
    storage[("对象存储 SeaweedFS<br/>视频、封面、分片")]
    browser -- "HTTP / SSE" --> gateway
    gateway -- "页面、接口" --> api
    gateway -- "看视频、传分片" --> storage
    api -- "签地址、合并、删除" --> storage
    api --> mysql
    api --> redis
    api -- "点赞" --> mq
    worker -- "批量写点赞、领取发件箱、写通知" --> mysql
    worker -- "投递、消费" --> mq
    worker -- "发布“有新通知”、推收件箱" --> redis
```

API 跑两个一样的实例，网关把请求分给手上没做完的最少的那个；实例自己不保存状态，随时可以加一个、停一个。每个实例是一个进程，按业务分包（用户、视频、Feed、关注、通知），每个请求依次经过请求 ID、访问日志、指标、panic 恢复、截止时间（普通请求 10 秒）、请求体限制等中间件。点赞先存进 RabbitMQ 的仲裁队列（写到磁盘以后才确认），API 就回复成功；worker 攒一批，把点赞和发件箱事件在同一个 MySQL 事务里提交，平时晚 0.1 秒左右。worker 再把事件投递到 RabbitMQ、写成通知，写好以后经 Redis 发布订阅提示 API（发不出去就记下来，Redis 恢复后补发），API 推给作者开着的页面。业务数据都以 MySQL 为准（刚收下、还在队列里的点赞除外），Redis 里是缓存、关注流的收件箱、限流计数、登录和上传会话、通知提示这类能重建或重来的状态，Redis 出问题时读请求改查 MySQL；Redis 客户端装了熔断器，连续出错以后暂时不再访问它，请求不用每次都等满超时。视频、封面和分片在对象存储里，浏览器经过网关直接存取，API 只签地址、合并和检查。组件、五条关键流程的时序图、部署和数据表见[架构说明](docs/learning/17_architecture.md)。

## 技术栈

| 层 | 用了什么 |
| --- | --- |
| 后端 | Go 1.27、Gin 1.11、GORM 1.31（go-sql-driver/mysql 1.10）、go-redis v9、amqp091-go、golang-jwt v5、bcrypt（x/crypto）、go-cache、singleflight（x/sync） |
| 存储与消息 | MySQL 8.4、Redis 8、RabbitMQ 4.2（仲裁队列、发布确认、死信队列）、SeaweedFS 4.59（S3 协议的对象存储，客户端是 aws-sdk-go-v2） |
| 前端 | Vue 3.5、TypeScript 5.9、Pinia 3、Vue Router 4、Vite 8、spark-md5 |
| 可观测 | log/slog（JSON）、Prometheus client_golang、net/http/pprof |
| 测试 | Go testing（testing/synctest、httptest、miniredis）、Vitest、Playwright |
| 交付 | Docker 多阶段构建、Docker Compose（七个服务）、HAProxy 3.2、滚动发布工具（`cmd/rollout`）、GitHub Actions |

## 快速启动

需要 Docker Desktop（或 Docker Engine 加 Compose）。在项目根目录用 PowerShell 执行：

```powershell
./scripts/init-compose-env.ps1
docker compose --env-file .env.compose up -d --build --wait --wait-timeout 180
```

第一条生成本机的 `.env.compose`（随机密码和密钥，Git 忽略；已经有的值不动，只补上缺的）；不在 Windows 上时，照 `.env.compose.example` 手动填一份。起来以后：

| 地址 | 内容 |
| --- | --- |
| `http://127.0.0.1:19080/` | 页面和 API（网关） |
| `http://127.0.0.1:18404/` | 网关的状态页：每个实例接不接请求、处理了多少、出错了多少 |
| `http://127.0.0.1:16060/metrics` | Prometheus 指标（调试端口，只在本机）。每个实例一个端口，在 16060～16069 里，`docker compose --env-file .env.compose ps api` 能看到是哪个 |
| `http://127.0.0.1:16060/debug/pprof/` | pprof，同上 |
| `http://127.0.0.1:15674/` | RabbitMQ 管理页面（账号 `gostream`，密码在 `.env.compose`） |

改了代码以后，用 `go run ./cmd/rollout` 发布新版本（不停机），`go run ./cmd/rollout -rollback` 退回上一个版本，见[多个 API 实例](docs/learning/28_multiple_instances.md)第 7 节。

`docker compose --env-file .env.compose down` 停掉并保留数据，加 `-v` 会删掉数据卷。不用 Compose、直接在本机跑 Go 的方式见下面的“环境与启动”。

## 演示

[演示流程](docs/learning/18_demo.md)：两个账号，约 10 分钟，从分片上传、发布、点赞评论到作者页面实时出现未读数，再看指标，最后跑一次缩短版的故障演练。截图由 `scripts/demo-screenshots.sh` 在一次性环境里自动走一遍演示时截取。

![粉丝看到的首页：最新流](docs/learning/images/demo-feed.png)

![作者的通知页：粉丝点赞、评论后不用刷新就出现](docs/learning/images/demo-notifications.png)

## 实测数据

都是单机 Docker Desktop（16 个 CPU）上的结果，不是生产数据；方法、完整数字和限制见链接。

- Feed 首页（[缓存测量](docs/learning/14_feed_cache_benchmark.md)）：测出连接池用的是 `database/sql` 的默认值（只留 2 个空闲连接），设好参数以后，32 个并发时每秒成功的请求从 2983 提到 7290（不开缓存）、从 3748 提到 8521（缓存命中），失败从 6.89%、5.55% 降到 0；再让带参数的查询一次发出（`interpolateParams`），同一镜像前后对比又提高 30%～42%。缓存命中在 32 个并发时比不开缓存多成功 12%，每秒 200 个请求时反而慢约 0.1 毫秒：这个缓存的作用是给数据库减压。
- 热点视频（[热点视频测量](docs/learning/20_hot_video_benchmark.md)）：一个视频一分钟 10 万个赞（每秒 1667 个）全部写进去，p99 49 毫秒；同一个视频每秒最多写进约 2250 个赞，卡在连接池和提交落盘上，不在锁上（行锁等待 0 次）。先出问题的是读：点赞数每次现数，10 万个赞时首页一个请求在 MySQL 里要 8.7 毫秒 CPU，32 个并发时每秒最多 724 个请求，比没有赞时少 94%。最慢的是通知：一个 worker 每秒写约 83 条，10 万条约要 20 分钟（按 10 分钟的速度推算）。读、写、通知三处后来都改了，见下面三条。
- 点赞计数表（[点赞计数表](docs/learning/25_like_counts.md)）：点赞数改成由 worker 大约每秒重新数一遍、写进单独一张表，页面直接读。热门视频有 10 万个赞时，32 个并发刷首页每秒成功的请求从 621 个到 11553 个，和没有赞时一样；一分钟涌进 10 万个赞、worker 同时在跑时，首页中位数从约 300 毫秒到 8～19 毫秒，失败从二十多个到 0，点赞数最多落后 1.4 秒。
- 点赞先进队列（[点赞先进队列](docs/learning/26_like_queue.md)）：点赞存进 RabbitMQ 就回复，worker 攒一批写进 MySQL。同一个视频，512 个人同时点赞时每秒收下的赞从约 1900 个到约 14500 个，p99 从约 1.1 秒到 70 毫秒；一分钟 10 万个赞时，首页 p99 从 214～814 毫秒到 3 毫秒。每秒 1667 个赞涌进来时 MySQL 卡住 5 秒：原来失败 22 个，恢复后 15 秒里点赞还要等三四秒；现在一个都不受影响，收下的赞全部写进了 MySQL。
- 关注流（[关注流](docs/learning/27_following_feed.md)）：100 万个视频，64 个人同时刷。原来把关注的作者的视频全部读出来排序，关注 200 人的读者每秒能打开 150 页，关注 1000 人的 29 页。改成每个作者只取最新的几个以后是 4270 页和 1156 页；再加上收件箱，两种读者都是约 9600 页，不再跟着关注的人数变慢。关注 1000 人的读者，没有别人抢的时候打开一页从 249 毫秒到 1.7 毫秒。代价是关注超过 100 人的读者，看到新视频一般晚半秒左右。
- 通知批量写（[通知批量写](docs/learning/24_notification_batches.md)）：上面那一环改成攒批以后（一批最多 200 条、一次提交、一次确认，投递员每批从 100 条加到 500 条），同样 10 万条通知 17.1 秒写完，平均每秒 5847 条；混合负载每秒 12000 个请求时，没写成的通知从 7 万多条变成 276 条，不再越积越多。
- 容量（[容量测量](docs/learning/21_capacity_benchmark.md)）：开环逐级加压，一次压一个接口，p99 不超过 100 毫秒时：首页最新流每秒约 14000 个，视频详情测到 20000 个还没到顶（进程内缓存），点赞每秒 1500 个（上限约 2300 个，卡在连接池和提交落盘），关注流只有 250～500 个、750 个时崩溃；按读多写少的比例混在一起，读请求在每秒 3000 个以内满足 100 毫秒，5000 个时崩溃。关注流崩溃的原因是 MySQL 的 `time_zone=SYSTEM`：按 TIMESTAMP 排序时每一行都要调 C 库的 `localtime_r`，里面有一把进程共用的锁；换成 `'+08:00'`（同一个时间）以后，同样的 SQL 在 16 个并发时每秒从 257 次到 5963 次，关注流每秒 3000 个时 p99 仍在 20 毫秒以内，混合负载测到每秒 12000 个也没崩。2026-12-16 已经把 Compose 里 MySQL 的时区改成 `'+08:00'`。
- 多个 API 实例（[多个 API 实例](docs/learning/28_multiple_instances.md)）：两个实例在网关后面，每秒 800 个请求下连续发布三次，约 10 万个请求 0 失败；原来换一次版本，约 1 秒没有人接请求。每个实例限 1 个 CPU、读请求 p99 不超过 100 毫秒时，1、2、3 个实例每秒能接约 2500、4000、7000 个请求，网关每个请求多花约 0.2 毫秒。传 1 GiB 的视频时，分片直接进对象存储，别人刷首页的 p99 从 55 毫秒降到 6 毫秒，API 用的 CPU 从 4.9 秒降到 0.8 秒。
- 首页时间线（[时间线增量更新](docs/learning/23_timeline_incremental_updates.md)）：原来发布、删除时整份删掉时间线，发布一多就“刚建就删”；改成增量更新以后，固定发布速度把首页读逐级加压，两种做法各测三遍：首页满足 p99 ≤ 100 毫秒的读，每秒发布 50、200 个时从每秒 12000 次提到 16000 次以上（梯子的最高一级，和不发布时一样），每秒发布 200 个时直接命中的读从 9%～34% 变成 100%；每秒发布 800 个以上时两种做法都被 MySQL 写入拖住（提交落盘时连接池被占满），每秒发布 2000 个时都撑不住。压测时逐页比对还抓到一个“过期重建和发布撞在一起会漏视频”的竞态，修好后三遍 120 级比对全部一致。
- 故障（[故障演练](docs/learning/15_fault_drills.md)）：13 个演练 178 项检查全部通过（改成两个 API 实例以后）。两个实例里杀掉一个或卡住一个，首页、详情、点赞 0 个失败；发布一个打不开首页的坏版本，发布工具自己发现、自己撤回，0 个请求失败。停掉或卡住 Redis 时首页、详情仍然 200，登录明确返回 503；RabbitMQ 停 60 秒或卡住 20 秒、worker 被 SIGKILL、MySQL 卡住 10 秒，点赞都照常成功，收下的赞和通知不丢不重；这些故障里关注流一直是 200，新视频最慢 8.7 秒出现，恢复以后一个不少。演练发现的问题修好以后，同一个演练前后对比：表被锁住 15 秒时，客户端放弃的 32 个请求从记成 500 和 ERROR 变成 499 和 WARN，MySQL 里等锁的连接从一直累积到 33 个变成停在 20 个左右、解锁之前清零；加了 Redis 熔断以后，Redis 卡住 30 秒时首页中位数从 303 毫秒回到 2.1 毫秒，等过超时的请求从 478 个降到 15 个（共 540 个）；worker 补发没发出去的提示以后，Redis 卡住期间的通知，作者的页面在解冻后 0.1 秒收到提示（这次赶巧，按设计最晚约 6 秒；原来一次都收不到）。

## 测试与验证

测试分四层：单元测试（不需要外部服务）、一次性 MySQL、RabbitMQ 和对象存储上的集成测试、容器和整套 Compose 的验收（带真实浏览器）、前端测试，细节见下面的“测试与验证范围”。

```bash
go test ./...
scripts/integration-test.sh
```

第一条只跑单元测试；第二条（bash，Windows 上用 Git Bash）先起一次性的 MySQL、RabbitMQ 和对象存储再跑全部测试，跑完删掉。性能测量和故障演练各一条命令：`bash scripts/feed-benchmark.sh`（首页缓存）、`bash scripts/hot-benchmark.sh`（热点视频，约 25 分钟）、`bash scripts/capacity-benchmark.sh`（容量，约 15 分钟）、`bash scripts/timezone-experiment.sh`（关注流和 MySQL 时区的实验，约 5 分钟）、`bash scripts/churn-benchmark.sh`（边发布边读；加 `CHURN_COMMAND=churn-limits` 测两种时间线做法的极限，约 18 分钟一遍）、`bash scripts/following-benchmark.sh`（关注流，约 2 分钟）、`bash scripts/instances-benchmark.sh`（多个实例、网关、发布和上传，约 12 分钟）、`bash scripts/fault-drill.sh`（都要先 `docker build -t gostream-api:dev .`）。GitHub Actions 每次 push 跑 Go 检查（gofmt、vet、-race）、前端检查和集成测试，push 到 main 时还跑容器和整套 Compose 加真实浏览器。

## 已知问题和限制

- 故障演练发现、还没修的：RabbitMQ 恢复以后，worker 最坏还要等约 30 秒才重试。已修的也有边界：`lock_wait_timeout` 只管表锁，行锁和本身很慢的查询在 MySQL 那边没有上限，MySQL 也察觉不到客户端已经走了，只是每个等锁的查询最多等 5 秒；Redis 熔断按连续失败跳闸（部分失败时可能不跳），每 5 秒的试探仍要等满超时，Redis 回来以后要到下一次试探成功才重新用上（演练里 2.5～3.3 秒）；没发出去的通知提示只记在 worker 的内存里，worker 重启就没了，API 订阅提示的连接卡住时也不会自己重连。详见[故障演练](docs/learning/15_fault_drills.md)第 9～12 节。
- 点赞数由 worker 统计，正常情况下晚一两秒；一个视频的赞越多，数一遍越久（10 万个约 27 毫秒），到百万级要换办法。详见[点赞计数表](docs/learning/25_like_counts.md)第 6 节。
- 点赞回复成功时在 RabbitMQ 里，平时晚 0.1 秒左右才写进 MySQL，刚点完就刷新可能看不到；RabbitMQ 只有一个节点，它的磁盘坏了，还没写库的赞会丢。详见[点赞先进队列](docs/learning/26_like_queue.md)第 9 节。
- 热点视频测出来的、还没改的：一个热点视频的赞一条一条通知，没有合并。详见[热点视频测量](docs/learning/20_hot_video_benchmark.md)第 4、7 节。
- 关注流：关注超过 100 人的读者，看到新视频一般晚半秒左右；worker 停了或者推送落后时最多晚 10 秒，之后改从 MySQL 查。worker 和 Redis 不在一台机器上时，两边的时钟要对准。详见[关注流](docs/learning/27_following_feed.md)第 9 节。
- 首页时间线：每秒发布几百个以上时，读和写共用一个连接池，发布的事务等提交落盘时会占满连接，首页也跟着变慢；Redis 出错、删不掉时间线时，已删除的视频最多还会在首页出现 1 分钟。详见[时间线增量更新](docs/learning/23_timeline_incremental_updates.md)第 5、8 节。
- 视频详情：删除作品时如果 Redis 写不进墓碑（比如熔断器开着），只记一条警告、不重试，已删除的视频最多约 11 分钟还能打开。别的实例靠 Redis 的通知清掉自己内存里的那一份，通知丢了时最多再显示 5 秒。
- 只有单机上的测量和演练，没有生产流量。API 有两个实例，但是都在一台机器上；网关、MySQL、Redis、RabbitMQ、对象存储都只有一个，坏了没有备用的。
- 实例被杀的那一刻，发出去、没等到回答的评论不知道写进去没有，用户再发一次就可能有两条（没有做幂等键）。Redis 出错时限流改用每个实例自己的计数，两个实例等于放宽一倍。详见[多个 API 实例](docs/learning/28_multiple_instances.md)第 10 节。
- 删除作品只删数据库记录，不删文件；媒体文件公开可读，没发布的文件知道地址也能访问。
- 过期上传和遗留分片的清理是手动命令，没有定时任务。

## 文档

| 文档 | 内容 |
| --- | --- |
| [架构说明](docs/learning/17_architecture.md) | 组件、关键流程的时序图、部署、数据表、设计取舍 |
| [演示流程](docs/learning/18_demo.md) | 10 分钟的演示脚本，每一步讲哪个技术点 |
| [项目经历与面试准备](docs/learning/19_project_experience.md) | 简历条目、口头介绍、常见追问，以及不能说的话 |
| [项目主线与阶段计划](docs/learning/00_project_roadmap.md) | M0～M7 的计划和每一步的进度 |
| [开发记录](docs/learning/16_development_log.md) | 每一步做了什么、怎么验证（原来写在 README 里） |
| [Feed 首页缓存测量](docs/learning/14_feed_cache_benchmark.md)、[热点视频测量](docs/learning/20_hot_video_benchmark.md)、[容量测量](docs/learning/21_capacity_benchmark.md)、[故障演练](docs/learning/15_fault_drills.md) | 实测的方法、结果和发现 |
| [容量测量新手版](docs/learning/22_capacity_for_beginners.md) | QPS、p99 这些名词是什么意思，测出来的数字怎么看，面试时怎么说 |
| [首页时间线的增量更新](docs/learning/23_timeline_incremental_updates.md) | 模拟面试里发现的“发布一多就刚建就删”：怎么改的，两种做法各自的极限，压测时发现的重建竞态和修法 |
| [通知批量写](docs/learning/24_notification_batches.md) | 高流量改造第一步：消费者攒批写通知，一批里有坏消息、写完没确认就崩溃时怎么办，参数怎么定的，改前改后的数字 |
| [点赞计数表](docs/learning/25_like_counts.md) | 高流量改造第二步：点赞数不再每次现数。为什么重新数而不是加 1，两个 worker 同时数怎么办，上线顺序，改前改后的数字 |
| [点赞先进队列](docs/learning/26_like_queue.md) | 高流量改造第三步：点赞存进 RabbitMQ 就回复，后台批量写库。乱序和重复怎么办，RabbitMQ 停了、卡住了怎么办，代价，上线顺序，改前改后的数字 |
| [关注流](docs/learning/27_following_feed.md) | 高流量改造第四步：先改查询，再给关注多的读者加收件箱（推拉结合）。怎么保证一个视频都不少，worker 停了怎么知道，代价，上线顺序，改前改后的数字 |
| [多个 API 实例](docs/learning/28_multiple_instances.md) | 高流量改造第五步：网关、对象存储、不停机发布。一个实例变成几个要改哪些地方，健康检查该查什么，新旧版本同时在线怎么办，代价，改前改后的数字 |
| [Compose 开发环境](docs/learning/12_compose_environment.md)、[配置](docs/learning/08_config_management.md)、[健康检查](docs/learning/09_health_checks.md)、[API 镜像](docs/learning/10_container_basics.md) | 环境和运维 |
| [Feed 设计](docs/learning/03_feed_design.md)、[模块设计与数据流](docs/learning/04_module_design.md)、[Vue 迁移](docs/learning/13_vue_migration.md) | 较早阶段的设计和验收记录 |
| [frontend/README.md](frontend/README.md) | 前端开发和测试 |

---

以下是开发时查阅的参考：手动清理、本机运行和配置、HTTP 接口、测试细节和文件导航。

## 手动清理过期上传

已有数据库先执行一次 `scripts/migrations/004_upload_status.sql`；新数据库使用最新 `scripts/schema.sql`。发布时通过事务锁定视频及可选封面的上传记录，创建视频并将上传状态更新为 `published`。清理只领取已过期、未被视频引用的 `pending` 记录，将其标记为 `deleting` 后删除文件，再删除上传记录。失败保留 `deleting` 以便下次重试。M5 第四步起，命令还删除分片上传留下的分片目录：会话在 Redis 里已经不存在或已经合并好、目录 10 分钟内没有改动的才删，需要配置 Redis，没配时跳过（见[开发记录](docs/learning/16_development_log.md)的“遗留分片的清理（M5 第四步）”）。配置了对象存储时（Compose 里就是），文件从存储里删，留下的分片是存储里没有结束的分片上传，判断的规则一样。

在项目根目录执行，默认读取 `.env`，只预览，不改变数据库状态或删除文件：

```powershell
go run ./cmd/cleanup-uploads
go run ./cmd/cleanup-uploads --limit=20
```

明确传入 `--execute` 才会真正处理一轮任务：

```powershell
go run ./cmd/cleanup-uploads --execute --limit=100 --timeout=30s
```

Compose 环境里，清理命令已经编进镜像（`/app/gostream-cleanup-uploads`），进 api 容器运行，环境变量和卷都和 API 一样，不需要本机的 `.env`：

```powershell
docker compose --env-file .env.compose exec api /app/gostream-cleanup-uploads
docker compose --env-file .env.compose exec api /app/gostream-cleanup-uploads --execute
```

保留期限固定为 24 小时。清理命令与 API 共用 `internal/config/config.yaml` 及环境变量覆盖规则，读取同一 DSN、媒体目录、分片目录和 Redis；相对目录按各自工作目录解析，因此均应从项目根目录运行。默认目录为 `uploads/videos`、`uploads/covers`、`uploads/chunks`，可通过 YAML 或环境变量修改。`limit` 范围为 1～1000，分别限制重试任务、新增过期候选和残留分片目录，一轮最多处理 `3 × limit` 项。优先重试 `deleting`，再处理过期 `pending`。预览不取得清理权，实际执行时仍重新锁定记录、检查状态与引用。用户上传的封面与视频都受保护，系统默认 `/cover.svg` 不参与清理。

单条失败会继续处理其他记录，输出成功、跳过、失败数量及错误；正常结束退出码为 0，运行失败（含部分失败）为 1，参数错误为 2。Ctrl+C 或超时停止后续处理，已经完成的文件删除和事务提交不会撤销。当前没有自动定时任务；已发布文件及删除视频后的文件回收不属于此命令的范围。

命令分支和失败行为通过 `go test ./cmd/cleanup-uploads` 使用替身测试；文件删除测试使用临时目录。MySQL 查询及行锁测试（`TestListExpiredPendingIntegration`、`TestClaimExpiredIntegration`）和下面的端到端测试都是集成测试，用 `scripts/integration-test.sh` 运行（见“测试与验证范围”），不运行真实上传目录的批量删除。

端到端验收测试编译真实命令，分别覆盖 YAML 自定义相对目录（无 `.env`）、环境变量覆盖 YAML/`.env` 的绝对目录、默认目录三种场景。每种场景新建独立的临时 MySQL 数据库和媒体目录，运行预览、`--execute` 和重复执行，验证过期视频及封面被清理，未过期、已发布和被引用的文件保留，`deleting` 任务可恢复（包括文件已不存在），旧目录及被覆盖目录的同名文件不变。后两种场景还给命令一个带密码的 Redis（miniredis，里面有真实格式的上传会话）：合并好的和会话已经不存在的分片目录被删掉，还在上传的、刚改动的和名字不是会话 ID 的目录保留，被覆盖的分片目录里的同名目录不变；第一种场景没配 Redis，分片目录一个都不动。它和其他 MySQL 集成测试一样，设置了 `GOSTREAM_TEST_MYSQL_DSN`（一次性 MySQL）才运行，每个场景在自己的临时库里跑、结束时删掉，不读 `.env`，也不碰项目数据库：

```bash
scripts/integration-test.sh -run '^TestCleanupCommandE2E$' -v ./cmd/cleanup-uploads/
```

当前版本每轮按 ID 查询前 `limit` 条重试任务，持续失败的记录可能占满该批次；尚未实现重试退避、游标推进和失败任务隔离，也未启用定时调度。

## 环境与启动

这一节是不用 Compose、直接在本机运行 Go 的方式，要自己准备 MySQL 8.4（建议和 Compose 一样用固定时区启动，比如 `--default-time-zone=+08:00`：默认的 SYSTEM 在高并发时会让关注流崩溃，见[容量测量](docs/learning/21_capacity_benchmark.md)第 4 节）；Redis 可选（不配时缓存、分片上传和实时提醒都关闭，限流计数和登录会话只在本进程内存里）；RabbitMQ 也可选：不配 `GOSTREAM_AMQP_URL` 时点赞由 API 直接写 MySQL，配了就要同时运行 worker，不然点赞一直留在队列里。开发时用的是 Windows 和 Go 1.27.1（`go.mod` 声明的版本），其他环境组合没有验证过。下面的例子假设 MySQL 在 `127.0.0.1:13306`，按自己的地址改。

### 1. 初始化数据库

在仓库根目录打开 PowerShell，登录 MySQL：

```powershell
mysql -h 127.0.0.1 -P 13306 -u root -p
```

进入 MySQL 客户端后执行，绝对路径请根据自己的项目位置调整：

```sql
SOURCE D:/code/Golang/GoStream/scripts/schema.sql;
```

脚本创建 `gostream` 数据库和全部 10 张表（`users`、`videos`、`uploads`、`video_likes`、`video_stats`、`video_comments`、`follows`、`big_authors`、`outbox_events`、`notifications`），不删除已有数据。`IF NOT EXISTS` 不会更新已有表的结构；它是初始建表脚本，不是数据库迁移系统。应用本身不会自动建表。视频作者外键关联 `users.id`，有视频记录的用户不能直接删除。

### 2. 配置本地环境

在仓库根目录执行一次：

```powershell
Copy-Item .env.example .env
```

如果已有 `.env`，不要重复复制覆盖。编辑 `.env`：

```dotenv
GOSTREAM_DSN="root:YOUR_PASSWORD@tcp(127.0.0.1:13306)/gostream?charset=utf8mb4&parseTime=true&loc=Local&interpolateParams=true&lock_wait_timeout=5"
JWT_SECRET=REPLACE_WITH_A_RANDOM_SECRET_AT_LEAST_32_BYTES
GOSTREAM_FEED_CURSOR_SECRET=REPLACE_WITH_A_DIFFERENT_RANDOM_SECRET_AT_LEAST_32_BYTES
```

DSN 里的 `interpolateParams=true` 让驱动把查询的参数转义后拼进 SQL，一次发出去；不加时每条带参数的查询要在 MySQL 上准备、执行、关闭，多等一次回复。它要求 `charset=utf8mb4` 这类安全的字符集（GBK、Big5 等会被驱动拒绝）。已有的 `.env` 没有它也能用，只是慢一点。Compose 里默认打开，见[开发记录](docs/learning/16_development_log.md)的“查询参数和细桶（M6 第四步的后续）”。

`lock_wait_timeout=5` 由驱动在每个连接上设成会话变量：查询等表锁（`LOCK TABLES`、DDL 造成的元数据锁）最多 5 秒，之后 MySQL 返回错误 1205；MySQL 的默认值是一年，而客户端走了 MySQL 也察觉不到，查询会一直等到锁放开。Compose 里的 API 和 worker 都带着它，见开发记录的“超时与客户端取消（加固第一步）”。

可选：设置 `GOSTREAM_REDIS_ADDR`（例如 `127.0.0.1:16379`）和 `GOSTREAM_REDIS_PASSWORD` 启用 Redis：缓存、所有实例共用的限流计数和登录会话。不设置时缓存关闭、直接读写 MySQL，限流计数和登录会话只存在本进程内存（API 重启后需要重新登录）。Compose 中的 API 已配置为 `redis:6379`，密码取自 `.env.compose`。

可选：设置 `GOSTREAM_AMQP_URL`（形如 `amqp://用户名:密码@127.0.0.1:15673/`，密码里的特殊字符要做 URL 编码），点赞就先存进 RabbitMQ、由 worker 写进 MySQL，所以要同时运行 `go run ./cmd/worker`。不设置时点赞由 API 直接写 MySQL。运行中 RabbitMQ 连不上时也会自动改成直接写，恢复以后再换回来。

可选：`GOSTREAM_SECURE_COOKIE` 决定 refresh token 的 Cookie 是否带 `Secure`（只通过 HTTPS 发送），只能是 `true`、`false` 或不设置（等同 `false`），其他值启动时报错。本机通过 http 访问时保持默认；部署到 HTTPS 时必须设为 `true`。

可选：`GOSTREAM_LOG_LEVEL` 设日志级别，可以是 `debug`、`info`、`warn`、`error`（大小写都行），不设置等同 `info`，写错时启动报错。API 和 worker 都读它；Compose 没有传这个变量，用默认的 `info`。日志格式见[开发记录](docs/learning/16_development_log.md)的“请求 ID 与结构化日志（M6 第二步）”。

可选：`GOSTREAM_DEBUG_ADDR` 打开 API 的调试端口（`/metrics` 和 `/debug/pprof`），本机用 `127.0.0.1:6060`；不设置就不开。它会暴露进程内部的情况，只能监听在本机或受信任的网络上。格式不对、端口和 HTTP 端口相同或端口被占用时启动失败。Compose 里已经打开，每个实例映射到宿主机 `127.0.0.1` 上 16060～16069 里的一个端口。用法见[开发记录](docs/learning/16_development_log.md)的“指标与 pprof（M6 第三步）”。

可选：数据库连接池的四个参数，不设置时用 `config.yaml` 的 `database` 一节（最多 50 个连接、留 50 个空闲、3 分钟换新、空闲 1 分钟关闭）：`GOSTREAM_DB_MAX_OPEN_CONNS`（0 表示不限）、`GOSTREAM_DB_MAX_IDLE_CONNS`（至少 1，不能比上一项多）、`GOSTREAM_DB_CONN_MAX_LIFETIME` 和 `GOSTREAM_DB_CONN_MAX_IDLE_TIME`（时长，比如 `3m`、`90s`，0 表示不限）。写错时启动失败。API 和清理命令都读；worker 用自己固定的小连接池。Compose 里每个 API 实例 40 个：发布时最多有 3 个实例，加上 worker 的 10 个，不能超过 MySQL 的 151 个。为什么要设见[开发记录](docs/learning/16_development_log.md)的“数据库连接池（M6 第四步的后续）”。

可选：`GOSTREAM_S3_ENDPOINT`（比如 `http://127.0.0.1:8333`）把上传的视频和封面放进对象存储，要同时设 `GOSTREAM_S3_ACCESS_KEY` 和 `GOSTREAM_S3_SECRET_KEY`；`GOSTREAM_S3_REGION` 和 `GOSTREAM_S3_BUCKET` 有默认值。不设置时放在本机的目录里，只适合一个 API 实例。设置以后前面要有网关：页面把分片直接传给存储、看视频直接从存储读，这两种请求由网关转过去（`gateway/haproxy.cfg`）。

可选：前面有网关时的三项，本机直接运行都不用设。`GOSTREAM_TRUSTED_PROXIES` 是网关的 IP 或网段，多个用逗号分开，只有从这里来的请求才相信 `X-Forwarded-For` 说的客户端 IP；`GOSTREAM_DRAIN_DELAY` 是停机时先等多久再关端口（让网关发现，Compose 里 3 秒）；`GOSTREAM_SHUTDOWN_TIMEOUT` 是最多等手上的请求多久（默认 5 秒，Compose 里 60 秒）。

将数据库密码和 JWT 密钥占位符替换成自己的配置。JWT 密钥应使用密码学随机源生成，例如在 PowerShell 中执行以下命令，将输出粘贴到 `JWT_SECRET`：

```powershell
$jwtKeyBytes = New-Object byte[] 32
$jwtRng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
$jwtRng.GetBytes($jwtKeyBytes)
$jwtRng.Dispose()
[BitConverter]::ToString($jwtKeyBytes).Replace("-", "")
```

`.env` 已通过 `.gitignore` 排除，不提交真实密码、密钥或登录 token。API 和清理命令都允许没有 `.env`，此时需要在进程环境中提供必要配置；文件存在但读取/解析失败仍会报错。`godotenv.Load()` 默认不覆盖进程中已有的同名环境变量。当前共用完整应用配置校验，清理命令也要求两项签名密钥有效，虽然清理业务本身不用 JWT。

两个入口均会读取 `internal/config/config.yaml` 中的非敏感默认配置：

```yaml
http:
  addr: "127.0.0.1:8080"
  trusted_proxies: []
  drain_delay: 0s
  shutdown_timeout: 5s
debug:
  addr: ""
storage:
  video_dir: "uploads/videos"
  cover_dir: "uploads/covers"
  chunk_dir: "uploads/chunks"
  objects:
    endpoint: ""
    region: "us-east-1"
    bucket: "gostream-media"
redis:
  addr: ""
database:
  max_open_conns: 50
  max_idle_conns: 50
  conn_max_lifetime: 3m
  conn_max_idle_time: 1m
```

`GOSTREAM_HTTP_ADDR`、`GOSTREAM_DEBUG_ADDR`、`GOSTREAM_VIDEO_DIR`、`GOSTREAM_COVER_DIR`、`GOSTREAM_CHUNK_DIR`、四个 `GOSTREAM_DB_*` 和上面说的那些可覆盖对应项，也可写入本地 `.env`。`http`、`database` 两节没写的项用代码里相同的默认值，旧的配置文件照样能用。最终配置在创建数据库连接前校验，三个目录都不能为空；密码和签名密钥只从环境变量读取。更换媒体目录不会自动迁移已有文件，HTTP 访问前缀仍为 `/media/videos`、`/media/covers`；分片目录只存还没合并的分片，没有对外访问的路由。合并好的视频从分片目录改名移进视频目录，所以这两个目录要在同一个文件系统上。用对象存储时这三个目录都不用。

### 3. 下载依赖并运行

```powershell
go mod download
npm --prefix frontend ci
npm --prefix frontend run build
go run ./cmd/server
```

从仓库根目录启动，以便读取 YAML 和可选的 `.env`。服务默认监听 `127.0.0.1:8080`，实际地址由配置决定，按 Ctrl+C 停止。`OpenGORM` 会检查数据库连接，但连接成功不代表表已存在。

### 4. 打开前端工作台

浏览器访问 `http://127.0.0.1:8080/`。本机首次需要 Node.js 24 执行前端构建，Gin 提供 web/dist 中的静态产物；运行时不需要 Node。Compose 使用 Dockerfile 自动构建。前端开发热更新、测试和目录说明见 [frontend/README.md](frontend/README.md)。

- 访客可浏览分页列表、按 ID 查看详情、播放可用的视频。
- 点击“登录 / 注册”创建账号或登录；注册成功后尝试自动登录。access token 只保存在当前页面内存中，refresh token 放在页面脚本读不到的 HttpOnly Cookie 里：刷新页面时用它换一个新的 access token，不用重新登录；access token 快过期时也会自动续期。“退出”会删除服务端会话，之前签发的 token 立刻失效；Redis 出问题、删不掉会话时，退出会失败并提示稍后再试，页面保持登录，不会假装已经退出。
- 点击“发布视频”，选择小于等于 100 MiB 的 MP4，填写标题。页面先上传文件，再发布元数据；发布失败时可在同一登录会话中重试，复用已上传地址。
- 也可以切换到“使用已上传地址”，填写本人上传接口返回的 `/media/videos/…` 地址。可以选择不超过 5 MiB 的 JPEG/PNG 封面，预览或移除；不选则使用 `/cover.svg`。自动抽帧尚未实现。
- 详情中仅向当前作者显示删除按钮，删除前二次确认；最终权限仍由后端判断。删除只移除数据库记录，当前不删除文件。上传后取消发布也可能留下文件。
- 公共视频列表、详情和媒体文件是公开访问的；“我的视频”列表需要登录，未发布文件只要知道地址也可访问。页面不显示 token，也不把它写入 localStorage 或 sessionStorage。

浏览器与 API 使用同一来源。前端源码在 `frontend/src`，通过 Vite 构建到 `web/dist`，由 `httpx.RegisterWeb` 提供。页面使用 Hash 路由，例如 `/#/mine`、`/#/publish`、`/#/videos/1`；后端 JSON API 仍为 `/me/videos`、`/videos`、`/videos/1`。旧 web 页面保留作学习对照，不再由当前路由或镜像提供。没有部署到云端。

## HTTP 接口

基础地址：本机直接运行时是 `http://127.0.0.1:8080`，Compose 里是 `http://127.0.0.1:19080`。除两个文件上传接口使用 `multipart/form-data` 外，POST 请求使用 `Content-Type: application/json`，字段放在 JSON 请求体中，不放在 URL 的 Params 中。标了“要 Redis”的路由只在配置了 Redis 时注册。

| 方法 | 路径 | 身份验证 | 成功结果 |
| --- | --- | --- | --- |
| POST | `/users` | 无 | 201，用户 ID 和用户名 |
| POST | `/login` | 用户名和密码 | 200，用户 ID、用户名和 access token；同时设置 refresh Cookie |
| POST | `/auth/refresh` | refresh Cookie | 200，用户 ID、用户名和新的 access token；同时换一个新的 refresh Cookie |
| POST | `/auth/logout` | 可选 refresh Cookie | 204，无响应体；删除服务端会话并清除 Cookie |
| GET | `/me` | Bearer token | 200，当前用户 ID 和用户名 |
| POST | `/videos` | Bearer token | 201，视频 ID、作者 ID 和标题 |
| POST | `/videos/:id/comments` | Bearer token | 201，新评论 ID、视频 ID、评论者 ID 和内容 |
| GET | `/videos/:id/comments` | 无 | 200，视频 ID、分页参数和评论数组 |
| DELETE | `/comments/:id` | Bearer token | 204，无响应体，仅评论作者可删除 |
| GET | `/videos/:id` | 无 | 200，视频元数据 |
| GET | `/videos` | 无 | 200，分页参数及视频数组 |
| GET | `/feed` | 可选 Bearer token；提供时须有效 | 200，最新视频及作者/点赞信息、字符串游标和 `has_more` |
| GET | `/feed/following` | Bearer token | 200，仅含已关注作者的作品，带作者/点赞信息、关注流游标和 `has_more` |
| GET | `/me/videos` | Bearer token | 200，仅当前用户的视频及分页参数 |
| DELETE | `/videos/:id` | Bearer token | 204，无响应体，仅作者可删除 |
| GET | `/videos/:id/like` | Bearer token | 200，`like_count` 和当前用户的 `liked` |
| PUT | `/videos/:id/like` | Bearer token | 204，无响应体；重复点赞仍成功。204 表示已经收下：配置了 RabbitMQ 时，平时 0.1 秒左右以后才查得到 |
| DELETE | `/videos/:id/like` | Bearer token | 204，无响应体；重复取消仍成功 |
| GET | `/users/:id/follow` | Bearer token | 200，`following`：当前用户是否关注目标用户 |
| PUT | `/users/:id/follow` | Bearer token | 204，无响应体；重复关注仍成功，不能关注自己 |
| DELETE | `/users/:id/follow` | Bearer token | 204，无响应体；重复取消仍成功 |
| POST | `/uploads/videos` | Bearer token | 200，原文件名、随机文件名、大小及 `play_url` |
| POST | `/uploads/covers` | Bearer token | 200，原文件名、随机文件名、大小及 `cover_url` |
| GET/HEAD | `/media/covers/:filename` | 无 | 封面图片内容或头信息。用对象存储时由网关直接转给存储，不经过 API，下一行也是 |
| GET/HEAD | `/media/videos/:filename` | 无 | 文件内容或元数据，支持 Range 分段读取 |
| POST | `/uploads/sessions` | Bearer token（要 Redis） | 201，分片上传会话：`session_id`、分片大小、片数、已收到的分片、状态和过期时间；`direct` 是 `true` 时分片直接传给对象存储 |
| GET | `/uploads/sessions/:id` | Bearer token（要 Redis） | 200，会话和已收到的分片，页面靠它续传 |
| POST | `/uploads/sessions/:id/parts/:index` | Bearer token（要 Redis 和对象存储） | 200，这一片的上传地址 `url`（带签名，15 分钟有效）和要带的 `content_md5`；请求体是 `{"md5":"…"}`。页面再把这一片 `PUT` 到这个地址 |
| PUT | `/uploads/sessions/:id/chunks/:index` | Bearer token（要 Redis） | 只在文件放在本机目录里时用。204；请求体是这一片的原始字节，请求头 `X-Chunk-MD5` 是它的 MD5，同一片重传结果一样 |
| DELETE | `/uploads/sessions/:id` | Bearer token（要 Redis） | 204，取消上传并空出名额 |
| POST | `/uploads/sessions/:id/complete` | Bearer token（要 Redis） | 200，合并好的文件：原文件名、随机文件名、大小及 `play_url`；再调用一次返回同样的结果 |
| GET | `/notifications` | Bearer token | 200，自己的通知，按 ID 从新到旧，带游标 |
| GET | `/notifications/unread-count` | Bearer token | 200，`count`：未读数 |
| PUT | `/notifications/:id/read` | Bearer token | 204，标记一条已读（别人的和不存在的都是 404） |
| PUT | `/notifications/read?up_to=` | Bearer token | 204，ID 不超过 `up_to` 的未读通知全部标记已读 |
| GET | `/notifications/stream` | Bearer token（要 Redis） | 200，SSE 推送连接：先写 `: connected`，有新通知写 `event: notification`，每 25 秒一行心跳 |
| GET | `/healthz` | 无 | 200，`{"status":"ok"}`：进程活着，不查任何依赖 |
| GET | `/readyz` | 无 | 200，`{"status":"ok"}`：接新请求；正在停机时 503，`{"status":"draining"}`。网关每秒问一次，不查 MySQL |
| GET | `/healthz/mysql` | 无 | 200，`{"status":"ok"}`；1 秒内 ping 不通 MySQL 时 503，`{"status":"not_ready"}`。给人和监控看 |

### 注册

```json
{"username":"alice","password":"example-password-123"}
```

用户名不能为空，密码长度为 8～72 字节。数据库用户名列长度为 32 个字符，但当前 handler 尚未主动检查用户名长度；超过表约束可能返回 500。用户名是否重复由 MySQL 唯一约束判断。成功示例（ID 由数据库分配）：

```json
{"id":1,"username":"alice"}
```

参数错误返回 400；重复用户名返回 409 和 `{"error":"用户名已经存在"}`；其他存储或内部处理错误返回 500。

### 登录

发送与注册相同形状的 JSON，使用已注册的账号密码。成功响应：

```json
{"id":1,"username":"alice","token":"<server-issued-token>"}
```

JSON 格式错误或缺少用户名/密码返回 400。用户不存在或密码校验失败返回 401 和 `{"error":"用户名或密码错误"}`。数据库查询或 token 签发失败返回 500。成功时还会设置 refresh token 的 Cookie `gostream_refresh`（见[开发记录](docs/learning/16_development_log.md)的“登录会话：刷新与撤销”）；会话存储（Redis）不可用时返回 503 和 `{"error":"登录服务暂时不可用，请稍后再试"}`。

### 当前用户

请求头：

```http
Authorization: Bearer <server-issued-token>
```

不需要请求体，也不接受客户端提供的用户 ID 来决定查询谁。中间件验证 token 后取出用户 ID，handler 根据该 ID 查询 MySQL。

Postman 中选择 **Authorization → Bearer Token**，只粘贴 token，不添加双引号或 `Bearer ` 前缀。不要选择需要填写 Secret 的 **JWT Bearer**，那是由 Postman 生成 JWT 的功能。

token 缺失、格式不正确、签名校验失败或过期返回 401；token 所属的会话已经结束（退出登录、被注销或过期）或 token 不带会话 ID 时也返回 401；数据库中的当前用户已不存在也返回 401；查询失败或请求内部身份信息异常返回 500。成功只返回 ID 和用户名，不返回密码或哈希。

### 视频元数据

发布使用 JSON：

```json
{"title":"示例视频","play_url":"/media/videos/<上传返回的文件名>.mp4","cover_url":"/cover.svg"}
```

作者 ID 从已验证的 token 获取。标题和地址去除首尾空白后不能为空，标题最多 100 个 Unicode 字符，两项地址分别最多 1024 个字符。视频地址必须使用本站上传接口返回的 `/media/videos/<文件名>` 路径。后端查询 `uploads`，同时匹配文件名、当前用户 ID 和 `file_type = video`；上传记录不存在、属于其他人或类型不匹配时返回 403。外部地址和异常路径返回 400，无有效 token 返回 401，数据库异常返回 500。文件内容是否完整可播放仍不由该校验保证。

详情示例：`GET /videos/1`。ID 非法或为 0 返回 400，不存在返回 404，数据库错误返回 500。成功返回 `id`、`author_id`、`title`、`play_url`、`cover_url`、`created_at`。

最新视频流：`GET /feed?limit=10`；继续加载时将响应的 `next_cursor` 原样作为 `cursor` 查询参数传回（通过 URL 参数工具编码）。按 `created_at DESC, id DESC` 排序；limit 不传或为 0 时默认 10，大于 50 时按 50 处理，负数或格式错误返回 400。响应包含 `videos`、`next_cursor`、`has_more`，没有更多数据时游标为空，空列表为 `[]`。非法游标返回 400 和 `INVALID_CURSOR`；数据库错误返回 500 和 `INTERNAL_ERROR`。游客可访问。刷新时清除游标；分页位置不代表用户实际观看进度。

Feed 游标签名使用独立的 `GOSTREAM_FEED_CURSOR_SECRET`，至少 32 字节，采用密码学随机源生成，与 JWT 密钥分开；部署多个实例时保持一致。密钥变化会使已有游标失效。公共页面已接入 Feed，“加载更多”追加结果，“刷新”和更改每批条数重新加载第一批；发布成功回到公共流刷新。“我的视频”仍使用独立页码分页。失败保留已有公共视频，游标失效时提示刷新，旧请求结果不能覆盖新列表。组合索引迁移和隔离执行计划验证见 [索引记录](docs/learning/05_feed_index_verification.md)。

Feed 每条视频新增 `author_name`、`like_count`、`liked`，分别表示作者名、总点赞数和当前用户是否点赞。游客可查看作者和总数，`liked=false`；携带 token 时必须验证，错误凭证返回 401。非空批次共 3 次数据库读取：视频、批量作者、批量点赞数；空批次仅查询视频。点赞数读 `video_stats`，由 worker 在点赞、取消点赞以后重新数出来，正常情况下晚一两秒；`liked` 直接查点赞记录，总是准的。个人状态不允许进入共享 HTTP 缓存。前端登录/退出时刷新列表，卡片展示作者、计数及已点赞标记。实现和测试证据见 [批量补全说明](docs/learning/06_feed_metadata.md)。

`node scripts/web_feed_test.cjs` 使用模拟 DOM/API 验证游标传递、刷新、追加、失败重试、模式切换、退出登录和请求竞态；`node scripts/web_publish_test.cjs` 同时验证发布后刷新公共流。它们不替代实际浏览器的布局与播放验收。

列表示例：`GET /videos?page=1&page_size=5`。默认页码 1、每页 10 条；页码范围 1～10000，每页范围 1～100，非法参数返回 400。偏移量为 `(page-1)*page_size`。响应包含 `page`、`page_size`、`videos`；没有记录时 `videos` 为 `[]`。列表按 `id DESC` 排序；并发新增或删除时，OFFSET 分页仍可能发生偏移。

删除示例：`DELETE /videos/1`。SQL 同时匹配视频 ID 和当前用户 ID。ID 非法返回 400，无有效 token 返回 401，没有匹配到属于自己的记录返回 404，删除成功返回 204 且无响应体，数据库错误返回 500。当前只删除元数据，不涉及文件清理。

### 上传与文件访问

`POST /uploads/videos` 使用 multipart/form-data，文件字段名必须是 `file`。缺少文件/空文件返回 400，文件超过 100 MiB 返回 413，非 MP4 后缀或文件头未识别为 `video/mp4` 返回 415，无有效登录返回 401，存储失败返回 500。文件头识别不保证视频完整或可播放。服务器另将整个请求体限制为 101 MiB，超限请求可能在 handler 之前被框架拒绝。

成功响应包含 `filename`、`saved_name`、`size`（字节）和 `play_url`（`/media/videos/<随机文件名>.mp4`）。磁盘目录为 `uploads/videos/`，不纳入 Git；用对象存储时放进桶里，名字是 `videos/<随机文件名>.mp4`。文件保存使用随机文件名并拒绝覆盖已有文件，保存失败时尝试清理不完整文件。保存成功后，写入 `uploads(user_id, saved_name, file_type)`，视频类型为 `video`；上传记录写入失败时返回 500，并尝试删除本次保存的文件。

媒体路由显式剥离 `/media/videos` 两段路径后访问该目录，不生成目录索引。普通 GET 返回完整文件，HEAD 返回头信息；有效字节范围请求返回 206，不存在文件返回 404。文件访问不要求登录。

大文件的分片上传在 M5 里分四步实现：第一步的上传会话见[开发记录](docs/learning/16_development_log.md)的“分片上传会话（M5 第一步）”，第二步见[开发记录](docs/learning/16_development_log.md)的“上传分片和取消（M5 第二步）”，第三步见[开发记录](docs/learning/16_development_log.md)的“合并与页面上的分片上传（M5 第三步）”，第四步见[开发记录](docs/learning/16_development_log.md)的“遗留分片的清理（M5 第四步）”。发布页现在先用分片上传；服务端没有分片上传时，才用上面的 `POST /uploads/videos` 一次传完。用对象存储时，分片由页面直接传给存储，见[多个 API 实例](docs/learning/28_multiple_instances.md)第 6 节。

## 测试与验证范围

测试分四层。需要外部服务的测试要设了对应的环境变量才运行，没设时自动跳过：

| 层 | 依赖 | 怎么打开 | 本机 | CI（`.github/workflows/ci.yml`） |
| --- | --- | --- | --- | --- |
| 单元测试 | 无：假的依赖、miniredis、临时目录、假 SQL 驱动 | 默认 | `go test ./...` | backend 任务，每次 push |
| 集成测试 | 一次性 MySQL、RabbitMQ、对象存储 | `GOSTREAM_TEST_MYSQL_DSN`、`GOSTREAM_TEST_AMQP_URL`、`GOSTREAM_TEST_S3_ENDPOINT` 和它的两个密钥 | `scripts/integration-test.sh` | integration 任务（服务容器），每次 push |
| 容器级验收 | Docker 和本地镜像 | `GOSTREAM_DOCKER_TEST=1`；`GOSTREAM_COMPOSE_TEST=1`，加 `GOSTREAM_COMPOSE_BROWSER_TEST=1` 跑真实浏览器 | 提交前手动运行 | compose 任务，push 到 main 和手动触发时 |
| 前端 | Node | 默认 | 在 `frontend` 里 `npm test`、`npm run test:e2e` | frontend 任务，每次 push |

```powershell
go test -v ./...
```

集成测试不碰项目数据库，也不读 `.env`：每个 MySQL 测试用 `internal/testutil/mysqltest` 在一次性服务器上建一个随机名字的库，导入 `scripts/schema.sql` 的全部表，测完删掉；RabbitMQ 的测试共用同一组队列，所以测试包要用 `-p 1` 依次运行。`scripts/integration-test.sh`（bash，Windows 上用 Git Bash）先起一次性的 MySQL 8.4.9、RabbitMQ 4.2 和 SeaweedFS 4.59 容器（不挂卷、随机端口、只监听 127.0.0.1），跑完无论成败都删掉；参数原样交给 `go test`：

```bash
scripts/integration-test.sh
```

```bash
scripts/integration-test.sh -run Feed -v ./cmd/server/
```

也可以自己起这几个服务、设好变量再运行 `go test -count=1 -p 1 ./...`。`GOSTREAM_TEST_MYSQL_DSN` 不带库名，例如 `root@tcp(127.0.0.1:3306)/?parseTime=true`；RabbitMQ 镜像自带的 guest 账号只能在容器内部用，要另设账号。`-race` 需要 cgo，Windows 上一般用不了，CI 在 Linux 上带着它跑。

容器级验收要先构建 `gostream-api:dev`，并在本地准备好 `mysql:8.4.9`、`redis:8-alpine`、`rabbitmq:4.2-management`、`haproxy:3.2-alpine`、`chrislusf/seaweedfs:4.59`：`TestContainerAPIIntegration` 把 API 镜像连到一个一次性 MySQL 容器，检查镜像内容、上传发布、数据库停掉又恢复和优雅退出；`TestComposeEnvironmentIntegration` 用随机项目名起整套 Compose（两个 API 实例、网关和对象存储都在），加上浏览器开关时还会用 Playwright 跑真实页面，见 [Compose 学习说明](docs/learning/12_compose_environment.md)。

默认自动测试覆盖：正确/错误密码、正确/错误 JWT 密钥、过期 token、无 token 时拦截后续处理、有效 token 时放行并传递用户 ID。默认跳过需要外部服务的测试，不启动监听端口，不需要 `.env` 或 MySQL。

上传与保存测试使用自动清理的临时目录，覆盖 14 个上传场景、落盘字节一致性、随机命名、公开 GET/HEAD、Range 及不存在文件。识别测试使用最小 MP4 文件头样本，不等同于视频解码测试。可单独运行 `go test -v ./internal/video -run '^(TestUpload|TestSaveVideo)$'`。

注册、重复注册、登录、`/me` 及视频发布、详情、列表已通过本地 Postman 手动验证；未穷尽 HTTP 参数和 token 的全部边界情况。

删除权限集成测试 `TestDeleteIntegration` 在进程内构造 HTTP 请求，连接一次性 MySQL 上它自己的库，创建两个临时账号和测试视频。联调场景覆盖评论删除及评论作者/视频作者区分、评论分页、空数组及视频隔离、发表评论、字符边界、身份防伪和评论级联清理、取消点赞及双账号、双视频隔离、点赞及联合主键去重、删除视频级联清理点赞、双账号个人列表隔离、公共列表、封面上传及类型记录、默认及本人封面发布、封面归属和地址校验、发布权限、本站路径校验、文件类型限制，以及缺少/无效 token、非法/零 ID、他人不能删除、越权尝试后记录保留、作者删除、删除后查询和重复删除。本人上传及发布也在准备测试数据时验证；数据库查询失败通过独立测试模拟。

关注关系、关注流、视频详情缓存、最新流时间线、登录会话、事件发件箱与通知、上传记录的过期领取、Feed 索引迁移、健康检查、整条 Gin + GORM 链路、打开连接池时设好参数（`internal/database`），以及测量程序 feedbench 的造数据、语句统计、热点视频测量的准备、清空、扫描行数和落盘统计，容量测量的准备（访客、关注和评论只加一次，每次重新登录）、每一级只算自己的请求和语句，以及对着假 API 逐级加压（到第一个撑不住的一级就停、点赞不重复、混合负载里某一类太慢也算撑不住），边发布边读的准备（发布用户只加一次、每一级现加上传记录、每次重新登录）和测完翻页比对最新的视频，这些 MySQL 测试都用上面的一次性库（缓存测试使用进程内的 miniredis，不需要真实 Redis）。投递员、RabbitMQ 发布器、消费者和 worker 的测试还要 `GOSTREAM_TEST_AMQP_URL`（`TestRelayMySQLIntegration` 和 `TestWorkerTurnsEventsIntoNotifications` 两个变量都要）。M6 第一步之前，有 10 个测试读 `.env` 里的项目数据库，Windows MySQL 停用以后一直被跳过：8 个已改成用一次性库，2 个要人工配合的工具（要先手动起服务的点赞 HTTP 测试、手动浏览器环境）已删除，它们的检查由现有的测试和 Compose 验收覆盖。

当前环境可能打印 Sonic 不支持该 Go 版本并回退到 `encoding/json` 的警告；已观察到现有测试可通过，不表示已完成依赖兼容性验证。

## 文件导航

| 文件 | 用途 |
| --- | --- |
| `cmd/server/main.go`、`instance.go` | 加载配置、设置 JSON 日志、装配数据库和 handler、注册中间件和路由、启动 Gin，以及按配置打开调试端口（`/metrics` 和 pprof）；一个实例自己身上有什么、怎么停机不丢请求在 `instance.go`（由 AI 助手直接写入） |
| `internal/health/handler.go` | 三个健康检查：接不接新请求、进程活着吗、连得上 MySQL 吗 |
| `gateway/haproxy.cfg` | 网关的配置：请求怎么分、什么时候重试、哪些请求转给对象存储，每一段旁边写了原因 |
| `internal/gateway/`、`cmd/rollout/` | 读网关的状态；发布工具：一次换一个实例，新的没问题才停旧的，有问题自动撤回（由 AI 助手直接写入） |
| `internal/objectstore/`、`cmd/copy-media/` | 对象存储的客户端（S3 协议）；把磁盘上已有的视频和封面抄进对象存储（由 AI 助手直接写入） |
| `internal/user/handler.go` | 用户接口参数解析、HTTP 响应、登录凭证签发、刷新与退出（refresh Cookie） |
| `internal/user/service.go`、`repository.go`、`errors.go` | 用户业务规则、GORM 存储及可识别错误 |
| `internal/user/model.go` | 用户模型 |
| `internal/user/password.go` | bcrypt 哈希生成和校验 |
| `internal/database/mysql.go`、`gorm.go` | 创建 MySQL 连接池、检查连接并初始化 GORM |
| `internal/httpx/http.go` | 完整请求体限制、multipart 临时文件清理和公开媒体访问 |
| `internal/httpx/timeout.go` | 请求截止时间中间件：给请求的 context 设截止时间，结束时把原来的请求放回去（用户编写；`cmd/server` 给普通请求 10 秒，推送、上传、合并和媒体文件跳过） |
| `internal/breaker/` | Redis 熔断器（用户编写）：状态机（关闭、打开、半开，`breaker.go`）和 go-redis 的 Hook（`redis.go`，新连接的初始化命令直接放行）；API 和 worker 的 Redis 客户端都装上，连续 5 次调用失败打开，5 秒后放一个调用试探，API 的状态和拒绝数在调试端口的 `/metrics` 里 |
| `internal/observe/` | 请求 ID 中间件（`requestid.go`）、给日志加 `request_id` 的 slog Handler（`handler.go`，客户端断开的请求把 ERROR 降成 WARN）、访问日志（`accesslog.go`，客户端断开的 5xx 记成 499）、panic 恢复（`recovery.go`）、HTTP 指标中间件（`metrics.go`）和调试端口的路由（`debug.go`），这六个文件由用户编写；JSON 日志器和日志级别（`logger.go`），带 Go 运行时和进程指标的指标仓库（`registry.go`），最新流时间线的两个计数器（`timeline_metrics.go`） |
| `internal/auth/jwt.go` | access token（JWT）签发和验证：带会话 ID，15 分钟有效 |
| `internal/auth/session.go` | 登录会话：Redis 与进程内存两种存储，refresh token 轮换、重复使用检测和删除 |
| `internal/auth/middleware.go` | Bearer token 鉴权中间件：验证签名后确认会话仍在，把用户 ID、会话 ID 和 token 过期时间放进上下文 |
| `internal/auth/*_test.go`、`internal/user/*_test.go` | 基础单元测试 |
| `internal/video/handler.go`、`model.go` | 视频元数据接口和模型 |
| `internal/video/delete_integration_test.go` | 连接 MySQL 的删除权限集成测试 |
| `internal/video/storage.go`、`storage_test.go` | 文件保存和测试 |
| `internal/video/upload_test.go` | 上传与公开文件读取测试 |
| `internal/video/chunk.go`、`chunk_store.go`、`chunk_files.go`、`chunk_service.go`、`chunk_handler.go` | 分片上传：规则常量、三种状态、合并锁的时长、会话结构、每片的长度和合并后的文件名（`chunk.go`）；Redis 里的会话哈希、分片位图和每人没传完的会话集合，用 Lua 脚本原子地检查上限再创建、在会话还在接收时记下一片、取消时删除并空出名额，以及带令牌、会过期的合并锁（开始、完成、放开）（`chunk_store.go`）；先写临时文件、边写边算 MD5、校验后改名的分片保存，合并时的文件头判断、按序拼接和校验（`chunk_files.go`）；参数校验、生成会话 ID、只给本人查询、先写文件后标记、先删会话后删分片，合并时先写记录、再放文件、最后标完成（`chunk_service.go`）；创建、查询、上传分片、取消和合并接口（`chunk_handler.go`）；合并好的视频由 `upload_repository.go` 的 `AddMergedVideo` 写成 pending 上传记录；会话已经结束却还留在磁盘上的分片目录，由 `chunk_cleanup.go` 找出并删除（清理命令调用） |
| `internal/video/direct_upload.go`、`direct_cleanup.go`、`media_files.go` | 用对象存储时：给每一片签上传地址、合并和检查；取消没人要的分片上传；文件放在磁盘上还是对象存储里（由 AI 助手直接写入） |
| `internal/follow/` | 关注关系的 Handler、Service、Repository 及测试 |
| `internal/video/video_repository.go`、`video_cache.go`、`video_local_cache.go`、`video_notices.go`、`video_service.go` | 视频详情与删除的 MySQL 访问、Redis 缓存、进程内缓存以及 Cache-Aside 与 singleflight 规则；删除时写“不存在”标记当墓碑、回写用 SET NX，挡住删除前读到旧数据、删除后才写回的请求；发布、删除时经 Redis 通知每个实例清掉进程内缓存里的那一份（这两处由 AI 助手按你的要求直接写入） |
| `internal/feed/timeline.go` | 最新流的 Redis 时间线：按发布时间排序的 ID、公开字段、窗口哨兵；发布、删除时用 Lua 脚本增量更新，过期后整条重建，重建期间的发布和删除先记下来、写回时合并（这两处修改由 AI 助手按你的要求直接写入）；`service.go` 记录每个请求这一页从哪里来、真正执行了几次重建（`TimelineMetrics`） |
| `internal/feed/repository.go` 的 `ListFollowing`、`inbox.go`、`inboxes.go`、`fanout.go`、`inbox_repository.go` | 关注流：每个作者只取最新几个的查询；Redis 里的收件箱（读、占位、写回、推、删，用 Lua 脚本）；一页从收件箱还是从 MySQL 来、后台建收件箱；worker 处理发布、关注和心跳（这几处由 AI 助手按你的要求直接写入） |
| `internal/ratelimit/` | 固定窗口限流：Redis 计数、单机计数、Redis 故障时的降级包装和 Gin 中间件 |
| `internal/outbox/` | 事件发件箱：事件类型和内容（`events.go`），在调用方的事务里写待发送事件，一条或一批（`outbox.go`），投递员领取、发送、标记和清理，并且隔 2 秒发一条心跳（`relay.go`） |
| `internal/mq/` | RabbitMQ：声明交换机、通知队列、计数队列、点赞队列、收件箱队列和死信队列（`topology.go`），投递员用的带发布确认和 mandatory 的发布器，断线后重连（`publisher.go`），API 用的发送器：很多请求同时发、各等各的确认，连接由后台维护（`sender.go`），攒批、手动确认、拒绝进死信、原地重试的消费者（`consumer.go`） |
| `internal/video/like_op.go`、`like_repository.go`、`like_service.go`、`like_counts.go` | 点赞：一次操作和它在队列里的格式；把一批操作写进 MySQL，旧的和重复的跳过；先进队列、进不去再直接写，给每次操作一个时间；重新数点赞数和对账（这几处由 AI 助手按你的要求直接写入） |
| `internal/notification/` | 通知：事件转换成通知、列表条目和分页结构（`notification.go`），读写 `notifications` 表并翻译数据库错误（`repository.go`），处理事件、分页和已读（`service.go`），列表、未读数、已读接口（`handler.go`），按用户登记推送连接、提示合并、关闭时结束所有连接的 Hub（`hub.go`），SSE 推送连接（`stream.go`），经 Redis 发布订阅传“有新通知”的提示（`signal.go`），提示发不出去时记下接收者、每秒补发一轮（`retry.go`，worker 用；按分工该由用户写，这个文件用户让 AI 助手直接写入） |
| `cmd/worker/` | 后台进程：读取 worker 配置（`internal/config/worker.go`），同时运行点赞消费者（`likes.go`）、发件箱投递员、通知消费者、计数消费者（`like_counts.go`）和收件箱消费者（`feed_inbox.go`），写好通知后经 Redis 提示 API（可选，发不出去的提示在 Redis 恢复后补发），收到 SIGTERM 后退出 |
| `frontend/` | Vue/TS 源码、状态、路由、Vite 构建和前端测试；分片上传在 `src/lib/chunked-upload.ts` |
| `web/dist/` | 可重建的前端产物，Git 忽略；旧 web 文件仅作迁移对照 |
| `internal/httpx/web.go`、`assets.go` | 只提供构建产物，未知 API 保持 404；各个版本的页面文件存在 Redis 里，新旧版本同时在线时互相都给得出来 |
| `.github/workflows/ci.yml` | 四个任务：backend（格式、vet、race、编译）、frontend（检查、构建、浏览器夹具回归）、integration（一次性 MySQL、RabbitMQ 和对象存储上的全部 Go 测试）、compose（镜像、容器和整套 Compose 加真实浏览器，只在 main 和手动触发时） |
| `scripts/schema.sql` | 数据库初始建表脚本 |
| `scripts/integration-test.sh`、`start-test-storage.sh` | 本机起一次性 MySQL、RabbitMQ 和对象存储跑集成测试，跑完删掉容器；第二个只起对象存储，CI 也用它 |
| `scripts/feed-benchmark.sh`、`compose.bench.yaml`、`cmd/feedbench/` | Feed 首页缓存测量：脚本起一个隔离的 Compose 项目（`compose.bench.yaml` 多一个不配 Redis 的 API），测量期间每秒采样容器里的 TIME_WAIT，测完归类 API 日志里的错误；`feedbench` 造数据、跑各个场景、读 `/metrics` 和 MySQL 的 performance_schema、按错误内容归类失败、输出 Markdown 报告到 `bench-results/`（Git 忽略） |
| `scripts/hot-benchmark.sh`、`cmd/feedbench/` 的 `hot`、`drain` | 热点视频测量：脚本起一个隔离的 Compose 项目，宿主机约每 2 秒读一次 docker stats；`feedbench hot` 加 10 万个粉丝和一个热点视频，像登录接口一样建会话、签 token，依次测读（赞从 0 到 10 万）、写（并发 16、64、256）和一分钟 10 万个赞的回放，记下每条语句扫描的行数和 CPU、行锁等待、redo 和 binlog 的落盘、连接池等待；`feedbench drain` 在启动 RabbitMQ 和 worker 以后计时通知积压，超时就按速度推算并标明。报告写到 `bench-results/hot-时间.md`（Git 忽略） |
| `scripts/capacity-benchmark.sh`、`cmd/feedbench/` 的 `ramp`、`mix` | 容量测量：脚本起一个隔离的 Compose 项目，宿主机约每 2 秒读一次 docker stats；`feedbench ramp` 加 1 万个访客（每人关注 20 个作者）和评论，像登录接口一样建会话、签 token，一次压一个接口（首页、关注流、视频详情、点赞），开环逐级加压，到第一个撑不住的一级就停，算出满足 p99 ≤ 20、100 毫秒的最大 QPS，每级记下每请求的 MySQL 时间、扫描的行、连接池等待、goroutine、内存、GC 和 CPU；`feedbench mix` 在启动 RabbitMQ 和 worker 以后把十种请求按比例混在一起逐级加压，读请求和写请求的延迟目标分开算，每级记下通知积压。报告写到 `bench-results/capacity-时间.md`（Git 忽略） |
| `scripts/churn-benchmark.sh`、`cmd/feedbench/` 的 `churn`、`churn-limits` | 边发布边读：脚本起一个隔离的 Compose 项目（只有 MySQL、Redis 和 API，`CHURN_IMAGE` 选 API 镜像，方便同样的参数比较两个版本），宿主机约每 2 秒读一次 docker stats；发布走真实的发布接口，压测程序先在 MySQL 里加好上传记录，登录用户轮流发。`feedbench churn` 固定首页每秒读的次数、逐档加大发布速度；`feedbench churn-limits` 在固定的发布速度下把首页读逐级加压、在固定的读速度下把发布逐级加压，到第一个撑不住的一级就停，算出满足 p99 ≤ 20、100 毫秒的最高一级。每一级记下时间线直接答出、等重建、回 MySQL 的次数和重建次数，测完游客翻页取最新的 500 个视频和 MySQL 逐个比对。报告写到 `bench-results/churn-时间.md`、`churn-limits-时间.md`（Git 忽略） |
| `scripts/following-benchmark.sh`、`cmd/feedbench/` 的 `following` | 关注流测量：脚本起一个隔离的 Compose 项目，五个服务都在（只有一个 API 实例；`FOLLOWING_IMAGE` 选 API 和 worker 的镜像，方便比较两个版本）；`feedbench following` 加三组读者，分别关注 20、200、1000 个作者，先一个人、再 64 个人同时打开关注流，记下每页的延迟、MySQL 读的行数和 CPU、来自收件箱的比例，再量新视频多久能看到，最后把每组的页面和 MySQL 逐个比对。报告写到 `bench-results/following-时间.md`（Git 忽略） |
| `scripts/instances-benchmark.sh`、`cmd/feedbench/` 的 `scale`、`gateway`、`upload` | 多个实例的测量，分四部分（`INSTANCES_PARTS` 选）：1、2、3 个实例（每个限 1 个 CPU）各能撑多少混合请求；经过网关和直接连实例差多少；一边压一边连着发布几次；传 1 GiB 的视频时别人的首页慢不慢，文件在 API 磁盘上和在对象存储里各测几轮。报告写到 `bench-results/instances-时间.md`（Git 忽略） |
| `scripts/timezone-experiment.sh` | 关注流为什么崩的实验：在隔离的 Compose 项目里让 1～32 个 mysql 客户端同时跑关注流的查询（还有两个对照写法），MySQL 的 `time_zone` 分别是 `SYSTEM` 和 `'+08:00'`，比较每秒能完成多少次、每次的 CPU，并核对两种设置读出的时间一样。报告写到 `bench-results/timezone-时间.md`（Git 忽略） |
| `scripts/fault-drill.sh`、`cmd/faultdrill/` | 故障演练：脚本起一个隔离的 Compose 项目、跑完删掉；`faultdrill` 在宿主机上用 `docker compose` 停掉、卡住、杀掉服务或者一个 API 实例，发布好的和坏的版本，锁表、开推送连接，期间持续发请求，检查降级和恢复、数据不丢不重，输出 Markdown 报告到 `drill-results/`（Git 忽略） |
| `internal/testutil/` | 测试辅助：进程内 HTTP 请求（`http.go`），给每个 MySQL 集成测试建一个带全部表、测完删除的临时库（`mysqltest/`） |

目录按业务和职责分包，HTTP 服务是一个程序，Compose 里跑两个一样的实例，另有后台进程 `cmd/worker`（投递员和四个消费者）和独立的手动命令（清理、抄文件、发布）。启动入口依赖 `database`、`auth`、`user`、`video`、`feed`、`follow`、`notification`、`observe`，`user` 依赖 `auth`；鉴权包不依赖用户业务包。`internal` 限制这些包供本项目内部使用。评论、点赞和上传清理使用 service/repository 分层；用户注册、登录和当前用户查询、关注关系、通知也已完成 Handler → Service → Repository 分层；视频元数据与发布等部分 GORM 数据访问仍在 Handler 中。
