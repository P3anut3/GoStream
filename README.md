# GoStream

一个用于学习 Go 后端开发的短视频项目，逐个模块实现和验证。当前完成用户认证、视频元数据管理、视频及封面本地上传、文件归属校验与公开文件访问，并提供 Vue 3 + TypeScript + Pinia + Vue Router 工作台。

开发与学习的统一入口：[项目主线与阶段计划](docs/learning/00_project_roadmap.md)、[模块设计与数据流](docs/learning/04_module_design.md)。M0 核心流程见 [验收记录](docs/learning/07_m0_acceptance.md)。配置管理、健康检查、[API 镜像](docs/learning/10_container_basics.md)、[Compose 持久化](docs/learning/12_compose_environment.md)、[Vue 迁移与真实双账号浏览器验收](docs/learning/13_vue_migration.md)已完成。M1 阶段提交已推送到 GitHub，基础 CI 首次运行通过。

## 当前功能

- Gin HTTP 服务，单进程运行。
- GORM + MySQL 数据访问，用户名唯一约束。
- bcrypt 密码哈希与校验，不存储明文密码。
- HS256 JWT（access token），包含用户 ID、登录会话 ID、签发时间和 15 分钟有效期；refresh token 放在 HttpOnly Cookie 中，用于续期和退出登录。
- Bearer token 鉴权中间件：验证签名和过期时间后，还确认所属会话仍然存在，退出登录后已签发的 token 立刻失效。
- 公开健康检查：`GET /healthz` 不查数据库；`GET /readyz` 对数据库连接池执行最长 1 秒的 PingContext。成功返回 200、`{"status":"ok"}`；就绪失败返回 503、`{"status":"not_ready"}`，不返回底层错误，详见 [健康检查](docs/learning/09_health_checks.md)。
- 密码、JWT 和鉴权中间件的基础单元测试。
- 视频元数据存储、公开查询、分页查询和仅作者可删除的权限控制。
- 显式开启的 MySQL 上传、发布、个人列表与删除权限集成测试。
- JPEG/PNG 封面上传（最大 5 MiB）、预览、默认封面与归属校验。
- MP4 上传：非空、最大 100 MiB、后缀与文件头初步识别、随机文件名和本地保存。
- 本地前端：注册登录、当前用户、上传并发布、本人已上传地址发布、公共及我的视频列表、详情播放与作者删除。
- 关注关系 API：关注、取消关注和关注状态查询；关系有向、重复操作幂等、不能关注自己。视频详情页已有作者关注按钮；关注流 `GET /feed/following` 与视频库“关注”标签页只展示已关注作者的作品。
- 视频详情缓存：`GET /videos/:id` 先查进程内缓存（go-cache，5 秒），再查 Redis（Cache-Aside，可选，未配置 Redis 时直接读 MySQL）；未命中时用 singleflight 合并同一视频的并发回源，不存在的 ID 缓存 30 秒“不存在”标记；删除作品后让缓存失效，发布后清除新 ID 的标记，Redis 故障时降级到 MySQL。
- 最新流时间线缓存：`GET /feed` 先读 Redis 里最新 500 条视频的时间线（有序集合存顺序，哈希存公开字段），超出这 500 条或 Redis 故障时回源 MySQL；作者名和点赞信息每次查询。发布、删除作品后时间线整条失效，下次读取时重建。
- 限流：登录（每个 IP 每分钟 10 次）、注册（每个 IP 每小时 10 个）、刷新登录凭证（每个 IP 每分钟 30 次）以及发布、上传、评论、点赞、关注、删除等写操作（每个用户每分钟共 60 次）使用固定窗口计数，超过上限返回 429 和 `Retry-After`。计数放在 Redis 里供所有实例共用，Redis 故障或未配置时改用单机计数。
- 登录会话：refresh token 7 天滑动过期，每次刷新都换新的，已换掉的旧 token 再被使用时注销整个会话；会话存在 Redis（只存哈希），未配置 Redis 时存在本进程内存。刷新页面不用重新登录，退出登录在服务端生效。
- 事件发件箱（M4 第一步）：点赞和评论成功时，在同一个 MySQL 事务里往 `outbox_events` 写一条待发送事件（`like.created`、`comment.created`，只存 ID）；重复点赞、给自己的视频点赞或评论都不写。事件先存在发件箱里，再由投递员发到 RabbitMQ（见下一条）。
- 投递员 worker（M4 第二步）：独立进程 `cmd/worker` 每秒用 `FOR UPDATE SKIP LOCKED` 从发件箱领一批待发送事件，发到 RabbitMQ 的 topic 交换机 `gostream.events`（routing key 是事件类型）；RabbitMQ 确认收到、且没有因为无队列接收而退回时，才填上 `published_at`。RabbitMQ 不可用时事件留在发件箱，退避重试后自动补发；每小时删除发出满 7 天的事件。事件发到通知队列 `gostream.notifications`，再由消费者写成通知（见下一条）。
- 通知消费者（M4 第三步）：worker 里的第二个任务从 `gostream.notifications` 取消息，把点赞、评论事件写成视频作者的通知（`notifications` 表，008 迁移），数据库提交后才确认（ACK）。同一事件只留一条通知（唯一键去重），视频已经删除的事件不写；事件本身有问题的消息直接进死信队列，数据库暂时不可用时原地等待、重试同一条，不退回队列。作者在通知页查看（见下一条）。
- 通知列表与已读（M4 第四步）：侧栏“通知”显示未读数（有新通知时由服务端推送，见下一条），通知页从新到旧列出谁赞了、评论了你的哪个视频（评论被删除时显示“评论已删除”），按游标加载更多；点一条通知会标记已读并打开视频，“全部已读”只标页面上已经显示的通知。`GET /notifications`、`GET /notifications/unread-count`、`PUT /notifications/:id/read`、`PUT /notifications/read?up_to=` 都要登录，每个人只能看到、改动自己的通知。
- 实时提醒（M4 第五步）：登录后页面保持一条推送连接 `GET /notifications/stream`（SSE，用 fetch 带上 Authorization 读取）。worker 写好通知后经 Redis 发布订阅告诉 API，API 在这个作者的推送连接上写一行提示，页面收到后重新查未读数；通知页已经打开时提示“有新通知，点击刷新”。推送只是提示，通知以数据库为准；推送断开、页面在后台或 API 没有配置 Redis 时，页面退回每 60 秒查一次。
- 分片上传（M5）：`POST /uploads/sessions` 用文件名、大小和 MD5 创建上传会话，分片大小（5 MiB）和片数由服务端决定；会话绑定当前用户，从创建起 24 小时后过期，每人最多 3 个没传完的上传。`PUT /uploads/sessions/:id/chunks/:index` 上传一片（校验长度和 MD5，先写临时文件再改名，同一片重传结果一样），`GET /uploads/sessions/:id` 查询已经收到的分片，页面刷新后靠它续传，`DELETE /uploads/sessions/:id` 取消上传并空出名额，`POST /uploads/sessions/:id/complete` 把分片按顺序合并成视频（校验大小、MD5 和 MP4 文件头；同时到达的合并只做一次，再调用一次返回同样的结果），之后和普通上传一样发布。发布页用 spark-md5 算摘要、3 片同时上传、显示进度，刷新后重新选同一个文件只传缺的分片，也可以取消。会话存在 Redis 里，分片存在 `uploads/chunks`；API 没有配置 Redis 时不提供分片上传，页面退回普通上传（100 MiB 以内）。取消、过期或合并后没删掉的分片目录，由清理命令 `cmd/cleanup-uploads` 删除（第四步）。

当前已迁移到 Gin 1.11.0 + GORM 1.31.1（MySQL 驱动 1.6.0）。阅读变化见 [迁移指南](docs/learning/02_gin_gorm_migration.md)。已通过 go-redis 接入 Redis（视频详情与最新流缓存、限流计数、登录会话、worker 发给 API 的新通知提示，以及分片上传会话）；已通过 amqp091-go 接入 RabbitMQ（worker 进程发送发件箱事件，并消费通知队列写成通知）；API 仍为单进程模块化应用，另有独立的 worker 进程。

## Compose 快速启动

Docker Desktop 运行后，在项目根目录执行：

```powershell
./scripts/init-compose-env.ps1
docker compose --env-file .env.compose up -d --build --wait --wait-timeout 180
```

访问 `http://127.0.0.1:19080/`；RabbitMQ 管理页面为 `http://127.0.0.1:15674/`，账号 `gostream`、密码在本机忽略文件 `.env.compose`。API 的调试端口在 `http://127.0.0.1:16060/metrics`（指标）和 `/debug/pprof/`（pprof），只对本机开放。初始化脚本不会覆盖已有文件。Compose 共五个服务：api、worker（发件箱投递员，和 api 用同一个镜像，入口是 `/app/gostream-worker`，不对外开放端口）、mysql、redis、rabbitmq。

这套环境使用独立数据库和上传卷，不会自动导入 Windows MySQL 的旧账号、作品和本机 uploads 文件。普通 `docker compose --env-file .env.compose down` 保留数据；`down -v` 会删除卷。端口、服务名、初始化规则和测试方法见 [Compose 学习说明](docs/learning/12_compose_environment.md)。下面的“环境与启动”是直接在本机运行 Go 的另一种方式。

## 手动清理过期上传

已有数据库先执行一次 `scripts/migrations/004_upload_status.sql`；新数据库使用最新 `scripts/schema.sql`。发布时通过事务锁定视频及可选封面的上传记录，创建视频并将上传状态更新为 `published`。清理只领取已过期、未被视频引用的 `pending` 记录，将其标记为 `deleting` 后删除文件，再删除上传记录。失败保留 `deleting` 以便下次重试。M5 第四步起，命令还删除分片上传留下的分片目录：会话在 Redis 里已经不存在或已经合并好、目录 10 分钟内没有改动的才删，需要配置 Redis，没配时跳过（见下文“遗留分片的清理（M5 第四步）”）。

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

当前开发环境为 Windows、Go 1.27.1、MySQL 8.4.9。`go.mod` 声明 Go 1.27.1；尚未验证其他环境组合。MySQL 地址和端口可通过配置修改，本地学习实例使用 `127.0.0.1:13306`。

### 1. 初始化数据库

在仓库根目录打开 PowerShell，登录 MySQL：

```powershell
mysql -h 127.0.0.1 -P 13306 -u root -p
```

进入 MySQL 客户端后执行，绝对路径请根据自己的项目位置调整：

```sql
SOURCE D:/code/Golang/GoStream/scripts/schema.sql;
```

脚本创建 `gostream` 数据库和 `users`、`videos`、`uploads`、`video_likes`、`video_comments` 表，不删除已有数据。`IF NOT EXISTS` 不会更新已有表的结构；它是初始建表脚本，不是数据库迁移系统。应用本身不会自动建表。视频作者外键关联 `users.id`，有视频记录的用户不能直接删除。

### 2. 配置本地环境

在仓库根目录执行一次：

```powershell
Copy-Item .env.example .env
```

如果已有 `.env`，不要重复复制覆盖。编辑 `.env`：

```dotenv
GOSTREAM_DSN="root:YOUR_PASSWORD@tcp(127.0.0.1:13306)/gostream?charset=utf8mb4&parseTime=true&loc=Local&interpolateParams=true"
JWT_SECRET=REPLACE_WITH_A_RANDOM_SECRET_AT_LEAST_32_BYTES
GOSTREAM_FEED_CURSOR_SECRET=REPLACE_WITH_A_DIFFERENT_RANDOM_SECRET_AT_LEAST_32_BYTES
```

DSN 里的 `interpolateParams=true` 让驱动把查询的参数转义后拼进 SQL，一次发出去；不加时每条带参数的查询要在 MySQL 上准备、执行、关闭，多等一次回复。它要求 `charset=utf8mb4` 这类安全的字符集（GBK、Big5 等会被驱动拒绝）。已有的 `.env` 没有它也能用，只是慢一点。Compose 里默认打开，见“查询参数和细桶（M6 第四步的后续）”。

可选：设置 `GOSTREAM_REDIS_ADDR`（例如 `127.0.0.1:16379`）和 `GOSTREAM_REDIS_PASSWORD` 启用 Redis：缓存、所有实例共用的限流计数和登录会话。不设置时缓存关闭、直接读写 MySQL，限流计数和登录会话只存在本进程内存（API 重启后需要重新登录）。Compose 中的 API 已配置为 `redis:6379`，密码取自 `.env.compose`。

可选：`GOSTREAM_SECURE_COOKIE` 决定 refresh token 的 Cookie 是否带 `Secure`（只通过 HTTPS 发送），只能是 `true`、`false` 或不设置（等同 `false`），其他值启动时报错。本机通过 http 访问时保持默认；部署到 HTTPS 时必须设为 `true`。

可选：`GOSTREAM_LOG_LEVEL` 设日志级别，可以是 `debug`、`info`、`warn`、`error`（大小写都行），不设置等同 `info`，写错时启动报错。API 和 worker 都读它；Compose 没有传这个变量，用默认的 `info`。日志格式见“请求 ID 与结构化日志（M6 第二步）”。

可选：`GOSTREAM_DEBUG_ADDR` 打开 API 的调试端口（`/metrics` 和 `/debug/pprof`），本机用 `127.0.0.1:6060`；不设置就不开。它会暴露进程内部的情况，只能监听在本机或受信任的网络上。格式不对、端口和 HTTP 端口相同或端口被占用时启动失败。Compose 里已经打开，只映射到宿主机的 `127.0.0.1:16060`。用法见“指标与 pprof（M6 第三步）”。

可选：数据库连接池的四个参数，不设置时用 `config.yaml` 的 `database` 一节（最多 50 个连接、留 50 个空闲、3 分钟换新、空闲 1 分钟关闭）：`GOSTREAM_DB_MAX_OPEN_CONNS`（0 表示不限）、`GOSTREAM_DB_MAX_IDLE_CONNS`（至少 1，不能比上一项多）、`GOSTREAM_DB_CONN_MAX_LIFETIME` 和 `GOSTREAM_DB_CONN_MAX_IDLE_TIME`（时长，比如 `3m`、`90s`，0 表示不限）。写错时启动失败。API 和清理命令都读；worker 用自己固定的小连接池。为什么要设见“数据库连接池（M6 第四步的后续）”。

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
debug:
  addr: ""
storage:
  video_dir: "uploads/videos"
  cover_dir: "uploads/covers"
  chunk_dir: "uploads/chunks"
database:
  max_open_conns: 50
  max_idle_conns: 50
  conn_max_lifetime: 3m
  conn_max_idle_time: 1m
```

`GOSTREAM_HTTP_ADDR`、`GOSTREAM_DEBUG_ADDR`、`GOSTREAM_VIDEO_DIR`、`GOSTREAM_COVER_DIR`、`GOSTREAM_CHUNK_DIR` 和四个 `GOSTREAM_DB_*` 可覆盖上述对应项，也可写入本地 `.env`。`database` 一节没写的项用代码里相同的默认值，旧的配置文件照样能用。最终配置在创建数据库连接前校验，三个目录都不能为空；密码和签名密钥只从环境变量读取。更换媒体目录不会自动迁移已有文件，HTTP 访问前缀仍为 `/media/videos`、`/media/covers`；分片目录只存还没合并的分片，没有对外访问的路由。合并好的视频从分片目录改名移进视频目录，所以这两个目录要在同一个文件系统上（Compose 里它们在同一个卷）。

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
- 点击“登录 / 注册”创建账号或登录；注册成功后尝试自动登录。access token 只保存在当前页面内存中，refresh token 放在页面脚本读不到的 HttpOnly Cookie 里：刷新页面时用它换一个新的 access token，不用重新登录；access token 快过期时也会自动续期。“退出”会删除服务端会话，之前签发的 token 立刻失效。
- 点击“发布视频”，选择小于等于 100 MiB 的 MP4，填写标题。页面先上传文件，再发布元数据；发布失败时可在同一登录会话中重试，复用已上传地址。
- 也可以切换到“使用已上传地址”，填写本人上传接口返回的 `/media/videos/…` 地址。可以选择不超过 5 MiB 的 JPEG/PNG 封面，预览或移除；不选则使用 `/cover.svg`。自动抽帧尚未实现。
- 详情中仅向当前作者显示删除按钮，删除前二次确认；最终权限仍由后端判断。删除只移除数据库记录，当前不删除文件。上传后取消发布也可能留下文件。
- 公共视频列表、详情和媒体文件是公开访问的；“我的视频”列表需要登录，未发布文件只要知道地址也可访问。页面不显示 token，也不把它写入 localStorage 或 sessionStorage。

浏览器与 API 使用同一来源。前端源码在 `frontend/src`，通过 Vite 构建到 `web/dist`，由 `httpx.RegisterWeb` 提供。页面使用 Hash 路由，例如 `/#/mine`、`/#/publish`、`/#/videos/1`；后端 JSON API 仍为 `/me/videos`、`/videos`、`/videos/1`。旧 web 页面保留作学习对照，不再由当前路由或镜像提供。没有部署到云端。

## HTTP 接口

基础地址：`http://127.0.0.1:8080`。除两个文件上传接口使用 `multipart/form-data` 外，POST 请求使用 `Content-Type: application/json`，字段放在 JSON 请求体中，不放在 URL 的 Params 中。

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
| PUT | `/videos/:id/like` | Bearer token | 204，无响应体；重复点赞仍成功 |
| DELETE | `/videos/:id/like` | Bearer token | 204，无响应体；重复取消仍成功 |
| GET | `/users/:id/follow` | Bearer token | 200，`following`：当前用户是否关注目标用户 |
| PUT | `/users/:id/follow` | Bearer token | 204，无响应体；重复关注仍成功，不能关注自己 |
| DELETE | `/users/:id/follow` | Bearer token | 204，无响应体；重复取消仍成功 |
| POST | `/uploads/videos` | Bearer token | 200，原文件名、随机文件名、大小及 `play_url` |
| POST | `/uploads/covers` | Bearer token | 200，原文件名、随机文件名、大小及 `cover_url` |
| GET / HEAD | `/media/covers/:filename` | 不需要 | 封面图片内容或头信息 |
| GET/HEAD | `/media/videos/:filename` | 无 | 文件内容或元数据，支持 Range 分段读取 |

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

JSON 格式错误或缺少用户名/密码返回 400。用户不存在或密码校验失败返回 401 和 `{"error":"用户名或密码错误"}`。数据库查询或 token 签发失败返回 500。成功时还会设置 refresh token 的 Cookie `gostream_refresh`（见下文“登录会话：刷新与撤销”）；会话存储（Redis）不可用时返回 503 和 `{"error":"登录服务暂时不可用，请稍后再试"}`。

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

Feed 每条视频新增 `author_name`、`like_count`、`liked`，分别表示作者名、总点赞数和当前用户是否点赞。游客可查看作者和总数，`liked=false`；携带 token 时必须验证，错误凭证返回 401。非空批次共 3 次数据库读取：视频、批量作者、批量点赞聚合；空批次仅查询视频。个人状态不允许进入共享 HTTP 缓存。前端登录/退出时刷新列表，卡片展示作者、计数及已点赞标记。实现和测试证据见 [批量补全说明](docs/learning/06_feed_metadata.md)。

