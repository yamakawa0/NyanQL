// メモリ内の固定ドライバ。所有ID不一致や取消し後に余分なDDLが送られないことを調べる。
package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type fixture struct {
	id                               int64
	active                           bool
	failRollback                     bool
	commits, rollbacks, drops, opens int
}
type testConnector struct{ *fixture }

func (c testConnector) Driver() driver.Driver { return nil }
func (c testConnector) Connect(context.Context) (driver.Conn, error) {
	c.opens++
	return c.fixture, nil
}
func (f *fixture) Close() error                        { return nil }
func (f *fixture) Prepare(string) (driver.Stmt, error) { return nil, errors.New("未使用") }
func (f *fixture) Begin() (driver.Tx, error)           { f.active = true; return f, nil }
func (f *fixture) Commit() error                       { f.active = false; f.commits++; return nil }
func (f *fixture) Rollback() error {
	f.active = false
	f.rollbacks++
	if f.failRollback {
		return mismatch
	}
	return nil
}

type oneRow []driver.Value

func (r oneRow) Columns() []string { return make([]string, len(r)) }
func (r oneRow) Close() error      { return nil }
func (r oneRow) Next(dst []driver.Value) error {
	if r[0] == "done" {
		return io.EOF
	}
	copy(dst, r)
	r[0] = "done"
	return nil
}
func (f *fixture) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case q == lookup+",@@TRANCOUNT":
		return oneRow{nil, int64(0)}, nil
	case q == lookup:
		return oneRow{f.id}, nil
	case strings.HasPrefix(q, "UPDATE ") && f.active:
		return oneRow{int64(1)}, nil
	case strings.HasPrefix(q, "SELECT label FROM ") && f.active:
		return oneRow{"保持中"}, nil
	case strings.Contains(q, "WITH (XLOCK,ROWLOCK,HOLDLOCK)"):
		return oneRow{int64(1)}, nil
	case strings.Contains(q, "WITH (TABLOCKX,HOLDLOCK)"):
		return oneRow{int64(8)}, nil
	case q == "SELECT @@SPID,@@TRANCOUNT,XACT_STATE()" && f.active:
		return oneRow{int64(7), int64(1), int64(1)}, nil
	case q == "SELECT @@TRANCOUNT,XACT_STATE()" && !f.active:
		return oneRow{int64(0), int64(0)}, nil
	}
	return nil, mismatch
}
func (f *fixture) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	if !strings.HasPrefix(q, "DROP TABLE ") || !f.active {
		return nil, mismatch
	}
	f.drops++
	return driver.RowsAffected(0), nil
}
func TestT08Controller(t *testing.T) {
	for _, scenario := range []string{"正常", "所有不一致", "解放失敗", "保持期限", "EOF後始末"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &fixture{id: 9}
				pool := sql.OpenDB(testConnector{f})
				pool.SetMaxOpenConns(1)
				pool.SetMaxIdleConns(0)
				ctx := context.Background()
				conn, err := pool.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				c := control{conn: conn, session: 7, prefix: "##fixture_", ids: map[string]int{"items": 9, "gate": 9}}
				for _, cmd := range []string{"lock", "authorize 7", "create", "release", "rows", "held", "settle"} {
					if _, err := c.command(ctx, cmd); err == nil {
						t.Fatal("照合前に操作を受理")
					}
				}
				if _, err := c.command(ctx, "authorize 8"); err != nil {
					t.Fatal(err)
				}
				if _, err := c.command(ctx, "lock"); err != nil {
					t.Fatal(err)
				}
				if _, err := c.command(ctx, "held"); err != nil {
					t.Fatal(err)
				}
				switch scenario {
				case "所有不一致":
					f.id = 10
				case "解放失敗":
					f.failRollback = true
				case "保持期限":
					time.Sleep(holdLimit + time.Second)
					synctest.Wait()
					if f.active || f.rollbacks != 1 {
						t.Fatal("親が停止しても期限で解除される必要あり")
					}
				case "正常":
					if _, err := c.command(ctx, "release"); err != nil {
						t.Fatal(err)
					}
				}
				ok := c.cleanup()
				if ok != (scenario == "正常" || scenario == "EOF後始末") || f.opens != 1 || f.active || (scenario == "所有不一致" && f.drops != 0) || (ok && f.drops != 2) {
					t.Fatal("所有・解放・後始末の判定")
				}
				conn.Close()
				pool.Close()
				if pool.Stats().InUse != 0 || pool.Stats().OpenConnections != 0 {
					t.Fatal("接続が残存")
				}
			})
		})
	}
}

func TestT08ReadOnly(t *testing.T) {
	c := control{readOnly: true, session: 7}
	for _, cmd := range []string{"authorize 9", "create", "rows", "lock", "held", "release", "settle"} {
		if _, err := c.command(context.Background(), cmd); err == nil {
			t.Fatal("診断モードの対象外", cmd)
		}
	}
	if !c.cleanup() {
		t.Fatal("未作表での終了")
	}
}
