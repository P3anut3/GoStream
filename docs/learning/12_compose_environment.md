# M1：Compose 开发环境

状态（2026-11-02）：四服务、SIGTERM、隔离重建及持久化测试已通过；后续 Vue 迁移与真实浏览器验收也已完成，见 [迁移记录](13_vue_migration.md)。Redis 自 M3 起用于视频详情缓存，RabbitMQ 仅完成环境准备。阶段提交已推送到 GitHub，基础 CI 首次运行通过。

更新（2026-11-13，M4 第二步）：新增 worker 服务（发件箱投递员），Compose 现为五个服务。worker 复用 `gostream-api:dev` 镜像，入口是 `/app/gostream-worker`，只注入 `GOSTREAM_DSN` 和 `GOSTREAM_AMQP_URL`，不开放端口；等 MySQL、RabbitMQ 健康后启动，运行中二者不可用时退避重试，`docker stop` 时以退出码 0 结束。本机 gostream-dev 已换新镜像并启动 worker，发件箱里已有的 4 条事件已发到通知队列。下文第 6 节的编号列表是 2026-11-02 四服务时的记录。

更新（2026-11-14，M4 第三步）：worker 同时运行通知消费者，把通知队列里的事件写进新表 notifications（008 迁移），服务数不变。gostream-dev 已经用户同意执行 008，并用 `up -d --no-build --no-deps --wait api worker` 只重建这两个容器；此前排队的 4 条消息变成作者 1 的 4 条通知，通知队列清空，死信队列为 0。

更新（2026-11-14，M4 第四步）：API 新增通知列表、未读数和已读接口，页面新增“通知”入口和通知页，服务数不变。gostream-dev 已经用户同意执行 009（只给 notifications 加 `idx_notifications_unread (recipient_id, read_at)` 索引，4 条通知不变），并同样只重建 api 和 worker；`/healthz`、`/readyz` 返回 200，不带凭证访问 `/notifications`、`/notifications/unread-count` 返回 401。

更新（2026-11-14，M4 第五步）：worker 新增 `GOSTREAM_REDIS_ADDR`、`GOSTREAM_REDIS_PASSWORD`，并等 Redis 健康后启动（写好通知后经 Redis 发布订阅提示 API）；API 新增推送连接 `GET /notifications/stream`。服务数不变，没有数据库迁移。gostream-dev 同样只重建 api 和 worker；`/healthz`、`/readyz` 返回 200，不带凭证访问 `/notifications/stream` 返回 401，Redis 频道 `gostream:notifications:v1` 有 1 个订阅者（API），通知队列和死信队列都是 0。

更新（2026-12-06，M6 第四步）：新增只给测量用的 `compose.bench.yaml`，由 `scripts/feed-benchmark.sh` 叠在 compose.yaml 上使用，日常的 dev 环境不用它。它多一个 `api-nocache` 服务：用 `extends` 继承 api 的全部设置，只是把 `GOSTREAM_REDIS_ADDR` 设成空（Feed 每次都查 MySQL），并用 `ports: !reset []` 去掉端口映射，测量程序在项目网络里访问它。它还把 MySQL 的健康检查改成用 root：compose.yaml 里的健康检查每 5 秒用 API 的账号 gostream 连一次库，会混进测量按这个账号统计的连接数和语句数。测量项目只启动 mysql、redis、api、api-nocache，不启动 worker 和 RabbitMQ（发件箱每秒查一次，也会混进统计），名字、密码和端口都随机，测完连同数据卷一起删除。

更新（2026-12-07，连接池修复）：`compose.bench.yaml` 给 api 和 api-nocache 加了四个只写名字、不写值的环境变量 `GOSTREAM_DB_MAX_OPEN_CONNS`、`GOSTREAM_DB_MAX_IDLE_CONNS`、`GOSTREAM_DB_CONN_MAX_LIFETIME`、`GOSTREAM_DB_CONN_MAX_IDLE_TIME`（用 YAML 锚点 `&pool` 写一次、`<<: *pool` 复用）。不写值的变量只在运行 Compose 的 shell 里设了时才传进容器，没设时容器里没有这个变量，API 用 `config.yaml` 的连接池设置；这样同一个镜像就能测不同的连接池设置。`compose.yaml` 没有改，dev 环境用 `config.yaml` 的默认值。