`node scripts/web_feed_test.cjs` 使用模拟 DOM/API 验证游标传递、刷新、追加、失败重试、模式切换、退出登录和请求竞态；`node scripts/web_publish_test.cjs` 同时验证发布后刷新公共流。它们不替代实际浏览器的布局与播放验收。

列表示例：`GET /videos?page=1&page_size=5`。默认页码 1、每页 10 条；页码范围 1～10000，每页范围 1～100，非法参数返回 400。偏移量为 `(page-1)*page_size`。响应包含 `page`、`page_size`、`videos`；没有记录时 `videos` 为 `[]`。列表按 `id DESC` 排序；并发新增或删除时，OFFSET 分页仍可能发生偏移。

删除示例：`DELETE /videos/1`。SQL 同时匹配视频 ID 和当前用户 ID。ID 非法返回 400，无有效 token 返回 401，没有匹配到属于自己的记录返回 404，删除成功返回 204 且无响应体，数据库错误返回 500。当前只删除元数据，不涉及文件清理。

### 上传与文件访问

`POST /uploads/videos` 使用 multipart/form-data，文件字段名必须是 `file`。缺少文件/空文件返回 400，文件超过 100 MiB 返回 413，非 MP4 后缀或文件头未识别为 `video/mp4` 返回 415，无有效登录返回 401，存储失败返回 500。文件头识别不保证视频完整或可播放。服务器另将整个请求体限制为 101 MiB，超限请求可能在 handler 之前被框架拒绝。

成功响应包含 `filename`、`saved_name`、`size`（字节）和 `play_url`（`/media/videos/<随机文件名>.mp4`）。磁盘目录为 `uploads/videos/`，不纳入 Git。文件保存使用随机文件名并拒绝覆盖已有文件，保存失败时尝试清理不完整文件。保存成功后，写入 `uploads(user_id, saved_name, file_type)`，视频类型为 `video`；上传记录写入失败时返回 500，并尝试删除本次保存的文件。

媒体路由显式剥离 `/media/videos` 两段路径后访问该目录，不生成目录索引。普通 GET 返回完整文件，HEAD 返回头信息；有效字节范围请求返回 206，不存在文件返回 404。文件访问不要求登录。

大文件的分片上传在 M5 里分四步实现：第一步的上传会话见下文“分片上传会话（M5 第一步）”，第二步见“上传分片和取消（M5 第二步）”，第三步见“合并与页面上的分片上传（M5 第三步）”，第四步见“遗留分片的清理（M5 第四步）”。发布页现在先用分片上传；服务端没有分片上传时，才用上面的 `POST /uploads/videos` 一次传完。

## 测试与验证范围

测试分四层。需要外部服务的测试要设了对应的环境变量才运行，没设时自动跳过：

| 层 | 依赖 | 怎么打开 | 本机 | CI（`.github/workflows/ci.yml`） |
| --- | --- | --- | --- | --- |
| 单元测试 | 无：假的依赖、miniredis、临时目录、假 SQL 驱动 | 默认 | `go test ./...` | backend 任务，每次 push |
| 集成测试 | 一次性 MySQL、RabbitMQ | `GOSTREAM_TEST_MYSQL_DSN`、`GOSTREAM_TEST_AMQP_URL` | `scripts/integration-test.sh` | integration 任务（服务容器），每次 push |
| 容器级验收 | Docker 和本地镜像 | `GOSTREAM_DOCKER_TEST=1`；`GOSTREAM_COMPOSE_TEST=1`，加 `GOSTREAM_COMPOSE_BROWSER_TEST=1` 跑真实浏览器 | 提交前手动运行 | compose 任务，push 到 main 和手动触发时 |
| 前端 | Node | 默认 | 在 `frontend` 里 `npm test`、`npm run test:e2e` | frontend 任务，每次 push |

```powershell
go test -v ./...
```

集成测试不碰项目数据库，也不读 `.env`：每个 MySQL 测试用 `internal/testutil/mysqltest` 在一次性服务器上建一个随机名字的库，导入 `scripts/schema.sql` 的全部表，测完删掉；RabbitMQ 的测试共用同一组队列，所以测试包要用 `-p 1` 依次运行。`scripts/integration-test.sh`（bash，Windows 上用 Git Bash）先起一次性的 MySQL 8.4.9 和 RabbitMQ 4.2 容器（不挂卷、随机端口、只监听 127.0.0.1），跑完无论成败都删掉；参数原样交给 `go test`：

```bash
scripts/integration-test.sh
```

```bash
scripts/integration-test.sh -run Feed -v ./cmd/server/
```

也可以自己起这两个服务、设好两个变量再运行 `go test -count=1 -p 1 ./...`。`GOSTREAM_TEST_MYSQL_DSN` 不带库名，例如 `root@tcp(127.0.0.1:3306)/?parseTime=true`；RabbitMQ 镜像自带的 guest 账号只能在容器内部用，要另设账号。`-race` 需要 cgo，Windows 上一般用不了，CI 在 Linux 上带着它跑。

容器级验收要先构建 `gostream-api:dev`，并在本地准备好 `mysql:8.4.9`、`redis:8-alpine`、`rabbitmq:4.2-management`：`TestContainerAPIIntegration` 把 API 镜像连到一个一次性 MySQL 容器，检查镜像内容、上传发布、数据库停掉又恢复和优雅退出；`TestComposeEnvironmentIntegration` 用随机项目名起整套 Compose，加上浏览器开关时还会用 Playwright 跑真实页面，见 [Compose 学习说明](docs/learning/12_compose_environment.md)。

默认自动测试覆盖：正确/错误密码、正确/错误 JWT 密钥、过期 token、无 token 时拦截后续处理、有效 token 时放行并传递用户 ID。默认跳过需要外部服务的测试，不启动监听端口，不需要 `.env` 或 MySQL。

上传与保存测试使用自动清理的临时目录，覆盖 14 个上传场景、落盘字节一致性、随机命名、公开 GET/HEAD、Range 及不存在文件。识别测试使用最小 MP4 文件头样本，不等同于视频解码测试。可单独运行 `go test -v ./internal/video -run '^(TestUpload|TestSaveVideo)$'`。

注册、重复注册、登录、`/me` 及视频发布、详情、列表已通过本地 Postman 手动验证；未穷尽 HTTP 参数和 token 的全部边界情况。

删除权限集成测试 `TestDeleteIntegration` 在进程内构造 HTTP 请求，连接一次性 MySQL 上它自己的库，创建两个临时账号和测试视频。联调场景覆盖评论删除及评论作者/视频作者区分、评论分页、空数组及视频隔离、发表评论、字符边界、身份防伪和评论级联清理、取消点赞及双账号、双视频隔离、点赞及联合主键去重、删除视频级联清理点赞、双账号个人列表隔离、公共列表、封面上传及类型记录、默认及本人封面发布、封面归属和地址校验、发布权限、本站路径校验、文件类型限制，以及缺少/无效 token、非法/零 ID、他人不能删除、越权尝试后记录保留、作者删除、删除后查询和重复删除。本人上传及发布也在准备测试数据时验证；数据库查询失败通过独立测试模拟。

关注关系、关注流、视频详情缓存、最新流时间线、登录会话、事件发件箱与通知、上传记录的过期领取、Feed 索引迁移、健康检查、整条 Gin + GORM 链路、打开连接池时设好参数（`internal/database`），以及测量程序 feedbench 的造数据和语句统计，这些 MySQL 测试都用上面的一次性库（缓存测试使用进程内的 miniredis，不需要真实 Redis）。投递员、RabbitMQ 发布器、消费者和 worker 的测试还要 `GOSTREAM_TEST_AMQP_URL`（`TestRelayMySQLIntegration` 和 `TestWorkerTurnsEventsIntoNotifications` 两个变量都要）。M6 第一步之前，有 10 个测试读 `.env` 里的项目数据库，Windows MySQL 停用以后一直被跳过：8 个已改成用一次性库，2 个要人工配合的工具（要先手动起服务的点赞 HTTP 测试、手动浏览器环境）已删除，它们的检查由现有的测试和 Compose 验收覆盖。

当前环境可能打印 Sonic 不支持该 Go 版本并回退到 `encoding/json` 的警告；已观察到现有测试可通过，不表示已完成依赖兼容性验证。

## 文件导航

| 文件 | 用途 |
| --- | --- |
| `cmd/server/main.go` | 加载配置、设置 JSON 日志、装配数据库和 handler、注册中间件和路由、启动 Gin，以及按配置打开调试端口（`/metrics` 和 pprof） |
| `internal/user/handler.go` | 用户接口参数解析、HTTP 响应、登录凭证签发、刷新与退出（refresh Cookie） |
| `internal/user/service.go`、`repository.go`、`errors.go` | 用户业务规则、GORM 存储及可识别错误 |
| `internal/user/model.go` | 用户模型 |
| `internal/user/password.go` | bcrypt 哈希生成和校验 |
| `internal/database/mysql.go`、`gorm.go` | 创建 MySQL 连接池、检查连接并初始化 GORM |
| `internal/httpx/http.go` | 完整请求体限制、multipart 临时文件清理和公开媒体访问 |
| `internal/observe/` | 请求 ID 中间件（`requestid.go`）、给日志加 `request_id` 的 slog Handler（`handler.go`）、访问日志（`accesslog.go`）、panic 恢复（`recovery.go`）、HTTP 指标中间件（`metrics.go`）和调试端口的路由（`debug.go`），这六个文件由用户编写；JSON 日志器和日志级别（`logger.go`），带 Go 运行时和进程指标的指标仓库（`registry.go`），最新流时间线的两个计数器（`timeline_metrics.go`） |
| `internal/auth/jwt.go` | access token（JWT）签发和验证：带会话 ID，15 分钟有效 |
| `internal/auth/session.go` | 登录会话：Redis 与进程内存两种存储，refresh token 轮换、重复使用检测和删除 |
| `internal/auth/middleware.go` | Bearer token 鉴权中间件：验证签名后确认会话仍在，把用户 ID、会话 ID 和 token 过期时间放进上下文 |
| `internal/auth/*_test.go`、`internal/user/*_test.go` | 基础单元测试 |
| `internal/video/handler.go`、`model.go` | 视频元数据接口和模型 |
| `internal/video/delete_integration_test.go` | 连接 MySQL 的删除权限集成测试 |
| `internal/video/storage.go`、`storage_test.go` | 文件保存和测试 |
| `internal/video/upload_test.go` | 上传与公开文件读取测试 |
| `internal/video/chunk.go`、`chunk_store.go`、`chunk_files.go`、`chunk_service.go`、`chunk_handler.go` | 分片上传：规则常量、三种状态、合并锁的时长、会话结构、每片的长度和合并后的文件名（`chunk.go`）；Redis 里的会话哈希、分片位图和每人没传完的会话集合，用 Lua 脚本原子地检查上限再创建、在会话还在接收时记下一片、取消时删除并空出名额，以及带令牌、会过期的合并锁（开始、完成、放开）（`chunk_store.go`）；先写临时文件、边写边算 MD5、校验后改名的分片保存，合并时的文件头判断、按序拼接和校验（`chunk_files.go`）；参数校验、生成会话 ID、只给本人查询、先写文件后标记、先删会话后删分片，合并时先写记录、再放文件、最后标完成（`chunk_service.go`）；创建、查询、上传分片、取消和合并接口（`chunk_handler.go`）；合并好的视频由 `upload_repository.go` 的 `AddMergedVideo` 写成 pending 上传记录；会话已经结束却还留在磁盘上的分片目录，由 `chunk_cleanup.go` 找出并删除（清理命令调用） |
| `internal/follow/` | 关注关系的 Handler、Service、Repository 及测试 |
| `internal/video/video_repository.go`、`video_cache.go`、`video_local_cache.go`、`video_service.go` | 视频详情与删除的 MySQL 访问、Redis 缓存、进程内缓存以及 Cache-Aside 与 singleflight 规则 |
| `internal/feed/timeline.go` | 最新流的 Redis 时间线：按发布时间排序的 ID、公开字段、窗口哨兵与整条重建；`service.go` 记录每个请求这一页从哪里来、真正执行了几次重建（`TimelineMetrics`） |
| `internal/ratelimit/` | 固定窗口限流：Redis 计数、单机计数、Redis 故障时的降级包装和 Gin 中间件 |
| `internal/outbox/` | 事件发件箱：事件类型和内容（`events.go`），在调用方的事务里写一行待发送事件（`outbox.go`），投递员领取、发送、标记和清理（`relay.go`） |
| `internal/mq/` | RabbitMQ：声明交换机、通知队列和死信队列（`topology.go`），带发布确认和 mandatory 的发布器，断线后重连（`publisher.go`），手动确认、拒绝进死信、原地重试的消费者（`consumer.go`） |
| `internal/notification/` | 通知：事件转换成通知、列表条目和分页结构（`notification.go`），读写 `notifications` 表并翻译数据库错误（`repository.go`），处理事件、分页和已读（`service.go`），列表、未读数、已读接口（`handler.go`），按用户登记推送连接、提示合并、关闭时结束所有连接的 Hub（`hub.go`），SSE 推送连接（`stream.go`），经 Redis 发布订阅传“有新通知”的提示（`signal.go`） |
| `cmd/worker/` | 后台进程：读取 worker 配置（`internal/config/worker.go`），同时运行发件箱投递员和通知消费者，写好通知后经 Redis 提示 API（可选），收到 SIGTERM 后退出 |
| `frontend/` | Vue/TS 源码、状态、路由、Vite 构建和前端测试；分片上传在 `src/lib/chunked-upload.ts` |
| `web/dist/` | 可重建的前端产物，Git 忽略；旧 web 文件仅作迁移对照 |
| `internal/httpx/web.go` | 只提供构建产物，未知 API 保持 404 |
| `.github/workflows/ci.yml` | 四个任务：backend（格式、vet、race、编译）、frontend（检查、构建、浏览器夹具回归）、integration（一次性 MySQL 和 RabbitMQ 服务容器上的全部 Go 测试）、compose（镜像、容器和整套 Compose 加真实浏览器，只在 main 和手动触发时） |
| `scripts/schema.sql` | 数据库初始建表脚本 |
| `scripts/integration-test.sh` | 本机起一次性 MySQL 和 RabbitMQ 跑集成测试，跑完删掉容器 |
| `scripts/feed-benchmark.sh`、`compose.bench.yaml`、`cmd/feedbench/` | Feed 首页缓存测量：脚本起一个隔离的 Compose 项目（`compose.bench.yaml` 多一个不配 Redis 的 API），测量期间每秒采样容器里的 TIME_WAIT，测完归类 API 日志里的错误；`feedbench` 造数据、跑各个场景、读 `/metrics` 和 MySQL 的 performance_schema、按错误内容归类失败、输出 Markdown 报告到 `bench-results/`（Git 忽略） |
| `internal/testutil/` | 测试辅助：进程内 HTTP 请求（`http.go`），给每个 MySQL 集成测试建一个带全部表、测完删除的临时库（`mysqltest/`） |

目录按业务和职责分包，HTTP 服务仍是一个进程，另有后台进程 `cmd/worker`（投递员和通知消费者）和独立的手动清理命令。启动入口依赖 `database`、`auth`、`user`、`video`、`feed`、`follow`、`notification`、`observe`，`user` 依赖 `auth`；鉴权包不依赖用户业务包。`internal` 限制这些包供本项目内部使用。评论、点赞和上传清理使用 service/repository 分层；用户注册、登录和当前用户查询、关注关系、通知也已完成 Handler → Service → Repository 分层；视频元数据与发布等部分 GORM 数据访问仍在 Handler 中。

## 下一阶段

M2 关注关系与关注流已完成。M3 已完成：视频详情的 Cache-Aside、本地缓存、singleflight、空值缓存、最新流时间线，登录、注册、刷新和写操作限流，以及登录凭证的刷新与撤销。M4 已完成：第一步事件发件箱（点赞、评论与事件在同一个事务里提交）、第二步投递员（`cmd/worker` 把发件箱里的事件发到 RabbitMQ）、第三步通知消费者（把通知队列里的事件写成作者的通知）、第四步通知列表与已读（接口、侧栏未读数和通知页）和第五步 SSE 实时提醒（worker 经 Redis 提示 API，页面用推送代替轮询）。M5 上传增强与恢复能力已完成：第一步分片上传会话（创建会话、查询进度）、第二步上传分片与取消上传、第三步合并与页面上的分片上传（续传、取消）和第四步遗留分片的清理（清理命令删除取消、过期或合并后没删掉的分片目录）。M6 工程交付与面试证据进行中：第一步测试分层与 CI 已完成（读 `.env` 的旧集成测试改用一次性数据库，CI 多了 integration 和 compose 两个任务，见“测试与验证范围”），第二步请求 ID 与结构化日志已完成（每个请求一个 ID，日志改成一行一条的 JSON，每个请求一行访问日志，见“请求 ID 与结构化日志（M6 第二步）”），第三步指标与 pprof 已完成（Prometheus 格式的请求数、耗时直方图和正在处理的请求数，只在本机开放的调试端口，见“指标与 pprof（M6 第三步）”），第四步 Feed 首页缓存测量已完成（时间线指标、压测程序和一次性环境里的测量脚本，实测命中、未命中、并发冷启动和吞吐，见“Feed 首页缓存测量（M6 第四步）”），测量发现的连接池问题已经修好（见“数据库连接池（M6 第四步的后续）”），另外两项（查询参数一次发出、耗时直方图细桶）也已改完（见“查询参数和细桶（M6 第四步的后续）”），之后是故障演练和交付材料；按主线分阶段实现，见项目计划。CI 在每次 push 和 PR 时由 GitHub Actions 运行，包括一次性 MySQL 和 RabbitMQ 上的集成测试；容器和 Compose 验收只在 main 和手动触发时运行（见“测试与验证范围”）。

### 上传表迁移

新环境使用 `scripts/schema.sql` 创建 `uploads` 表。已有 `video_uploads` 表的环境，在暂停服务后，对当前项目数据库执行一次 `scripts/migrations/001_generalize_uploads.sql`，随后启动新版服务。不要在已经迁移的数据库重复执行该迁移，也不要用初始建表脚本代替迁移。

迁移将 `video_uploads` 改名为 `uploads`，增加 `file_type VARCHAR(16) NOT NULL DEFAULT 'video'`；已有上传记录标记为 `video`，原有视频记录和磁盘文件不变。业务代码明确写入类型，封面上传写入 `cover`。MySQL DDL 隐式提交，不能通过普通事务回滚。已提供封面上传接口及发布时的封面归属校验，前端已支持选择、预览、移除封面，并在发布前上传图片。

### 封面上传

`POST /uploads/covers` 要求 Bearer token，使用 multipart/form-data，字段名为 `file`。支持 `.jpg`、`.jpeg`、`.png`（后缀不区分大小写），最大 5 MiB。JPEG 统一保存为 `.jpg`。通过 `image.DecodeConfig` 检查图片头格式和正尺寸，并要求与后缀匹配；不完整解码图片，也不保证所有像素数据完整或可显示。

