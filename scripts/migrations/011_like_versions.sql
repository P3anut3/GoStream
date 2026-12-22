-- 点赞先进队列以后，同一个人对同一个视频的几次操作，写进来的先后可能和操作的先后不一样，
-- 同一次操作也可能写两遍。每一行记下最后一次操作的结果和时间，旧的来晚了就不算数。
--   version：最后一次操作的时间（微秒）。原来的行是 0，任何新操作都比它新。
--   liked：1 是点赞，0 是取消了。取消点赞不再删行：删掉就没地方记 version，晚到的旧点赞会把它又点上。
-- 数一个视频的赞现在要带 liked = 1，所以索引从 (video_id) 换成 (video_id, liked)。
-- 已有数据库执行一次；新库由 schema.sql 创建。先执行它，再换 worker 和 API；旧代码在新表上照常能用。
ALTER TABLE video_likes
    ADD COLUMN liked TINYINT(1) NOT NULL DEFAULT 1,
    ADD COLUMN version BIGINT UNSIGNED NOT NULL DEFAULT 0,
    ADD KEY idx_video_likes_video_liked (video_id, liked),
    DROP KEY idx_video_likes_video_id;
