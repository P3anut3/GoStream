package database

import (
	"database/sql"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// WrapSQL reuses a connection pool (also used by isolated driver tests).
// Explicit business transactions stay explicit; single SQL writes need no
// additional implicit transaction. Schema changes remain SQL migrations.
func WrapSQL(pool *sql.DB) *gorm.DB {
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: pool, SkipInitializeWithVersion: true}), &gorm.Config{
		DisableAutomaticPing:   true,
		SkipDefaultTransaction: true,
		Logger:                 logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		panic(err)
	}
	return db
}

// OpenGORM 按 pool 的参数打开连接池（见 OpenDB），再包成 GORM。
func OpenGORM(dsn string, pool Pool) (*gorm.DB, error) {
	db, err := OpenDB(dsn, pool)
	if err != nil {
		return nil, err
	}
	return WrapSQL(db), nil
}
