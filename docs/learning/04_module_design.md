# GoStream 模块设计与数据流

这是与 00_project_roadmap.md 配套的设计说明。已有接口来自当前源码；标明“拟定”的接口/表尚未实现。
不把逻辑模块数量等同于进程或微服务数量，不在本轮搬迁现有文件。

## 1. 通用分层与数据归属

```text
HTTP Handler：绑定参数，取得认证身份，映射状态码和 JSON
    ↓
Service：业务校验、用例编排、事务边界和调用依赖
    ↓
Repository：参数绑定、查询/写入、映射存储错误
    ↓
MySQL
```

Handler 不决定客户端传入的 author_id 是否可信，当前用户身份必须来自 JWT 中间件。
路径 id 表示操作目标，不表示操作者身份。
跨多次写入的事务由用例统一组织，事务内 Repository 必须共享同一个事务连接。
新模块按此划分；视频 Handler 的历史 SQL 在相关用例演进时提取，不为统一外观集中重写。
当前部分 Repository 直接返回展示字段是已有实践；模块变复杂后再引入专门内部类型，不为了分层重复所有结构体。

## 2. 用户与认证

业务目标：用户能安全注册、登录，后续写操作识别真实操作者。

- 现有接口：POST /users、POST /login、POST /auth/refresh、POST /auth/logout、GET /me。
- 持久数据：users；username 唯一，password_hash 保存 bcrypt 结果。登录会话在 Redis 哈希 gostream:auth:v1:session:{会话ID} 中，不进 MySQL。
- 依赖：MySQL、JWT 签名工具；登录会话存 Redis（未配置时存本进程内存）；注册不依赖 Redis/MQ。
- 流程：绑定凭据 → Service 校验 → Repository 查询/保存 → 校验密码 → 新建会话 → Handler 签发带会话 ID 的 access token（15 分钟），refresh token 写入 HttpOnly Cookie。
- 关键失败：重复用户名、错误凭据、token 过期、会话已结束、refresh token 被重复使用、用户已不存在、数据库或 Redis 故障。
- 刷新与撤销（M3 已实现）：refresh token 为“会话ID.密钥”，Redis 哈希只存密钥的 SHA-256，7 天滑动过期；每次刷新用 Lua 脚本原子轮换，已换掉的旧 token 再出现就删除整个会话；中间件每个请求确认会话还在，退出后已签发的 access token 立刻失效；Redis 故障时中间件只按签名放行（最多 15 分钟），登录和刷新返回 503；退出删不掉会话时也返回 503，不清 Cookie，让用户稍后再退（2026-12-21 起）。
- 当前限制：两个标签页同一瞬间刷新会被当成重复使用而注销会话；没有查看或下线其他设备的功能；改版前签发的不带会话 ID 的 token 不再被接受。
- 登录限流（M3 已实现）：POST /login 按客户端 IP 每分钟 10 次、POST /users 每小时 10 个，由 internal/ratelimit 的 Gin 中间件在 Handler 之前判断，超限返回 429 + Retry-After，不会走到 bcrypt；Redis 故障时降级为单机计数。没有按账号限流（会被用来锁住别人的账号）。
- 后续：输入边界；多设备会话列表与单独下线；刷新的短暂宽限期。
- 验收：错误密码不成功，响应不带哈希，非法身份不能写操作；登录限流故障策略可解释；退出后旧 token 立刻失效，重放旧 refresh token 会注销会话。

## 3. 上传与媒体访问

业务目标：用户上传文件，系统提供自己的播放/封面地址。

