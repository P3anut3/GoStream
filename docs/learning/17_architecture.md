# 架构说明

这份文档说明 GoStream 现在由哪些部分组成、关键请求怎么走、怎么部署、数据怎么存，以及几个主要的设计取舍。内容按 2026-12-23（高流量改造第五步：多个 API 实例）的代码写成，图里的名字（路由、表、队列、Redis 用途）都和源码核对过；以后代码改了，以源码为准。每一步当时为什么这么做、怎么验证的，见[开发记录](16_development_log.md)。

## 1. 组件

```mermaid
flowchart TB
    browser["浏览器：Vue 3 页面<br/>用 fetch 读 SSE 推送"]
    gateway["网关：HAProxy<br/>每秒问每个实例还接不接请求"]
    subgraph api["API 进程（cmd/server），两个一样的实例"]
        mw["中间件：请求 ID → 访问日志 → 指标 → panic 恢复<br/>→ 截止时间 → 请求体限制"]
        handlers["接口：user、video、feed、follow、notification<br/>鉴权（JWT + 会话）、限流"]
        hub["Hub：按用户登记推送连接"]
        debug["调试端口：/metrics、/debug/pprof"]
    end
    subgraph worker["worker 进程（cmd/worker）"]
        liker["点赞消费者：攒一批写库"]
        relay["投递员：每秒领取待发送事件"]
        consumer["通知消费者：消息变成通知"]
        counter["计数消费者：重新数点赞数"]
        pusher["收件箱消费者：把新视频推给粉丝"]
    end
    mysql[("MySQL：10 张表<br/>含发件箱 outbox_events")]
    redis[("Redis：详情缓存、时间线、关注流收件箱<br/>限流计数、登录会话、上传会话、通知频道")]
    mq[("RabbitMQ：点赞队列<br/>交换机 gostream.events<br/>通知、计数、收件箱队列，死信队列")]
    storage[("对象存储：SeaweedFS，S3 协议<br/>视频、封面、还没合并的分片")]
    browser --> gateway
    gateway -- "页面、接口、推送" --> mw --> handlers
    gateway -- "看视频和封面，传分片" --> storage
    handlers --> mysql
    handlers --> redis
    handlers -- "签上传地址、合并、检查、删除" --> storage
    handlers -- "点赞：存好就回复" --> mq
    mq --> liker
    liker -- "写 video_likes 和发件箱" --> mysql
    redis -- "订阅收到提示" --> hub
    hub -- "推送提示" --> browser
    relay -- "FOR UPDATE SKIP LOCKED" --> mysql
    relay -- "发布并等确认" --> mq
    mq --> consumer
    mq --> counter
    counter -- "重新数，写 video_stats" --> mysql
    mq --> pusher
    pusher -- "推进粉丝的收件箱，记下心跳" --> redis
    consumer -- "写通知，唯一键去重" --> mysql
    consumer -- "发布提示" --> redis
```

