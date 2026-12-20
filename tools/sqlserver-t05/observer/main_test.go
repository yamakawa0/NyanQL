package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
)

// 所有権・取消しの試験専用。予定した呼出し以外はその場で失敗させる。
type commandStep struct {
	prefix string
	row    []driver.Value
	err    error
}
type scriptConn struct {
	t     *testing.T
	steps []commandStep
}

func (s *scriptConn) take(op string) commandStep {
	s.t.Helper()
	if len(s.steps) == 0 || !strings.HasPrefix(op, s.steps[0].prefix) {
		s.t.Fatalf("想定外の観測器操作 %s", op)
	}
	next := s.steps[0]
	s.steps = s.steps[1:]
	return next
}
func (s *scriptConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("予期しないPrepare")
}
func (s *scriptConn) Close() error              { return nil }
func (s *scriptConn) Begin() (driver.Tx, error) { return s, s.take("begin").err }
func (s *scriptConn) Commit() error             { return s.take("commit").err }
func (s *scriptConn) Rollback() error           { return s.take("rollback").err }
func (s *scriptConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(0), s.take(q).err
}
func (s *scriptConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	step := s.take(q)
	return &scriptRows{values: step.row}, step.err
}

type scriptRows struct{ values []driver.Value }

func (r *scriptRows) Columns() []string { return make([]string, len(r.values)) }
func (r *scriptRows) Close() error      { return nil }
func (r *scriptRows) Next(dest []driver.Value) error {
	if r.values == nil {
		return io.EOF
	}
	copy(dest, r.values)
	r.values = nil
	return nil
}

type scriptConnector struct{ conn *scriptConn }

func (c scriptConnector) Driver() driver.Driver                        { return c }
func (c scriptConnector) Open(string) (driver.Conn, error)             { return c.conn, nil }
func (c scriptConnector) Connect(context.Context) (driver.Conn, error) { return c.conn, nil }

func TestT05ObserverOwnership(t *testing.T) {
	query := func(q string, v ...driver.Value) commandStep { return commandStep{prefix: q, row: v} }
	exec := func(q string) commandStep { return commandStep{prefix: q} }
	absent := query(lookup+", @@TRANCOUNT", nil, int64(0))
	token := strings.Repeat("a", 32)
	name := "[##nyanql_t05_" + token + "_a]"
	create := []commandStep{exec("begin"), query(lookup, nil), exec("CREATE TABLE " + name), query(lookup, int64(42))}
	for _, tc := range []struct {
		name           string
		before, after  []commandStep
		created, clean bool
	}{
		{"所有表を削除", appendCopy(create, exec("commit")), []commandStep{exec("begin"), query("SELECT COUNT_BIG(*) FROM "+name, int64(0)), query(lookup, int64(42)), exec("DROP TABLE " + name), exec("commit"), absent}, true, true},
		{"同名の既存表", []commandStep{exec("begin"), query(lookup, int64(55)), exec("rollback")}, nil, false, true},
		{"別IDへの差し替え", appendCopy(create, exec("commit")), []commandStep{exec("begin"), query("SELECT COUNT_BIG(*) FROM "+name, int64(0)), query(lookup, int64(88)), exec("rollback")}, true, false},
		{"作成結果不明で表が存在", appendCopy(create, commandStep{prefix: "commit", err: errors.New("合成切断")}), []commandStep{query(lookup+", @@TRANCOUNT", int64(42), int64(0))}, false, false},
		{"削除後の残存", appendCopy(create, exec("commit")), []commandStep{exec("begin"), query("SELECT COUNT_BIG(*) FROM "+name, int64(0)), query(lookup, int64(42)), exec("DROP TABLE " + name), exec("commit"), query(lookup+", @@TRANCOUNT", int64(42), int64(0))}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &scriptConn{t: t, steps: appendCopy(tc.before, tc.after...)}
			db := sql.OpenDB(scriptConnector{d})
			defer db.Close()
			ctx := context.Background()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			o := observer{conn: conn, session: 61, token: token, owned: map[string]int{}}
			for _, args := range [][]string{{"create", "a"}, {"authorize", "61"}, {"authorize", "-1"}} {
				if _, err := o.command(ctx, args); err == nil {
					t.Fatal("照合前の許可")
				}
			}
			if _, err := o.command(ctx, []string{"authorize", "62"}); err != nil {
				t.Fatal(err)
			}
			got, err := o.command(ctx, []string{"create", "a"})
			if (err == nil) != tc.created || tc.created && got["object_id"] != 42 {
				t.Fatal("作表判定")
			}
			if o.cleanup() != tc.clean || len(d.steps) != 0 {
				t.Fatal("後始末判定・SQL呼出し")
			}
		})
	}
}

// 後続ケースの期待列とバッキング配列を共有しない。
func appendCopy(base []commandStep, extra ...commandStep) []commandStep {
	return append(append([]commandStep(nil), base...), extra...)
}