- 现有接口：POST /uploads/videos、POST /uploads/covers；GET/HEAD /media/videos/:filename、/media/covers/:filename。
- 数据：uploads；磁盘 uploads/videos、uploads/covers。
- 核心流程：JWT 身份 → 大小/格式检查 → 随机文件名 → 保存文件 → 写 uploads pending → 返回地址。
- 数据库写失败时尝试删除刚写入的文件；文件系统与数据库没有共享事务，删除失败必须记录并支持后续恢复。
- MP4 文件头检查是初步类型识别，不宣称完整转码或内容有效性审核。
- 媒体读取当前公开，不因为上传接口鉴权就认为播放地址私有。未来私有视频必须同时设计文件访问授权。
- Range 请求用于分段读取；与分片上传是两种不同能力。
- 清理命令只处理符合条件的过期 pending/deleting 上传；当前不会自动回收所有已删作品的文件。
- 分片接口（M5）：POST /uploads/sessions 创建会话、GET /uploads/sessions/:id 查询进度（第一步已实现）；PUT /uploads/sessions/:id/chunks/:index 上传一片、DELETE /uploads/sessions/:id 取消（第二步已实现）；POST /uploads/sessions/:id/complete 合并（第三步已实现）。路径里用 chunks/:index，不用最初拟定的 parts/:part，和代码里的叫法一致。
- 分片会话（第一步已实现）：存在 Redis，绑定创建它的用户，记录文件名、总大小、分片大小、片数、MD5 和过期时间；分片大小（5 MiB）、文件上限（1 GiB）、有效期（从创建起 24 小时，不延长）和每人 3 个没传完的上限都由服务端决定。用 Lua 脚本原子地清掉过期的、数一数、没满才创建；已收到的分片记在位图里。别人的会话和不存在的一样返回 404。MD5 只用来校验，不当作凭证，不做秒传。合并成功接回已有的 uploads pending → Publish 链路（第三步已实现）。
- 合并（第三步已实现）：会话状态 uploading → merging → completed。Lua 脚本抢锁（会话还在接收分片，或上一次合并的锁已经过期），记下随机令牌和 2 分钟后的过期时间；标记完成、放开锁都要令牌对得上，旧的锁持有者改不了已经被接手的会话。合并后的文件名是 {会话ID}.mp4：做两遍结果一样，uploads 唯一键冲突 1062 算已经写过。顺序是在会话目录里拼临时文件并校验（第 0 片的 MP4 文件头、每片的长度、整个文件的 MD5）→ 写 uploads pending → 改名进视频目录（两个目录要在同一个文件系统上）→ 标 completed 并空出名额 → 删分片目录：记录在、文件不在时清理命令删得掉记录，最后才标完成。合并最多 1 分钟、不随请求取消。文件本身有问题（400/415）时先放锁再像取消一样删掉会话；其他错误放回 uploading（503）。页面用 spark-md5 算摘要、3 片并发、localStorage 记会话 ID 以便续传，服务端没有分片上传时退回普通上传。
- 分片文件（第二步已实现）：存在 storage.chunk_dir 下以会话 ID 命名的目录里，第 i 片是 i.part；先写同目录的临时文件，边写边算 MD5，长度正好、摘要一致才改名（原子替换），所以正式分片任何时候都是完整的；先写文件、再用 Lua 在会话还在接收时 SETBIT，位图和会话同时过期。取消先用 Lua 删会话、位图和名额，再删目录；删不掉的目录、取消时还在传的分片和过期会话留下的分片由清理命令删除（第四步已实现）。
- 遗留分片清理（第四步已实现）：cmd/cleanup-uploads 调用 internal/video/chunk_cleanup.go 的 ChunkCleanupService。以 Redis 为准，和 API 的判断一致：只看分片目录下名字是会话 ID 的目录（Lstat，文件和符号链接不碰），10 分钟内有改动的不动，会话不存在或 completed 才删，uploading、merging 和不认识的状态不动。会话结束后不会复活（ID 不重复使用、completed 不回退、脚本不会重建已删除的哈希），所以查一次就能删，不加锁；查会话出错或没配 Redis 时一个都不删。合并好的视频有 uploads pending 记录，仍由原来的过期清理处理。分片单独限流（每人每分钟 300 片），取消用写操作额度。

## 4. 视频作品与发布

业务目标：把上传资源变成可浏览的作品，并管理本人作品。

