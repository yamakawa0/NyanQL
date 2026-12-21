package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// 既定のSQLだけに応答する。DDL、所有照合、Commitが実際にドライバへ届いた順序を数える。
type probe struct {
	id                                        driver.Value
	begins, drops, commits, rollbacks, states int
	queries, execs, closes                    int
	fault                                     string
}
type connector struct{ p *probe }

func (c connector) Connect(context.Context) (driver.Conn, error) { return c.p, nil }
func (connector) Driver() driver.Driver                          { return nil }
func (p *probe) Prepare(string) (driver.Stmt, error)             { return nil, mismatch }
func (p *probe) Close() error                                    { p.closes++; return nil }
func (p *probe) Begin() (driver.Tx, error)                       { p.begins++; return p, nil }
func (p *probe) Commit() error {
	p.commits++
	if p.fault == "commit" {
		return mismatch
	}
	return nil
}
func (p *probe) Rollback() error { p.rollbacks++; return nil }

type mockRows struct{ values []driver.Value }

func (r *mockRows) Columns() []string { return make([]string, len(r.values)) }
func (r *mockRows) Close() error      { return nil }
func (r *mockRows) Next(dest []driver.Value) error {
	if r.values == nil {
		return io.EOF
	}
	copy(dest, r.values)
	r.values = nil
	return nil
}
func (p *probe) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	p.queries++
	var values []driver.Value
	switch {
	case strings.Contains(q, "ORIGINAL_LOGIN()"):
		values = []driver.Value{"nyanql_sqlserver_test", "nyanql_probe_login", int64(61), "17.0.5065.9", "Standard Developer Edition (64-bit)", int64(170)}
	case q == "SELECT CAST(@@SPID AS int)":
		values = []driver.Value{int64(61)}
	case q == "SELECT @@TRANCOUNT, XACT_STATE()":
		p.states++
		values = []driver.Value{int64(0), int64(0)}
		if p.fault == "state" && p.states == 2 {
			values[1] = int64(1)
		}
	case q == lookup:
		values = []driver.Value{p.id}
		if p.fault == "owner" && p.begins == 2 {
			values[0] = int64(52)
		}
	case strings.Contains(q, "TABLOCKX,HOLDLOCK"):
		values = []driver.Value{int64(0)}
	case strings.Contains(q, "CONVERT(varchar(64),precise_id),CONVERT(varchar(64),amount)"):
		if p.fault == "rows" {
			return nil, mismatch
		}
		values = []driver.Value{int64(1), "9223372036854775807", "99999999999999999999.999999999999999999"}
	default:
		return nil, mismatch
	}
	return &mockRows{values}, nil
}
func (p *probe) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	p.execs++
	switch {
	case q == "SET IMPLICIT_TRANSACTIONS OFF; SET TRANSACTION ISOLATION LEVEL READ COMMITTED":
	case strings.HasPrefix(q, "CREATE TABLE") && strings.Contains(q, "precise_id BIGINT NOT NULL, amount DECIMAL(38,18) NOT NULL"):
		if p.fault == "create" {
			return nil, mismatch
		}
		p.id = int64(51)
	case strings.HasPrefix(q, "DROP TABLE"):
		p.drops++
		if p.fault != "residual" {
			p.id = nil
		}
	default:
		return nil, mismatch
	}
	return driver.RowsAffected(0), nil
}

func TestObserverLifecycle(t *testing.T) {
	for _, tc := range []struct {
		fault, end               string
		ok                       bool
		begins, drops, rollbacks int
	}{
		{"", "rows\ncleanup\n", true, 2, 1, 0}, {"", "", false, 1, 0, 0},
		{"owner", "cleanup\n", false, 2, 0, 1}, {"residual", "cleanup\n", false, 2, 1, 0},
		{"commit", "cleanup\n", false, 1, 0, 0}, {"state", "cleanup\n", false, 1, 0, 0},
		{"create", "cleanup\n", false, 1, 0, 1},
	} {
		t.Run(tc.fault+"/"+strings.TrimSpace(tc.end), func(t *testing.T) {
			p := &probe{fault: tc.fault}
			db := sql.OpenDB(connector{p})
			defer db.Close()
			c, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			var out bytes.Buffer
			ok := serve(&observer{conn: c, name: "##nyanql_t09_test"}, db, strings.NewReader("identity\nauthorize 62\ncreate\n"+tc.end), &out)
			if ok != tc.ok || p.begins != tc.begins || p.drops != tc.drops || p.rollbacks != tc.rollbacks {
				t.Fatalf("終了=%t Begin=%d DROP=%d Rollback=%d", ok, p.begins, p.drops, p.rollbacks)
			}
			if tc.ok {
				var data []map[string]any
				dec := json.NewDecoder(&out)
				for dec.More() {
					var r map[string]any
					if err := dec.Decode(&r); err != nil {
						t.Fatal(err)
					}
					data = append(data, r)
				}
				if len(data) != 6 || data[5]["absent"] != true || data[5]["pool_closed"] != true || data[5]["connection_released"] != true || data[3]["object_id"] != float64(51) {
					t.Fatal("作表と後始末")
				}
				rows, ok := data[4]["rows"].([]any)
				if !ok || len(rows) != 1 {
					t.Fatal("観測行数")
				}
				row := rows[0].([]any)
				if row[1] != "9223372036854775807" || row[2] != "99999999999999999999.999999999999999999" {
					t.Fatal("独立観測の十進桁列")
				}
			}
		})
	}
}