缺少文件或空文件返回 400；超限返回 413；不支持的后缀、无效图片头或内容与后缀不匹配返回 415；无有效登录返回 401；文件保存或上传记录写入失败返回 500。数据库写入失败时尝试删除本次封面文件。

成功返回 `filename`、`saved_name`、`size` 和 `cover_url`（`/media/covers/<随机文件名>.jpg` 或 `.png`）。封面保存到 `uploads/covers/`，公开访问，不生成目录列表；数据库记录到 `uploads`，类型为 `cover`。前端发布窗口已接入封面选择及预览；发布时依次上传视频、上传可选封面、提交视频元数据。同一登录会话内失败重试会复用已上传结果；更换封面清除其缓存，切换登录清除两类上传缓存。发布时仅允许系统默认封面 `/cover.svg`，或 `/media/covers/<文件名>`：上传封面必须在 `uploads` 中同时匹配文件名、当前用户及 `file_type = cover`。没有匹配记录返回 403；外部地址、子目录、编码路径及查询或片段后缀返回 400；归属查询异常返回 500。拒绝发布不会删除文件和上传记录，已发布视频的查询和播放保持原样。

`go test -v ./internal/video -run '^TestUploadCover$'` 使用测试数据库替身，覆盖 17 个上传场景及静态图片访问、原始字节保存、失败清理；真实 MySQL 的封面上传记录验证包含在 `TestDeleteIntegration` 中。

当前 Vue 发布测试见 `frontend/tests`，通过 `npm --prefix frontend test` 和构建后的 `npm --prefix frontend run test:e2e` 运行。原 `scripts/web_publish_test.cjs` 仅用于迁移前页面，不能证明 Vue 正确。

### 本阶段页面验收

Vue 迁移已完成 Chromium 响应夹具回归和隔离 Compose 中的真实双账号验收，覆盖上传及封面、发布、MP4 解码播放、Range、Feed/个人分页、点赞评论和跨账号权限。详见 [迁移与验收记录](docs/learning/13_vue_migration.md)，不宣称所有浏览器兼容或所有编码格式可播放。

### 点赞

`PUT /videos/:id/like` 无需请求体，用户 ID 从 JWT 上下文获取。首次或重复点赞均返回 204；非法或为零的 ID 返回 400，视频不存在返回 404，无有效 token 返回 401，数据库异常返回 500。`video_likes` 使用 `(user_id, video_id)` 联合主键防止重复，删除视频时通过外键级联清理点赞。新环境使用初始建表脚本；旧环境可执行 `scripts/migrations/002_video_likes.sql`。点赞、取消及查询已接入详情窗口。从 M4 第一步起，第一次给别人的视频点赞时，会在同一个事务里写一条 `like.created` 事件（见“事件发件箱”）。

`DELETE /videos/:id/like` 只删除当前用户对指定视频的点赞，不需要请求体。首次和重复取消均返回 204；格式正确但不存在的视频 ID 同样返回 204；非法、零或负数 ID 返回 400；无有效 token 返回 401；数据库异常返回 500。双账号、双视频的真实 MySQL 测试确认，取消不会影响其他用户或当前用户对其他视频的点赞。

### 点赞状态与实际 HTTP 验证

`GET /videos/:id/like` 查询而不修改点赞：返回 `like_count`（这条视频的总点赞数）和 `liked`（当前登录用户是否点赞）。两个账号的总数相同，个人状态可以不同。视频不存在返回 404，非法或零 ID 返回 400，无有效 token 返回 401，数据库异常返回 500。GET 必须绑定 `GetLikeStatus`，不要绑定会写入记录的 `Like`。

原来要先手动启动后端、再对 `http://127.0.0.1:8080` 发请求的 `TestLikeHTTPIntegration` 已在 M6 第一步删除：它读 `.env`、直接签发不带会话的 token，现在的服务端会拒绝。它的 9 个场景都有别的测试覆盖：鉴权和非法 ID 在 `like_test.go`，查询无副作用、两个账号的总数与个人状态（包括两人都点赞时总数为 2）、重复点赞、取消及重复取消、不存在的视频在 `TestDeleteIntegration`，经过真实路由的点赞在 `TestGinGORMHTTPIntegration`。

### 前端点赞交互

打开视频详情后，登录用户会查询 `GET /videos/:id/like` 并显示数量和个人状态。未点赞时点击发送 PUT，已点赞时发送 DELETE，成功后重新 GET，以后端结果更新显示。查询失败提供重试，操作失败要求重新查询后再操作，不直接在前端增减数量。请求处理中禁用重复操作，关闭详情、切换视频或账号后忽略旧响应。访客显示登录提示，当前接口要求鉴权，因此访客不查询点赞数量。状态不会自动轮询，可点击“刷新点赞”获取其他用户操作后的结果。

运行 `node scripts/web_likes_test.cjs` 可验证模拟 DOM/API 下的完整交互、重复点击、失败重试、登录失效及旧响应隔离；不包含真实浏览器渲染验收。

### 发表评论

`POST /videos/:id/comments` 要求 Bearer token 和 JSON 请求体，如 `{"content":"拍得不错！"}`。用户 ID 来自中间件，视频 ID 来自 URL。内容去除首尾空白后必须为 1～500 个 Unicode 字符；非法 ID、JSON 或内容返回 400，未登录返回 401，视频不存在返回 404，数据库异常返回 500。成功返回 201，包含新评论的 `id`、`video_id`、`user_id`、`content`。相同用户可重复评论，每次生成独立 ID；删除视频时评论通过外键级联清理。评论别人的视频时，同一个事务里还会写一条 `comment.created` 事件；写事件失败时评论也一起回滚，返回 500 和“保存评论失败”。

初始建表脚本包含评论表；已有环境可执行 `scripts/migrations/003_video_comments.sql`。已有表不会被重复创建。默认测试检查参数、JSON、鉴权及模拟数据库异常；真实 MySQL 联调检查存储内容、独立评论 ID、500/501 中文字符边界、忽略请求体伪造身份及视频删除级联。评论列表及作者删除已实现；前端详情窗口已接入评论分页、发表和作者删除。

`GET /videos/:id/comments?page=1&page_size=10` 允许访客访问。默认第 1 页、每页 10 条，page 范围 1～10000，page_size 范围 1～100，按评论 ID 降序排列并仅查询指定视频。成功返回 `video_id`、`page`、`page_size`、`comments`；视频存在但没有评论或页码超过最后一页时返回 200 和 `[]`，视频不存在返回 404，非法参数返回 400，数据库异常返回 500。真实 MySQL 测试覆盖分页无重叠、末页不足、跨视频隔离、内容与时间字段和访客访问。

`DELETE /comments/:id` 中的 ID 是评论 ID。仅允许评论作者删除，通过 SQL 同时匹配评论 ID 和 JWT 用户 ID。成功返回 204，无响应体；不存在、不属于自己或重复删除返回 404；非法、零、负数 ID 返回 400；无有效 token 返回 401；数据库异常返回 500。视频作者不能以视频所有者身份单独删除其他用户的评论；删除整个视频时评论仍会级联清理。真实 MySQL 测试使用两个账号互相评论对方的视频，确认越权请求保留评论、作者可删除、其他评论不受影响。

### 前端评论区

详情页提供每页 5 条的公开评论列表、上一页/下一页和刷新。登录后可提交 1～500 个 Unicode 字符的评论，成功后回到第一页；失败保留输入。网络异常时先刷新确认结果再手动重试，当前没有评论提交的请求幂等键。仅对当前评论作者显示删除按钮，确认后调用后端权限校验；删掉末页唯一评论时回到上一页。评论通过 Vue 文本插值输出，不作为 HTML 解析。切换视频、离开详情或切换账号会使旧请求失效。

评论与点赞的当前前端回归位于 `frontend/tests/e2e`；真实浏览器测试由隔离 Compose 入口执行，见迁移文档。旧 `scripts/web_comments_test.cjs` 等保留为历史测试，不作为 Vue 验收证据。

### 评论与点赞的分层示例

发表评论、评论列表、删除评论，以及点赞、取消点赞、点赞状态查询均已分层。文件仍处于 `internal/video` 包，不引入额外框架。

| 文件 | 职责 |
| --- | --- |
| `comment.go` | 评论接口的身份、URL、JSON 与分页解析，将业务结果映射成 HTTP 响应 |
| `comment_service.go` | 校验评论内容，将删除未命中转为业务错误，通过存储接口创建、查询和删除评论 |
| `comment_repository.go` | 评论 SQL，视频存在性检查、分页、扫描结果、受影响行数及自增 ID |
| `like.go` | 点赞接口的身份和视频 ID 解析，以及 HTTP 响应 |
| `like_service.go` | 将重复点赞视为成功，通过存储接口执行点赞、取消和状态查询 |
| `like_repository.go` | 点赞 SQL，将 MySQL 唯一键冲突转换为业务可识别的错误 |

请求流向为 Handler → CommentService → CommentRepository → MySQL。Service 只依赖一个小的 Go interface，不依赖 Gin 或数据库连接。`cmd/server/main.go` 依次创建 SQLCommentRepository、CommentService、Handler，并把前一个对象交给后一个对象；这是依赖传递，不是发起业务请求。Handler 暂时仍持有 DB，供尚未分层的其他处理函数使用。

Service 的错误不包含 HTTP 状态码；Handler 将内容无效映射为 400、视频不存在映射为 404、存储异常映射为 500。原有请求、状态码、成功响应字段和安全错误提示保持不变。测试中的 Handler 也必须明确配置 CommentService。

`go test -v ./internal/video -run '^TestCommentServiceCreateComment$'` 不启动 HTTP、不访问 MySQL，8 个子场景通过仓储替身验证非法内容不触发存储、内容规范化、中文及 emoji 边界、错误及 context 传递。其他 Service 测试验证删除、点赞及查询行为，真实 MySQL 联调继续验证整条 HTTP → Service → Repository 链路。

### 关注关系

`internal/follow` 按 Handler → Service → Repository 分层。操作人只来自 JWT，目标用户来自路径 `:id`；请求体中的身份字段一律忽略。

- `PUT /users/:id/follow`：关注。首次和重复关注都返回 204；关注自己返回 400，目标用户不存在返回 404。
- `DELETE /users/:id/follow`：取消关注。本来没关注、目标不存在或目标是自己都返回 204，表示当前已不再关注。
- `GET /users/:id/follow`：返回 `{"following": true|false}`，带 `Cache-Control: private, no-store` 和 `Vary: Authorization`；目标用户不存在返回 404。
- 三个接口都要求 Bearer token，缺失或无效返回 401；非法、零、负数或溢出的 ID 返回 400；数据库异常返回 500，不回显内部错误。

`follows(follower_id, followee_id, created_at)` 以 `(follower_id, followee_id)` 为主键防止重复关注，`idx_follows_followee_id` 支持反向查询，两个外键指向 `users(id)`，`CHECK (follower_id <> followee_id)` 在数据库层兜底禁止自关注。新库由 `scripts/schema.sql` 创建；已有库执行一次 `scripts/migrations/006_follows.sql`。

默认测试用假驱动和仓储替身覆盖 SQL、参数顺序、错误翻译、业务规则和 25 个 HTTP 场景。设置 `GOSTREAM_TEST_MYSQL_DSN` 后，另运行 Repository 集成测试和端到端 HTTP 测试（注册登录、关注、幂等、拒绝情况、跨账号隔离、取消），运行方式见“测试与验证范围”。

详情页在作者信息下方提供关注按钮。游客点击先打开登录窗口，不发送请求；登录后用 GET 读取状态，点击发送 PUT 或 DELETE，成功后重新 GET，以后端结果更新按钮；作者本人看不到按钮；读取失败时禁用按钮并提供“重新读取关注状态”。切换视频或账号后忽略旧响应。Chromium 夹具测试覆盖这些交互和请求顺序；隔离 Compose 的真实浏览器测试验证双账号关注、返回页面后状态保持、取消关注和作者本人不显示按钮。

`GET /feed/following` 要求 Bearer token，只返回当前用户关注的作者的作品；排序、limit+1 和批量作者/点赞补全与最新流相同。游标在签名内记录流类型，最新流游标不能续读关注流，反之亦然，误用返回 400 `INVALID_CURSOR`；游标不含身份，关注者始终来自 JWT。续读按 (created_at, id) 位置进行，没有快照：翻页期间新关注的作者的旧作品可能出现在后续页，已取关作者的剩余作品不再出现。视频库的“关注”标签页需要登录，使用独立的游标，切换标签或账号时重新加载。Go 单元测试覆盖游标类型绑定、分页与错误映射；设置 `GOSTREAM_TEST_MYSQL_DSN` 后，集成和端到端测试验证筛选、同一时间边界不越界、有向关系、取关后不可见和游标不能混用；隔离 Compose 真实浏览器测试验证关注页分页、自己的作品不进入关注流以及取关后关注页为空。

### 视频详情缓存

`GET /videos/:id` 由 `VideoService` 按 Cache-Aside 读取：先查 Redis 键 `gostream:video:v1:{id}`，命中直接返回；未命中再查 MySQL，并把公开字段（id、作者、标题、播放和封面地址、发布时间）写回 Redis，过期时间为 10 分钟加 0～60 秒随机值，避免大量键同时过期。点赞数和“我是否点赞”等个人或易变数据不进入缓存。`DELETE /videos/:id` 先删数据库记录，成功后再删除缓存；删除缓存失败时只记日志，旧数据最多保留到过期（不超过 11 分钟），这是明确的失效窗口，不是强一致。Redis 读写失败一律记日志并降级到 MySQL，详情页不因缓存故障不可用；Redis 客户端使用短超时，命令和建连都不重试，就绪检查不包含 Redis。go-redis 默认建连失败会再试 5 次、每次间隔 100ms，而 `DialerRetries` 小于等于 0 都按默认处理，所以必须显式设为 1：实测 Redis 拒绝连接时，默认配置下一次缓存读取要约 400ms 才失败，设为 1 后不到 10ms。

Redis 前面还有一层进程内缓存 `LocalVideoCache`（go-cache，5 秒）。它同样实现 `VideoCache` 接口并包在 Redis 外面，Service 不知道缓存有两层；本地命中时不访问 Redis。代价是每个进程各有一份本地缓存，互不通知：某个实例删除或发布作品后，其他实例最多 5 秒内仍可能返回旧结果。

两层都未命中时，`singleflight` 按视频 ID 合并同一进程内的并发回源（防缓存击穿）：同一时刻只有一次 MySQL 查询，其余请求等待共享结果。共享查询用 `context.WithoutCancel` 保留请求上下文里的值，但不随第一个调用方取消，另有 3 秒超时；每个调用方仍可自行放弃等待。合并只在单个进程内有效，N 个实例最多同时查 N 次。

MySQL 确认视频不存在时，两层缓存都记一个“不存在”标记（Redis 中的值为 `missing`，30 秒；本地为 nil 指针），重复访问同一个不存在的 ID 不再查库（防缓存穿透）；数据库报错时不写标记。`MissingTTL` 未配置时不写标记，因为 Redis 中过期时间为 0 表示永不过期。发布作品的事务提交后会清除新 ID 的缓存，避免发布前被访问过的 ID 在发布后仍返回 404；清除必须在提交之后，否则并发读取可能把标记写回。

已知窗口：读请求刚从 MySQL 读到旧数据，随后作品被删除并清除缓存，读请求再把旧数据写回时，旧数据最多保留到 Redis 过期；某次访问查完 MySQL、尚未写标记时恰好发布了这个 ID，标记最多多挡 30 秒。两者概率都很低，由 TTL 兜底。

响应字段和状态码与接入缓存前一致。默认测试覆盖 Cache-Aside 命中与未命中、缓存读写失败降级、先删库后删缓存、Repository 的 SQL 与错误翻译（数据库故障不会被说成“不存在”）、基于 miniredis 的键、过期时间、抖动与“不存在”标记、本地缓存的命中、过期与跨实例陈旧、发布在事务提交后才清标记，以及 Redis 拒绝连接时客户端立即失败。并发测试使用 `testing/synctest`：20 个并发未命中只查一次库，第一个调用方取消后其余调用方仍拿到结果。`TestVideoDetailCacheHTTPIntegration` 用两个路由模拟两个 API 实例，共享 MySQL 和 miniredis，验证本地命中既不查库也不访问 Redis、另一个实例从 Redis 命中、删除后失效并写入“不存在”标记、Redis 停机降级与恢复后回填、发布后新作品立即可见。没有进行压测，不给出命中率或性能提升数值。

### 最新流时间线缓存

`GET /feed`（最新流）的视频列表先问 Redis 时间线，回答不了再查 MySQL；游标、`limit+1` 和作者名、点赞信息的批量补全都不变，作者名、点赞数和“我是否点过赞”每次查 MySQL，不进入所有人共用的缓存。时间线由两个 key 组成：有序集合 `gostream:feed:latest:v1:ids` 的成员是补零到 20 位的视频 ID、分数是发布时间（毫秒）；哈希 `gostream:feed:latest:v1:videos` 存每个视频的公开字段（id、作者、标题、播放和封面地址、发布时间）。同一毫秒发布的视频按成员字典序排，补零后字典序等于数字顺序，所以 Redis 的顺序与 MySQL 的 `ORDER BY created_at DESC, id DESC` 一致；续读按游标的 (发布时间, ID) 取“同一毫秒且 ID 更小的”加“更早的”，两次查询放在同一个 `MULTI` 里，不会用时间减 1 的方式跳过同一时刻的视频。

时间线只保存最新的 500 条（窗口），最底部放一个分数为 0 的哨兵：`end` 表示窗口已包含全部视频，读到它就是没有更多；`more` 表示更早的视频只在 MySQL，翻到窗口之外的那一页回源 MySQL。既没读满一页、也没碰到哨兵，说明时间线不存在或不完整（过期、被删除或内容缺失），这时从 MySQL 读最新的 501 条重建：删除旧的两个 key、写入 ID、哨兵和内容并设置过期在同一个 `MULTI` 中完成，同一进程内并发的重建用 singleflight 合并为一次，共享重建不随第一个调用方取消并有 3 秒超时。窗口大小或过期时间不大于 0 时拒绝写入，因为过期时间为 0 会让时间线永不过期。

作品发布事务提交后、删除成功后，`video` 包通过自己定义的 `LatestFeed` 接口让时间线整条失效（不 import `feed` 包，由 `main.go` 装配），下一次读取时重建。整条时间线 1 分钟过期：重建的请求刚从 MySQL 读完、尚未写回时恰好发布或删除了作品，旧列表可能被写回，新作品最多晚 1 分钟出现、已删除的作品最多多显示 1 分钟。Redis 读写失败时记录日志并回源 MySQL；关注流不使用这条时间线，仍直接查询 MySQL。没有做发布时增量 `ZADD` 的写时维护：`Video.CreatedAt` 由 MySQL 默认值填写，发布时拿不到准确的分数，增量更新还要处理与重建的并发，留作后续优化。