- 现有接口：POST /videos、GET /videos/:id、GET /videos、GET /me/videos、DELETE /videos/:id。
- 数据：videos；引用 uploads 中属于作者的视频/封面资源。
- 发布流程：校验标题/地址 → 开启事务 → 锁上传记录并检查归属/状态 → 创建作品 → 更新 uploads 为 published → 提交。
- 清理与发布通过相同上传记录的行锁协调；不能在锁释放后凭之前读到的 pending 状态直接删除文件。
- 当前作品写入 videos 就表示发布，没有独立审核队列；uploads.status 不作为作品可见性字段。
- 删除作品按 id + author_id 条件执行；点赞、评论依赖外键级联删除，物理媒体仍保留。
- 详情缓存（M3 已实现）：GET /videos/:id 经 VideoService 读取，依次为进程内 go-cache（5 秒）、Redis（key gostream:video:v1:{id}，只缓存公开字段，TTL 10 分钟加 0～60 秒随机值）、经 singleflight 合并的 MySQL 回源；两层缓存都实现 VideoCache 接口，本地缓存包在 Redis 外面。MySQL 确认不存在时写 30 秒“不存在”标记，发布事务提交后清除；删除先删库，再在两层缓存写 30 秒的“不存在”标记当墓碑（2026-12-19 起；原来直接删缓存）：回写用 SET NX，Redis 没写进去时本地也不记，所以删除前读到旧数据、删除后才写回的请求盖不掉墓碑；写墓碑失败时旧数据最多保留到过期（≤11 分钟），其他实例的本地缓存最多再陈旧 5 秒；Redis 读写失败只记日志并降级到 MySQL。
- 最新流时间线（M3 已实现）：feed.Service 先问 RedisTimeline（有序集合 gostream:feed:latest:v1:ids 存补零 ID 和毫秒发布时间，哈希 gostream:feed:latest:v1:videos 存公开字段，底部哨兵 end/more），回答不了再查 MySQL；重建读 Window()+1 行并用 singleflight 合并。video 包用自己定义的 LatestFeed 接口在发布提交后、删除成功后让时间线失效，不 import feed 包，由 main.go 把 feed.Service 传给视频 Handler。
- 后续发布事务扩展：同一事务写出 video.published 事件的 outbox 行，提交后由 Worker 转发。
- 验收：A 不能发布 B 的资源，不能删 B 的作品；事务失败无半条作品；清理竞争不破坏已发布作品。

## 5. Feed 与内容组装

业务目标：浏览者得到有序的一批作品与继续加载的位置。

- 现有接口：GET /feed?limit=10&cursor=...；独立 internal/feed。
- 当前实现：按 created_at DESC,id DESC，组合游标、limit+1；只读 videos 的公开字段。
- 返回：videos、next_cursor、has_more；前端保存 next_cursor，不自行解析或修改。
- 当前接口不是推荐模型，也不记录实际观看进度。
- M0：接通页面；计划索引 idx_videos_created_at_id(created_at,id)；批量查询作者、点赞数和用户点赞状态。
- 个人点赞状态读取需要明确的可选认证：无 token 按游客处理；提供了无效 token 时返回 401，不能悄悄认为已登录。
- 批量组装保持原始排序，不能因数据库 IN 查询顺序不确定而打乱列表。
- 公共缓存保存公开视频实体/公共计数，个性化状态按当前请求补充。
- 关注流已实现：GET /feed/following（需登录）；推荐流将来可独立 GET /feed/recommended，不共用 latest 的时间过滤。
- 推荐接口边界：输入用户/会话与续读标记，返回有序候选 ID 和下一标记；Feed 批量补全及检查可展示性。
- 推荐会话快照、去重和行为事件均是后续方案，当前不创建空的推荐微服务。
- 验收：同时间边界、删除边界、新插入、空批次、失效游标、刷新与追加、请求竞态都可验证。

## 6. 点赞与评论

业务目标：用户对公开作品互动，作者/本人权限边界清楚。

- 现有点赞接口：PUT /videos/:id/like、DELETE /videos/:id/like、GET /videos/:id/like。
- 数据：video_likes；(user_id,video_id) 唯一；重复点赞/取消幂等。2026-12-22 起（M7 第三步）：点赞先存进 RabbitMQ 就回复，worker 批量写库，用不了时 API 直接写；每一行记最后一次操作的时间（version）和结果（liked），更旧的和重复的操作跳过，取消点赞不删行。见 [26 号文档](26_like_queue.md)。
- 现有评论接口：POST/GET /videos/:id/comments、DELETE /comments/:id。
- 数据：video_comments；同一用户可发多条评论，不对 (user_id,video_id) 加唯一约束。
- 评论校验去掉首尾空白、1～500 Unicode 字符；只允许删除本人评论。
- 当前同步 MySQL 写入是成功依据；重复请求、唯一键错误与真实数据库错误要区分。
- 事件（M4 第一步已实现）：新增点赞、评论与 like.created / comment.created 事件在同一个事务里写入 outbox_events；重复点赞回滚、不产生事件；给自己的视频点赞或评论不产生事件；取消点赞、删除评论不产生事件，也不撤回已写的事件。（M7 第二步起，给自己的视频点赞、取消点赞写 like.changed，只用来重新数点赞数，不通知任何人。）
- 评论重复发送是否防重需要单独产品约定，不能把重复内容一律当成重复请求。
- 验收：两个用户点赞数一致、个人状态不同；重复点赞不增加记录；删除他人评论失败；不存在视频不能新增互动。

