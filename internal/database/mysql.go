package database

import (
	"context"
	"database/sql"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// Pool 是 database/sql 连接池的四个参数。零值表示这一项不改，沿用 database/sql 的默认值：
// 打开的连接数不限、最多留 2 个空闲连接、连接用多久和空闲多久都不限。
// 只留 2 个空闲连接时，并发一高就会不停地新建、关闭连接（见 docs/learning/14_feed_cache_benchmark.md 第 5 节），
// 所以 API 和 worker 都显式设置。
type Pool struct {
	MaxOpen     int           // 最多同时打开多少个连接；到上限后，要连接的请求排队等别人还回来
	MaxIdle     int           // 用完还回来时最多留多少个空闲连接，多出来的直接关掉
	MaxLifetime time.Duration // 一个连接从建立起最多用多久，到时间就关掉，下次重新建
	MaxIdleTime time.Duration // 一个连接最多空闲多久，超过就关掉
}

// apply 把不是零值的参数设到连接池上。
// 零值跳过而不是照着设：SetMaxIdleConns(0) 的意思是一个空闲连接都不留，比默认的 2 个还糟。
func (p Pool) apply(db *sql.DB) {
	if p.MaxOpen > 0 {
		db.SetMaxOpenConns(p.MaxOpen)
	}
	if p.MaxIdle > 0 {
		db.SetMaxIdleConns(p.MaxIdle)
	}
	if p.MaxLifetime > 0 {
		db.SetConnMaxLifetime(p.MaxLifetime)
	}
	if p.MaxIdleTime > 0 {
		db.SetConnMaxIdleTime(p.MaxIdleTime)
	}
}

// OpenDB 创建连接池，设好池的参数，再用一次 Ping 确认 MySQL 连得上。
func OpenDB(dsn string, pool Pool) (*sql.DB, error) {
	db, err := sql.Open("mysql", dsn) //创建数据库连接池对象，不代表连接已经验证成功
	if err != nil {
		return nil, err
	}
	// 参数在第一次用之前设好：Ping 建的第一个连接也按这些规则管理。
	pool.apply(db)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second) //实际检查数据库是否可连接；这里最多等待 3 秒。
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}
