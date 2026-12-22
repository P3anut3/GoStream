-- 粉丝太多的作者（超过 1 万）：发布时不再推进每个粉丝的收件箱，粉丝读关注流的时候自己来取。
-- worker 推送时发现谁的粉丝超过了，就写进这张表；只加不删，粉丝后来变少了也还是读的时候取，结果一样。
-- 已有数据库执行一次；新库由 schema.sql 创建。先执行它，再换 worker 和 API：新代码会查这张表。
CREATE TABLE big_authors (
    author_id BIGINT UNSIGNED NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (author_id),
    CONSTRAINT fk_big_authors_author FOREIGN KEY (author_id) REFERENCES users(id)
);
