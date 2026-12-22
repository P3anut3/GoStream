-- 视频的计数，每个视频一行，现在只有点赞数。点赞、取消点赞以后，worker 把这个视频的赞重新数一遍写进来；
-- 首页、关注流、详情页直接读这一行，不再每次 COUNT(*)。没有这一行就是 0 个赞。
-- 不放在 videos 表里：点赞时外键检查会给 videos 那一行加共享锁，在那一行上改计数会和点赞互相等。
-- 已有数据库执行一次；新库由 schema.sql 创建。
CREATE TABLE IF NOT EXISTS video_stats (
    video_id BIGINT UNSIGNED NOT NULL,
    like_count BIGINT UNSIGNED NOT NULL DEFAULT 0,
    PRIMARY KEY (video_id),
    CONSTRAINT fk_video_stats_video FOREIGN KEY (video_id) REFERENCES videos(id)
        ON DELETE CASCADE
);

-- 把已有的赞先数一遍。重复执行也没关系：数出来是多少就写多少。
INSERT INTO video_stats (video_id, like_count)
SELECT video_id, COUNT(*) FROM video_likes GROUP BY video_id
ON DUPLICATE KEY UPDATE like_count = VALUES(like_count);