默认测试覆盖：40 条大量同一秒发布的视频按 1、2、3、7、50 条一页翻到底与 MySQL 顺序完全一致；补零成员、毫秒分数、只缓存公开字段和过期时间；窗口内、跨越窗口底部、窗口之外的页面；从未建立、被删除、只缺内容或只缺顺序时判为需要重建；空列表；拒绝无效配置；损坏数据与 Redis 故障。Service 测试覆盖命中不查视频表、缺失时只重建一次、超出窗口与各种失败回源 MySQL、关注流不使用时间线，并用 `testing/synctest` 验证 20 个并发请求只重建一次、第一个调用方取消后重建继续。`TestLatestFeedTimelineHTTPIntegration` 用带与不带 Redis 的两个路由读同一份 MySQL 数据，逐页比较响应完全一致；完整翻页只查询一次视频表（重建），预热后游客翻页不查询视频表；登录用户与游客的点赞状态各自正确；发布和删除后下一次读取重建并反映变化；Redis 停机时每页回源 MySQL 且结果一致。没有进行压测，不给出性能提升数值。

### 限流

`internal/ratelimit` 提供固定窗口限流和 Gin 中间件，`main.go` 把它挂在路由上：

| 路由 | 按什么计数 | 上限 |
| --- | --- | --- |
| `POST /login` | 客户端 IP | 每分钟 10 次 |
| `POST /users` | 客户端 IP | 每小时 10 个 |
| `POST /auth/refresh` | 客户端 IP | 每分钟 30 次 |
| 发布、删除作品，上传视频和封面，点赞与取消，评论与删除评论，关注与取关 | 登录用户 ID（排在 JWT 中间件之后） | 每分钟共 60 次 |

读接口不限流。中间件在 Handler 之前判断，超过上限返回 `429`、`Retry-After`（向上取整的秒数，剩余不到 1 秒也报 1 秒）和 `{"error":"请求太频繁，请 N 秒后再试"}`，被拒绝的登录不会走到 bcrypt，也不会查数据库；前端直接显示这条错误信息。计数器的 key 为 `gostream:ratelimit:v1:{规则}:{ip:地址 或 user:ID}`，每次请求在同一个 `MULTI` 里执行 `INCR`、`EXPIRE … NX` 和 `PTTL`：窗口从第一次请求开始，被拒绝的请求不会把窗口往后推，也不会留下没有过期时间的计数器；万一出现没有过期时间的旧计数器，`EXPIRE NX` 会补上。固定窗口在两个窗口交界处最多可能放过两倍的请求，对登录防护可以接受；更平滑的滑动窗口或令牌桶留作后续。

Redis 正常时所有实例共用计数；Redis 出错时 `FailoverLimiter` 改用本进程内存里的计数（go-cache，加锁保证并发计数准确），既不全部放行也不全部拒绝，代价是部署 N 个实例时总上限放大为 N 倍；未配置 Redis 时只用单机计数。Redis 不可用期间每个请求仍会先尝试 Redis，客户端建连不重试，连接被拒绝时会立即失败；更完善的做法是加熔断，暂时不做。规则写错（名称为空、上限或窗口不大于 0）在启动时 panic；写操作取不到用户 ID 返回 500，说明路由漏了 JWT 中间件。路由器不信任任何代理（`SetTrustedProxies(nil)`），伪造 `X-Forwarded-For` 不能换一个 IP 绕过限流；在 Docker 端口转发下所有本机请求看起来来自同一个网关 IP，共用一个登录额度。只按 IP 限制登录，挡不住多个 IP 轮流猜同一个账号；按账号限制又可能被用来锁住别人的账号，这一取舍暂未处理。

默认测试覆盖：Redis 计数在窗口内的放行与拒绝、`Retry-After` 为窗口剩余时间、被拒绝的请求不延长窗口、窗口结束后从 1 重新计数、不同规则和身份互不影响、为没有过期时间的计数器补上过期时间；单机计数的同样语义，以及 100 个 goroutine 同时发出 2000 次请求时正好放行 100 次；Redis 故障时降级后仍然限流。中间件测试覆盖 429 的响应头与正文、Handler 不被执行、不足 1 秒向上取整、伪造转发头无效、按用户分别计数、缺少用户 ID 返回 500、限流器失败时放行、无效规则启动即失败。`TestRouterRateLimits` 在有和没有 Redis 两种装配下验证登录第 11 次、注册第 11 次、刷新第 31 次、写操作第 61 次被拒绝，写操作共用额度且不同用户互不影响，读接口刷 100 次不受限；`TestRouterRateLimitsWhileRedisIsDown` 验证 Redis 停机后改用单机计数仍然限流。

### 登录会话：刷新与撤销

登录后有两个凭证：

| | access token | refresh token |
| --- | --- | --- |
| 形式 | HS256 JWT，`sub` 为用户 ID，`sid` 为会话 ID | `会话ID.密钥`：32 个十六进制字符，加 32 字节随机数的 base64url |
| 有效期 | 15 分钟 | 7 天，每次刷新重新计时 |
| 保存位置 | 页面内存（Pinia），不写 localStorage | HttpOnly Cookie `gostream_refresh`，`SameSite=Strict`、`Path=/auth` |
| 用途 | 每个请求的 `Authorization: Bearer` | 只发给 `POST /auth/refresh` 和 `POST /auth/logout` |

会话保存在 Redis 哈希 `gostream:auth:v1:session:{会话ID}` 中（字段 `user`、`refresh`、`previous`），只存密钥的 SHA-256，不存原文。`POST /auth/refresh` 用一段 Lua 脚本原子地完成“比对、换新、重新计时”：提交的密钥与当前密钥一致时换一个新密钥，并把旧密钥的哈希记到 `previous`；提交的恰好是已经换掉的上一个密钥，说明 refresh token 可能被盗用，删除整个会话，这个会话的所有 token 立刻失效。两个同时到达的刷新只有一个成功。

鉴权中间件验证签名和过期时间后，再用 `EXISTS` 确认会话还在：退出登录（`POST /auth/logout` 删除会话并清除 Cookie）或会话被注销后，已经签发的 access token 立刻返回 401，不用等它过期。可选鉴权的 `GET /feed` 同样检查，带着已失效的 token 返回 401，不会被当成游客。不带会话 ID 的旧 token（改版前签发的两小时 token）无法撤销，一律返回 401，部署后所有人需要重新登录一次。

| 刷新的情况 | 结果 |
| --- | --- |
| 成功 | 200 和 `{"id","username","token"}`，同时设置新的 Cookie |
| 没有 Cookie、格式错误、会话不存在或已过期、密钥不对、重复使用 | 401 和 `{"error":"登录已过期，请重新登录"}`，并清除 Cookie |
| 用户已被删除 | 401，删除会话并清除 Cookie |
| 会话存储（Redis）出错 | 503，保留 Cookie，Redis 恢复后可以继续刷新 |

退出总是返回 204 并清除 Cookie；服务端删除会话失败只记日志，会话会在过期后消失。刷新时旧密钥已经在 Lua 脚本里作废，所以新 Cookie 在查询用户之前就写入响应，即使随后查询失败，浏览器也能拿新 Cookie 重试。

Redis 故障时的取舍：鉴权中间件查不了会话，就只按签名和过期时间放行（fail open），已登录的用户不会因为 Redis 故障全部掉线，代价是故障期间已经退出的 access token 最多还能用 15 分钟；登录和刷新要创建或延长长期凭证，返回 503（fail closed）。未配置 Redis 时会话存在本进程内存（go-cache 加锁实现同样的语义），API 重启后所有人需要重新登录，也不能部署多个实例。Compose 中的 Redis 开启了 AOF，API 或 Redis 重启后会话仍然有效。

前端在第一次路由跳转前用 Cookie 换一次 access token，有效就恢复登录；access token 过期前 1 分钟自动刷新；请求收到 401 时先刷新一次再重发，重发仍是 401 才退出登录。同一时刻只发一个刷新请求，因为服务端会把同一个旧 token 用两次当成盗用。退出时先清本地状态再请求服务端，定时刷新随之取消，迟到的刷新结果会被丢弃。

已知限制：两个标签页恰好在同一瞬间刷新时，后到的请求会被当成重复使用，整个会话被注销，需要重新登录；可以用短暂的宽限期解决，暂未处理。每个需要登录的请求多一次 Redis `EXISTS`，没有压测数据。如果给 Redis 设置了 `maxmemory` 和淘汰策略，会话可能被淘汰，用户会被迫重新登录，生产环境应为会话使用不淘汰数据的配置或单独的实例。没有查看或下线其他设备的功能。

默认测试覆盖：

- 会话存储（Redis 与进程内存两种实现跑同一组测试）：创建、轮换、删除；重复使用注销整个会话，之后最新的 token 也失效；格式错误、非十六进制或长度不对的会话 ID、猜错的密钥都被拒绝，且不影响真实会话；20 个并发刷新正好 1 个成功；Redis 里只有哈希，过期时间在刷新时重新计时；Redis 故障时如实返回错误。
- 中间件：会话存在时放行、已结束时 401、没有会话 ID 时 401（Redis 故障时也是）、Redis 故障时按签名放行，可选鉴权同样检查；access token 15 分钟过期。
- Handler：登录设置 HttpOnly、SameSite=Strict、Path=/auth、7 天的 Cookie，会话存储故障返回 503；刷新的轮换与重复使用、缺失或无效 Cookie 被清除、存储故障时保留 Cookie、用户已删除、查询用户失败时仍交出新 Cookie；退出删除会话且总是 204；`Secure` 跟随配置。
- `TestAuthSessionHTTPIntegration`（MySQL，Redis 与进程内存两种装配）：刷新轮换后新旧两个 access token 都可用；重放旧 refresh token 后，会话里所有 token 立刻 401；退出后 `/me` 和 `/feed` 立刻 401；Redis 停机时 `/me` 仍可用，刷新和登录返回 503，Redis 恢复后同一个 Cookie 可以继续刷新。
- 前端：页面加载只用一次 Cookie 恢复登录，没有 Cookie 时安静地保持游客；401 后刷新并重发一次，并发的 401 共用一个刷新；刷新失败或重发仍 401 时退出；旧请求的 401 不会清掉新登录；过期前 1 分钟刷新；503 时保留登录；退出立刻生效，并取消定时刷新、忽略迟到的刷新结果。UI 测试验证刷新页面后仍是登录状态且不写 localStorage/sessionStorage，退出后刷新页面仍是游客；隔离 Compose 浏览器验收在真实环境中验证刷新页面保持登录、页面脚本读不到这个 Cookie、退出后旧 access token 立刻 401。

### 事件发件箱（M4 第一步）

点赞或评论成功后要通知视频作者，但“写 MySQL”和“发 RabbitMQ”属于两个系统，放不进同一个事务：先写库再发消息，中间崩溃会丢通知；先发消息再写库，事务回滚就通知了一件没发生的事。所以采用事务发件箱：业务数据和一行“待发送事件”在同一个 MySQL 事务里提交，要么都在，要么都不在；处理请求时 API 不连 RabbitMQ，之后由投递员（M4 第二步）把事件发出去。

`outbox_events` 的字段：`id`（事件 ID，消费者靠它去重）、`event_type`、`payload`（JSON）、`created_at`、`published_at`（NULL 表示还没发送），索引 `(published_at, id)` 供投递员按顺序取待发送的事件。已有数据库先执行一次 `scripts/migrations/007_outbox_events.sql`（只新建这张表），再启动新版 API，否则点赞和评论会失败；新数据库由 `schema.sql` 创建。

| 事件类型 | payload |
| --- | --- |
| `like.created` | `{"actor_id", "author_id", "video_id"}` |
| `comment.created` | `{"actor_id", "author_id", "video_id", "comment_id"}` |

事件只存 ID，用户名、标题和评论内容在展示通知时再查。事件类型也是第二步发到 RabbitMQ 时的 routing key，单词之间用点分隔，topic 交换机的 `like.*` 这类绑定才能匹配。

- `SQLLikeRepository.LikeVideo` 和 `SQLCommentRepository.CreateComment` 在 GORM 的 `Transaction` 里先用 `INSERT … SELECT` 插入点赞或评论，再查视频作者，最后用 `outbox.Add(tx, …)` 写事件，事务里每条 SQL 都用 `tx`。插入时的外键检查给这条视频加了共享锁，提交前视频删不掉，所以一定查得到作者。
- 重复点赞（主键冲突）回滚，不产生新事件，接口仍返回 204；视频不存在返回 404，也不产生事件。
- 给自己的视频点赞或评论：照常保存，不写事件。取消点赞、删除评论不产生事件，已写的事件不撤回。点赞、取消、再点赞会产生第二个事件。
- 写事件失败时整个事务回滚，点赞或评论也不保存，接口返回 500。
- payload 以字符串传入：DSN 开启 `interpolateParams` 时，`[]byte` 会被拼成二进制字符串，MySQL 的 JSON 列会拒绝（错误 3144）。

默认测试用一个支持事务的假驱动检查：点赞和评论在一个事务里依次执行插入、查作者、写事件，每条 SQL 都在事务的连接上；成功时提交，任何一步失败都回滚；开启或提交事务失败时如实返回错误；评论失败时返回 ID 0 和安全的提示文字；事件类型和 JSON 字段名固定不变。`TestOutboxMySQLIntegration`（真实 MySQL）检查 `schema.sql` 与 007 迁移建出的表结构完全一致；第一次点赞、评论各留下一条内容正确、`published_at` 为 NULL 的事件；重复点赞、给自己的视频、不存在的视频都不留事件；取消点赞不留事件，再点赞再留一条；8 个并发重复点赞只留一条；发件箱表不可用时点赞和评论都回滚。投递员发送成功后才会填上 `published_at`，见下一节。

### 投递员 worker（M4 第二步）

`cmd/worker` 是和 API 分开运行的进程，只需要 `GOSTREAM_DSN` 和 `GOSTREAM_AMQP_URL`（形如 `amqp://用户名:密码@主机:5672/`，密码里的特殊字符要做 URL 编码；格式不对时启动失败，错误信息不回显地址），不需要 JWT 等 API 用的密钥。Compose 的 worker 服务和 API 用同一个镜像，入口是 `/app/gostream-worker`。

`outbox.Relay`（`internal/outbox/relay.go`）每一轮：在读已提交的事务里用 `SELECT … WHERE published_at IS NULL ORDER BY id LIMIT 100 FOR UPDATE SKIP LOCKED` 领一批 → 交给发布器 → 只给 RabbitMQ 确认收到的事件填 `published_at = NOW()` → 提交。先发送、确认后再标记，中途出错最多重复发送，不会丢事件（至少一次）；重复的消息由消费者按事件 ID 去重（见下一节）。多个 worker 同时运行时，`SKIP LOCKED` 让它们领不同的行。读已提交不加间隙锁：如果用默认的可重复读，投递员占着一批事件期间，新的点赞往发件箱插入事件会被挡住（测试里 3 秒后超时），读已提交下则立即完成。

`Run` 在发件箱为空时每秒查一次；刚好发满一批就马上领下一批；出错时等待 1、2、4……秒，最长 30 秒，成功一次后恢复正常节奏；收到 SIGTERM 或 Ctrl+C 时，当前这一批没有标记的事件随事务回滚，下次启动再发。启动时和此后每小时删除发出满 7 天的事件（`published_at < NOW() - INTERVAL 7 DAY`，每条 DELETE 最多 1000 行，删到不足 1000 行为止；还没发送的行 `published_at` 为 NULL，不会被删除）。

`mq.Publisher`（`internal/mq`）：

- 每次连接时声明拓扑：topic 交换机 `gostream.events`；quorum 队列 `gostream.notifications`，绑定 `like.created`、`comment.created`，投递超过 5 次的消息进死信交换机；死信交换机 `gostream.events.dead`（fanout）和死信队列 `gostream.notifications.dead`。队列参数建好后不能修改（参数不同会报 PRECONDITION_FAILED），所以第三步要用的死信设置在这一步一起建好。
- 每条消息：routing key 和 `type` 都是事件类型，`message_id` 是发件箱 id，`content_type` 为 `application/json`，持久化，`timestamp` 为事件创建时间，消息体是 payload。
- 开启发布确认，并以 mandatory 方式发布：只有确认收到、且没有因为无队列接收而被退回的事件才算发送成功。被退回或等确认超时（5 秒）的事件留在发件箱，下一轮重发；出错后关掉当前通道，下一次重新连接。

已知限制：单节点 RabbitMQ 的磁盘数据丢失（例如 `down -v`）会丢掉已经确认的消息，生产环境应使用多节点集群，必要时可以把一段时间内的 `published_at` 改回 NULL 重新发送（消费者按事件 ID 去重）；还没有监控死信队列。

默认测试覆盖：投递员用假数据库检查读已提交、领取语句、只标记确认收到的事件、部分失败时已确认的照常提交、领取或标记失败时回滚；用 `testing/synctest` 的虚拟时钟检查退避（上限 5 秒时为 1、2、4、5、5 秒）、成功后重置、发满一批立即再领、每小时清理、取消后立即返回；`DeletePublished` 分 1000、1000、500 三轮删除。`TestRelayMySQLIntegration`（MySQL）检查按 ID 顺序发送并标记、部分确认、第二个投递员跳过被锁的行、投递员占着一批时仍能插入新事件、只删除旧的已发送事件。`TestPublisherRabbitMQIntegration`（RabbitMQ）检查消息属性、被退回的事件不算成功、断线后自动重连、被拒绝的消息进死信队列。worker 的端到端测试和 Compose 验收在第三步扩展为检查通知，见下一节。

### 通知消费者（M4 第三步）

worker 里和投递员并排运行的第二个任务：从 `gostream.notifications` 取消息，写成视频作者的通知。两个任务各是一个 goroutine（`sync.WaitGroup.Go`），收到 SIGTERM 或 Ctrl+C 时一起停止。

表 `notifications`（`scripts/migrations/008_notifications.sql`）：`recipient_id`（视频作者）、`actor_id`、`event_id`、`event_type`、`video_id`、`comment_id`（只有评论通知有）、`created_at`（事件发生的时间，取自消息的 timestamp，RabbitMQ 积压时也不变）、`read_at`（NULL 表示未读，第四步使用）。唯一键 `(recipient_id, event_id)` 让同一条消息投递两次也只留一条通知；`(recipient_id, id)` 索引留给第四步的通知列表。视频外键带 `ON DELETE CASCADE`，作者删除视频时通知一起删除（变异测试显示，去掉它以后，有通知的视频就删不掉了）；`comment_id` 不加外键，评论被删除时通知保留。

`internal/notification`（第四步又加了通知列表和已读，见下一节）：