- **网关**（`gateway/haproxy.cfg`）：浏览器唯一连得到的地方。页面和接口分给手上没做完的请求最少的那个 API 实例；每秒问一次每个实例的 `/readyz`，坏了的、说自己要停了的不再分；没做成的请求换一个实例再试（`POST` 发出去以后不试）。看文件和传分片直接转给对象存储，不经过 API。
- **API**（`cmd/server`）：两个一样的实例，自己身上不留别人没有的东西，所以随时可以加一个、换一个（[多个 API 实例](28_multiple_instances.md)）。每个实例是一个进程，按业务分包（`internal/user`、`video`、`feed`、`follow`、`notification`），大部分模块是 Handler → Service → Repository 三层。所有请求先经过 `internal/observe` 的中间件：给请求一个 ID（`X-Request-ID`）、请求结束时写一行 JSON 访问日志、记 Prometheus 指标、把 panic 变成 500；再经过 `internal/httpx` 的两个：给普通请求的 context 设 10 秒截止时间（推送连接、上传、合并和媒体文件除外），限制请求体大小。客户端中途断开造成的 5xx，访问日志和指标记成 499，日志从 ERROR 降成 WARN。需要登录的路由用 `internal/auth` 的中间件验证 JWT，并在 Redis 里确认这个登录会话还在；写操作再经过 `internal/ratelimit` 的限流。API 和 worker 的 Redis 客户端都装了 `internal/breaker` 的熔断器（go-redis 的 Hook）：连续 5 次调用失败以后 5 秒内不访问 Redis，调用直接失败、各功能照常降级，之后放一个调用去试探。
- **调试端口**：同一个进程的第二个监听地址，只提供 `/metrics` 和 `/debug/pprof`，用自己的路由表，公开端口上这两类路径是 404；Compose 里只映射到宿主机的 127.0.0.1，每个实例一个端口。
- **worker**（`cmd/worker`）：和 API 用同一个镜像、不同的入口，同时跑五件事。点赞消费者从点赞队列取出点赞、取消点赞，攒成一批（最多 500 个、最多等 5 毫秒），一个事务写进 MySQL；投递员（`internal/outbox`）每秒从发件箱领一批待发送事件（最多 500 条）发到 RabbitMQ；通知消费者（`internal/mq`、`internal/notification`）把通知队列里的消息攒成一批（最多 200 条、最多等 20 毫秒），一次写成作者的通知，再经 Redis 发布订阅告诉 API，一批里每个作者只提示一次；计数消费者从另一个队列取点赞、取消点赞的事件，攒 1 秒，把点赞变了的视频重新数一遍，写进 `video_stats`，启动时和每小时再对一次账；收件箱消费者从第四个队列一个一个地取事件，把新发布的视频推进粉丝的收件箱（2.5 节）。通知的提示发不出去时记下接收者，每秒补发一轮，Redis 恢复后补上。
- **MySQL** 存全部业务数据，是唯一的事实来源。**Redis** 里是缓存、关注流的收件箱、限流计数、登录会话、分片上传会话和通知提示这类能重建或重来的状态。**对象存储**里是视频和封面的文件，还有传到一半的分片；MySQL 里只记文件名。**RabbitMQ** 里有两类消息：API 存进去的点赞（还没写进 MySQL），和 worker 从发件箱发出去的事件。API 连不上它时，点赞改为直接写 MySQL。

## 2. 关键流程

### 2.1 首页（最新流）

```mermaid
sequenceDiagram
    participant B as 浏览器
    participant A as API
    participant R as Redis
    participant M as MySQL
    B->>A: GET /feed?limit=10（游客或带 token）
    opt 带了 token
        A->>R: 确认登录会话还在（Redis 出错时只按签名放行）
    end
    A->>R: 读时间线：ZREVRANGE 取这一页的 ID，HMGET 取视频字段
    alt 命中
        R-->>A: 这一页的视频
    else 时间线不存在
        A->>M: 读最新的 501 条（singleflight，同时只重建一次）
        A->>R: 写回时间线（ID 的有序集合和视频哈希）
    else 超出 500 条的窗口，或 Redis 出错
        A->>M: 按游标查视频
    end
    A->>M: 批量查作者名，批量读 video_stats 里数好的点赞数和自己有没有点过
    A-->>B: 200，videos、签名的 next_cursor、has_more
```

- 游标用单独的密钥（`GOSTREAM_FEED_CURSOR_SECRET`）签名，客户端改不了；最新流和关注流的游标不能混用。
- 时间线只缓存“最新 500 条的顺序和公开字段”，作者名和点赞数每次查 MySQL：点赞数变得快，放进缓存就要频繁失效。点赞数读的是 worker 数好的一行（`video_stats`），不现数，所以热门视频和普通视频一样快；代价是点赞以后一两秒才变（[点赞计数表](25_like_counts.md)）。发布、删除作品时用 Lua 脚本增量更新（加入这一个、修剪到 500 条，或者只删这一个），失败时退回整条删掉；时间线 1 分钟过期，下一次读取时重建（多读一条，判断窗口外还有没有更早的视频）。重建要先读 MySQL 再写 Redis，这期间的发布记进 `recent`、删除记进 `removed`（各留 10 秒），写回的脚本把它们合并、剔除，已经有完整的时间线时不覆盖（[时间线增量更新](23_timeline_incremental_updates.md)）。
- 每个请求这一页从哪里来记在 `gostream_feed_timeline_reads_total{result}`（hit、rebuilt、fallback、error）。
- 视频详情 `GET /videos/:id` 是另一套缓存：先查进程内缓存（go-cache，5 秒），再查 Redis，都没有时用 singleflight 合并同一个视频的并发回源；不存在的 ID 缓存 30 秒的“不存在”标记，防止反复打到 MySQL。删除作品时不是删掉缓存，而是写这个标记当墓碑；回写用 SET NX（key 不存在才写），删除前读到旧数据、删除后才写回的请求盖不掉它。进程内缓存每个实例各有一份：发布、删除以后往 Redis 频道发一条通知，每个实例听到就清掉自己的那一份，通知丢了还有 5 秒过期兜底。