更新（2026-12-07，查询参数）：`compose.yaml` 里 api 和 worker 的 `GOSTREAM_DSN` 末尾加了 `&interpolateParams=${COMPOSE_MYSQL_INTERPOLATE_PARAMS:-true}`。`${变量:-默认值}` 是 Compose 的插值写法：变量没设或为空时用 `true`，所以 dev 环境和已有的 `.env.compose` 不用改就打开了；运行 Compose 的 shell 里设 `COMPOSE_MYSQL_INTERPOLATE_PARAMS=false` 就关掉，测量用它在同一个镜像上做对比。`api-nocache` 用 `extends` 继承 api，DSN 跟着一起变。这个变量不在 `.env.compose.example` 里，平时不用设。

更新（2026-12-16，MySQL 时区）：mysql 服务加了启动参数 `command: ["--default-time-zone=${COMPOSE_MYSQL_TIME_ZONE:-+08:00}"]`。MySQL 的 `time_zone` 默认是 SYSTEM（跟着容器的 `TZ=Asia/Shanghai`），每次换算 TIMESTAMP 都调 C 库的 `localtime_r`，里面有一把整个进程共用的锁；关注流按 `created_at` 排序，一个请求要换算约 1000 次，每秒几百个请求就抢锁崩溃（[容量测量](21_capacity_benchmark.md)第 4 节）。`+08:00` 和上海时间是同一个钟（没有夏令时），读出来的时间不变，MySQL 按固定偏移自己算，不再调 C 库。设 `COMPOSE_MYSQL_TIME_ZONE=SYSTEM` 换回原来的设置，测量用它做前后对比；`compose.bench.yaml` 不再单独设时区。gostream-dev 用 `up -d --wait mysql` 只重建了 mysql 容器（数据卷保留，api 和 worker 断线后自己重连）：前后 8 张表的行数、视频和通知的时间、`GET /feed` 返回的 JSON 都一样，`/healthz`、`/readyz` 返回 200。`TestComposeEnvironmentIntegration` 多了一项检查：全局和会话时区都是 `+08:00`，同一个本地时间在 `+08:00` 和 SYSTEM 下是同一个时刻。这个变量不在 `.env.compose.example` 里，平时不用设。

更新（2026-12-22，M7 第二步）：worker 多了一个消费者，从新队列 `gostream.like-counts` 取点赞事件，把点赞数写进新表 `video_stats`（010 迁移）；服务数不变，compose.yaml 没有改。已有的数据卷按这个顺序升级：先执行 `scripts/migrations/010_video_stats.sql`，再换 worker，最后换 api。先换 api 的话，新 API 查不到表，首页会返回 500。gostream-dev 还没有升级。

更新（2026-12-22，M7 第三步）：api 多了环境变量 `GOSTREAM_AMQP_URL`（和 worker 的一样），点赞先存进新队列 `gostream.likes` 就回复；worker 多了一个消费者，攒一批写进 MySQL。api 的 `depends_on` 里没有加 rabbitmq：连上之前、RabbitMQ 停了的时候，点赞由 api 直接写 MySQL。服务数不变。已有的数据卷按这个顺序升级：先执行 `scripts/migrations/010_video_stats.sql`（第二步的，还没执行过的话）和 `scripts/migrations/011_like_versions.sql`，再换 worker，最后换 api。先换 api 的话，新代码查不到新列，首页会返回 500。gostream-dev 还没有升级。

更新（2026-12-22，M7 第四步）：worker 又多了一个消费者，从新队列 `gostream.feed-inbox` 取事件，把新发布的视频推进粉丝在 Redis 里的收件箱；投递员隔 2 秒往这个队列发一条心跳。服务数不变，compose.yaml 没有改。已有的数据卷按这个顺序升级：先执行 `scripts/migrations/012_videos_author_created_index.sql` 和 `013_big_authors.sql`，再换 worker，最后换 api（[关注流](27_following_feed.md)第 11 节）。gostream-dev 还没有升级。

更新（2026-12-23，M7 第五步）：多了两个服务，现在是七个：网关 `gateway`（HAProxy，配置在 `gateway/haproxy.cfg`）和对象存储 `storage`（SeaweedFS，新的卷 `storage_data`）；api 默认跑两个实例（`COMPOSE_API_REPLICAS`）。为什么这么做、每一段配置在防什么，见[多个 API 实例](28_multiple_instances.md)。和以前不一样的地方：