- `FromEvent` 按事件类型把 payload 解析成第一步的 `outbox.LikeCreated` / `outbox.CommentCreated`；类型不认识、内容解析不了、缺少 ID 或时间、自己给自己的事件都返回 `ErrInvalidEvent`。
- `GORMRepository.Create` 用 `INSERT … SELECT … FROM videos WHERE id = ?` 写入：视频已删除时插入 0 行，算处理完；唯一键冲突（1062）说明是重复投递，也算处理完；外键检查失败（1452，用户不存在）返回 `ErrInvalidEvent`；其他错误原样返回。
- `Service.HandleEvent` 先转换、再保存，无效的事件不会碰数据库。

`mq.Consumer`（`internal/mq/consumer.go`）：

- 每次连接时声明拓扑，prefetch 为 10（最多同时拿着 10 条还没确认的消息），手动确认。
- 把消息还原成 `outbox.Event`：`message_id` 是事件 ID（不是正整数的消息直接拒绝），`type` 是事件类型，消息体是 payload，`timestamp` 是事件时间（缺失，或比现在晚一小时以上时，用当前时间）。
- 处理成功（包括重复投递、视频已删除）且数据库已经提交后才确认；Handler 返回 `mq.ErrReject` 时拒绝且不重新入队，消息进死信队列；其他错误把消息拿在手里，等 1、2、4……秒（最长 30 秒）再处理同一条，不退回队列——退回一次就算一次投递，数据库停机十几秒就可能把没问题的消息送进死信；收到停止信号时不应答，连接关闭后消息回到队列，下次启动再处理。
- 连接断开或订阅被取消（比如队列被删除）时等待后重连，同样是 1、2、4……秒，最长 30 秒，订阅成功过一次就从 1 秒重新开始。
- `cmd/worker` 的 `handleEvent` 把 `notification.ErrInvalidEvent` 翻译成 `mq.ErrReject`：通知包不依赖 RabbitMQ，`mq` 包也不知道通知。

投递次数上限：在 RabbitMQ 4.2 上实测，消费者没有确认就断开连接，和带重新入队的拒绝，都会让投递次数加 1；一条消息最多投递 6 次（第 1 次加 5 次重投），之后以 `delivery_limit` 为原因进入死信队列。它防的是“处理某条消息时进程反复崩溃”的死循环。

已知限制：死信队列只能在管理页面人工查看，没有自动重放和监控；消费者假设消息来自投递员；数据库长时间不可用时，拿在手里的消息超过 RabbitMQ 的确认超时（consumer_timeout，默认 30 分钟）会被重新投递并计一次投递次数，按默认值推算约 3 小时后进入死信队列（未实测）；部署顺序应先执行 008 再换新 worker，顺序反了不会丢消息，消费者会一直重试，日志持续报错，直到表建好。

默认测试覆盖：`FromEvent` 的点赞、评论和 17 种无效事件；Service 不把无效事件交给数据库、数据库错误原样返回；Repository 用假驱动检查 SQL、参数顺序、评论 ID、1062 算完成、1452 算无效、其他错误可重试；消费者用假的应答记录检查先处理后确认、拒绝不重新入队、坏的 `message_id` 直接拒绝、用 `testing/synctest` 的虚拟时钟检查原地重试（上限 5 秒时为 1、2、4、5、5、5 秒）且中间不退回队列、停止时不应答、确认失败时重连、时间的处理、默认值、连不上时反复重连且日志不含密码；`handleEvent` 只把无效事件变成拒绝。`TestNotificationMySQLIntegration`（MySQL）检查 `schema.sql` 与 008 建出的表完全一致、点赞和评论变成带事件时间的未读通知、重复事件（包括 8 个同时到达）只留一条、删除评论通知保留、已删除视频的事件不写、删除视频时通知一起删除、用户不存在的事件无效、数据库不可用时可以重试。`TestConsumerRabbitMQIntegration`（RabbitMQ）检查确认、拒绝进死信、暂时失败原地重试、队列被删除后重新声明并订阅、prefetch 为 2 时只拿 2 条、一直不应答的消息投递 6 次后进死信。`TestWorkerTurnsEventsIntoNotifications`（MySQL + RabbitMQ）检查 RabbitMQ 不可用时事件留在发件箱，可用后点赞和评论变成通知、通知时间等于事件写进发件箱的时间、内容不完整的事件进死信、队列清空、取消后干净退出。变异测试改错 60 处（47 处单元测试、13 处需要真实 MySQL 或 RabbitMQ），全部被抓住。隔离 Compose 验收（带真实浏览器）检查第二个账号点赞后作者有了通知、发件箱和通知队列清空、死信队列为空；worker 停止期间的评论留在发件箱，容器重建、worker 重新启动后变成通知，点赞通知仍只有一条。

### 通知列表与已读（M4 第四步）

四个接口都要登录，接收者只取自 JWT 中间件放进上下文的用户 ID，每条 SQL 都带 `recipient_id = ?`；查询参数里的用户 ID 一律忽略。

| 接口 | 作用 | 成功 | 失败 |
| --- | --- | --- | --- |
| `GET /notifications?limit=20&cursor=` | 通知列表，新的在前 | 200 `{"notifications": [...], "next_cursor": "41", "has_more": true}` | limit 不在 1～50、cursor 不是正整数时 400 |
| `GET /notifications/unread-count` | 未读数 | 200 `{"count": 3}` | — |
| `PUT /notifications/:id/read` | 标记一条已读 | 204（第一次和重复标记都是） | ID 不是正整数 400；不存在或不是自己的 404 |
| `PUT /notifications/read?up_to=41` | 把 id 不大于 up_to 的未读通知标成已读 | 204 | up_to 缺失或不是正整数 400 |

两个 GET 带 `Cache-Control: private, no-store` 和 `Vary: Authorization`；两个 PUT 和点赞、关注共用每人每分钟 60 次的写操作额度。列表的每一条是扁平字段：`id`、`type`、`actor_id`、`actor_name`、`video_id`、`video_title`、`comment_id`（点赞是 null）、`comment_content`（点赞或评论已删除时是 null）、`created_at`、`read`；没有通知时 `notifications` 是 `[]`，不是 null。

- 列表用一条 SQL：`JOIN users`、`JOIN videos` 带出用户名和视频标题，`LEFT JOIN video_comments` 带出评论内容（评论删了也不丢通知），不再逐条查询（避免 N+1）。
- 翻页用游标：`next_cursor` 是本页最后一条的 id，下一页查 `id < cursor`，`ORDER BY id DESC`，Service 多查一条判断有没有下一页，走 `(recipient_id, id)` 索引。翻页期间到达的新通知排在最前面，不会让后面的页重复或漏掉（OFFSET 会）。游标不签名：查询永远限定在自己的通知里，改游标也只能翻到自己的。
- 单条已读：`UPDATE … SET read_at = NOW() WHERE id = ? AND recipient_id = ? AND read_at IS NULL`；改到 0 行时再用 `EXISTS` 分清“已经读过”（204）和“不存在或不是自己的”（404）。两种 404 完全一样，别人没法试探哪些 ID 存在；`read_at IS NULL` 让重复标记保留第一次读的时间。
- 全部已读：`up_to` 是页面上最新那条的 id，打开页面之后才到的通知不会被一起标掉。
- 未读数：`SELECT COUNT(*) … WHERE recipient_id = ? AND read_at IS NULL`。`scripts/migrations/009_notifications_unread_index.sql` 加了 `(recipient_id, read_at)` 索引；测试插入 600 行、`ANALYZE TABLE` 后 EXPLAIN 为 `type=ref key=idx_notifications_unread Extra=Using where; Using index`（只读索引，不回表）。去掉这个索引时，MySQL 改用唯一键 `uk_notifications_recipient_event`，`Extra` 只剩 `Using where`，要逐行回表看 `read_at`。
- 前端：侧栏“通知”带未读数（0 不显示，超过 99 显示 99+）；登录、恢复登录时查一次，之后每 60 秒查一次，标记已读后立即刷新，查询失败时保留原来的数字；换账号时丢弃旧账号还没返回的结果。通知页 `/notifications` 需要登录，未读的高亮显示，有“刷新通知”“全部已读”“加载更多”；点一条先标记已读再打开视频，标记失败也照样打开。用户名、标题和评论内容都按文本显示，不会被当成 HTML。手机宽度下侧栏导航排成两行（6 个入口放在一行会横向溢出）。开发服务器的代理也加上了 `/notifications`。

已知限制：未读数原先靠 60 秒轮询，第五步起改为服务端推送（见下一节）；不能删除通知，也没有免打扰设置；只有点赞和评论两种通知。

默认测试覆盖：Service 的默认和最大条数、多查一条算 `has_more`、游标从本页最后一条开始、坏的 limit 和游标不进数据库、空列表是 `[]`；Handler 的 JSON 字段和顺序、缓存头、400/404/500、数据库错误不外泄、上下文里没有用户时一律 500 且不碰数据库、查询参数里的用户 ID 被忽略；Repository 用假驱动检查四条 SQL、参数顺序、NULL 和已读标记的读取、已读和“不是自己的”两种零行情况。`TestNotificationListMySQLIntegration`（MySQL）检查翻页和字段、删除评论后内容为 null、每个人只看到和数到自己的、重复标记保留第一次读的时间、别人的和不存在的都是未找到、全部已读停在 up_to 且不碰别人的通知（up_to 越过别人的通知也一样），以及 EXPLAIN；`TestNotificationMySQLIntegration` 同时检查 `schema.sql` 与 008、009 建出的表完全一致。`TestNotificationHTTPMySQLIntegration` 经真实路由走完：粉丝点赞、评论、取消再点赞，把发件箱事件交给通知服务（代替 worker），作者翻页、计数、标记，粉丝看不到也改不了作者的通知。路由测试检查四个接口未登录时 401、两个 PUT 计入写操作额度。前端单元测试覆盖轮询、失败保留计数、换账号丢弃旧结果、游标续读和去重、标记一条和全部已读；夹具浏览器测试覆盖登录后回到通知页、未读数、转义显示、加载更多、点开标记已读、全部已读停在已加载的最新一条、刷新后新通知仍是未读；真实浏览器测试（Compose）让第二个账号点赞、评论后，作者在通知页收到两条通知、点开一条、全部已读。变异测试改错 45 处（34 处单元测试、11 处需要真实 MySQL），全部被抓住。

### 实时提醒（M4 第五步）

`GET /notifications/stream` 要登录，返回一个不结束的响应（`Content-Type: text/event-stream`，带 `Cache-Control: private, no-store`、`Vary: Authorization` 和 `X-Accel-Buffering: no`）：

```text
: connected

event: notification
data: {}

: ping
```

冒号开头的行是注释，浏览器会跳过：连上时先写一行，让页面马上拿到响应头；之后每 25 秒写一行作为心跳。有新通知时写一条 `notification` 事件，里面没有通知内容，页面收到后自己去查未读数。

| 情况 | 结果 |
| --- | --- |
| 没有登录、token 失效或会话已删除 | 401（鉴权中间件） |
| 这个用户已经有 5 条推送连接 | 429 |
| 服务正在关闭 | 503 |
| API 没有配置 Redis | 404：不注册这个路由，页面只轮询 |

- 提示怎么到达：worker 把通知写进数据库之后，往 Redis 频道 `gostream:notifications:v1` 发布 `{"recipient_id":N}`；发送失败只记日志、照常确认消息，因为通知已经存好了。每个 API 进程订阅这个频道，把提示交给内存里的 Hub；Hub 按用户 ID 找到这个用户的推送连接，往每条连接容量为 1 的 channel 里放一个提示，放的时候不等待：channel 已满说明上一个提示还没处理完，这次直接合并掉。所以一条很慢的连接拖不住转发提示的 goroutine，短时间来很多赞也只会让页面多查一两次。
- 提示丢了怎么办：发布订阅不保存消息，API 没订阅上时发的提示会丢。API 每次（重新）订阅成功，都给所有连接补发一个提示；页面每次连上也先查一次未读数；推送连接最多活到 access token 过期（15 分钟），所以漏掉的提示最晚在下一次重连时补上。
- 长连接的鉴权：推送连接只在建立时经过中间件，所以中间件把会话 ID 和 token 的过期时间也放进上下文。token 过期时服务端结束连接，页面用新 token 重连；每次心跳复查一次会话，会话被删除（在别处退出、检测到 refresh token 被盗用）后最多 25 秒连接就结束；Redis 查不了时继续，和中间件的降级一样。
- 写超时与关闭：每次写之前用 `http.ResponseController` 设 10 秒写超时，写完立刻 Flush。不能给 `http.Server` 设 `WriteTimeout`，那会把所有长连接掐断。`Shutdown` 只等连接变成空闲，推送连接永远不会空闲，所以用 `RegisterOnShutdown(hub.Close)` 在关闭开始时结束所有推送连接，`Shutdown` 才能很快完成。
- 前端（`src/api/stream.ts`、`src/stores/notifications.ts`）：浏览器自带的 EventSource 不能带 Authorization 头，只能把 token 放进 URL，所以用 fetch 读响应体，自己按空行切出事件。推送连着时不轮询；断开后退回 60 秒轮询，再等 1、2、4…最多 30 秒（乘 0.5～1 的随机数，避免服务重启时所有页面同时重连）重连，连上持续 30 秒后重新从 1 秒算；401 时换一次 token 再连，换来的 token 还是 401 就按退避时间重试；404 说明服务端没有推送，这次登录不再尝试；60 秒什么都没收到（心跳也算）就主动断开重连。页面切到后台时断开推送、改为轮询，回到前台马上重连：HTTP/1.1 下浏览器对一个站点最多开 6 个连接，每个标签页都占一条推送会把其他请求堵住。收到提示后未读数变多、而通知页已经加载过列表时，页面顶部提示“有新通知，点击刷新”，不自动刷新列表，免得正在看的内容跳走。侧栏“通知”的 `data-live` 属性标出推送是否连着。

已知限制：只有一个 Redis 频道，每个 API 进程都会收到所有用户的提示，再自己筛选；没有让多个标签页共用一条连接，也没有用 HTTP/2；Redis 长时间不可用时，已经连着的页面要到下一次重连（最多 15 分钟）才看到新通知。

默认测试覆盖（不需要真实 Redis，用 miniredis）：Hub 只提示对应的用户、多个提示合并成一个、每人最多 5 条、关闭后拒绝新连接、用户没有连接后从 map 里删掉、并发使用（`-race`）；Stream handler 用 `testing/synctest` 在虚拟时间里检查响应头、开头的注释、提示、25 秒心跳和会话复查、Redis 故障时继续、token 到期、浏览器断开、Hub 关闭、写失败立即结束、每次写的 10 秒期限和 Flush，以及 429、503、500；Redis 部分检查提示只到接收者、格式不对的消息被丢弃、空闲时间超过客户端读超时以后仍能收到、Redis 重启后重新订阅并补发；中间件把会话 ID 和过期时间放进上下文；worker 写好通知后才发提示、发送失败不影响确认、没配置 Redis 时不发。真实 HTTP 服务器测试收到发给自己的提示、收不到别人的，有推送连接时 `Shutdown` 也立刻完成。`TestWorkerTurnsEventsIntoNotifications`（MySQL + RabbitMQ + miniredis）检查点赞和评论各给作者发一个提示、坏事件不发。前端单元测试覆盖事件解析（三种换行、任意位置切开）、连接结果、停止和恢复轮询、退避和随机数、连接稳定后重置、401 只换一次 token、404 不再尝试、退出登录、60 秒静默、页面隐藏、提示合并和“有新通知”；夹具浏览器测试检查推送提示马上更新未读数并出现刷新提示。Compose 测试检查粉丝点赞后作者的推送连接收到提示、删除一个会话后它的推送连接在下一次心跳时结束；真实浏览器测试中作者的页面不刷新，第二个账号点赞、评论后 20 秒内未读数变成 2。变异测试：Go 改错 57 处，56 处被单元测试抓住，剩下的“不把会话存储传给 Stream handler”只有真实的 25 秒心跳才看得出来，由 Compose 测试里删除会话那一项覆盖（没有用改坏的镜像实际跑过）；前端改错 32 处全部被抓住；另外去掉 Hub 的锁会被 `-race` 抓住。

### 分片上传会话（M5 第一步）

大文件一次传完，网络一断就得从头再来，也看不到进度。分片上传先建一个上传会话，再把文件切成 5 MiB 的分片一片片传，断了只补缺的那几片。这一步只做会话的创建和查询；上传分片、取消、合并和页面上的续传在后面几步实现。

两个接口都要登录：

| 接口 | 作用 | 成功 | 失败 |
| --- | --- | --- | --- |
| `POST /uploads/sessions` | 创建上传会话，请求体 `{"filename":"demo.mp4","size":262144000,"md5":"<32 位十六进制>"}` | 201 和会话 | 请求体不是这个格式、文件名不以 .mp4 结尾或超过 255 个字符、大小不在 1 字节～1 GiB、md5 不是 32 位十六进制时 400；已有 3 个没传完的上传时 429；Redis 出错时 503 |
| `GET /uploads/sessions/:id` | 查询会话和已经收到的分片 | 200 和会话 | 不存在、已过期、不是自己的、ID 格式不对，都是同一个 404；Redis 出错时 503 |

两个接口返回同一种结构，不带用户 ID：

```json
{"session_id": "<32 位十六进制>", "filename": "demo.mp4", "size": 262144000, "chunk_size": 5242880, "chunks": 50,
 "md5": "<小写>", "received": [], "state": "uploading", "expires_at": "2026-11-17T09:00:00Z"}
```

- 规则由服务端决定：分片固定 5 MiB（只有最后一片可以更小），文件最大 1 GiB（最多 205 片），会话从创建起 24 小时后过期、上传不会延长，每人同时最多 3 个没传完的上传。客户端只能照着用：不能用极小的分片放大请求数，也不能用很大的分片绕过请求体限制。`received` 没有分片时是 `[]`，不是 null；`expires_at` 统一是 UTC。
- 会话存在 Redis 里，每个会话用三个键：哈希 `gostream:upload:v1:session:{id}`（用户、文件名、大小、分片大小、片数、MD5、过期时间、状态）；位图 `…:session:{id}:chunks`（第 i 位是 1 表示第 i 片收到了，第二步开始写；每个字节里高位在前，第 0 片是第一个字节的 0x80）；有序集合 `gostream:upload:v1:user:{uid}:sessions`（成员是没传完的会话 ID，分数是过期时间）。会话哈希和用户集合都用 EXPIREAT 到点自动删除，用户集合跟着最新的会话过期。
- 先检查再创建放在一个 Lua 脚本里：删掉集合里已经过期的会话、数一数，不到 3 个才写会话、设过期时间、加入集合。整段脚本原子执行；如果拆成几条命令，两个同时到达的请求可能都看到“还剩一个名额”。MULTI 没法根据中间结果决定后面执行什么，WATCH 冲突时要重试。现在的时间由 Go 传进脚本，测试里可以控制时钟。
- 会话绑定创建它的用户：查询时比对会话里的用户和 JWT 里的用户，别人的会话和不存在的一样返回 404，不暴露哪些 ID 存在。会话 ID 是 16 字节的 crypto/rand 随机数，猜不到，但这只是第二道防线。ID 先检查格式（32 个小写十六进制字符）再拼 Redis 键，拼不出别的键（比如在 ID 后面加 `:chunks` 就会指向位图）。
- MD5 只用来在合并后确认文件完整，不当作凭证：不做“秒传”（服务端已有同样摘要的文件就直接算上传成功），否则知道别人视频 MD5 的人就能凭空“上传”一份。文件名只用来显示，从来不拿它拼路径。
- 创建会话和其他写操作共用每人每分钟 60 次的额度；查询进度不限流，带 `Cache-Control: private, no-store` 和 `Vary: Authorization`。API 没有配置 Redis 时不注册这两个路由（404），页面只用普通上传。