### 2.2 点赞 → 通知 → 实时提醒

```mermaid
sequenceDiagram
    participant F as 粉丝的浏览器
    participant A as API
    participant M as MySQL
    participant W as worker
    participant Q as RabbitMQ
    participant R as Redis
    participant U as 作者的浏览器
    U->>A: GET /notifications/stream（一直开着）
    F->>A: PUT /videos/7/like
    A->>R: 确认会话，写操作限流计数，查视频在不在（缓存）
    alt 连着 RabbitMQ
        A->>Q: 把点赞和操作时间发进 gostream.likes，等确认（最多 1 秒）
        A-->>F: 204
        Q->>W: 攒一批，最多 500 个
        W->>M: 一个事务：写 video_likes，再写 outbox_events（like.created）
    else 没连着，或者等不到确认
        A->>M: 同一个函数，API 自己写这一个
        A-->>F: 204
    end
    loop 每秒
        W->>M: 领取待发送事件（FOR UPDATE SKIP LOCKED，每批最多 500 条）
        W->>Q: 发到 gostream.events，等发布确认
        W->>M: 标记 published_at，提交
    end
    Q->>W: 投递到 gostream.notifications
    W->>M: 写通知（这个事件已经写过就算成功）
    W->>R: 发布提示（失败就记下接收者，之后补发）
    W->>Q: 确认消息
    R->>A: 订阅收到提示
    A-->>U: 推送一行 notification 事件
    U->>A: GET /notifications/unread-count
```

- 点赞存进 RabbitMQ（仲裁队列，写到磁盘以后才确认）就算成功，平时 0.1 秒内写进 MySQL；MySQL 卡住时点赞照常，恢复以后再写。每个点赞、取消点赞都带操作时间，`video_likes` 的每一行记着最后一次的时间，更旧的和重复的都跳过，所以消息乱序、重复，或者 API 和 worker 各写了一遍，结果都一样（[点赞先进队列](26_like_queue.md)）。
- 点赞和发件箱事件在同一个事务里提交：要么都成功，要么都没有。没有变化的点赞不写事件；给自己的视频点赞、取消点赞没有人要通知，写的是 `like.changed`，只进计数队列。评论由 API 直接写 MySQL，评论和事件也在同一个事务里。
- `like.created` 同时进两个队列：通知队列和计数队列（`gostream.like-counts`）。计数消费者攒 1 秒、最多 2000 条，把涉及的视频去重，每个只重新数一遍：先锁住 `video_stats` 里的行，再数，再写回。写的是数出来的结果，不是加减，所以重复投递无害。
- 投递员只有在 RabbitMQ 确认收到、而且没有因为无队列接收被退回时，才标记 `published_at`。RabbitMQ 不可用时事件留在发件箱，退避（1、2、4…最多 30 秒）后重试。
- 消费者攒批：一批最多 200 条，从第一条起最多等 20 毫秒，一条 INSERT 写完、提交一次，再一次确认整批（prefetch 是两批的量，400）。一批里有坏消息、或者写入失败时，对半拆开再试，直到把坏的那条单独分出来。同一个事件只会有一条通知（唯一键 `(recipient_id, event_id)`），所以重复投递无害；事件本身有问题的消息进死信队列；数据库暂时不可用时原地退避重试，不退回队列。
- 推送只是“有新东西”的提示，通知以 MySQL 为准。Hub 给每条连接一个容量为 1 的通道，满了就合并；每人最多 5 条推送连接；每 25 秒一行心跳，心跳时复查会话；API 重新订阅成功时给所有连接补发一个提示。worker 发不出去的提示记下接收者（同一个人只记一次，最多 1 万人），每秒补发一轮；熔断打开时补发直接被拒绝，冷却时间到了，补发的那次调用就是试探。Redis 卡住时 API 的订阅连接不断、不会重新订阅，那时靠的就是这个补发。页面在推送断开、在后台或服务端没有推送时，每 60 秒查一次。

### 2.3 登录、刷新和退出