- **19080 现在是网关的端口**，api 自己不再对外开放；网关的状态页是 `http://127.0.0.1:18404/`（`COMPOSE_GATEWAY_ADMIN_PORT`）。
- **调试端口每个实例一个**，在 16060～16069 里（`COMPOSE_API_DEBUG_PORTS`，原来的 `COMPOSE_API_DEBUG_PORT` 不再使用），`docker compose --env-file .env.compose ps api` 能看到哪个实例是哪个端口。
- **上传的文件在 `storage_data` 里**，不再写进 `uploads_data`。旧文件用镜像里的 `/app/gostream-copy-media` 抄过去，默认只看不改，加 `--execute` 才抄；`uploads_data` 还挂着，就是为了能抄。
- **`.env.compose` 多了一项** `COMPOSE_STORAGE_SECRET_KEY`：再运行一次 `scripts/init-compose-env.ps1`，它只补上缺的，已有的不动。
- **发布新版本用 `go run ./cmd/rollout`**，不再用 `up -d --build`：后者会把两个实例一起换掉。
- 停机先等 3 秒让网关发现，再最多等 60 秒让请求做完，所以 api 的 `stop_grace_period` 是 70 秒。
- 健康检查用的 `/readyz` 不再查 MySQL（[健康检查](09_health_checks.md)）。

没有数据库迁移。gostream-dev 还没有升级，第一次升级会断几秒，步骤在 28 号文档第 13 节。`TestComposeEnvironmentIntegration` 跟着改成两个实例，加真实浏览器的一遍约 2 分钟，已经通过：两个实例都分到请求；客户端自己写的 `X-Forwarded-For` 骗不过限流和日志；一个实例删掉的视频，另一个也马上不显示；没有签名、改过的分片传不上去；整套停掉再起来，传到一半的视频接着传完。

更新（2026-12-06，M6 第三步）：api 多了一个调试端口：环境变量 `GOSTREAM_DEBUG_ADDR: 0.0.0.0:6060`，端口映射 `127.0.0.1:${COMPOSE_API_DEBUG_PORT:-16060}:6060`。宿主机上 `http://127.0.0.1:16060/metrics` 是 Prometheus 格式的指标，`/debug/pprof/` 是 pprof（`go tool pprof` 可以直接读这个地址）。它只映射到 127.0.0.1，局域网里的其他机器访问不到；同一个 Compose 网络里的容器可以访问 `api:6060`，以后加 Prometheus 时靠这一点拉取。19080 上 `/metrics` 和 `/debug/pprof` 是 404。已有的 `.env.compose` 不用改，没写 `COMPOSE_API_DEBUG_PORT` 就用 16060；`init-compose-env.ps1` 新生成的文件会写上这一行。worker 没有调试端口。`TestComposeEnvironmentIntegration` 多了一项检查：用 `docker compose port api 6060` 找到随机端口（必须在 127.0.0.1 上），`/metrics` 里有前面那个 `/videos` 请求的计数、Go 运行时和进程指标，能取到 heap profile，公开端口上这两个路径是 404。

更新（2026-12-05，M6 第二步）：api 和 worker 的日志改成一行一条的 JSON（`log/slog`），还是写到标准输出，用 `docker compose --env-file .env.compose logs --no-log-prefix api` 查看；`--no-log-prefix` 去掉每行前面的容器名，剩下的每一行都能直接当 JSON 解析。每个响应都带 `X-Request-ID`，api 的日志里这个请求的访问日志和错误日志带同一个 `request_id`，用 `Select-String` 按 ID 过滤就能找到它们。健康检查每隔几秒请求一次 `/readyz`，成功的探测不记，日志不会被它刷屏。级别默认 info，compose.yaml 没有改，也没有传 `GOSTREAM_LOG_LEVEL`。`TestComposeEnvironmentIntegration` 多了一项检查：带着已知的 `X-Request-ID` 请求 `/videos`，响应头原样返回，`docker compose logs --no-log-prefix api` 里有这个请求的一行 JSON 访问日志，并且没有 `/readyz` 的记录。