已知限制：第一步时还没有取消接口，建满 3 个会话后要等最早的那个过期，第二步加上了取消；Redis 里的数据丢了，会话也就丢了，只能重新上传（不假定丢失后还能续传）；各 API 实例的时钟有偏差时，名额会提前或推迟几秒释放。

默认测试覆盖（用 miniredis，不需要真实 Redis）：存储写入的 8 个字段和 24 小时过期、用户集合的分数和过期、第 4 个会话被拒绝且不留下数据、别的用户不受影响、会话到期那一刻释放名额、5 个用户各 20 个并发请求都正好成功 3 个、位图的位序和片数之外的位被忽略、数据损坏或位图读不出来时报错（而不是当作不存在）、Redis 停掉时报错；Service 的非法输入不碰存储、边界值（255 个字符、1 字节、正好 1 GiB）、MD5 统一成小写、片数和过期时间、只给本人看、格式不对的 ID 不查 Redis；Handler 的字段、`received` 是 `[]`、UTC 时间、400/404/429/503/500、Redis 的错误不外泄、缓存头；路由测试检查没有 Redis 时 404、未登录 401、别人 404，创建计入写操作额度而查询不计。Compose 测试在真实 Redis 上建 3 个会话，第 4 个返回 429，另一个账号查不到，会话的 TTL 约 24 小时，API 容器重建后会话还在。变异测试改错 62 处，全部被单元测试抓住；其中把“数一数”挪到 Go 里、和创建分成两步做时，20 个同时到达的请求有 10 个通过了检查。

### 上传分片和取消（M5 第二步）

会话建好以后，浏览器把文件一片一片传上来；中途不想传了可以取消，空出名额。两个接口都要登录：

| 接口 | 请求 | 成功 | 失败 |
| --- | --- | --- | --- |
| `PUT /uploads/sessions/:id/chunks/:index` | 请求体是这一片的原始字节；请求头 `X-Chunk-MD5` 是这一片的 MD5（32 位十六进制） | 204，同一片再传一次也是 204 | 序号不是整数或超出范围、`X-Chunk-MD5` 缺失或格式不对、长度不对（错误信息写出应该是多少字节）、MD5 对不上时 400；不存在、过期、不是自己的 404；会话已经不接收分片（第三步开始合并以后）409；分片额度用完 429；Redis 或磁盘出错 503 |
| `DELETE /uploads/sessions/:id` | 无 | 204 | 不存在、过期、不是自己的 404（取消第二次也是 404）；正在合并 409；Redis 出错 503 |

- 分片存在 `storage.chunk_dir`（默认 `uploads/chunks`，环境变量 `GOSTREAM_CHUNK_DIR`），每个会话一个用会话 ID 命名的子目录，第 i 片是 `i.part`；这个目录没有对外访问的路由。Compose 里是 `/app/uploads/chunks`，和视频、封面在同一个 `uploads_data` 卷里：API 容器重建后分片还在，第三步合并好的文件也能直接改名移进视频目录。
- 每片的长度是固定的：除了最后一片都是会话里记下的分片大小，最后一片是剩下的部分。服务端最多读这么多字节再加 1，多一个字节就知道太长了，不会被超大的请求体拖住；读的同时用 `io.MultiWriter` 算 MD5，每次只过 32 KB，内存占用和分片大小无关。
- 先写临时文件（同一目录里的 `3.<随机数>.tmp`），长度和 MD5 都对才改名成 `3.part`：同一个文件系统里改名是原子的，`3.part` 任何时候都是完整的，重传已经收到的一片时写到一半崩溃也不会留下半个分片。写坏或校验失败时临时文件会被删掉，原来的 `3.part` 不受影响。
- 先写文件，再记位图：位图里是 1，就一定有完整的文件。记位图的 Lua 脚本先确认会话还在、状态还是 `uploading`，才 SETBIT，并把位图的过期时间设成会话的过期时间（EXPIREAT），两者同时消失；第三步开始合并以后，晚到的分片就记不上了。
- 重传是幂等的：同一片再传就重新写、改名覆盖，已经是 1 的位还是 1。两个请求同时传同一片时，各写各的临时文件，后改名的生效。Windows 上同一个文件同时被改名会失败（实测 400 次里 277 次“拒绝访问”），客户端重传一次即可；API 在 Compose 里跑在 Linux 上，改名是原子替换。
- 取消先用一个 Lua 脚本删掉会话哈希、位图和它在用户集合里的名额，再删分片目录；目录删不掉只记日志，因为名额已经空出来、取消已经生效。取消时正在传的那一片，标记时会发现会话没了（404），它写下的文件和过期会话留下的分片，都由清理命令删除（见“遗留分片的清理（M5 第四步）”）。
- 路径只用校验过的会话 ID（32 个小写十六进制字符）和范围内的序号拼接；ID 为空时 `filepath.Join` 会指向整个分片目录，所以删除之前必须先校验。
- 分片单独一个额度：每人每分钟 300 片（约每秒 25 MiB），不和点赞、评论等写操作共用每分钟 60 次的额度，否则传一个 1 GiB 的文件（205 片）至少要 3 分半钟，期间也点不了赞。取消上传用写操作额度。

已知限制：残留的分片要等运行清理命令才删（第四步）；改名前没有 fsync，机器断电时已经确认的分片可能不完整，要到合并时用整个文件的 MD5 才能发现；Windows 上并发传同一片可能失败一次。

默认测试覆盖（miniredis 和临时目录）：保存分片的内容和重传覆盖；太短、太长、空的和 MD5 不对时报对应的错误，原来的分片保留、不留下临时文件；1 MiB 的请求体只读 11 个字节（分片 10 字节）；写到一半时 `2.part` 仍是旧的完整版本，客户端中途断开时报读取错误；目录建不出来时报错；16 个 goroutine 同时传同一片（只在 Linux 上跑）。存储的位序、位图和会话同时过期，不接收分片和会话不存在时不设位也不建位图，删除会话、位图和名额后能再建一个，正在合并的不删。Service 的各种拒绝都在读请求体之前，片长按会话的分片大小算，先写文件后标记（标记那一刻文件已经完整），取消不碰别人的和格式不对的 ID（空 ID 不会删掉整个目录），目录删不掉时取消仍然成功（Windows 上用打开着的文件、Linux 上用普通文件挡住目录）。Handler 的 204 没有响应体、小写的请求头、400/404/409/503/500、Redis 的错误不外泄。路由测试检查四条路由没有 Redis 时 404、未登录 401，分片不占写操作额度、每人每分钟 300 片，取消计入写操作额度；`TestChunkedUploadThroughTheRouter` 经真实路由传完一个 3 片的文件（乱序、重传一片、一片摘要不对），查询显示全部收到，磁盘上的分片拼起来就是原文件，取消后 404、目录没了、名额空出来。Compose 测试在真实的卷里传一片，摘要不对或片长不对时 400，非 root 用户能建分片目录，取消第二个会话后能再建一个，API 容器重建后分片和位图都还在，取消后目录被删掉。变异测试改错 56 处，全部被单元测试抓住。

### 合并与页面上的分片上传（M5 第三步）

分片都传上来以后，`POST /uploads/sessions/:id/complete` 把它们按顺序拼成一个视频，放进视频目录，写一条 pending 的上传记录；之后和普通上传一样，拿返回的 `play_url` 调 `POST /videos` 发布。发布页也改成了分片上传。这一步没有数据库迁移。接口要登录，用写操作的额度（每人每分钟 60 次）：

| 情况 | 返回 | 说明 |
| --- | --- | --- |
| 合并好了，或者之前合并过 | 200 | `{"filename","saved_name","size","play_url"}`，和 `POST /uploads/videos` 一样；`saved_name` 是会话 ID 加 `.mp4` |
| 还有分片没收到，或者别的请求正在合并 | 409 | 页面查一次进度再决定：缺分片就补，正在合并就隔 2 秒再问 |
| 拼出来的大小或 MD5 不对 | 400 | 会话和分片已经删掉，只能重新上传；哪一片、差多少只写进日志 |
| 第 0 片的开头不是 MP4 | 415 | 同上；判断方法和普通上传一样（`http.DetectContentType`） |
| 不存在、过期、不是自己的 | 404 | 和其他分片接口一样 |
| Redis、磁盘或 MySQL 出错 | 503 | 会话放回 uploading，可以再试，也可以取消 |

- 会话多了两个状态：`uploading` → `merging` → `completed`。第二步的两个脚本只认 `uploading`，所以合并开始以后，传分片和取消都返回 409。
- 抢锁放在 Lua 里：会话还在接收分片，或者上一次合并的锁已经过期，才改成 `merging`，并记下这次合并的令牌（16 字节随机数）和锁的过期时间（2 分钟）。同时到达的合并只有一个抢得到，其他的拿到 409。“分片都收到了”在 Go 里检查就够：位图只会从 0 变成 1，检查时看到都收到了，抢锁时也一定还都在。
- 锁会过期：抢到锁的进程中途崩溃，没有人会把状态改回去，锁过期后下一次合并请求接手。锁带令牌：过期以后，原来的进程可能还活着，放回 `uploading`、标记 `completed` 都要求令牌对得上（fencing token）。合并本身最多做 1 分钟，比锁短。
- 文件名由会话 ID 决定（`{会话ID}.mp4`，和普通上传的随机文件名格式一样，清理命令也认得）：合并做第二遍时写的是同一个文件、同一条记录，第二次插入撞上唯一键 1062，算已经写过。
- 写入顺序：先在会话自己的分片目录里拼临时文件并校验（第 0 片的文件头、每片 `LimitReader(长度+1)`、整个文件的 MD5）→ 写上传记录 → 改名进视频目录 → Lua 标记 `completed`（令牌对得上才算，同时空出名额）→ 删分片目录。记录在、文件不在时，清理命令会删掉记录；反过来文件在、记录不在，清理命令是顺着记录找文件的，那个文件就没人删得掉了。最后才标完成：会话说“合并好了”的时候，文件和记录一定都在。
- 临时文件不放视频目录，因为 `/media/videos` 会返回视频目录里的任何文件；所以分片目录和视频目录要在同一个文件系统上，改名才能成功。Compose 里两者在同一个卷。
- 合并不随请求取消（`context.WithoutCancel`）：浏览器断开了也做完，下次调用直接拿到结果；但另有 1 分钟超时。失败后的收尾（放开锁、删会话）用不会结束的上下文，不受这 1 分钟的限制。
- 合并完成后，会话和位图留到原来的 24 小时过期：再调一次 complete 返回同样的结果，查询进度显示 `completed`、分片都已收到。名额在完成时就空出来了。
- 页面（`frontend/src/lib/chunked-upload.ts`、`src/stores/publish.ts`、`src/views/PublishView.vue`）：点“上传并发布”后，先用 spark-md5 每次读 5 MiB 算出整个文件的 MD5，再建会话、同时传 3 片（每片先算自己的 MD5 放进 `X-Chunk-MD5`），最后合并，之后和原来一样上传封面、发布，进度条依次显示算摘要、上传和合并。网络错误和 503 每片最多重试 3 次（等 1、2、4 秒），429 按 `Retry-After` 等；400 说明文件在上传途中被改了，停下；404 说明会话已经没了，下次从头传。会话 ID 按用户记在 localStorage 里（按文件名、大小和修改时间找）：刷新页面后重新选同一个文件，先查进度，只传缺的分片，不用重新算整个文件的 MD5；会话 ID 不是凭证。“取消上传”会中断正在传的请求，删掉服务端的会话和本机记录；合并开始后不能取消。建会话返回 404（服务端没配 Redis）或 503 时，100 MiB 以内的视频改用普通上传。页面的大小上限改为 1 GiB。前端新加了依赖 spark-md5 3.0.2（WTFPL 或 MIT 许可），没有装 `@types/spark-md5`，用到的两个方法在 `src/spark-md5.d.ts` 里声明。

已知限制：合并时磁盘上要多放一份文件；改名前没有 fsync（和普通上传一样）；进程在合并中途崩溃时，要等锁过期（2 分钟）才能接着合并；位图说收到了、磁盘上的分片却没了时会一直返回 503，只能取消重传；刷新后要重新选文件，本机记录换个浏览器就没了；MD5 在页面主线程里算，算大文件时页面可能有点卡；没传完的上传满 3 个时，只能重新选那些文件传完、取消，或等它们过期。取消、过期或合并后没删掉的分片目录由清理命令删除（第四步）。

合并 1 GiB（205 片）的耗时在本机测过：Windows 本地磁盘 1.37～1.48 秒，Linux 容器里的 Docker 卷 1.33～1.78 秒。这是一次本机测量（分片刚写完、还在页缓存里），不是性能结论，只用来确认 1 分钟的合并超时留有足够余量。

默认测试覆盖（miniredis、临时目录和假 SQL 驱动）：文件头判断（大文件、不到 512 字节、文本、空文件、读不出来）；每片多读一个字节就停、长度不对和整个文件的 MD5 不对、临时文件留在会话目录里、失败时不留临时文件、合并途中被取消；Lua 抢锁（锁没过期时拒绝、过期那一刻接手、读不出过期时间算过期、合并好的不再合并、不存在的不创建、20 个并发请求只有 1 个抢到）、令牌对不上时不能标记完成也不能放开、完成后空出名额但会话和位图保留；Service 的写入顺序（写记录时文件还没进视频目录，标记完成时文件和记录都在）、文件本身有问题时先放锁再删会话、其他错误放回 uploading 且下次能合并成功、锁被接手或已经被别人完成、请求断开后合并照样完成且有 1 分钟期限、收尾不受这个期限限制、每次合并的令牌都不一样、16 个请求同时合并只有一个真正去做、崩溃留下的锁过期后被接手；Handler 的 200/400/404/409/415/503 和错误信息不外泄；`AddMergedVideo` 的 SQL、1062 算成功、1452 不算。路由测试检查合并路由没有 Redis 时 404、未登录 401、用写操作额度；`TestChunkedUploadPublishesThroughTheRouter`（MySQL + miniredis）经真实路由完成一次分片上传：缺一片时 409、别人合并 404、合并结果和文件内容一致、可以 Range 读取、只有本人能发布、发布后上传记录变成 published、完成后不能再传分片或取消、名额空出来。前端：spark-md5 的结果和 Node 的 MD5 一致、最多 3 片同时传、续传只传缺的分片、各种情况从头传或退回普通上传、重试和等待时间、一片失败就取消其他分片、合并时的 409、取消；夹具浏览器测试检查每片的 `X-Chunk-MD5`、合并时显示“正在合并”且不能取消、刷新后只补传缺的分片、取消后删掉会话。Compose 测试在真实的卷里合并一个两片的上传、播放地址返回的内容和原文件一致、发布成功、Redis 里标成 completed 并空出名额、MD5 不对时 400 并删掉会话；真实浏览器测试中发布页依次发出建会话（201）、传一片（204）、合并（200），合并出来的视频能播放。变异测试：参考实现改错 63 处、合并进来的代码改错 64 处，全部被单元测试抓住；前端改错 42 处，全部被抓住。

### 遗留分片的清理（M5 第四步）

合并成功和取消时，API 会顺手删掉会话的分片目录；但有几种情况会把目录留下来：传到一半不管了，24 小时后会话在 Redis 里过期（最常见，一个最大 1 GiB）；取消或合并后目录没删掉（比如 Windows 上文件被占用）；取消的同时还有一片在传，那一片又把目录建了出来。这一步让清理命令 `cmd/cleanup-uploads` 也删除这些目录。没有数据库迁移，API 和页面都不变。

- 判断以 Redis 为准，和 API 一致：API 认为会话已经没了，清理才删。分片目录下只看名字是 32 位小写十六进制（会话 ID）、本身是目录的项；文件、符号链接（用 `os.Lstat`，不跟着链接走）和名字不对的一律不碰。所以就算 `chunk_dir` 配错、指到了视频目录，也删不到视频文件。
- 宽限期 10 分钟（`ChunkCleanupGrace`）：每传一片、每次开始合并都会在目录里新建文件，目录的修改时间跟着更新；10 分钟内有改动的目录这一轮先不动，修改时间在将来的（时钟往回调过）也算刚改动。10 分钟比合并最长的 1 分钟、合并锁的 2 分钟都长得多。
- 再查 Redis 里的会话：不存在（过期或已取消）或 `completed`（已经合并好）才算残留；`uploading`、`merging` 和不认识的状态都不动。还活着的会话一个字节都不能删，否则就破坏了“位图里是 1，磁盘上就一定有完整的分片”这条规则。
- 会话结束以后不会再变回活着：会话 ID 是 16 字节随机数，不会重复使用；`completed` 没有退回去的路；所有改会话的 Lua 脚本都先确认哈希还在，不在就直接返回，不会把会话重新建出来。所以找到就删，不像上传记录的清理那样加锁再查一遍（`pending` 随时可能变成 `published`）。
- 不知道就不删：查会话出错（连不上、超时）时，这一轮不再判断剩下的目录，前面已经确认的照删，命令以失败退出；没配 Redis 时打印“未配置 Redis：不知道哪些分片上传还在进行，跳过残留的分片目录。”，一个都不删。
- 预览（默认）多列一类“残留分片目录（10 分钟内有改动的不算）：N 个”，每个目录一行：会话 ID、原因（“过期或已取消”或“已经合并好”）和最后改动时间。`--execute` 先处理原来的两类上传记录，再删分片目录（两者互不依赖，上传记录没清理成功时分片目录照样清理），多输出一行“分片目录：删除=N 失败=M”；删不掉的目录计入失败，下一轮再试。
- 合并好的视频文件不归这一类管：它已经在视频目录里，有 pending 上传记录，没发布的 24 小时后由前两类清理。
- 代码：`internal/video/chunk_cleanup.go`（用户编写，审查后修正了 2 处编译错误、把 `path.Join` 换成 `filepath.Join`，以及格式和错别字）的 `ChunkCleanupService`。`FindLeftovers` 只读，预览和执行都用它；`RunOnce` 找到再逐个 `os.RemoveAll`，返回原来的 `CleanupReport`。它只依赖一个方法的接口 `ChunkSessionReader`（`Get`），`RedisChunkStore` 已经实现了；删除用的函数是一个字段，测试里换成会失败的。命令里的 Redis 客户端超时 1 秒、不重试。
- 镜像里多了 `/app/gostream-cleanup-uploads`，Compose 里进 api 容器运行（见上文“手动清理过期上传”）。