```mermaid
sequenceDiagram
    participant B as 浏览器
    participant A as API
    participant R as Redis
    participant M as MySQL
    B->>A: POST /login
    A->>R: 登录限流计数（每个 IP 每分钟 10 次）
    A->>M: 查用户，bcrypt 校验密码
    A->>R: 建会话：哈希里存 refresh 密钥的 SHA-256，7 天过期
    A-->>B: 200 access token（JWT，带会话 ID，15 分钟），Cookie gostream_refresh（HttpOnly，Path=/auth）
    B->>A: 之后的请求带 Authorization
    A->>R: 确认会话还在（退出后立刻 401）
    B->>A: POST /auth/refresh（浏览器自动带上 Cookie）
    A->>R: Lua 脚本：密钥对上就换新的，旧密钥再出现就删掉整个会话
    A-->>B: 新的 access token 和新的 Cookie
    B->>A: POST /auth/logout
    A->>R: 删除会话
    A-->>B: 204，清除 Cookie
```

- JWT 本身撤销不了，所以 token 里带会话 ID，每个请求查一次 Redis：退出、会话过期或被注销以后，已经签发的 token 立刻失效。
- refresh token 是“会话 ID.密钥”，Redis 里只存密钥的哈希；每次刷新都换新的，并记住上一个。上一个密钥再被使用，说明它可能被偷了，整个会话删掉。Cookie 是 HttpOnly（页面脚本读不到）、SameSite=Strict、只发给 `/auth`；access token 只放在页面内存里。
- Redis 故障时：已登录的请求只按签名放行（最多 15 分钟），登录和刷新返回 503。退出删不掉会话时也返回 503，不清 Cookie，页面提示稍后再试：要是照样返回成功，会话还在，Redis 恢复以后这次登录的 token 又能用，留着的 refresh token 还能一直刷新（2026-12-21 起，之前是只记警告、照样返回 204）。没有配置 Redis 时会话存在本进程内存。

### 2.4 分片上传

```mermaid
sequenceDiagram
    participant B as 浏览器
    participant A as API
    participant R as Redis
    participant S as 对象存储
    participant M as MySQL
    B->>B: spark-md5 算整个文件的 MD5
    B->>A: POST /uploads/sessions（文件名、大小、MD5）
    A->>S: 开始一次分片上传，拿到编号
    A->>R: Lua 脚本：没传完的不到 3 个才建会话，24 小时过期
    A-->>B: 201 会话 ID、分片大小 5 MiB、片数
    loop 每一片（页面同时传 3 片）
        B->>A: POST /uploads/sessions/ID/parts/N，带这一片的 MD5
        A-->>B: 这一片的上传地址，签名里写死了片号、长度和 MD5，15 分钟有效
        B->>S: PUT 这个地址（经过网关，不经过 API）
        S-->>B: 200，内容和 MD5 对不上是 400
    end
    Note over B,S: 刷新页面后查会话，收到了哪几片由 API 去问存储，重新选同一个文件只传缺的片
    B->>A: POST /uploads/sessions/ID/complete
    A->>R: 拿合并锁（带令牌，会过期）
    A->>M: 写一条 pending 的上传记录
    A->>S: 把分片合成 videos/ID.mp4
    A->>S: 看大小对不对，开头 512 字节是不是 MP4
    A->>R: 会话标记为 completed
    A-->>B: 200 play_url（再调用一次返回同样的结果）
    B->>A: POST /videos 发布，和普通上传一样
```

- 同一片重传结果一样；取消上传会删掉会话、空出名额。
- 合并不随请求取消：浏览器断开了也做完，下次调用直接拿到结果。每一步都可以重做：上次已经合过了，存储会说没有这次上传，这时看文件在不在。检查没通过的，文件、记录和会话都删掉。
- 取消不掉、过期了的分片上传，由手动的清理命令 `cmd/cleanup-uploads` 取消。没有配置 Redis 时不提供分片上传，页面退回一次传完的普通上传（100 MiB 以内）。
- 没有配置对象存储时（本机直接运行一个 API），分片传给 API、存在它的磁盘上，合并时拼成一个文件、核对整个文件的 MD5，再改名移进视频目录（M5 的做法，代码都还在）。

### 2.5 关注流

