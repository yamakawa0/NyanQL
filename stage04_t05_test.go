package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/mattn/go-sqlite3"
)

// SQL Server方言で生成した文をSQLiteで実行し、ドライバ境界の呼出しと実件数を測る。
type t05Probe struct {
	path      string
	mu        sync.Mutex
	calls     []string
	statement string
	args      []any
	affected  []int64
	duplicate bool
}

func (p *t05Probe) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }
func (p *t05Probe) Connect(context.Context) (driver.Conn, error) {
	c, err := p.Driver().Open(p.path)
	if err != nil {
		return nil, err
	}
	return &t05Conn{c.(*sqlite3.SQLiteConn), p}, nil
}

type t05Conn struct {
	*sqlite3.SQLiteConn
	probe *t05Probe
}
type t05Result struct {
	driver.Result
	probe *t05Probe
}

func (r t05Result) RowsAffected() (int64, error) {
	n, err := r.Result.RowsAffected()
	r.probe.mu.Lock()
	defer r.probe.mu.Unlock()
	r.probe.affected = append(r.probe.affected, n)
	return n, err
}
func (c *t05Conn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	p := c.probe
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, "Exec")
	p.statement = strings.TrimSpace(q)
	for _, arg := range args {
		p.args = append(p.args, arg.Value)
	}
	result, err := c.SQLiteConn.ExecContext(ctx, q, args)
	if err != nil {
		var cause sqlite3.Error
		p.duplicate = errors.As(err, &cause) && cause.ExtendedCode == sqlite3.ErrConstraintPrimaryKey
		return nil, err
	}
	return t05Result{result, p}, nil
}
func (c *t05Conn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.probe.mu.Lock()
	c.probe.calls = append(c.probe.calls, "Query")
	c.probe.mu.Unlock()
	return c.SQLiteConn.QueryContext(ctx, q, args)
}

func TestT05LoadedMutations(t *testing.T) {
	resetJavascriptInclude(t)
	dir := t.TempDir()
	assets := filepath.Join("tools", "sqlserver-t05")
	read := func(path string) string {
		data, err := os.ReadFile(filepath.Join(assets, path))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	probe := &t05Probe{path: filepath.Join(dir, "rows.db")}
	reader, err := sql.Open("sqlite3", probe.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	previous, kind := db, dbType
	pool := sql.OpenDB(probe)
	pool.SetMaxOpenConns(1)
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() { db, dbType = previous, kind; pool.Close() })
	for _, name := range []string{"cases.js", "api.json"} {
		writeTestFile(t, filepath.Join(dir, name), read(name))
	}
	queries := map[string]string{
		"insert": "INSERT INTO [%s] (id, label) VALUES (@p1, @p2), (@p3, @p4);",
		"update": "UPDATE [%s] SET label = @p1 WHERE id = @p2;",
		"delete": "DELETE FROM [%s] WHERE id = @p1;",
	}
	for _, route := range []string{"a", "b"} {
		name := "##nyanql_t05_test_" + route
		if _, err := reader.Exec("CREATE TABLE [" + name + "] (id INTEGER PRIMARY KEY,label TEXT NOT NULL)"); err != nil {
			t.Fatal(err)
		}
		for op := range queries {
			writeTestFile(t, filepath.Join(dir, route+"_"+op+".sql"), strings.ReplaceAll(read("sql/"+op+".sql"), "[T05_TABLE]", "["+name+"]"))
		}
	}
	var cases []struct {
		Step, Op    string
		Affected    *int64
		Args, After []any
	}
	if err = json.Unmarshal([]byte(read("expected.json")), &cases); err != nil || len(cases) != 8 {
		t.Fatal("固定ケース一覧", err)
	}
	for _, transport := range []string{"stdio", "streamable_http"} {
		t.Run(transport, func(t *testing.T) {
			// HTTP計測は一時設定にhttptestの合成Originを1件だけ許可する。
			if transport == "streamable_http" {
				defs := decodeTestJSONObject(t, []byte(read("api.json")))
				server := defs["t05"].(map[string]any)
				server["transport"] = transport
				server["allowedOrigins"] = []string{"https://client.example"}
				raw, err := json.Marshal(defs)
				if err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(dir, "api.json"), string(raw))
			}
			cfg, err := loadAPIConfigFile(filepath.Join(dir, "api.json"))
			if err != nil {
				t.Fatal(err)
			}
			send := r08MCPClient(t, cfg.Snapshot, "t05")
			for _, route := range []string{"a", "b"} {
				for _, tc := range cases {
					t.Run(route+"/"+tc.Step, func(t *testing.T) {
						p := probe
						p.mu.Lock()
						p.calls, p.args, p.affected, p.duplicate = nil, nil, nil, false
						p.mu.Unlock()
						body := send(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"mutation","arguments":{"route":%q,"step":%q}}}`, route, tc.Step))
						p.mu.Lock()
						defer p.mu.Unlock()
						table := "##nyanql_t05_test_" + route
						if !reflect.DeepEqual(p.calls, []string{"Exec"}) || p.statement != fmt.Sprintf(queries[tc.Op], table) {
							t.Fatal("SQLまたは呼出し回数", p.statement, p.calls)
						}
						wantArgs := append([]any(nil), tc.Args...)
						for i, v := range wantArgs {
							if n, ok := v.(float64); ok {
								wantArgs[i] = int64(n)
							}
						}
						if !reflect.DeepEqual(wantArgs, p.args) {
							t.Fatalf("別引数の順序・型・値 %v", p.args)
						}
						if tc.Affected == nil {
							want := map[string]any{"content": []any{map[string]any{"type": "text", "text": "Tool execution failed"}}, "isError": true}
							if !p.duplicate || len(p.affected) != 0 || !reflect.DeepEqual(body, want) {
								t.Fatal("制約違反の原因、応答または件数取得が不一致")
							}
						} else {
							want := map[string]any{"rowsAffected": float64(*tc.Affected)}
							if route == "a" {
								want = map[string]any{"success": true, "status": float64(200), "result": map[string]any{}}
							}
							if !reflect.DeepEqual(p.affected, []int64{*tc.Affected}) || !reflect.DeepEqual(body["structuredContent"], want) || body["isError"] == true {
								t.Fatal("更新件数・応答", body, p.affected)
							}
							blocks := body["content"].([]any)
							if len(blocks) != 1 {
								t.Fatal("text件数")
							}
							block := blocks[0].(map[string]any)
							if block["type"] != "text" || !reflect.DeepEqual(decodeTestJSONObject(t, []byte(block["text"].(string))), want) {
								t.Fatal("text応答")
							}
						}
						rows, err := reader.Query("SELECT id,label FROM [" + table + "] ORDER BY id")
						if err != nil {
							t.Fatal(err)
						}
						defer rows.Close()
						got := []any{}
						for rows.Next() {
							var id int
							var label string
							if err := rows.Scan(&id, &label); err != nil {
								t.Fatal(err)
							}
							got = append(got, []any{float64(id), label})
						}
						if rows.Err() != nil || !reflect.DeepEqual(got, tc.After) {
							t.Fatal("確定行集合", got)
						}
					})
				}
			}
		})
	}
}