已知限制：还活着的会话目录里，进程崩溃留下的临时文件（`*.tmp`、`merge-*.tmp`）要等会话结束才随目录一起删；清理要和 API 连同一个 Redis，连错的话还活着的会话会被当成已经结束，所以先看预览；没有定时任务，要手动运行；Windows 上分片目录的位置如果是个普通文件，读目录时报“找不到路径”，会被当成目录还没建（Linux 上报错）。

默认测试覆盖（临时目录、假的会话读取和 miniredis）：只有会话不存在或已经合并好的目录算残留（还在上传、正在合并和不认识的状态都不算），找残留时不删东西；整个目录连同里面的分片和临时文件一起删掉，再跑一次没有事做；宽限期的边界（正好 10 分钟算、差 1 秒不算、修改时间在将来不算），宽限期内的目录不查 Redis；名字不对的目录、大写的会话 ID、31 和 33 个字符、文件和指向别处的符号链接都不碰（符号链接只在 Linux 上测）；查会话出错时停下、之后的目录不判断、之前找到的照删；`limit` 的范围和凑够就停；一个目录删不掉时其他的照删、下一轮补删；分片目录不存在；超时或 Ctrl+C（context 结束）以后不再查也不删；真实的 `RedisChunkStore`（取消、合并好、从没有过会话的目录算残留，还在上传的不算，过期以后都算，Redis 停了一个都不删）。命令测试检查预览的列表、Redis 出错时预览失败、没配 Redis 的提示、执行时先上传记录后分片目录、两者用同一个时间、各自的失败都进 stderr 并以 1 退出。端到端测试编译真实命令，连一次性 MySQL 和带密码的 miniredis（见上文“手动清理过期上传”）。Compose 测试在 api 容器里运行清理命令：一个合并好但目录又被建出来的上传、一个会话被删掉（模拟过期）的上传，两个目录在预览里列出、执行后被删掉；还在上传的、刚改动的和名字不是会话 ID 的目录保留，那个上传还能接着传。变异测试：清理代码改错 29 处、命令改错 11 处，全部被单元测试和命令测试抓住；只有 Linux 能抓住的 2 处（`Lstat` 换成 `Stat`、读不出分片目录时不报错）和只有端到端测试能抓住的 4 处（不连 Redis、不传 Redis 密码、分片目录用错），也全部被抓住。参考实现和合并进来的代码都跑过这 46 处。

### 请求 ID 与结构化日志（M6 第二步）

出了问题要能查到是哪个请求、走到哪一步、为什么失败。这一步给每个 HTTP 请求一个请求 ID；API 和 worker 的日志改用标准库 `log/slog`，每条日志是一行 JSON，写到标准输出。同一个请求打出的日志都带同一个 `request_id`，拿响应头里的 ID 就能在日志里找到这个请求的全部记录。没有数据库迁移，接口的响应体和页面都不变。

- 请求 ID：请求头里带了合法的 `X-Request-ID`（1～64 个字符，只有字母、数字和 `-`、`_`、`.`）就沿用，方便和前面的网关或调用方对上同一个 ID；没带或不合法（空格、换行、引号、中文、超长）就用 16 字节随机数生成 32 个十六进制字符。不合法的不原样写进日志，防止有人塞换行伪造日志行（日志注入）。ID 写回响应头 `X-Request-ID`，并放进请求的 context；key 是不导出的空结构体类型，别的包造不出同一个 key，不会互相覆盖。
- 日志自动带 ID：`ContextHandler` 包在 slog 的 JSON Handler 外面，写日志时 context 里有请求 ID 就加一个 `request_id` 字段。业务代码写 `slog.ErrorContext(ctx, "消息", "error", err)` 就行，不用每处手动传 ID。`WithAttrs`、`WithGroup` 返回的 Handler 也要包回 `ContextHandler`，否则 `logger.With(...)` 之后的日志会丢掉 ID。
- 访问日志：每个请求结束时写一行 `"msg":"request"`，字段有 `method`、`route`（路由模板，比如 `/videos/:id`，按接口统计时用它；没有匹配的路由时为空）、`path`（实际路径，不带查询串）、`status`、`bytes`（响应体字节数，没有响应体时是 0）、`duration_ms`、`client_ip`、登录用户的 `user_id` 和 `request_id`。5xx 记 ERROR，其余记 INFO（4xx 是调用方的问题）。不记请求头、查询串和请求体：里面可能有 token、Cookie 和密码。成功的 `/healthz`、`/readyz` 不记，因为 Compose 每隔几秒探测一次，全记下来会把别的日志淹没；失败的照记，就绪探测返回 503 时是一行 ERROR。
- panic：`Recovery` 接住 handler 里的 panic，记一条 ERROR（`"msg":"panic"`，带 panic 的值、调用栈和请求 ID），返回 500 和 `{"error":"服务器内部错误"}`，进程不会因为一个请求崩掉；响应已经开始发送时状态码改不了，只停止后面的处理。`http.ErrAbortHandler` 是故意中止响应的信号，原样抛给 `net/http`。`recover` 只能接住同一个 goroutine 里的 panic，handler 自己另开的 goroutine 要自己处理。
- 中间件顺序：`RequestID` → `AccessLog` → `Recovery` → 请求体限制 → 各个路由。ID 要最先有，后面每一层的日志才能带上它；`Recovery` 在 `AccessLog` 里面，panic 变成的 500 也会被访问日志记下。路由改用 `gin.New()`，不再用 `gin.Default()` 自带的文本访问日志和恢复中间件。
- 请求路径上原来的 65 处 `log.Printf` 改成带 context 的 `slog.ErrorContext`、`WarnContext`、`InfoContext`，错误放进 `error` 字段（handler 用 `c.Request.Context()`，service 用传进来的 ctx）：返回 500 的记 ERROR；降级后还能继续的记 WARN（缓存读写失败、限流用的 Redis 不可用、删会话或删分片目录失败、refresh token 被重复使用）；合并出来的文件没有通过校验（文件本身的问题）记 INFO。
- 后台的日志（启动信息、worker 的投递员和消费者、Redis 订阅等，共 19 处）仍用 `log.Printf`：`slog.SetDefault` 以后，标准库 `log` 的输出也交给同一个 JSON Handler，所以它们也是一行 JSON，但级别都是 INFO、消息是一整句、没有请求 ID。清理命令的输出不变，还是给人看的文本。
- 级别由 `GOSTREAM_LOG_LEVEL` 决定（见“配置本地环境”）。API 和 worker 启动时用 `observe.NewJSONLogger` 创建日志器，再用 `slog.SetDefault` 设成默认。
- 代码：`internal/observe` 的 `requestid.go`、`handler.go`、`accesslog.go`、`recovery.go` 由用户编写，逻辑与参考实现一致，审查后把类型名 `requestIDkey` 改成 `requestIDKey`，并修正了几处注释和标点；`logger.go`、测试、`main.go` 和 worker 的装配、65 处日志替换由我完成。

在 Compose 里查一个请求的日志（把引号里的内容换成响应头 `X-Request-ID` 的值）：

```powershell
docker compose --env-file .env.compose logs --no-log-prefix api | Select-String '响应头里的 ID'
```

已知限制：请求 ID 只在一个进程里传递，worker 处理事件时的日志不带发起请求的 ID；要跨进程、跨服务追踪，得用 OpenTelemetry 这类方案的 trace ID（W3C `traceparent` 头），这里没有做。外面传来的 ID 只检查格式，不保证唯一；伪造别人的 ID 只会让日志混在一起，不影响权限。日志只写到标准输出，没有收集、检索和保留策略（生产上一般交给 Loki、ELK 这类系统）。SSE 推送连接断开时才记一行，`duration_ms` 是连接持续的时间。后台日志里的错误也是 INFO 级别。Compose 里访问日志的 `client_ip` 是 Docker 网络网关的地址（gostream-dev 里实测是 172.18.0.1），原因和“限流”一节一样：路由器不信任代理头，端口转发进来的请求都来自网关，看不到浏览器的真实地址。

默认测试覆盖（`httptest` 和写进内存的日志）：请求 ID——没带时生成 32 位十六进制、两次请求不同、handler 拿到的和响应头一致；合法的（1 个字符、64 个字符、UUID 等）原样沿用；空串、65 个字符、空格、换行、引号、中文、分号、制表符、斜杠和冒号都被换成生成的；context 里后放的其他值不影响取 ID。日志 Handler——带请求 context 的日志有 `request_id`、没有的不加这个字段、`With` 和 `WithGroup` 之后照样带、写哪些级别由里面那层决定。访问日志——一行带全部字段、查询串和请求头里的 token 与 Cookie 不进日志、5xx 是 ERROR、404 是 INFO 且 `route` 为空、204 的 `bytes` 是 0 不是 -1、游客没有 `user_id`、成功的探测不记、失败的就绪探测记 ERROR、耗时包括整个 handler。Recovery——panic 变成 500，先记 panic 的值、调用栈和请求 ID，再由访问日志记下这个 500；响应已经开始写时状态码和内容不变，panic 照样记；`http.ErrAbortHandler` 原样抛出且不记 panic；正常请求只有访问日志。日志器——各个级别（大小写都行）、写错的级别报错并说出变量名、输出 JSON 并带请求 ID。路由测试 `TestRouterLogsEachRequestWithItsID` 用真实的 `newRouter`：前三个全局中间件依次是 `RequestID`、`AccessLog`、`Recovery`；数据库连接池关闭时，视频列表、Feed 和登录（三个包的 handler）都返回 500，每个请求的错误日志和访问日志带同一个请求 ID；成功的 `/healthz` 没有日志；不带 ID 的 `/me` 返回 401，日志和响应头里是同一个生成的 ID。Compose 测试带着已知的 `X-Request-ID` 请求 `/videos`，响应头原样返回，api 容器的日志里有这个请求的一行 JSON（`msg`、`route`、`status`、`level`、`request_id` 都对），并且没有 `/readyz` 的记录。变异测试：改错 38 处（请求 ID 8 处、日志 Handler 4 处、访问日志 11 处、Recovery 6 处、日志器 3 处、中间件装配和三处日志调用 6 处），全部被单元测试和路由测试抓住；参考实现、用户代码和合并后的代码各跑过一遍。

### 指标与 pprof（M6 第三步）

日志回答“这一个请求怎么了”，指标回答“整个服务现在怎么样”（每秒多少请求、多慢、错多少），pprof 回答“CPU 和内存花在哪”。这一步用 Prometheus 官方的 Go 客户端（`github.com/prometheus/client_golang` v1.25.0）在 API 里记录 HTTP 指标，再加一个默认关闭、只对本机开放的调试端口，提供 `/metrics` 和 `/debug/pprof`。没有数据库迁移，公开接口和页面都不变。

| 指标 | 类型 | 标签 | 回答什么 |
| --- | --- | --- | --- |
| `gostream_http_requests_total` | Counter（只增不减） | method、route、status | 每秒多少请求、错误率 |
| `gostream_http_request_duration_seconds` | Histogram（分桶计数） | method、route | 耗时分布、p95/p99 |
| `gostream_http_requests_in_flight` | Gauge（可增可减） | 无 | 此刻有多少请求正在处理 |

这三个对应面向请求的服务常用的 RED 方法（Rate、Errors、Duration）。另外还有 Go 运行时（`go_goroutines`、`go_memstats_*`、`go_gc_duration_seconds` 等）和进程（`process_cpu_seconds_total`、`process_resident_memory_bytes` 等）的指标，由库自带的收集器提供。

- 标签值只有有限的几种：每种标签组合都是一条时间序列，Prometheus 要为每一条占内存。route 用路由模板（`/videos/:id`），没匹配到路由的记成 `unmatched`；method 由客户端决定，不在 GET、HEAD、POST、PUT、PATCH、DELETE、OPTIONS 里的一律记成 `OTHER`，否则有人换着花样发请求就能让序列无限增长；status 是具体状态码。用户 ID、请求 ID 绝不进标签，按请求追查用日志。直方图不带 status，错误率从计数器算。
- 耗时直方图的桶是 0.5、1、2.5、5、10、25、50、100、250、500 毫秒和 1、2.5、5、10 秒。库默认的桶从 5 毫秒开始，分不出缓存命中（通常不到 1 毫秒）和未命中（几毫秒）。分位数是在桶内按比例估算的，桶越密越准。第四步的测量发现 1～2.5 毫秒这一格还是太粗，后来在 1～10 毫秒之间又加了 7 个桶（见“查询参数和细桶（M6 第四步的后续）”）。
- 中间件顺序：RequestID → AccessLog → Metrics → Recovery → 请求体限制。Metrics 在 Recovery 外面，panic 变成的 500 也会被计数；正在处理的请求数进来时加 1，用 `defer` 减 1。健康探测也计数（有自己的 route，查询时可以排除）；SSE 推送连接断开时才记一次耗时，落在 `+Inf` 桶。
- 指标仓库：`observe.NewRegistry()` 新建一个仓库，不用库里全局默认的那个。仓库作为参数传给 `NewHTTPMetrics(reg)`（参数类型 `prometheus.Registerer`，只能往里注册）和 `NewDebugHandler(gatherer)`（`prometheus.Gatherer`，只能读），每个测试都能拿到干净的仓库，不会重复注册，计数也不会互相串。
- 调试端口（`GOSTREAM_DEBUG_ADDR`，默认不开）用标准库自己新建的 `http.ServeMux`，只有 `GET /metrics`（Prometheus 文本格式）和 `/debug/pprof/` 下的路径（Index、cmdline、profile、symbol、trace，heap、goroutine 等按名字取），公开端口上这两类路径都是 404。没有用全局的 `http.DefaultServeMux`：`import net/http/pprof` 会把 pprof 注册到它上面，谁用 `http.ListenAndServe(addr, nil)` 起服务，pprof 就跟着暴露出去。
- 调试服务器启动时先 `net.Listen`，端口被占用就启动失败，不会出现“以为开了其实没开”。读请求头超时 5 秒，写超时 30 秒。pprof 按 `?seconds=` 采样时（CPU、trace、差值 profile）会自己把这次响应的写截止时间延长 seconds 秒，所以采样时长不受写超时限制（设计时以为超过写超时会返回 400，那是旧版 Go 的行为，测试发现后改了）。退出时最后才关调试端口，关业务端口的那几秒里还能用它看进程在做什么。拉取 `/metrics` 不走 Gin，不写访问日志。
- Compose：api 在容器里监听 `0.0.0.0:6060`（同一网络里的容器可以访问 `api:6060`，以后的 Prometheus 靠这一点拉取），只映射到宿主机的 `127.0.0.1:16060`（`COMPOSE_API_DEBUG_PORT`），局域网里的其他机器访问不到。
- 代码：`internal/observe` 的 `metrics.go`（`HTTPMetrics`、`NewHTTPMetrics`、`Metrics`）和 `debug.go`（`NewDebugHandler`）由用户编写，与参考实现逐字节一致；`registry.go`、配置项 `debug.addr`、main.go 的装配和调试服务器、测试由我完成。`newRouter` 多了一个 `*observe.HTTPMetrics` 参数，传 nil 就不记指标（多数测试这样传）。

常用命令（Compose 里用 16060；本机直接运行时换成 `GOSTREAM_DEBUG_ADDR` 设的端口）：

```powershell
curl.exe -s http://127.0.0.1:16060/metrics
```

```powershell
go tool pprof -top http://127.0.0.1:16060/debug/pprof/heap
```

```powershell
go tool pprof -http=127.0.0.1:8081 "http://127.0.0.1:16060/debug/pprof/profile?seconds=10"
```

第一条看当前的指标；第二条列出占内存最多的函数；第三条采 10 秒 CPU，然后在浏览器里打开火焰图（pprof 的“Graph”视图需要另装 Graphviz）。以后有 Prometheus 服务器时可以这样查询（第四步会用到）：

```text
每秒请求数： sum by (route) (rate(gostream_http_requests_total[1m]))
5xx 比例：   sum(rate(gostream_http_requests_total{status=~"5.."}[5m])) / sum(rate(gostream_http_requests_total[5m]))
p95 耗时：   histogram_quantile(0.95, sum by (le, route) (rate(gostream_http_request_duration_seconds_bucket[5m])))
```

已知限制：还没有 Prometheus 服务器定时拉取和保存，所以只有当前值，没有历史曲线和告警，第四步做性能测量时再定；worker 还没有指标和调试端口（发件箱积压、发送失败等放到第五步）；block 和 mutex profile 默认关闭；调试端口没有鉴权，安全只靠它只监听在本机或受信任的网络上，Compose 网络里的其他容器都能访问 `api:6060`；分位数是按桶估算的近似值。

默认测试覆盖：指标中间件——三个不同的 ID 只算一条序列；方法、路由、状态码分别计数，直方图按路由合并、不分状态码；50 个不存在的路径都记在 `unmatched`；`FOO`、`BAR`、`PROPFIND`、小写 `get` 都记成 `OTHER`，`DELETE`、`HEAD` 保留原名；panic 变成的 500 被计数，正在处理的请求数回到 0；请求处理中正在处理的请求数是 1，结束后是 0；20 毫秒的请求，耗时样本至少 0.02 秒、在 10 毫秒的桶之上、桶的边界正好是那 14 个值；指标只注册在传入的仓库里，同一个仓库注册两次会 panic；名字、单位和说明通过 promlint。调试路由——`/metrics` 返回文本格式和仓库里的指标；pprof 的 Index、heap、goroutine、cmdline、symbol、1 秒的 CPU profile 和 trace 都能取到；其他路径 404；建两次也不碰全局的 `DefaultServeMux`。指标仓库有 Go 运行时和进程的指标。配置——空字符串不开；本机、所有网卡、IPv6 合法；只有空白、缺端口、非数字、0、超过 65535、和 HTTP 端口相同（换个主机也算）都报错；YAML 和环境变量都能设，环境变量设成空字符串就关掉；仓库里的 `config.yaml` 默认不开。调试服务器——地址为空不开；能取到指标和 1 秒的 CPU profile；超时设置；端口被占用时报错；Shutdown 后端口关闭。路由测试 `TestRouterCountsRequestsAndKeepsTheDebugRoutesOff` 用真实的 `newRouter`：前四个全局中间件依次是 RequestID、AccessLog、Metrics、Recovery；公开端口上 `/metrics`、`/debug/pprof/`、`/debug/pprof/heap` 都是 404；请求按路由模板、`unmatched` 和 `OTHER` 记下。Compose 测试检查调试端口只映射到 127.0.0.1，`/metrics` 里有刚才那个 `/videos` 请求的计数和 0.5 毫秒的桶、正在处理的请求数、Go 运行时和进程指标，能取到 gzip 的 heap profile，公开端口上 `/metrics` 和 `/debug/pprof/` 都是 404。变异测试：改错 36 处（指标中间件 14 处、调试路由 8 处、指标仓库 2 处、配置 6 处、main.go 的装配和调试服务器 6 处），全部被单元测试和路由测试抓住；参考实现、用户代码和合并后的代码各跑过一遍。

### Feed 首页缓存测量（M6 第四步）

