-- 关注流要从每个作者那里取最新的几个视频：索引里除了 author_id 还要有发布时间，倒着读几条就够，
-- 不用把这个作者的视频全部读出来排序。主键 id 自动跟在索引最后，同一秒发布的也有固定的先后。
-- 原来只有 author_id 的索引用不上了：新索引以 author_id 开头，按作者查、外键检查都能用它。
-- 已有数据库执行一次；新库由 schema.sql 创建。先执行它，再换 API；旧代码在新索引上照常能用。
ALTER TABLE videos
    ADD KEY idx_videos_author_created (author_id, created_at),
    DROP KEY idx_videos_author_id;