更新（2026-12-05，M6 第一步）：CI 新增 compose 任务，在 push 到 main 和手动触发时运行：构建 `gostream-api:dev`，拉取 MySQL、Redis、RabbitMQ 镜像，安装 Playwright 的 Chromium，然后跑 `TestContainerAPIIntegration` 和带真实浏览器的 `TestComposeEnvironmentIntegration`，和本机提交前的验收是同一组测试。compose.yaml 没有改。

更新（2026-12-05，M5 第四步）：镜像里多了清理命令 `/app/gostream-cleanup-uploads`（和 API、worker 同一个镜像），用 `docker compose --env-file .env.compose exec api /app/gostream-cleanup-uploads` 在 api 容器里运行：环境变量和卷都和 API 一样，默认只预览，加 `--execute` 才删除。它删除过期、未发布的上传，以及会话已经结束的分片目录（`uploads_data` 卷里的 `chunks/<会话ID>/`）。服务数不变，compose.yaml 没有改，没有数据库迁移；gostream-dev 同样只重建 api 和 worker，在里面只运行了预览。

更新（2026-12-01，M5 第三步）：API 新增 `POST /uploads/sessions/:id/complete`，把分片在 `uploads_data` 卷的 `chunks/<会话ID>/` 里拼成临时文件，再改名移进同一个卷的 `videos/`（改名要求两个目录在同一个文件系统上，Compose 里正好是同一个卷）。服务数不变，没有数据库迁移，compose.yaml 没有改；镜像里的前端构建多装了 spark-md5。gostream-dev 同样只重建 api 和 worker（镜像 54a65f79aa68 → 6ff624a5c9f5）；`/healthz`、`/readyz` 返回 200，五条分片路由不带凭证返回 401，API 提供的发布页已经是分片上传的新版本，`/app/uploads` 和 `/app/uploads/videos` 在同一个设备上；Redis 里没有上传相关的键，Redis 频道仍有 1 个订阅者，通知队列和死信队列都是 0。

更新（2026-11-21，M5 第二步）：API 新增 `GOSTREAM_CHUNK_DIR: /app/uploads/chunks`，分片存在已有的 `uploads_data` 卷里（不加新卷），镜像里也建了这个目录；新增 `PUT /uploads/sessions/:id/chunks/:index`、`DELETE /uploads/sessions/:id`。服务数不变，没有数据库迁移。gostream-dev 同样只重建 api 和 worker；`/healthz`、`/readyz` 返回 200，四条分片路由不带凭证返回 401，卷里的 `/app/uploads` 属于 API 的用户 10001，`chunks/` 在第一次收到分片时建立；Redis 频道仍有 1 个订阅者，通知队列和死信队列都是 0。

更新（2026-11-21，M5 第一步）：API 新增分片上传会话 `POST /uploads/sessions`、`GET /uploads/sessions/:id`，会话存在 Redis 里。服务数不变，没有数据库迁移，compose.yaml 也没有改。gostream-dev 同样只重建 api 和 worker；`/healthz`、`/readyz` 返回 200，不带凭证访问这两个接口返回 401，API 日志显示 Redis 也用于分片上传会话；Redis 频道 `gostream:notifications:v1` 仍有 1 个订阅者，通知队列和死信队列都是 0。

本机 `gostream-dev` 开发栈已启动，四服务均 healthy；首页返回 200，`/healthz` 和 `/readyz` 均返回 ok。使用全新的开发卷，没有导入原 Windows MySQL 数据。原停止状态的 redis 容器和原本机配置保留。

## 1. 这一轮解决什么问题

以前需要分别准备数据库、启动 Go 服务，并手工确认它们使用同一组配置。现在通过根目录 `compose.yaml` 描述 API、MySQL、Redis、RabbitMQ、端口、健康检查和数据卷，让开发环境可以重复启动。

Dockerfile 负责“怎样构建 API 镜像”；Compose 负责“怎样把这些容器组合运行”。两个 API 实例是同一个程序的两份，增加容器不等于拆分业务微服务。