```mermaid
sequenceDiagram
    participant U as 作者的浏览器
    participant F as 粉丝的浏览器
    participant A as API
    participant M as MySQL
    participant W as worker
    participant Q as RabbitMQ
    participant R as Redis
    U->>A: POST /videos
    A->>M: 一个事务：写视频，再写 outbox_events（video.published）
    A-->>U: 201
    W->>Q: 投递员每秒投递事件，隔 2 秒再发一条心跳
    Q->>W: 按顺序，一个一个地取
    W->>M: 查作者的粉丝（超过 1 万就不推，记进 big_authors）
    W->>R: 推进粉丝的收件箱；处理到心跳，写下“推到哪了”
    F->>A: GET /feed/following
    A->>R: 读收件箱，顺便看“推到哪了”
    alt 有收件箱，推送没落后
        A->>M: 按 ID 取这一页，核对还在不在、还关注着没有
        A->>M: 关注的大作者，单独取他们最新的几个，合在一起
    else 关注不超过 100 人、没有收件箱、推送落后、Redis 出错
        A->>M: 每个关注的作者取最新的几个，合起来排序
        Note over A,R: 没有收件箱的，后台建一个，下次就有了
    end
    A-->>F: 200，videos、签名的 next_cursor、has_more
```

- 收件箱只放视频的 ID 和发布时间，最新的 100 个，留 24 小时。内容每次从 MySQL 取，所以删掉的视频、取关的作者马上就不见了，不用去改收件箱。
- 读者多看到一个不该有的，核对时会去掉；少了一个却没有人知道。所以建收件箱时先占位再读 MySQL，占位带令牌；推送有没有落后，靠和视频排在同一个队列里的心跳判断，落后超过 10 秒就改查 MySQL。细节见[关注流](27_following_feed.md)第 4、5 节。
- 每一页从哪里来记在 `gostream_feed_following_pages_total{source}`（inbox、light、missing、beyond、stale、error）。

## 3. 部署（Compose）

```mermaid
flowchart LR
    subgraph host["宿主机，只监听 127.0.0.1"]
        p1["19080 页面和 API"]
        p4["18404 网关的状态页"]
        p2["16060～16069 指标和 pprof，每个实例一个"]
        p3["15674 RabbitMQ 管理页"]
    end
    subgraph project["Compose 项目 gostream-dev"]
        gateway["gateway：haproxy 3.2"]
        api["api × 2<br/>健康检查 /readyz"]
        worker["worker<br/>同一个镜像，没有端口"]
        mysql[("mysql 8.4.9<br/>卷 mysql_data")]
        redis[("redis 8<br/>AOF，卷 redis_data")]
        mq[("rabbitmq 4.2<br/>卷 rabbitmq_data")]
        storage[("storage：seaweedfs 4.59<br/>卷 storage_data")]
    end
    p1 --> gateway
    p4 --> gateway
    p2 --> api
    p3 --> mq
    gateway --> api
    gateway --> storage
    api --> mysql
    api --> redis
    api --> mq
    api --> storage
    worker --> mysql
    worker --> mq
    worker --> redis
```

- 镜像 `gostream-api:dev` 用多阶段构建：Node 构建前端，Go 编出 `gostream`、`gostream-worker`、`gostream-cleanup-uploads`、`gostream-copy-media` 四个静态程序，最后放进 debian bookworm slim，用非 root 用户（10001）运行；API 同时提供前端的构建产物。
- api 等 mysql、redis 和 storage 健康以后才启动，不等 rabbitmq：连上之前点赞由它自己写库；gateway 等 api；worker 等 mysql、rabbitmq、redis。七个服务都是 `restart: unless-stopped`。
- api 收到 SIGTERM 后先让 `/readyz` 回答 503、端口不关，等 3 秒（网关发现、不再给新请求），再关掉推送连接、等手上的请求做完，最多 60 秒（`stop_grace_period` 是 70 秒）。worker 没确认的消息随连接关闭回到队列。
- 发布新版本用 `go run ./cmd/rollout`：先换 worker，再一次换一个 api 实例，新的没问题才停旧的，有问题自动撤回；`-rollback` 退回上一个版本。镜像有三个标签：`dev` 是要发布的，`running` 是正在运行的，`previous` 是上一个。直接 `up -d` 会把两个实例一起换掉。
- MySQL 只在数据卷为空的第一次启动时执行 `scripts/schema.sql`；已有的卷要手动执行 `scripts/migrations/` 里新的迁移。
- 宿主机上另外还开着 MySQL（13307）、Redis（16379）、AMQP（15673），都只在 127.0.0.1，方便本机工具连。密码都在 Git 忽略的 `.env.compose` 里。
- 性能测量（`scripts/feed-benchmark.sh`）和故障演练（`scripts/fault-drill.sh`）各起一个随机名字的一次性项目，不碰这个开发环境。