## 7. 关注关系与关注流（已实现）

业务目标：A 关注 B，关注流只展示 B 等已关注作者的作品。

- 已实现模块 internal/follow：Handler → Service → Repository。目录名采用 follow，不再使用早期规划的 social/。
- 表 follows(follower_id,followee_id,created_at)：联合主键防重复；idx_follows_followee_id 用于粉丝方向查询；两个外键指向 users(id)，不级联删除（当前没有删除用户的功能）；CHECK (follower_id <> followee_id) 兜底禁止自关注。迁移 006 与 schema.sql 建出的结构一致。
- 操作者 follower_id 只来自 JWT，目标 followee_id 来自路径；请求体中的身份字段被忽略。
- 接口约定：PUT /users/:id/follow 首次与重复均为 204，自关注 400，目标不存在 404；DELETE /users/:id/follow 一律 204（关系不存在即已达成目标）；GET /users/:id/follow 返回 {"following": bool}，目标不存在 404，禁止共享缓存。
- Repository 用 INSERT … SELECT 在一条语句中检查目标存在并插入，用主键冲突 1062 识别重复；Service 拒绝自关注，并把重复关注视为成功。Repository 仍区分"新建"和"已存在"，M4 只对首次关注产生通知事件。
- 关注流：GET /feed/following 需登录，只取当前用户关注的作者，沿用 created_at、id 稳定排序、limit+1 与批量元数据。Service 的 list 由两种流共用，fetch 决定数据来源。游标在签名内记录 latest/following，不能混用，也不携带身份。续读没有快照，翻页期间关系变化会影响后续页。
- 关注流的取法（2026-12-22 起，见[关注流](27_following_feed.md)）：每个关注的作者用索引 (author_id, created_at) 取最新的 limit+1 个，合起来排序；关注超过 100 人的读者在 Redis 里有收件箱，作者发布时由 worker 推进去，粉丝超过 1 万的作者（表 big_authors）不推，读的时候取。
- 不把关注关系和缓存同时当作两份事实；MySQL 是事实，收件箱只放视频 ID，每次读都去 MySQL 核对，拿不准就直接查 MySQL。
- 发布视频、关注别人时，在同一个事务里写发件箱事件 video.published、follow.created，由 worker 更新收件箱。
- 页面：详情页作者信息下方的关注按钮；游客先登录，作者本人不显示，状态以后端 GET 结果为准。
- 验收：关系 API 已由单元、HTTP、真实 MySQL 集成和端到端测试覆盖（有向、幂等、自关注、目标不存在、未登录、非法 ID、跨账号隔离）；关注按钮、关注流与关注标签页已通过 Chromium 夹具与隔离 Compose 真实浏览器验收；MySQL 集成和端到端测试验证多账号筛选、同一时间边界不越界、取关后不可见和游标不能混用。

## 8. 事件、Worker 与通知（M4 已完成）

业务目标：互动成功后可靠产生作者提醒；服务故障后可以补处理。

