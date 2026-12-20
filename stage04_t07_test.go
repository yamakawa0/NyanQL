package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
)

// SQLiteが実際に制約・確定状態を処理する。製品に渡した接続だけを計測する。
type t07Call struct {
	op       string
	conn, tx int
	sql      string
	args     []driver.NamedValue
	cause    sqlite3.ErrNoExtended
}

type t07Probe struct {
	path                      string
	connections, transactions int
	calls                     []t07Call
}

func (p *t07Probe) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }
func (p *t07Probe) Connect(context.Context) (driver.Conn, error) {
	c, err := p.Driver().Open(p.path)
	if err != nil {
		return nil, err
	}
	p.connections++
	return &t07Conn{SQLiteConn: c.(*sqlite3.SQLiteConn), p: p, id: p.connections}, nil
}

type t07Conn struct {
	*sqlite3.SQLiteConn
	p      *t07Probe
	id, tx int
}

func (c *t07Conn) record(op string) {
	c.p.calls = append(c.p.calls, t07Call{op: op, conn: c.id, tx: c.tx})
}
func (c *t07Conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.SQLiteConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.p.transactions++
	c.tx = c.p.transactions
	c.record("Begin")
	return &t07Tx{tx, c}, nil
}

type t07Tx struct {
	driver.Tx
	conn *t07Conn
}

func (tx *t07Tx) Commit() error {
	err := tx.Tx.Commit()
	tx.conn.record("Commit")
	tx.conn.tx = 0
	return err
}
func (tx *t07Tx) Rollback() error {
	err := tx.Tx.Rollback()
	tx.conn.record("Rollback")
	tx.conn.tx = 0
	return err
}

type t07Result struct {
	driver.Result
	conn *t07Conn
}

func (r t07Result) RowsAffected() (int64, error) {
	n, err := r.Result.RowsAffected()
	r.conn.record(fmt.Sprintf("RowsAffected(%d)", n))
	return n, err
}
func (c *t07Conn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	res, err := c.SQLiteConn.ExecContext(ctx, q, args)
	entry := t07Call{op: "Exec", conn: c.id, tx: c.tx, sql: strings.TrimSpace(q), args: append([]driver.NamedValue(nil), args...)}
	var e sqlite3.Error
	if errors.As(err, &e) {
		entry.cause = e.ExtendedCode
	}
	c.p.calls = append(c.p.calls, entry)
	if err != nil {
		return nil, err
	}
	return t07Result{res, c}, nil
}
func (c *t07Conn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.record("Query")
	return c.SQLiteConn.QueryContext(ctx, q, args)
}

type t07Case struct{ Step, First, Before, Second, After, Failure string }

func t07Committed(t *testing.T, reader *sql.DB, want map[string]string) {
	t.Helper()
	rows, err := reader.Query("SELECT id,label FROM [T07_TABLE] ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var id, label string
		if err := rows.Scan(&id, &label); err != nil {
			t.Fatal(err)
		}
		got[id] = label
	}
	if rows.Err() != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("別接続の確定行", got, want)
	}
}