## 4. 数据表

```mermaid
erDiagram
    USERS ||--o{ VIDEOS : "发布"
    USERS ||--o{ UPLOADS : "上传"
    USERS ||--o{ VIDEO_LIKES : "点赞"
    VIDEOS ||--o{ VIDEO_LIKES : "被赞"
    VIDEOS ||--o| VIDEO_STATS : "数好的计数"
    USERS ||--o{ VIDEO_COMMENTS : "评论"
    VIDEOS ||--o{ VIDEO_COMMENTS : "下面的评论"
    USERS ||--o{ FOLLOWS : "关注别人"
    USERS ||--o{ FOLLOWS : "被关注"
    USERS ||--o| BIG_AUTHORS : "粉丝超过 1 万"
    USERS ||--o{ NOTIFICATIONS : "收到"
    USERS ||--o{ NOTIFICATIONS : "触发"
    VIDEOS ||--o{ NOTIFICATIONS : "关于"
    USERS {
        bigint id PK
        varchar username UK
        varchar password_hash "bcrypt"
    }
    VIDEOS {
        bigint id PK
        bigint author_id FK
        varchar title
        varchar play_url
        varchar cover_url
        timestamp created_at "两个索引：(created_at, id) 给最新流，(author_id, created_at) 给关注流"
    }
    UPLOADS {
        bigint id PK
        bigint user_id FK
        varchar saved_name UK
        varchar file_type "video 或 cover"
        varchar status "pending、published、deleting"
    }
    VIDEO_LIKES {
        bigint user_id PK
        bigint video_id PK
        tinyint liked "1 点赞，0 取消了"
        bigint version "最后一次操作的时间，微秒"
    }
    VIDEO_STATS {
        bigint video_id PK
        bigint like_count "worker 重新数出来写进去"
    }
    VIDEO_COMMENTS {
        bigint id PK
        bigint video_id FK
        bigint user_id FK
        varchar content
    }
    FOLLOWS {
        bigint follower_id PK
        bigint followee_id PK
    }
    BIG_AUTHORS {
        bigint author_id PK "发布时不推，粉丝读的时候取"
    }
    OUTBOX_EVENTS {
        bigint id PK
        varchar event_type "like.created、like.changed、comment.created、video.published、follow.created"
        json payload "只存 ID"
        timestamp published_at "NULL 表示还没发出"
    }
    NOTIFICATIONS {
        bigint id PK
        bigint recipient_id FK
        bigint actor_id FK
        bigint event_id "和 recipient_id 唯一"
        bigint video_id FK
        bigint comment_id
        timestamp read_at "NULL 表示未读"
    }
```

- 删除视频时，它的点赞、点赞数、评论和通知由外键级联删除；文件不删。
- `video_stats` 是从 `video_likes` 数出来的，丢了可以重建；没有某个视频的行就当 0 个赞。只有 worker 写它。
- `video_likes`、`follows` 用联合主键防止重复，`follows` 还有“不能关注自己”的 CHECK 约束。取消点赞不删行，改成 `liked = 0`，读点赞的地方都要带 `liked = 1`。
- `outbox_events` 不和别的表建外键：它只是待发送的事件，发出满 7 天由投递员删除；`notifications.event_id` 也就不设外键，靠和 `recipient_id` 的唯一键去重。`notifications.comment_id` 不设外键，评论删了通知还在，页面显示“评论已删除”。
- 只有 `scripts/schema.sql` 一个初始建表脚本，已有的库按 `scripts/migrations/` 的编号手动升级（目前到 013）。

## 5. 主要的设计取舍