- 事件（第一步已实现）：event_type 为 like.created 或 comment.created，同时是发到 RabbitMQ 的 routing key；payload 只含 ID（actor_id、author_id、video_id，评论另有 comment_id），不携带密码、token 或会变的展示内容；event_id 用发件箱自增的 id，时间用 created_at。没有 version 字段：以后改 payload 要兼容已经写入的旧事件。
- 表 outbox_events（第一步已实现，007 迁移）：id、event_type、payload JSON、created_at、published_at（NULL 为待发送），索引 (published_at, id)；由 internal/outbox 的 Add 在业务事务里写入。
- 投递员（第二步已实现，internal/outbox/relay.go）：读已提交事务里按 id 用 SELECT … FOR UPDATE SKIP LOCKED 领取最多 100 条待发事件，多个 worker 不会领到同一条；读已提交不加间隙锁，领取期间新事件仍可写入（可重复读下会被挡住，已实测）。先发布、等确认，再只给已确认的事件写 published_at，同一事务提交；失败等待 1、2、4… 秒，最多 30 秒，成功后恢复每秒轮询；每小时按 MySQL 时钟分批（每批 1000 行）删除发出满 7 天的事件。
- 表 notifications（第三步已实现，008 迁移）：id、recipient_id、actor_id、event_id、event_type、video_id、comment_id（只有评论通知有）、created_at（事件发生的时间）、read_at（NULL 为未读，第四步使用）；唯一键 (recipient_id, event_id) 去重，索引 (recipient_id, id) 留给通知列表。recipient、actor、video 有外键，video 带 ON DELETE CASCADE（视频删除时通知一起删，否则有通知的视频删不掉）；comment_id 不加外键，删评论不撤回通知。
- 消费者（第三步已实现，internal/mq/consumer.go + internal/notification）：prefetch 10，手动确认；消息还原成 outbox.Event 后交给 notification.Service.HandleEvent。写入用 INSERT … SELECT … FROM videos：视频已删时插入 0 行，算处理完；1062（已有这条通知）算处理完；1452（用户不存在）算无效事件。处理完、数据库提交后才 ACK；无效事件（类型未知、内容解析不了、缺 ID 或时间、自己给自己）拒绝且不重新入队，进死信队列；其他错误（数据库不可用）把消息拿在手里原地退避重试（1、2、4…最长 30 秒），不退回队列，因为退回一次就计一次投递。停止时不应答，消息随连接关闭回到队列。实测 RabbitMQ 4.2：没确认就断开连接、带重新入队的拒绝都计一次投递，最多投递 6 次后以 delivery_limit 进死信，用来挡住让进程反复崩溃的消息。
- RabbitMQ（发布端第二步、消费端第三步已实现，internal/mq）：topic 交换机 gostream.events，routing key 即事件类型；仲裁队列 gostream.notifications 绑定 like.created、comment.created，x-delivery-limit 为 5，超过或被拒绝的消息经 fanout 交换机 gostream.events.dead 进 gostream.notifications.dead。发布用持久消息，message_id 为事件 ID，开启 publisher confirms 并以 mandatory 发布（没有队列接收会被退回，按未确认处理）；出错后关闭通道，下次重新连接。消息投递按可能重复处理，不宣称恰好一次。
- 业务事务提交但发布失败：outbox 保留待发；发布成功但标记失败：允许重发，由消费者去重。
- Worker（第二、三步已实现，第五步加上提示）：cmd/worker 读取 GOSTREAM_DSN、GOSTREAM_AMQP_URL，Redis（GOSTREAM_REDIS_ADDR、GOSTREAM_REDIS_PASSWORD）可选，写好通知后经 Redis 发布提示，发送失败只记日志；投递员和消费者是同一进程里的两个 goroutine；启动时连不上 MySQL 直接报错退出（Compose 会重启它），运行中 MySQL 或 RabbitMQ 不可用时退避重试、不退出；SIGTERM 或 Ctrl+C 取消 context，未标记的事件随事务回滚、未确认的消息回到队列，两个任务都停下后进程以退出码 0 结束。main 把 notification.ErrInvalidEvent 翻译成 mq.ErrReject，业务包不依赖 RabbitMQ。
- 接口（第四步已实现，都要登录）：GET /notifications?limit=&cursor=（id 倒序，游标是上一页最后一条的 id，limit 默认 20、最大 50）、GET /notifications/unread-count、PUT /notifications/:id/read（标记已读是幂等的“设成已读”，所以和点赞、关注一样用 PUT，不用最初拟定的 PATCH）、PUT /notifications/read?up_to=（全部已读只到页面上最新那条）。未读数靠 009 的 (recipient_id, read_at) 覆盖索引；前端原先每 60 秒查一次未读数，第五步起改为收到推送提示才查，推送断开时才轮询。
- 通知只给接收者读取（第四步已实现）：接收者只取自 JWT，每条 SQL 都带 recipient_id；别人的通知 ID 和不存在的 ID 一样返回 404，不暴露哪些 ID 存在。SSE 通道同样不能信任客户端传来的 recipient_id。
- 实时流（第五步已实现）：GET /notifications/stream 要登录，浏览器用带 Authorization 的 fetch 读取（EventSource 不能带请求头，不把长期 JWT 放进 URL）。worker 写好通知后往 Redis 频道 gostream:notifications:v1 发布 {"recipient_id":N}；每个 API 进程订阅这个频道，交给内存里的 Hub，Hub 按用户找到连接，往每条连接容量为 1 的 channel 里不等待地放提示，满了就合并。每人最多 5 条连接（429），关闭期间 503，没有 Redis 时不注册路由（404，前端只轮询）。连接每 25 秒写一行心跳并复查会话，最多活到 access token 过期；每次写设 10 秒写超时；服务关闭时 RegisterOnShutdown 先关 Hub，Shutdown 不必干等长连接。
- SSE 是提示通道，持久化通知是事实：提示里没有通知内容，页面收到后重新查未读数，所以提示可以丢。发布订阅不保存消息，API 重新订阅成功后给所有连接补发一个提示，页面每次连上先查一次；推送成功不等于已读。
- 消息处理不直接依赖用户当前是否在线；自己给自己互动在写事件时就已排除（第一步），消费端按事件 ID 去重。

