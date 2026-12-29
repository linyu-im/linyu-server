package rdb

import (
	"database/sql"
	"testing"
	"testing/synctest"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-sql-driver/mysql"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/config"
)

func TestMySQLParameterRoundTrips(t *testing.T) {
	c := config.MysqlRdbConfig{User: "sample", Password: "sample", Host: "127.0.0.1", Port: 3306, Database: "chat"}
	cfg, err := mysql.ParseDSN(mysqlDSN(c))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Params["charset"] != "utf8mb4" || cfg.MultiStatements || !cfg.ParseTime || cfg.Loc != time.Local {
		t.Fatal("unexpected MySQL encoding, statement or time options")
	}
	if !cfg.InterpolateParams {
		t.Error("each parameterized operation still requires a separate prepare round trip")
	}
}

// 只验证 database/sql 的连接池行为，使用本地内存驱动，不依赖外部数据库。
func TestMySQLPoolReusesBurstConnectionsAndReleasesIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, err := sql.Open(sqlite.DriverName, ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		configureMySQLPool(pool)
		if pool.Stats().MaxOpenConnections != 0 {
			t.Fatal("unexpected concurrency limit")
		}
		burst := func(n int) {
			held := make([]*sql.Conn, n)
			for i := range held {
				held[i], err = pool.Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
			}
			for _, conn := range held {
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
			}
		}
		burst(24)
		if got := pool.Stats(); got.Idle != 16 || got.MaxIdleClosed != 8 {
			t.Fatalf("pool retained %d idle connections and closed %d excess connections", got.Idle, got.MaxIdleClosed)
		}
		time.Sleep(2 * time.Minute)
		burst(16)
		if got := pool.Stats(); got.MaxIdleClosed != 8 || got.MaxIdleTimeClosed != 0 {
			t.Fatalf("warm burst discarded connections: %+v", got)
		}
		time.Sleep(3*time.Minute + 2*time.Second)
		if got := pool.Stats(); got.OpenConnections != 0 || got.MaxIdleTimeClosed != 16 {
			t.Fatalf("idle connections not reclaimed: %+v", got)
		}
	})
}