```mermaid
flowchart LR
    B[Windows 浏览器] -->|127.0.0.1:19080| G[网关 HAProxy :8080]
    G -->|页面、接口| API[Gin API :8080，两个实例]
    G -->|看视频、传分片| S[对象存储 :8333] --> FILES[(storage_data)]
    API -->|storage:8333 合并、删除| S
    API -->|mysql:3306| DB[(MySQL)]
    DB --> DATA[(mysql_data)]
    API -.->|redis:6379 缓存、限流、会话| R[Redis] --> RD[(redis_data)]
    API -.->|rabbitmq:5672 点赞| MQ
    W[Worker 投递员与消费者] -->|mysql:3306 批量写点赞、领取事件、写通知| DB
    W -->|rabbitmq:5672 消费点赞、发布事件、消费通知| MQ[RabbitMQ] --> MD[(rabbitmq_data)]
    W -.->|redis:6379 发布新通知提示| R
```

M3 起 API 通过 `GOSTREAM_REDIS_ADDR`、`GOSTREAM_REDIS_PASSWORD` 连接 Redis，用于缓存、限流计数和登录会话，M5 起也存分片上传会话（虚线表示运行中 Redis 故障时 API 仍可服务：读请求回源 MySQL，已登录的请求按签名放行，登录、刷新、退出和分片上传暂时返回 503，普通上传不受影响）。M4 第二步起 worker 从 MySQL 领取发件箱事件、发到 RabbitMQ，第三步起再从通知队列取回事件、写成通知。M7 第三步起 API 也连 RabbitMQ，把点赞存进去；运行中连不上时，点赞改为直接写 MySQL（所以也是虚线）。第五步起 worker 也用同一组变量连接 Redis，写好通知后往频道 `gostream:notifications:v1` 发布提示，API 订阅这个频道，再推给浏览器的推送连接；Redis 故障时通知照常写入，页面在轮询或重连时看到。

## 2. 首次启动与日常使用

在项目根目录打开 PowerShell，Docker Desktop 保持运行：

```powershell
./scripts/init-compose-env.ps1
docker compose --env-file .env.compose config --quiet
docker compose --env-file .env.compose up -d --build --wait --wait-timeout 180
docker compose --env-file .env.compose ps
```

初始化脚本生成本机 `.env.compose`，各项密码和签名密钥分别使用密码学随机源生成；文件存在时保留原设置。它已被 Git 排除，公开模板是 `.env.compose.example`。普通本机运行继续用 `.env`；两套运行方式使用不同数据库、密钥和上传目录。

`--env-file` 提供 Compose 的变量替换值，`environment` 再逐项注入容器；它不是把文件里的所有变量自动交给 Go。进程中已有的同名变量可能覆盖文件值，排查时先确认变量来源。不要把包含真实密钥的完整 `docker compose config` 输出贴到公开位置；校验语法使用 `config --quiet`。

| 用途 | Windows 访问地址 | Compose 网络内地址 |
| --- | --- | --- |
| 页面及 API（网关） | http://127.0.0.1:19080/ | gateway:8080 → api:8080、storage:8333 |
| 网关的状态页 | http://127.0.0.1:18404/ | gateway:8404 |
| 对象存储 | 不对外 | storage:8333 |
| MySQL | 127.0.0.1:13307 | mysql:3306 |
| Redis | 127.0.0.1:16379 | redis:6379 |
| RabbitMQ AMQP | 127.0.0.1:15673 | rabbitmq:5672 |
| RabbitMQ 管理页面 | http://127.0.0.1:15674/ | rabbitmq:15672 |

端口可在 `.env.compose` 修改。主机端口只绑定 127.0.0.1，用于本机学习。RabbitMQ 默认用户名是 `gostream`，密码在该文件的 `COMPOSE_RABBITMQ_PASSWORD`；MySQL 应用账号也是 `gostream`。

停止并保留容器：

```powershell
docker compose --env-file .env.compose stop
```

移除容器和项目网络，但保留命名数据卷：

```powershell
docker compose --env-file .env.compose down
```

再次使用 `up -d --wait` 启动。修改 Go 源码后用 `go run ./cmd/rollout` 发布新版本：构建镜像，再一次换一个实例，期间页面一直能用；修改源码不会自动更新已经构建的镜像。

## 3. 为什么地址是 mysql:3306

`"127.0.0.1:13307:3306"` 表示“把 Windows 的 13307 转发到 MySQL 容器的 3306”。API 容器通过 Compose 网络中的服务名 `mysql` 找到 MySQL，直接使用容器端口 3306。