## 9. 工程基础与依赖故障策略（目标）

| 组件 | 承担什么 | 故障时的目标行为 |
| --- | --- | --- |
| MySQL | 账号、作品、关系、互动、通知等事实 | 依赖写入不能假成功；就绪检查体现不可用 |
| Redis | 读缓存、限流、短期会话（登录会话、分片上传会话） | Feed 缓存可受控回源；分片会话不能假定丢失后仍可续传，Redis 出错时分片上传返回 503、普通上传不受影响；限流明确失败策略 |
| RabbitMQ | 异步事件传输 | 有 outbox 时交互写入仍可提交，事件延迟，恢复后补发 |
| 本地文件系统（2026-12-23 起 Compose 里换成对象存储，见 28 号文档） | 视频/封面/分片 | 上传失败不能发布空地址；回收必须先判断归属与生命周期；分片先写临时文件再改名，和 Redis 没有共同的事务，靠写入顺序（先文件后位图）和删除顺序（先 Redis 后文件）加上定期清理兜底 |
| SSE | 在线通知提示 | 页面退避重连、断开时退回轮询，连上时查一次未读数；Redis 中断时提示丢失，通知本身不受影响，也不回滚已经完成的互动 |

存活检查拟定 /healthz：进程可处理请求；就绪检查拟定 /readyz：关键依赖可服务。
Redis/MQ 是否导致不就绪取决于接口的降级策略，不能把所有可选依赖一概设为强依赖。
（2026-12-23 改了：/readyz 连 MySQL 也不查，只回答“还接不接新请求”；查 MySQL 的是 /healthz/mysql，见 28 号文档第 4 节。）
YAML/env 配置在启动时校验；统一管理 MySQL/Redis/MQ 连接和超时，不在每个请求里重新建立客户端。
日志记录请求 ID、操作和必要错误，不记录密码、密钥、完整 token 或上传文件内容。
pprof 受控开放；Compose 与 CI 使用隔离数据和测试账号，不自动对本地业务库执行清理。

## 10. 目录演进：只在需要时创建

```text
cmd/
  server/             当前 API 入口
  cleanup-uploads/    已有手动清理命令（M5 第四步起也删除残留的分片目录）
  worker/             M4 再创建
internal/
  user/ auth/         已有用户与认证
  video/              已有作品、上传、点赞、评论
  feed/               已有最新流
  follow/             M2 关注关系（关注流位于 feed/）
  notification/       M4 通知
  config/             M1 配置
  database/ httpx/    已有基础设施
  event/              M4 可靠消息抽象，届时按实际需求收敛
frontend/             M1 Vue 客户端；验收后再替换原 web 发布方式
scripts/migrations/   版本化数据库变更
docs/learning/        路线、模块设计、阶段说明
```

点赞/评论是否从 video 移出属于后续维护选择，不作为当前流程跑通的前置条件。
测试继续邻近对应包；跨进程/环境验收可单独归类，不集中搬走所有 *_test.go。

## 11. 设计变更规则

每个未来模块真正开工前，只细化当前模块的请求/响应、表、索引、权限和失败场景。
本文件中拟定的接口用于稳定方向，不要求现在一次性实现，也不伪装为已发布 API。
改变已实现接口时记录兼容策略和回归范围，不因为参考项目路径不同就批量改名。
性能提升必须有实测；微服务拆分必须有部署、团队或独立扩缩容需求，不能仅由模块多推导。