| 决定 | 为什么 | 代价 | 记录在哪 |
| --- | --- | --- | --- |
| API 跑两个实例，前面用 HAProxy，一次换一个地发布 | 一个实例时，每次发布约 1 秒没人接请求，它挂了全站就没了。选 HAProxy 不选 nginx：开源版的 nginx 不会主动去问实例好不好，实例也没办法说“我要停了” | 原来只放在一个进程里的东西都要搬出去：文件、分片、进程内缓存、页面的静态文件、客户端 IP；网关自己只有一个，它挂了还是全站没 | [多个 API 实例](28_multiple_instances.md)第 2、3、5、7 节 |
| `/readyz` 不查 MySQL | 两个实例连的是同一个 MySQL，它一卡住，查了的话两个会同时被摘掉。MySQL 冻结 10 秒：查，370 次看视频、185 次点赞失败，推送全断；不查，一次都没有失败 | 要查 MySQL 的请求会等着、失败，网关不替它挡；MySQL 好不好要另外看 `/healthz/mysql` | 同上，第 4 节 |
| 视频放进对象存储，页面拿 API 签的地址直接传 | 几个实例要用同一份文件；大文件不进 API，别人的首页不跟着慢；合并不用再读一遍内容 | 多一个服务；整个文件的 MD5 服务端不再核对，只核对每一片；存储重启后约 17 秒内的上传要等 | 同上，第 6 节 |
| 点赞先存进 RabbitMQ 就回复，worker 攒一批写库 | 一个赞一个事务，每个都要等一次落盘，每秒两千多个就到头，MySQL 一卡点赞就卡。存进仲裁队列已经落盘，不会丢；一批合用一次提交 | “成功”从“在 MySQL 里”变成“在 RabbitMQ 里”，刚点完就刷新可能看不到；消息会乱序和重复，所以每次操作带时间，取消不删行；API 多依赖一个 RabbitMQ，用不了时退回直接写库 | [点赞先进队列](26_like_queue.md)，[故障演练](15_fault_drills.md)第 13 节 |
| 关注流推拉结合：关注超过 100 人的读者有收件箱，作者发布时推进去；粉丝超过 1 万的作者不推，读的时候取 | 只靠查询，成本跟着关注的人数涨，关注 1000 人时 64 个并发每秒 1156 页；用收件箱每秒 9626 页，和关注 200 人一样。全用推的话，百万粉丝的作者发一个视频要写百万份 | 关注多的读者看到新视频一般晚半秒左右，推送落后时最多晚 10 秒；多一个队列、一张小表，还要用占位、令牌和心跳保证不漏 | [关注流](27_following_feed.md) |
| 点赞、评论和事件同一个事务写进发件箱，再由 worker 投递，而不是写完库再直接发 MQ | 写成功和“要发通知”要么都发生、要么都不发生；RabbitMQ 挂了事件也不丢 | 通知至少晚一个轮询间隔（1 秒）；发件箱要定期清理 | 开发记录“事件发件箱（M4 第一步）”“投递员 worker（M4 第二步）” |
| 最少一次投递，消费者靠唯一键做到幂等 | 投递员和消费者崩溃、重连时都可能重复，与其避免重复，不如让重复无害 | 每个消费者都要能安全地重复处理 | 开发记录“通知消费者（M4 第三步）”，[故障演练](15_fault_drills.md)演练 4 |
| 点赞数单独一张表，由 worker 重新数出来 | 现数的成本和赞数成正比，10 万个赞的视频会拖慢整个首页。在点赞的事务里直接加 1 更糟：同一个视频的赞都要排队等同一行的锁，原型里从每秒 2214 个掉到 106 个。重新数而不是加减，消息重复也不会错 | 点赞数晚一两秒；赞越多，数一遍越久（10 万个约 27 毫秒），到百万级要换办法；多一张表和一个队列 | [点赞计数表](25_like_counts.md) |
| 消费者攒一批再写，失败时对半拆开再试 | 慢在每条通知单独提交、单独等落盘；一批合用一次提交，同一台机器上消费者从每秒约 81 条到 11193 条 | 没确认的消息从最多 10 条变成最多 400 条，崩溃时要重来的更多；有坏消息的那一批会慢下来 | [通知批量写](24_notification_batches.md) |
| 实时提醒用 Redis 发布订阅加进程内 Hub，推送只是提示 | worker 和 API 是不同的进程，API 也可能有多个实例；数据以 MySQL 为准，提示丢了不丢数据 | 提示可能丢：Redis 停掉时 API 重新订阅以后提醒所有连接，卡住时靠 worker 补发，都补不上时页面靠重连和轮询 | 开发记录“实时提醒（M4 第五步）”，故障演练演练 2 |
| SSE 而不是 WebSocket | 只需要服务端到浏览器的单向提示，走普通 HTTP；用 fetch 带 Authorization，不把 token 放进 URL | HTTP/1.1 下每个标签页占一个连接，所以页面在后台时断开改轮询；每人最多 5 条 | 同上 |
| 15 分钟的 JWT 加服务端会话 | 带会话 ID、每个请求查一次 Redis，退出立刻生效；refresh token 轮换，旧的再出现就注销整个会话 | 每个请求多一次 Redis 调用；Redis 故障时只能按签名放行，退出会失败（503，要等 Redis 恢复再退） | 开发记录“登录会话：刷新与撤销”“退出登录在 Redis 出问题时返回 503” |
| 时间线只缓存最新 500 条的顺序和公开字段 | 点赞数变得快，不缓存；发布、删除时增量更新（原来整条失效，发布一多就“刚建就删”），每分钟过期重建一次兜底，singleflight 防止同时重建 | 命中时仍要两条 MySQL 查询，实测单个请求不比不开缓存快，它的作用是给数据库减压 | 开发记录“最新流时间线缓存”，[缓存测量](14_feed_cache_benchmark.md)，[时间线增量更新](23_timeline_incremental_updates.md) |
| 详情两级缓存加空值缓存 | 热门视频在进程内留 5 秒，Redis 供多个实例共用；发布、删除时通知每个实例清掉自己的那一份；不存在的 ID 缓存 30 秒，防止反复穿透；删除时写这个标记当墓碑、回写用 SET NX，挡住来晚的旧数据 | 通知丢了的话，别的实例最多再显示 5 秒旧内容；写墓碑失败时只记日志，旧数据最多留到过期（≤11 分钟） | 开发记录“视频详情缓存”“视频详情删除时的墓碑” |
| Redis 客户端装熔断器（go-redis 的 Hook），连续 5 次失败打开、5 秒后放一个试探 | Redis 不可用时，每个请求都重新试一次、等满超时；熔断以后调用直接失败，现有的降级逻辑不用改，只是失败来得快 | Redis 回来以后最多再晚一个冷却期才重新用上，这段时间照旧降级；按“连续失败”跳闸，部分失败时可能不跳 | 开发记录“Redis 熔断（加固第二步）”，故障演练第 11 节 |
| worker 记下发不出去的提示，每秒补发一轮 | Redis 卡住时 API 的订阅连接不断、不会重新订阅，原来卡住期间的提示全丢；提示只是让页面去查未读数，所以记人不记提示，一个人补一个就够 | 只记在 worker 的内存里，重启就没了；Redis 收到了但回复超时时会重复补发；卡住的只是 API 和 Redis 之间时提示仍会丢 | 开发记录“补发提示（加固第二步的后一半）”，故障演练第 12 节 |
| 固定窗口限流，计数放 Redis，故障时改单机计数 | 多实例共用额度；一个 MULTI 里 INCR、EXPIRE NX、PTTL，实现简单 | 窗口交界处可能放过约两倍的突发；Redis 故障时各实例各算各的 | 开发记录“限流” |
| 分片上传：会话在 Redis，分片在对象存储，合并带锁 | 大文件能续传、能取消；同时到达的合并只做一次 | 依赖 Redis；要清理没人要的分片 | 开发记录 M5 的四节 |
| 连接池参数和 `interpolateParams` 按实测来定 | 默认只留 2 个空闲连接，高并发时耗尽本地端口；参数一次发出少等一次回复 | 连接一直开着；只适用于 utf8mb4 这类安全的字符集 | 缓存测量第 10、11 节 |
| 普通请求 10 秒截止时间，MySQL 会话 `lock_wait_timeout=5`，客户端断开的 5xx 记 499 | 依赖卡住时请求到点放弃，放开 goroutine 和连接；表被锁住时 MySQL 自己最多等 5 秒，等锁的线程不再越积越多；用户关页面不算服务器出错，不拉高 5xx | 截止时间只让 Go 这边放弃，MySQL 察觉不到客户端走了；`lock_wait_timeout` 只管表锁，行锁和慢查询没有服务端上限；推送、上传、合并和媒体文件不设截止时间 | 开发记录“超时与客户端取消（加固第一步）”，故障演练第 10 节 |
| 指标和 pprof 放在单独的调试端口 | 公开端口不暴露进程内部情况；只映射到 127.0.0.1 | 多一个端口和配置项 | 开发记录“指标与 pprof（M6 第三步）” |

还没做的（见 README 的“已知问题和限制”）：行锁和慢查询的服务端超时、API 订阅提示的连接卡住时主动重连、网关和各个存储的备份节点、文件的回收和定时清理。