func TestT07LoadedTransactions(t *testing.T) {
	resetJavascriptInclude(t)
	dir := t.TempDir()
	assets := filepath.Join("tools", "sqlserver-t07")
	read := func(name string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(assets, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for _, n := range []string{"api.json", "cases.js", "sql/first.sql", "sql/second.sql"} {
		writeTestFile(t, filepath.Join(dir, filepath.Base(n)), read(n))
	}
	var cases []t07Case
	if err := json.Unmarshal([]byte(read("expected.json")), &cases); err != nil || len(cases) != 7 {
		t.Fatal("固定7ケース", err)
	}
	cfg, err := loadAPIConfigFile(filepath.Join(dir, "api.json"))
	if err != nil {
		t.Fatal(err)
	}
	probe := &t07Probe{path: filepath.Join(dir, "observed.db")}
	reader, err := sql.Open("sqlite3", probe.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := reader.Exec("CREATE TABLE [T07_TABLE] (id TEXT NOT NULL PRIMARY KEY, label TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	old, kind := db, dbType
	pool := sql.OpenDB(probe)
	pool.SetMaxOpenConns(1)
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() { pool.Close(); db, dbType = old, kind })
	send := r08MCPClient(t, cfg.Snapshot, "t07")
	want := map[string]string{}
	for _, route := range []string{"http", "nil", "b", "c"} {
		for i, tc := range cases {
			// 例外を捕捉するJSとその回復はB・Cだけで実行する。
			if (route == "http" || route == "nil") && i >= 5 {
				break
			}
			t.Run(route+"/"+tc.Step, func(t *testing.T) {
				t07Committed(t, reader, want)
				first, second := route+tc.First, route+tc.Second
				params := map[string]any{"first": first, "before": tc.Before, "second": second, "after": tc.After}
				expectedError := tc.Failure != ""
				probe.calls = nil
				txID := probe.transactions + 1
				switch route {
				case "http":
					values := url.Values{}
					for k, v := range params {
						values.Set(k, v.(string))
					}
					w := httptest.NewRecorder()
					handleRequestWithSnapshot(cfg.Snapshot, w, httptest.NewRequest("GET", "/pair?"+values.Encode(), nil))
					body := decodeTestJSONObject(t, w.Body.Bytes())
					if expectedError {
						if w.Code != 500 || body["success"] != false || body["result"] != nil {
							t.Fatal("HTTP失敗応答")
						}
					} else if w.Code != 200 || !reflect.DeepEqual(body, map[string]any{"success": true, "status": float64(200), "result": map[string]any{}}) {
						t.Fatal("HTTP正常応答")
					}
				case "nil":
					body, err := callNyanAPIInExecution(context.Background(), cfg.Snapshot, "pair", params, nil)
					if (err != nil) != expectedError || (expectedError && body != "") {
						t.Fatal("共有実行なしの応答")
					}
					if !expectedError && decodeTestJSONObject(t, []byte(body))["success"] != true {
						t.Fatal("内部API正常応答")
					}
				default:
					body := send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"transaction","arguments":{"route":%q,"step":%q}}}`, i+4, route, tc.Step))
					if expectedError {
						if !reflect.DeepEqual(body, map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "Tool execution failed"}}}) {
							t.Fatal("共通エラー")
						}
					} else {
						value := map[string]any{"first": float64(1), "second": float64(1)}
						if route == "b" {
							value = map[string]any{"success": true, "status": float64(200), "result": map[string]any{}}
						}
						if !reflect.DeepEqual(body["structuredContent"], value) {
							t.Fatal("共有JS正常応答")
						}
					}
				}
				ops := []string{"Begin", "Exec", "RowsAffected(1)", "Exec", "RowsAffected(1)", "Commit"}
				if expectedError {
					ops = []string{"Begin", "Exec", "RowsAffected(1)", "Exec", "Rollback"}
				}
				if len(probe.calls) != len(ops) {
					t.Fatalf("回数 %d / %d", len(probe.calls), len(ops))
				}
				for n, c := range probe.calls {
					if c.op != ops[n] || c.conn != probe.calls[0].conn || c.conn <= 0 || c.tx != txID {
						t.Fatal("接続・Tx・操作順", n, c)
					}
				}
				for pos, index := range []int{1, 3} {
					c := probe.calls[index]
					q := "INSERT INTO [T07_TABLE] (id, label) VALUES (@p1, @p2);"
					key, label := first, tc.Before
					var cause sqlite3.ErrNoExtended
					if pos == 1 {
						q = "INSERT INTO [T07_TABLE] (id, label) VALUES (@p1, NULLIF(@p2, 't07-null'));"
						key, label = second, tc.After
						switch tc.Failure {
						case "not_null":
							cause = sqlite3.ErrConstraintNotNull
						case "duplicate":
							cause = sqlite3.ErrConstraintPrimaryKey
						}
					}
					args := []driver.NamedValue{{Ordinal: 1, Value: key}, {Ordinal: 2, Value: label}}
					if c.sql != q || !reflect.DeepEqual(c.args, args) || c.cause != cause {
						t.Fatal("SQL・別引数・制約の不一致", index, c)
					}
				}
				if !expectedError {
					want[first] = tc.Before
					want[second] = tc.After
				}
				t07Committed(t, reader, want)
				if pool.Stats().InUse != 0 {
					t.Fatal("接続未解放")
				}
			})
			if t.Failed() {
				return
			}
		}
	}
}
