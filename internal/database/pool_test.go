package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// countingConnector hands out connections that do nothing, and counts how many are open: what
// database/sql opens and closes is all these tests look at.
type countingConnector struct{ open atomic.Int64 }

func (c *countingConnector) Connect(context.Context) (driver.Conn, error) {
	c.open.Add(1)
	return &countingConn{connector: c}, nil
}

func (c *countingConnector) Driver() driver.Driver { return countingDriver{} }

type countingDriver struct{}

func (countingDriver) Open(string) (driver.Conn, error) { return nil, errors.New("use the connector") }

type countingConn struct{ connector *countingConnector }

func (c *countingConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("no statements") }
func (c *countingConn) Begin() (driver.Tx, error)           { return nil, errors.New("no transactions") }
func (c *countingConn) Close() error {
	c.connector.open.Add(-1)
	return nil
}

// borrowAndReturn takes n connections at the same time, then gives them all back.
func borrowAndReturn(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	conns := make([]*sql.Conn, n)
	for i := range conns {
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		conns[i] = conn
	}
	for _, conn := range conns {
		conn.Close()
	}
}

func TestPoolZeroValueKeepsTheDatabaseSQLDefaults(t *testing.T) {
	for _, tc := range []struct {
		name string
		pool Pool
	}{
		{"zero value", Pool{}},
		// A negative value is skipped too: SetMaxIdleConns(-1) would keep no idle connection at all.
		{"negative values", Pool{MaxOpen: -1, MaxIdle: -1, MaxLifetime: -time.Second, MaxIdleTime: -time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connector := &countingConnector{}
			db := sql.OpenDB(connector)
			defer db.Close()
			tc.pool.apply(db)
			borrowAndReturn(t, db, 4)
			// No limit on open connections, and only database/sql's 2 idle ones survive the return.
			if s := db.Stats(); s.MaxOpenConnections != 0 || s.Idle != 2 || s.MaxIdleClosed != 2 || connector.open.Load() != 2 {
				t.Fatalf("database/sql's defaults: %+v, %d open", s, connector.open.Load())
			}
		})
	}
}

func TestPoolKeepsAsManyIdleConnectionsAsItsLimit(t *testing.T) {
	connector := &countingConnector{}
	db := sql.OpenDB(connector)
	defer db.Close()
	Pool{MaxOpen: 4, MaxIdle: 3}.apply(db)
	borrowAndReturn(t, db, 4)
	if s := db.Stats(); s.MaxOpenConnections != 4 || s.Idle != 3 || s.MaxIdleClosed != 1 || connector.open.Load() != 3 {
		t.Fatalf("4 borrowed, 3 kept, 1 closed: %+v", s)
	}
	// The next 3 requests reuse them: nothing new is opened.
	borrowAndReturn(t, db, 3)
	if s := db.Stats(); s.Idle != 3 || s.MaxIdleClosed != 1 || connector.open.Load() != 3 {
		t.Fatalf("idle connections are reused: %+v", s)
	}
}

func TestPoolMakesTheNextRequestWaitAtItsLimit(t *testing.T) {
	db := sql.OpenDB(&countingConnector{})
	defer db.Close()
	Pool{MaxOpen: 2, MaxIdle: 2}.apply(db)
	first, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Both are taken, so a third waits for one to come back, here until its context gives up.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := db.Conn(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a third connection waits at the limit: %v", err)
	}
	if s := db.Stats(); s.WaitCount != 1 || s.OpenConnections != 2 {
		t.Fatalf("one wait, still two connections: %+v", s)
	}
	first.Close()
	second.Close()
}

func TestPoolClosesConnectionsThatLivedTooLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		connector := &countingConnector{}
		db := sql.OpenDB(connector)
		defer db.Close()
		Pool{MaxIdle: 2, MaxLifetime: time.Minute}.apply(db)
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute + time.Second) // fake time inside the bubble
		conn.Close()
		// Given back after its lifetime, the connection is closed instead of kept.
		if s := db.Stats(); s.MaxLifetimeClosed != 1 || s.Idle != 0 || connector.open.Load() != 0 {
			t.Fatalf("closed when it came back too old: %+v", s)
		}
	})
}

func TestPoolClosesConnectionsThatIdledTooLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		connector := &countingConnector{}
		db := sql.OpenDB(connector)
		defer db.Close()
		Pool{MaxIdle: 2, MaxIdleTime: time.Minute}.apply(db)
		borrowAndReturn(t, db, 2)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if s := db.Stats(); s.Idle != 2 || s.MaxIdleTimeClosed != 0 {
			t.Fatalf("half a minute idle is fine: %+v", s)
		}
		// database/sql's cleaner checks at least once a second; after two minutes both are gone.
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if s := db.Stats(); s.Idle != 0 || s.MaxIdleTimeClosed != 2 || connector.open.Load() != 0 {
			t.Fatalf("closed after idling longer than a minute: %+v", s)
		}
	})
}

func TestPoolWithoutTimesKeepsIdleConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		connector := &countingConnector{}
		db := sql.OpenDB(connector)
		defer db.Close()
		Pool{MaxOpen: 3, MaxIdle: 3}.apply(db)
		borrowAndReturn(t, db, 3)
		time.Sleep(time.Hour)
		synctest.Wait()
		if s := db.Stats(); s.Idle != 3 || s.MaxIdleTimeClosed != 0 || s.MaxLifetimeClosed != 0 {
			t.Fatalf("without the two times nothing expires: %+v", s)
		}
	})
}

func TestOpenDBFailsWhenMySQLIsUnreachable(t *testing.T) {
	// Nothing listens on port 1: the ping fails at once and the pool is closed again.
	db, err := OpenDB("user:password@tcp(127.0.0.1:1)/gostream?timeout=1s", Pool{MaxOpen: 5, MaxIdle: 5})
	if err == nil || db != nil {
		t.Fatalf("no MySQL, no pool: %v", err)
	}
}