API 容器里的 `127.0.0.1` 是 API 容器自己，并不是 Windows，也不是 MySQL 容器。因此 Compose 给 Go 的 DSN 使用 `@tcp(mysql:3306)`，不能照搬本机运行的 `@tcp(127.0.0.1:13306)`。依据：[Compose 网络与服务名解析](https://docs.docker.com/compose/how-tos/networking/)。

## 4. 初始化与健康检查

新建 MySQL 数据卷第一次启动时，官方镜像执行只读挂载的 `scripts/schema.sql`，创建全部业务表（当前十张，含 006 的 follows、007 的 outbox_events、008 的 notifications、010 的 video_stats 和 013 的 big_authors）。复用已有数据库卷时不会重新执行初始化脚本；以后表结构改变仍需要显式执行迁移，不能只改 schema 后重启。

MySQL 健康检查使用应用账号连接数据库，并确认 users 表可查询。API 的 `depends_on: mysql: condition: service_healthy` 等待这个条件满足后启动；API 自身使用 `/readyz` 做健康检查（2026-12-23 起它不查 MySQL，只说接不接新请求）。Redis 通过带密码的 PING 检查，RabbitMQ 检查节点运行状态。

API 启动前等待 MySQL 和 Redis 健康。Redis 只是缓存：运行中故障时 API 降级到 MySQL，`/readyz` 也不检查 Redis；RabbitMQ 不是 API 的依赖，不应阻止 API 启动；worker 才依赖它，等 MySQL、RabbitMQ 和 Redis（第五步起）都健康后启动，worker 自己没有健康检查。`depends_on` 处理启动顺序；它不等于运行时自动修复，也不会因为容器变为 unhealthy 就自动重启它。`restart: unless-stopped` 处理进程退出后的重启。依据：[Compose 启动顺序](https://docs.docker.com/compose/how-tos/startup-order/)。

## 5. 数据为什么能保留

| 卷 | 挂载位置 | 保存什么 |
| --- | --- | --- |
| mysql_data | MySQL /var/lib/mysql | 账号、作品、上传记录、点赞、评论 |
| storage_data | 对象存储 /data | 视频、封面和还没合并的分片（2026-12-23 起） |
| uploads_data | API /app/uploads | 2026-12-23 以前的文件，抄进对象存储以后就用不到了。当时放的是视频和封面文件，M5 第二步起还有还没合并的分片（`chunks/`）；第三步起合并好的视频从 `chunks/` 改名移进 `videos/`；第四步起，会话已经结束的分片目录由 api 容器里的清理命令删除 |
| redis_data | Redis /data | 启用 AOF 后的数据 |
| rabbitmq_data | RabbitMQ /var/lib/rabbitmq | 节点、持久队列及消息等数据 |

默认项目名为 `gostream-dev`，实际卷名加此前缀，例如 `gostream-dev_mysql_data`。卷独立于容器生命周期；普通 `down` 后再 `up` 会复用。`down -v` 会删除本项目的数据卷，不是日常重启命令。修改项目名会选择另一组资源；持久化也不等于备份。依据：[Docker 数据卷](https://docs.docker.com/engine/storage/volumes/)。

API 以 UID/GID 10001 运行；镜像预先准备上传目录并授予权限，新命名卷初始化后已验证普通用户能上传。RabbitMQ 使用固定 hostname，避免重建时节点名变化导致数据目录不一致。持久化队列配合持久化消息才能验证消息跨重建保留，不能只挂载一个卷就认为所有消息必然可靠。

MySQL/RabbitMQ 初始化凭证主要在空数据目录时生效。已有卷后，只改 `.env.compose` 密码不等于修改数据库或 Broker 中已有账号的密码；应在服务内修改账号并同步应用配置。

## 6. 已执行的测试与边界

测试源码：`cmd/server/container_integration_test.go`、`cmd/server/compose_integration_test.go`。本轮 API 镜像为 `gostream-api:dev`，包含学习者已加入的 `syscall.SIGTERM`；默认 `docker stop` 退出码为 0。尚未模拟长时间请求的排空行为。

Compose 测试使用随机项目名、独立随机凭证、随机本机端口和独立卷，不读取 `.env` 或 `.env.compose`：

1. 四服务 healthy，首页与两个健康端点可访问。
2. 注册、登录、上传视频、发布作品和读取文件通过。
3. Redis 拒绝无密码请求，认证后可写入；RabbitMQ 可声明持久化交换机/队列并投递持久化消息。
4. 默认 SIGTERM 停止 API 正常退出，普通 down 后四个卷仍在。
5. 重建全部容器后，原 JWT/账号、作品记录、上传文件、Redis 值和 RabbitMQ 消息均保留。
6. 最终只删除本次测试项目的容器、网络和卷，开发环境数据不参与清理。

显式测试结果：`TestContainerAPIIntegration` PASS（约 25 秒），`TestComposeEnvironmentIntegration` PASS（约 48 秒）；`go test ./...`、`go vet ./...` 通过。时间仅为本机本轮运行记录，不是性能结论。

M4 第二步（2026-11-13）扩展了 Compose 测试：确认 worker 在运行；第二个账号点赞后，等发件箱没有待发事件，再用管理 API 查看通知队列，找到这次点赞的 `like.created` 消息（查看后放回队列，最多查看两次，因为每次查看都计入仲裁队列的投递次数上限）；默认 SIGTERM 停止 worker，退出码为 0；重建全部容器后这条消息仍在队列里。本轮 `TestComposeEnvironmentIntegration` 通过。（第三步起改为下面的检查。）

M4 第三步（2026-11-14）把这部分改为检查通知：第二个账号点赞后，等作者有了这条点赞通知、发件箱没有待发事件、通知队列清空（用容器里的 `rabbitmqctl list_queues` 计数，不取消息），并确认死信队列为空；默认 SIGTERM 停止 worker（退出码 0）后再评论一次，确认事件留在发件箱、还没有通知；重建全部容器后，点赞通知仍然只有一条，评论在 worker 重新启动后变成通知。本轮带真实浏览器的 `TestComposeEnvironmentIntegration` 通过（约 60 秒，本机记录，不是性能结论）。

M4 第四步（2026-11-14）再加上接口层面的检查：作者通过 `GET /notifications` 读到粉丝的点赞（未读），`GET /notifications/unread-count` 为 1；重建后能读到点赞和评论两条未读通知，未读数为 2。真实浏览器测试（`frontend/tests/e2e/live.spec.ts`）也加了通知：第二个账号点赞、评论后，作者在通知页收到两条通知（评论已被删除，显示“评论已删除”），点开一条变成已读并打开视频，“全部已读”后未读数消失。本轮 `TestComposeEnvironmentIntegration` 通过（约 59 秒）。

M4 第五步（2026-11-14）再加两项推送检查：作者开着推送连接时，粉丝点赞后 20 秒内连接上出现 `event: notification`；粉丝另登录一次、打开推送连接，再直接删除 Redis 里这个会话的键，连接在下一次心跳（25 秒）时结束。真实浏览器测试中作者的页面不刷新、推送连着（`data-live="yes"`，不轮询），第二个账号点赞、评论后未读数变成 2。本轮带真实浏览器的 `TestComposeEnvironmentIntegration` 通过（约 85 秒，多出来的主要是等这一次心跳；本机记录，不是性能结论）。

M5 第一步（2026-11-21）加上分片上传会话的检查：作者连续创建 3 个会话（201），第 4 个返回 429；查询自己的会话得到 `received: []`、`state: "uploading"`，粉丝查询同一个会话得到 404；在容器里用 redis-cli 确认会话的 TTL 在 86000～86400 秒之间、作者的集合里正好 3 个；重建全部容器后这个会话还能查到（会话在 Redis 里，Redis 开了 AOF）。这样 Lua 脚本在真实 Redis 上也跑过，不只是在 miniredis 里。本轮带真实浏览器的 `TestComposeEnvironmentIntegration` 通过（约 85 秒，本机记录，不是性能结论）。

M5 第二步（2026-11-21）再加分片的检查：作者给第一个会话传最后一片（2 MiB，204），同一片带错的摘要返回 400，给第二个会话传一片长度不对的返回 400；查询显示收到了第 2 片，`docker compose exec api ls` 看到卷里只有 `2.part`、没有临时文件（API 以非 root 用户建了分片目录）；粉丝取消作者的会话得到 404，作者取消第二个会话得到 204，之后能再建一个会话。重建全部容器后，第 2 片仍然记在位图里、文件仍在卷里；作者取消这个会话后，容器里的分片目录不见了。本轮带真实浏览器的 `TestComposeEnvironmentIntegration` 通过（约 86 秒，本机记录，不是性能结论）。

M5 第三步（2026-12-01）再加合并的检查（在重建全部容器之后做，这时作者正好还剩一个名额）：作者为一个 5 MiB 加 1000 字节、开头是 MP4 文件头的文件建会话（2 片），两片都传完后合并返回 200，`saved_name` 是会话 ID 加 `.mp4`；容器里 `/app/uploads/videos/` 下有这个文件、分片目录已经删掉，播放地址返回的内容和原文件逐字节一致；Redis 里这个会话标成 `completed`，作者的集合里已经没有它；用返回的地址发布作品返回 201。再建一个声明了错误 MD5 的会话，传完唯一的一片后合并返回 400，之后查询这个会话返回 404，分片目录和视频文件都不存在。真实浏览器测试里，发布页依次发出建会话（201）、传一片（204）、合并（200），发布的地址是 `/media/videos/<32 位十六进制>.mp4`，合并出来的视频在浏览器里能播放。本轮带真实浏览器的 `TestComposeEnvironmentIntegration` 通过（约 87 秒，本机记录，不是性能结论）。

M5 第四步（2026-12-05）再加清理命令的检查（在合并检查之后）：作者的第三个上传传一片，再建一个上传传一片后直接删掉它在 Redis 里的会话和位图（模拟 24 小时到期）；在 api 容器里把刚合并好的那个上传的分片目录重新建出来（模拟合并后没删掉），另建一个没有会话、刚改动的目录和一个名字不是会话 ID 的目录，再用 `touch -d '1 hour ago'` 把前三个目录和那个不认识的目录改成一小时前。`docker compose exec api /app/gostream-cleanup-uploads` 预览列出两个残留目录（“已经合并好”和“过期或已取消”），没有列出还在上传的和刚改动的；`--execute` 输出“分片目录：删除=2 失败=0”，那两个目录没了，其他三个还在，还在上传的那个上传能接着查到已经收到的分片。本轮 `TestComposeEnvironmentIntegration` 连同真实浏览器测试通过（约 92 秒）。

准备好六个本地镜像（API、MySQL、Redis、RabbitMQ、HAProxy、SeaweedFS）后可复现 Compose 测试：

```powershell
$env:GOSTREAM_COMPOSE_TEST = '1'
try {
    go test ./cmd/server -run '^TestComposeEnvironmentIntegration$' -count=1 -v -timeout=10m
} finally {
    Remove-Item Env:GOSTREAM_COMPOSE_TEST
}
```

普通测试默认跳过 Docker 测试。Compose 测试不自动构建或拉取镜像；先构建 `gostream-api:dev` 并准备 Compose 使用的 MySQL、Redis、RabbitMQ 镜像。测试使用 RabbitMQ 管理 HTTP API 作为探针，队列计数用容器里的 rabbitmqctl 读取；GoStream 自己的 AMQP 连接都在 worker 里（第二步发布、第三步消费）。上传的是文件头识别测试字节，没有证明真实视频解码；播放能力沿用 M0 的实际浏览器验收，Compose 中可再上传真实 MP4 手动检查。

## 7. 下一步与阅读检查

Vue/TypeScript 迁移和基础 CI 配置已完成，见迁移记录；阶段提交、远端关联及 GitHub 首次 CI 运行也已于 2026-11-02 完成，M1 结束。M2 关注模块也已完成；M3 已接入 Redis；M4 第二步起 worker 向 RabbitMQ 发布事件，第三步起也消费通知队列、写成通知，第五步起经 Redis 提示 API，由 API 推给浏览器；M4 已完成。M5 第一步起 API 也在 Redis 里保存分片上传会话，第二步起分片存在 uploads 卷的 `chunks/` 下，第三步起合并好的视频从 `chunks/` 改名移进同一个卷的 `videos/`。

先尝试回答：API 为什么访问 mysql:3306，而你在 Windows 连接数据库却使用 127.0.0.1:13307？如果只删 API 容器，作品记录和视频文件分别靠什么保留？