首页最新流的 Redis 时间线到底省了多少？这一步加了两个时间线指标、一个压测程序和一个测量脚本，在一次性环境里实测缓存命中、未命中和并发冷启动的延迟、错误率和每个请求发给 MySQL 的语句，并和不开缓存的同一个 API 对比。环境、方法、全部结果和分析见 [Feed 首页缓存测量](docs/learning/14_feed_cache_benchmark.md)。没有数据库迁移，接口和页面都不变。

- 时间线指标：`gostream_feed_timeline_reads_total{result}` 记每个请求这一页从哪里来（`hit` 命中；`rebuilt` 时间线不存在，重建后读到；`fallback` 超出窗口或重建后仍不完整，改查 MySQL；`error` 读或重建出错，改查 MySQL），`gostream_feed_timeline_rebuilds_total{result}` 记真正执行的重建（`ok`、`error`）。很多请求同时未命中时 singleflight 只重建一次，所以重建在共享的函数里计数，只记一次；等结果的每个请求各记一次 `rebuilt`。接口 `TimelineMetrics` 定义在使用它的 `feed` 包里，`observe` 包用 Prometheus 计数器实现，`feed` 不依赖 Prometheus；传 nil 就不记。标签值在启动时预先建好，没发生过的结果也显示 0。
- 压测程序 `cmd/feedbench`：`seed` 往空库里造固定的数据（1000 个用户、10000 个视频、30000 个点赞，随机种子固定）；`run` 跑五类场景（固定速率的不开缓存和缓存命中、缓存未命中、并发冷启动、闭环的最大吞吐），每类 3 轮、轮流执行，输出 Markdown 报告：客户端的精确分位数、服务端直方图的估算、时间线计数、每个请求发给 MySQL 的语句和新建连接（performance_schema）、按错误内容归类的失败。固定速率按时刻表发请求，延迟从本该发出的时刻算起（避免协同遗漏）；吞吐只算成功的请求。
- 测量脚本 `scripts/feed-benchmark.sh`：起一个随机名字的一次性 Compose 项目（MySQL、Redis、api 和 `compose.bench.yaml` 里不配 Redis 的 api-nocache，不启动 worker 和 RabbitMQ），feedbench 在同一个 Docker 网络上的容器里运行；测量期间每秒记下 API 和 MySQL 容器里 TIME_WAIT 的连接数，测完读 MySQL 的连接计数、把 API 日志里的错误归类；最后删掉整个项目，中途失败也删。报告和每秒的采样存到 `bench-results/`（Git 忽略）。要先构建 `gostream-api:dev`，完整测一次约 7 分钟：

```bash
bash scripts/feed-benchmark.sh
```

- 结果（单机 Docker Desktop，16 个 CPU；每秒 200 个请求时的 p50，单位毫秒）：不开缓存 2.55，缓存命中 2.42（MySQL 查询从 3 条变 2 条），缓存未命中 5.98；50 个请求同时未命中只重建 1 次，p50 12.8。32 个并发的闭环吞吐：不开缓存每秒成功 2970 个，缓存命中 3676 个。缓存只替掉了“按时间排序取最新”这一条查询，作者名和点赞数每次还查 MySQL，所以收益有限。
- 发现的问题，这一步只记录、没有修（第一个已在下一节修掉）：
  - 32 个并发时 2.3%～2.6% 的请求返回 500。`database/sql` 默认只留 2 个空闲连接，每个请求平均新建 0.56～0.67 个 MySQL 连接（每秒约 2000 个）；关掉的连接在 API 这边的 TIME_WAIT 里占着本地端口 60 秒，每轮 17～20 秒后 28232 个端口全被占满，再连 MySQL 就是 `cannot assign requested address`，健康检查也失败过一次。MySQL 本身没到上限（最多 53 个连接）。修法是设置连接池参数（`SetMaxIdleConns`、`SetMaxOpenConns`、`SetConnMaxLifetime`），再用同一个脚本重测。
  - 每条带参数的查询是 Prepare、Execute、Close 三个命令、等两次回复（Close 不等回复；最早写成“三次往返”，不准确）；DSN 加 `interpolateParams=true` 可以变成一个命令、等一次回复（已在后面一步改掉）。
  - 耗时直方图的桶在 1～10 毫秒之间太粗：命中和不开缓存的服务端 p50 估出来都是 1.75 毫秒，看不出差别；这一步的结论都用客户端的精确分位数（细桶已在后面一步加上）。
- 第三步说“性能测量时再定”的 Prometheus 服务器，这一步没有加：feedbench 在每轮前后直接抓 `/metrics` 相减，等于 Prometheus 的 `increase()`。
- 代码：按分工，`internal/feed/service.go` 里记录读取结果和重建次数的部分、`internal/observe/timeline_metrics.go` 由用户写。用户写好 `TimelineMetrics` 接口、四种读取结果和每个请求的记录以后，让我直接补完：加上重建计数、改几处注释错别字，并写了 `timeline_metrics.go`。`feed.NewService` 多了一个指标参数；main.go 用 `newAppMetrics` 一起创建 HTTP 指标和时间线指标；`cmd/feedbench`、脚本、`compose.bench.yaml` 和测试由我完成。

已知限制：单机测量，压测程序和服务抢同一批 CPU，容器之间没有真实网络的延迟；数据量小，全在 MySQL 的内存里；只测了游客的首页第一页，没测登录用户、翻页和关注流；吞吐受连接池问题拖累，不是接口的上限；服务端分位数是按桶估算的；脚本要 bash（Windows 上用 Git Bash）、Docker 和 Go。

默认测试覆盖：时间线指标——命中、重建后读到、超出窗口、重建后仍不完整、读 Redis 出错、重建查询出错、重建写入出错这 7 种情况各记对读取结果和重建结果；20 个请求同时未命中时记 20 次 `rebuilt`、1 次重建；关注流和不配时间线时什么也不记；计数器从 0 开始、按结果计数、名字符合 promlint 的规范。路由测试用真实的 `newRouter`：`/metrics` 里有全部四种读取结果和两种重建结果；Redis 正常、MySQL 连接池已关闭时，一次 `/feed` 记 1 次 `error` 读取和 1 次失败的重建。feedbench——最近秩分位数，失败不进延迟、按内容归类（去掉 URL 和客户端端口，截到 100 个字符）；开环按时刻表发、等待算进延迟，闭环、顺序发和同时放出；解析 Prometheus 文本格式（转义、坏行），直方图相减和按桶估算；假 API 加 miniredis 跑完整计划：场景轮流执行、客户端和服务端计数一致、各场景的时间线计数、报告的各个表、失败表、只算成功的吞吐、每轮的起止时间；一次性 MySQL 上造数据（拒绝非空库，造出来的账号都不能登录），一条带参数的查询是 Prepare、Execute、Close 各一次，每个新连接一条 SET NAMES，只统计这一轮。变异测试：改错 56 处（service.go 的读取结果和重建计数 9 处、计数器 5 处、main.go 的装配 2 处、feedbench 的统计和发请求 8 处、读 `/metrics` 6 处、场景计划和语句统计 12 处、失败归类和成功吞吐 14 处），全部被抓住。验证：Windows 全量（一次性 MySQL 和 RabbitMQ）408 个通过、4 个跳过；Linux 模拟 CI（gofmt、vet、编译、-race）410 个通过、2 个跳过、没有数据竞争；镜像 2c4d3fc29372；隔离 Compose 真实浏览器验收通过；gostream-dev 只重建 api 和 worker：时间线计数从 0 开始，一次 `GET /feed` 记 1 次 `rebuilt` 和 1 次成功的重建，19080 上 `/metrics` 仍是 404。

### 数据库连接池（M6 第四步的后续）

第四步的测量发现：`database/sql` 默认只留 2 个空闲连接，32 个并发时每个请求平均新建 0.6 个 MySQL 连接，关掉的连接在 TIME_WAIT 里把 API 容器的 28232 个本地端口占满，2.3%～2.6% 的请求返回 500。这一步给连接池设好参数，再用同一个脚本前后对比。没有数据库迁移，接口和页面都不变。

- `internal/database`（用户编写）：`Pool` 有四个参数，`MaxOpen`（最多同时打开，到了上限的请求排队）、`MaxIdle`（用完还回来时最多留几个空闲的）、`MaxLifetime`（一个连接最多用多久）、`MaxIdleTime`（最多空闲多久）。`OpenDB(dsn, pool)` 在第一次 Ping 之前把它们设到连接池上，`OpenGORM(dsn, pool)` 传下去。零值表示这一项沿用 `database/sql` 的默认值，所以 `Pool{}` 和原来完全一样；这也避开了 `SetMaxIdleConns(0)` 的坑，它的意思是一个空闲连接都不留。
- 配置：`config.yaml` 的 `database` 一节，默认最多 50 个连接、留 50 个空闲、3 分钟换新、空闲 1 分钟关闭；四个 `GOSTREAM_DB_*` 环境变量覆盖（见“配置本地环境”）。空闲数和上限一样，是驱动 go-sql-driver/mysql 的 README 建议的，小了连接就会频繁开关；最长使用时间按它的建议取小于 5 分钟。上限 50 是为 MySQL 默认的 151 个连接留余量：API 50 个、worker 固定 10 个，部署两个 API 也够。YAML 里没写的项用代码里相同的默认值，旧配置文件照样能用；DSN 有密码，仍只从 `GOSTREAM_DSN` 读。
- 连接池指标：API 用 client_golang 自带的 `collectors.NewDBStatsCollector` 在调试端口的 `/metrics` 上导出 `go_sql_*{db_name="gostream"}`：打开、使用中、空闲的连接数，排队等连接的次数和总时间，以及因为空闲已满、空闲太久、用够时长而关掉的连接数。feedbench 的报告据此多了一张“API 的连接池”表。
- 测量脚本：`compose.bench.yaml` 把四个 `GOSTREAM_DB_*` 透传给两个 API（运行脚本的 shell 里设了才传），报告开头写明这次用的设置。

前后对比：同一个镜像（74fd5103054e）连着测两次，第一次用环境变量把参数设回 `database/sql` 的默认值，第二次用新的默认值。

| 项目 | 旧设置 | 新默认值 |
| --- | --- | --- |
| 32 并发吞吐，不开缓存 / 缓存命中（成功的请求/秒） | 2983 / 3748 | 7290 / 8521 |
| 32 并发的失败占比 | 6.89% / 5.55% | 0 / 0 |
| 32 并发 p99（毫秒） | 27.2 / 21.6 | 11.1 / 9.50 |
| 每轮因空闲已满关掉的连接（32 并发） | 约 4.1 万 / 4.2 万 | 0 / 0 |
| 50 个请求同时未命中，p50（毫秒） | 12.7 | 9.66 |
| TIME_WAIT 最多（api / api-nocache） | 28242 / 28246 | 56 / 40 |
| 整次测量 MySQL 收到的新连接 | 252617 | 322 |

每秒 200 个请求的场景基本不变（两种设置下本来都不新建连接）。代价是连接一直开着：MySQL 那边同时连着的最多从 53 个变成 84 个（两个 API 一起开着）。修好以后缓存的作用也看得更清楚了：32 个并发时命中比不开缓存每秒多成功 17%。完整数字和解读见 [Feed 首页缓存测量](docs/learning/14_feed_cache_benchmark.md) 第 10 节。

```bash
GOSTREAM_DB_MAX_OPEN_CONNS=0 GOSTREAM_DB_MAX_IDLE_CONNS=2 GOSTREAM_DB_CONN_MAX_LIFETIME=0 GOSTREAM_DB_CONN_MAX_IDLE_TIME=0 bash scripts/feed-benchmark.sh
```

上面这条用旧设置测；不带这些变量就是新默认值。

已知限制：上限是按“一个 MySQL、最多两个 API”估的，API 副本再多就要调小上限或调大 MySQL 的 `max_connections`；到了上限，请求要排队等别人还回连接，`/readyz` 的 Ping 也一样（最多等 1 秒，超时返回 503），这次的测量没有压到上限（等连接 0 次）；worker 的连接池是写死的，不能配置；`interpolateParams=true` 和直方图的细桶还没做，放到下一小步，各自单独测。

默认测试覆盖：连接池（假的连接器加 `testing/synctest` 的假时间，不用 MySQL）——零值和负数沿用默认值（还回 4 个留 2 个）；上限 4、空闲 3 时还回 4 个留 3 个，再借 3 个不新建；上限 2 时第三个请求排队、等到超时；用够时长的连接还回来就关掉；空闲 1 分钟以上的连接被关掉，半分钟的不动；不设两个时长时放一个小时也不关；连不上 MySQL 时 `OpenDB` 返回错误。一次性 MySQL 上：`OpenDB` 返回的池子已经有上限，Ping 用的连接留着，第四个连接要排队；`OpenGORM` 用的是同一个上限。配置——没有 `database` 一节时用默认值；YAML 少写的项保留默认值；环境变量覆盖 YAML（包括设回 `database/sql` 的默认值）；不是整数或时长的值启动失败，错误信息只说变量名、不带值；DSN 写进 YAML 被拒绝；仓库里的 `config.yaml` 和代码里的默认值一致；校验的各种边界（0 表示不限、空闲至少 1、不能比上限多、时长不能为负）。装配——配置的四项都传到 `database.Pool`（API 和清理命令各一份）；`/metrics` 里有九个 `go_sql_*` 指标且 `db_name` 是 `gostream`，没有数据库时一个都没有；worker 的连接池是 10、10、3 分钟、1 分钟。feedbench——多个序列相加、没有的指标认得出来；连接池计数每轮的增量、上限、平均每次等多久；旧镜像（没有这些指标）不出这张表的行。Compose 测试检查调试端口上的连接上限是 50。变异测试：改错 46 处（连接池 8 处、配置 20 处、三个程序的装配 7 处、feedbench 11 处），全部被抓住；参考实现、用户代码和合并后的代码各跑过一遍。验证：Windows 全量 428 个通过、4 个跳过；Linux 模拟 CI（gofmt、vet、编译、-race）430 个通过、2 个跳过、没有数据竞争；镜像 74fd5103054e；隔离 Compose 真实浏览器验收通过；gostream-dev 只重建 api 和 worker：连接上限 50、日志没有 ERROR。

### 查询参数和细桶（M6 第四步的后续）

第四步测出来的另外两项也改掉了，同一个镜像开关前后各测一次。没有数据库迁移，接口和页面都不变。

- 带参数的查询一次发出：DSN 加 `interpolateParams=true`，驱动把参数转义后拼进 SQL，一个命令、等一次回复。不加时，`database/sql` 会在 MySQL 上先准备、再执行、再关闭，三个命令、等两次回复（关闭不等回复；第四步写成“三次往返”，不准确）。只有 `utf8mb4` 这类安全的字符集能这样做，GBK、Big5 等会被驱动拒绝。结果改走文本协议，由 `database/sql` 按 `Scan` 的目标类型转换，项目里的 `Scan` 都扫进有类型的变量。`compose.yaml` 里 api 和 worker 的 DSN 默认打开，`COMPOSE_MYSQL_INTERPOLATE_PARAMS=false` 关掉（只在测量对比时用）；`.env.example`、CI 和 `scripts/integration-test.sh` 的测试 DSN、容器测试的 DSN 也打开，测试和线上用同一种发法。没选 GORM 的 `PrepareStmt` 缓存：每个连接都在 MySQL 里留着预处理语句，全局最多 16382 个。
- 耗时直方图的桶从 14 个变 21 个（`internal/observe/metrics.go`，用户让我直接改）：1～2.5 毫秒每 0.25 毫秒一格，再往上 3、4、5、7.5、10 毫秒，10 毫秒以上不变。原来命中和不开缓存都落在一个 1～2.5 毫秒的桶里，服务端 p50 都估成 1.75。
- feedbench：报告里的语句说明讲两种发法；文本语句的清单超过 100 个字符截断。测量脚本的报告开头写明这次是否打开了 `interpolateParams`。

同一镜像（1516fb309942）前后对比：

| 项目 | interpolateParams=false | interpolateParams=true |
| --- | --- | --- |
| 每秒 200 个，p50：不开缓存 / 缓存命中（毫秒） | 2.48 / 2.34 | 1.82 / 1.91 |
| 32 并发吞吐：不开缓存 / 缓存命中（成功的请求/秒） | 7781 / 9558 | 11077 / 12446 |
| 每请求发给 MySQL 的命令：不开缓存 / 缓存命中 | 9 / 6 | 3 / 2 |
| 每请求在 MySQL 里的时间：不开缓存 / 缓存命中（毫秒） | 0.62 / 0.43 | 0.38 / 0.27 |
| 服务端 p50（细桶估算）：不开缓存 / 缓存命中（毫秒） | 1.48 / 1.41 | 0.80 / 0.86 |

吞吐提高 30%～42%，每请求在 MySQL 里的时间少 35%～39%。细桶以后服务端估算分得出命中和不开缓存。一个反直觉的结果：打开以后，每秒 200 个时缓存命中比不开缓存慢约 0.1 毫秒。命中路径要先从 Redis 读 ID、再读内容（两次不能并在一起的往返），加两条 MySQL 查询，一共 4 次往返；不开缓存是 3 条又快又便宜的 MySQL 查询。32 个并发时命中仍然多成功 12%，每请求在 MySQL 里的时间少 35%：这个缓存的作用是给数据库减压，不是降低单个请求的延迟。详见 [Feed 首页缓存测量](docs/learning/14_feed_cache_benchmark.md) 第 11 节。

```bash
COMPOSE_MYSQL_INTERPOLATE_PARAMS=false bash scripts/feed-benchmark.sh
```

上面这条测关掉时的情况；不带这个变量就是打开。

已知限制：改完以后服务端耗时大多在 1 毫秒以下，最忙的又成了 0.5～1 毫秒这一格，桶要跟着实际耗时调，这次没再改；命中路径的两次 Redis 往返可以用 Lua 脚本或整页缓存合成一次，没有做；本地 `.env` 里的 DSN 没有这个参数也能用，只是每条查询多等一次回复。

默认测试覆盖：直方图的桶正好是这 21 个，20 毫秒的请求在 10 毫秒那格之上。feedbench 统计语句的 MySQL 测试分两种发法各跑一次：准备再执行时是 3 个 Prepare、3 个 Execute、3 个 Close，拼参数时这三条变成文本 SELECT（MySQL 归一化后是 ``SELECT `id` FROM `videos` WHERE `id` > ? LIMIT ?``），两种情况算出来都是 5 条查询。语句截断去掉反引号、按字符截到 100 个并加省略号。全量测试（Windows 和 Linux -race）和容器测试都在打开 `interpolateParams` 的情况下通过。变异测试：改错 7 处（桶删一个、改回旧列表、挪动一个边界，截断的四种写错法），全部被抓住。验证：Windows 全量 428 个通过、4 个跳过；Linux 模拟 CI 430 个通过、2 个跳过、没有数据竞争；镜像 1516fb309942；隔离 Compose 真实浏览器验收通过；gostream-dev 只重建 api 和 worker：两个都打开了 `interpolateParams`，一次 `GET /feed` 后 API 账号的 Prepare 一个没多。
