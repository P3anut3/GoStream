package database

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"gostream/internal/testutil/mysqltest"
)

// TestOpenDBSetsThePoolBeforeTheFirstQuery runs against the disposable MySQL server: the pool that
// comes back already has the limits, and the connection of the ping is kept for the next query.
func TestOpenDBSetsThePoolBeforeTheFirstQuery(t *testing.T) {
	db, err := OpenDB(mysqltest.ServerDSN(t), Pool{MaxOpen: 3, MaxIdle: 2, MaxLifetime: time.Hour, MaxIdleTime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if s := db.Stats(); s.MaxOpenConnections != 3 || s.OpenConnections != 1 || s.Idle != 1 {
		t.Fatalf("the ping's connection stays idle in a pool limited to 3: %+v", s)
	}
	ctx := context.Background()
	held := make([]func() error, 0, 3)
	for range 3 {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.PingContext(ctx); err != nil {
			t.Fatal(err)
		}
		held = append(held, conn.Close)
	}
	waiting, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := db.Conn(waiting); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a fourth connection waits at the limit of 3: %v", err)
	}
	for _, release := range held {
		release()
	}
	if s := db.Stats(); s.OpenConnections != 2 || s.Idle != 2 || s.MaxIdleClosed != 1 || s.WaitCount != 1 {
		t.Fatalf("two of the three stay for the next queries, one is closed: %+v", s)
	}
	var one int
	if err := db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("the pool still answers: %d, %v", one, err)
	}
}

// OpenGORM hands its pool to OpenDB: the GORM handle sits on a pool with the same limits.
func TestOpenGORMUsesThePool(t *testing.T) {
	db, err := OpenGORM(mysqltest.ServerDSN(t), Pool{MaxOpen: 4, MaxIdle: 3})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if s := sqlDB.Stats(); s.MaxOpenConnections != 4 {
		t.Fatalf("GORM's pool is limited to 4: %+v", s)
	}
	var one int
	if err := db.Raw("SELECT 1").Scan(&one).Error; err != nil || one != 1 {
		t.Fatalf("GORM answers through it: %d, %v", one, err)
	}
}

// TestLockWaitTimeoutFromTheDSN checks what compose.yaml relies on: a lock_wait_timeout parameter in
// the DSN becomes a session variable of every connection (the driver sets unknown parameters as
// system variables), and a query that waits for a table lock (LOCK TABLES, DDL) then gives up after
// that many seconds with error 1205, while the lock is still held.
func TestLockWaitTimeoutFromTheDSN(t *testing.T) {
	db := mysqltest.New(t)
	ctx := context.Background()
	holder, err := db.DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := holder.ExecContext(ctx, "LOCK TABLES users WRITE"); err != nil {
		t.Fatal(err)
	}
	defer holder.ExecContext(ctx, "UNLOCK TABLES")

	config, err := mysql.ParseDSN(db.DSN)
	if err != nil {
		t.Fatal(err)
	}
	config.Params = map[string]string{"lock_wait_timeout": "1"}
	pool, err := OpenDB(config.FormatDSN(), Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var seconds int
	if err := pool.QueryRowContext(ctx, "SELECT @@SESSION.lock_wait_timeout").Scan(&seconds); err != nil || seconds != 1 {
		t.Fatalf("the session's lock_wait_timeout is %d (%v), want 1 from the DSN", seconds, err)
	}
	start := time.Now()
	var n int
	err = pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&n)
	elapsed := time.Since(start)
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1205 {
		t.Fatalf("a query on the locked table returned %v, want error 1205 (lock wait timeout)", err)
	}
	if elapsed < 900*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("the query gave up after %v, want about a second", elapsed)
	}
}