// 最後に完全に受信した要求までの実測を基準に、追加入力によるSQLと応答の増分を比較する。
type observedCalls struct{ begin, query, exec, drop, commit, rollback, replies int }

type replySink struct {
	calls, failAt int
	buf           bytes.Buffer
}

func (w *replySink) Write(b []byte) (int, error) {
	w.calls++
	if w.calls == w.failAt {
		return 0, io.ErrClosedPipe
	}
	return w.buf.Write(b)
}

func TestObserverRequestFrames(t *testing.T) {
	const identity = "identity\n"
	const authorized = identity + "authorize 62\n"
	const owned = authorized + "create\n"
	for _, tc := range []struct {
		name, prefix, tail string
		readFailure        bool
		failWrite          int
		fault              string
		want               observedCalls
		success            bool
	}{
		{name: "空EOF"},
		{name: "identity途中", tail: "identity"},
		{name: "authorize途中", prefix: identity, tail: "authorize 62"},
		{name: "create途中", prefix: authorized, tail: "create"},
		{name: "rows途中", prefix: owned, tail: "rows"},
		{name: "cleanup途中", prefix: owned, tail: "cleanup"},
		{name: "CRだけ", prefix: owned, tail: "cleanup\r"},
		{name: "長さ上限超過", prefix: owned, tail: strings.Repeat("x", 128) + "\ncleanup\n"},
		{name: "途中通信異常", prefix: owned, tail: "cleanup", readFailure: true},
		{name: "作表応答出力失敗", prefix: authorized, tail: "create\ncleanup\n", failWrite: 4, want: observedCalls{begin: 1, query: 6, exec: 1, commit: 1}},
		{name: "観測応答出力失敗", prefix: owned, tail: "rows\ncleanup\n", failWrite: 5, want: observedCalls{query: 4}},
		{name: "拒否後再要求", prefix: owned, tail: "rows\nrows\ncleanup\n", fault: "rows", want: observedCalls{query: 4, replies: 1}},
		{name: "同期した拒否後の明示cleanup", prefix: owned, tail: "rows\ncleanup\n", fault: "rows", want: observedCalls{begin: 1, query: 11, exec: 1, drop: 1, commit: 1, replies: 2}, success: true},
		{name: "LF", prefix: owned, tail: "cleanup\n", want: observedCalls{begin: 1, query: 7, exec: 1, drop: 1, commit: 1, replies: 1}, success: true},
		{name: "CRLF", prefix: owned, tail: "cleanup\r\n", want: observedCalls{begin: 1, query: 7, exec: 1, drop: 1, commit: 1, replies: 1}, success: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(input io.Reader, failWrite int) (observedCalls, bool) {
				p := &probe{fault: tc.fault}
				db := sql.OpenDB(connector{p})
				out := &replySink{failAt: failWrite}
				ok := runSession(db, "##nyanql_t09_test", input, out)
				if db.Stats().InUse != 0 || db.Stats().OpenConnections != 0 || p.closes != 1 {
					t.Fatal("専有接続・プール未解放")
				}
				return observedCalls{p.begins, p.queries, p.execs, p.drops, p.commits, p.rollbacks, bytes.Count(out.buf.Bytes(), []byte("\n"))}, ok
			}
			base, _ := run(strings.NewReader(tc.prefix), 0)
			var input io.Reader = strings.NewReader(tc.prefix + tc.tail)
			if tc.readFailure {
				input = io.MultiReader(input, iotest.ErrReader(io.ErrUnexpectedEOF))
			}
			end, ok := run(input, tc.failWrite)
			delta := observedCalls{end.begin - base.begin, end.query - base.query, end.exec - base.exec, end.drop - base.drop, end.commit - base.commit, end.rollback - base.rollback, end.replies - base.replies}
			if delta != tc.want || ok != tc.success {
				t.Fatalf("追加呼出し=%+v 終了成功=%t", delta, ok)
			}
		})
	}
}
