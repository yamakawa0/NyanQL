// 専有接続のDDLに失敗を注入し、結果不明時のSQL停止と所有確認を検査する。
package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"testing"
)

type mockConn struct {
	mode        string
	id          driver.Value
	sqls, drops int
}
type connector struct{ *mockConn }

func (c connector) Connect(context.Context) (driver.Conn, error) { return c.mockConn, nil }
func (connector) Driver() driver.Driver                          { return nil }
func (c *mockConn) Close() error                                 { return nil }
func (c *mockConn) Prepare(string) (driver.Stmt, error)          { return nil, mismatch }
func (c *mockConn) Begin() (driver.Tx, error)                    { c.sqls++; return c, nil }
func (c *mockConn) Commit() error {
	if c.mode == "commit" {
		return mismatch
	}
	return nil
}
func (c *mockConn) Rollback() error {
	if c.mode == "rollback" {
		return mismatch
	}
	return nil
}

type resultRow struct{ v []driver.Value }

func (r *resultRow) Columns() []string { return make([]string, len(r.v)) }
func (r *resultRow) Close() error      { return nil }
func (r *resultRow) Next(dst []driver.Value) error {
	if r.v == nil {
		return io.EOF
	}
	copy(dst, r.v)
	r.v = nil
	return nil
}
func (c *mockConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	c.sqls++
	switch {
	case q == lookup:
		return &resultRow{[]driver.Value{c.id}}, nil
	case strings.Contains(q, "SERVERPROPERTY"):
		return &resultRow{[]driver.Value{"nyanql_sqlserver_test", "nyanql_probe_login", int64(59), "17.0.5065.9", "Standard Developer Edition (64-bit)", int64(170)}}, nil
	case strings.HasPrefix(q, "SELECT TOP (7)"):
		return &resultRow{[]driver.Value{int64(1), int64(100), int64(7)}}, nil
	case strings.Contains(q, "TABLOCKX"):
		return &resultRow{[]driver.Value{int64(1)}}, nil
	case q == "SELECT @@SPID,@@TRANCOUNT,XACT_STATE()":
		if c.mode == "state" {
			return nil, mismatch
		}
		return &resultRow{[]driver.Value{int64(59), int64(0), int64(0)}}, nil
	}
	return nil, mismatch
}
func (c *mockConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	c.sqls++
	if strings.HasPrefix(q, "CREATE TABLE ") {
		c.id = int64(77)
		return driver.RowsAffected(0), nil
	}
	if strings.HasPrefix(q, "INSERT INTO ") {
		return driver.RowsAffected(1), nil
	}
	if !strings.HasPrefix(q, "DROP TABLE ") {
		return nil, mismatch
	}
	c.drops++
	if c.mode == "rollback" {
		return nil, mismatch
	}
	if c.mode != "residual" {
		c.id = nil
	}
	return driver.RowsAffected(0), nil
}
func TestT08CObserver(t *testing.T) {
	for _, mode := range []string{"ok", "owner", "commit", "rollback", "state", "residual"} {
		t.Run(mode, func(t *testing.T) {
			f := &mockConn{mode: mode, id: int64(77)}
			if mode == "owner" {
				f.id = int64(78)
			}
			db := sql.OpenDB(connector{f})
			defer db.Close()
			db.SetMaxOpenConns(1)
			ctx := context.Background()
			c, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			o := observer{c: c, spid: 59, name: "##fixture", id: 77, table: "owned"}
			if _, err = o.command(ctx, "authorize 59"); err == nil {
				t.Fatal("同一SPIDを受理")
			}
			if _, err = o.command(ctx, "authorize 70"); err != nil {
				t.Fatal(err)
			}
			if ok := o.cleanup(ctx); ok != (mode == "ok") {
				t.Fatal("後始末判定")
			}
			if (mode == "owner" && f.drops != 0) || (mode == "ok" && (f.drops != 1 || o.table != "dropped_absent")) {
				t.Fatal("所有・削除確認")
			}
			if mode == "rollback" || mode == "commit" || mode == "state" {
				n := f.sqls
				if !o.unsafe || o.cleanup(ctx) {
					t.Fatal("Tx状態不明を受理")
				}
				for _, cmd := range []string{"rows", "visible", "pending", "create"} {
					if _, err = o.command(ctx, cmd); err == nil {
						t.Fatal("不明後の追加SQL")
					}
				}
				if f.sqls != n {
					t.Fatal("解放失敗後にSQLを発行")
				}
			}
			if err = c.Close(); err != nil || db.Stats().InUse != 0 {
				t.Fatal("返却")
			}
		})
	}
}

func TestT08CObserverLifecycle(t *testing.T) {
	f := &mockConn{}
	db := sql.OpenDB(connector{f})
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	o := observer{c: conn, name: "##fixture", table: "not_created"}
	if _, err := o.command(ctx, "create"); err == nil {
		t.Fatal("照合前に作表")
	}
	r, err := o.command(ctx, "identity")
	if err != nil || r["match"] != true || r["spid"] != 59 {
		t.Fatal("照合")
	}
	for _, cmd := range []string{"authorize 59", "authorize -1", "authorize 32768", "create"} {
		if _, err := o.command(ctx, cmd); err == nil {
			t.Fatal("承認前に通過")
		}
	}
	if _, err := o.command(ctx, "authorize 70"); err != nil {
		t.Fatal(err)
	}
	if r, err := o.command(ctx, "create"); err != nil || r["object_id"] != 77 {
		t.Fatal("所有ID")
	}
	for _, cmd := range []string{"rows", "visible", "pending"} {
		r, err := o.command(ctx, cmd)
		if err != nil || r["spid"] != 59 {
			t.Fatal("観測接続")
		}
		rows := r["rows"].([][3]int)
		if len(rows) != 1 || rows[0] != [3]int{1, 100, 7} {
			t.Fatal("観測行")
		}
	}
	if !o.cleanup(ctx) || o.table != "dropped_absent" || f.drops != 1 {
		t.Fatal("所有表回収")
	}
}
