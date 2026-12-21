// 固定製品のGo→JS例外と、liveで配布する期限判定JSを同じVMで照合する。
package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dop251/goja"
	mssql "github.com/microsoft/go-mssqldb"
)

func TestT08DeadlineJS(t *testing.T) {
	prior := dbType
	dbType = "sqlserver"
	defer func() { dbType = prior }()
	script, err := os.ReadFile("tools/sqlserver-t08/live/deadline.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, step, prefix, want string
		cause                    error
	}{
		{"Query期限", "deadline", "error executing SQL query: ", "sql-deadline", context.DeadlineExceeded},
		{"Next期限", "deadline", "error converting rows to JSON: ", "sql-deadline", context.DeadlineExceeded},
		{"Close期限", "deadline", "error closing SQL rows: ", "sql-deadline", context.DeadlineExceeded},
		{"取消", "deadline", "error executing SQL query: ", "sql-canceled", context.Canceled},
		{"同じ平文", "deadline", "error executing SQL query: ", "cause-unknown", errors.New("context deadline exceeded")},
		{"物理接続", "deadline", "error executing SQL query: ", "connection-timeout", sqlServerConnectionError("SQL Serverへの接続確認が時間切れになりました")},
		{"NOWAIT", "nowait", "error executing SQL query: ", "server-lock-timeout", mssql.Error{Number: 1222}},
		{"取得時1222", "nowait", "error converting rows to JSON: ", "server-lock-timeout", mssql.Error{Number: 1222}},
		{"通信", "deadline", "error executing SQL query: ", "network-error", sqlServerConnectionError("SQL Serverへのネットワーク接続に失敗しました")},
		{"他の番号", "nowait", "error executing SQL query: ", "other-server-error", mssql.Error{Number: 2627}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := goja.New()
			var logs, calls []string
			vm.Set("nyanAllParams", map[string]any{"step": tc.step, "observer_spid": 8})
			vm.Set("console", map[string]any{"log": func(s string) { logs = append(logs, s) }})
			vm.Set("nyanRunSQL", func(call goja.FunctionCall) goja.Value {
				file := call.Argument(0).String()
				calls = append(calls, file)
				switch file {
				case "./first.sql":
					return vm.ToValue(map[string]int{"rowsAffected": 1})
				case "./health.sql":
					return vm.ToValue([]map[string]int{{"spid": 9, "state": 1, "depth": 1, "lock_wait": -1}})
				}
				panic(sqlJSException(vm, tc.prefix, sqlDriverError(tc.cause)))
			})
			_, err := vm.RunString(string(script))
			wantLogs := []string{tc.want}
			wantCalls := []string{"./nowait.sql"}
			if tc.step == "deadline" {
				wantLogs = append([]string{"prior-one", "enter-target/9"}, wantLogs...)
				wantCalls = []string{"./first.sql", "./health.sql", "./target.sql"}
			}
			if err == nil || !reflect.DeepEqual(logs, wantLogs) || !reflect.DeepEqual(calls, wantCalls) {
				t.Fatalf("分類 %v 呼出し %v", logs, calls)
			}
		})
	}
}

// SQL Server固有のセッション列とロック待ちを模擬する。先行INSERTとRollbackはSQLiteで実行する。
type t08DeadlineProbe struct{ *t07Probe }

func (p t08DeadlineProbe) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := p.t07Probe.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return t08DeadlineConn{c.(*t07Conn)}, nil
}

type t08DeadlineConn struct{ *t07Conn }

func (c t08DeadlineConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(q, "@@LOCK_TIMEOUT"):
		rows, err := c.t07Conn.QueryContext(ctx, "SELECT 19 AS spid,1 AS depth,1 AS state,-1 AS lock_wait", nil)
		if err != nil {
			return nil, err
		}
		return r06SQLiteIntRows{rows}, nil
	case strings.Contains(q, "WITH (READCOMMITTEDLOCK)"):
		c.record("対象Query")
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errors.New("未定義の照会")
}
func TestT08StdioDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetJavascriptInclude(t)
		dir := t.TempDir()
		assets := filepath.Join("tools", "sqlserver-t08")
		for _, name := range []string{"live/deadline.js", "live/health.sql", "live/target.sql", "first.sql"} {
			raw, err := os.ReadFile(filepath.Join(assets, name))
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(dir, filepath.Base(name)), string(raw))
		}
		api := filepath.Join(dir, "api.json")
		writeTestFile(t, api, `{"deadline_case":{"script":"deadline.js"},"t08":{"type":"mcp","transport":"stdio","tools":["deadline_case"]}}`)
		loaded, err := loadAPIConfigFile(api)
		if err != nil {
			t.Fatal(err)
		}
		probe := t08DeadlineProbe{&t07Probe{path: filepath.Join(dir, "fixture.db")}}
		reader, err := sql.Open("sqlite3", probe.path)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		if _, err := reader.Exec("CREATE TABLE t08_items(id INTEGER PRIMARY KEY,label TEXT NOT NULL)"); err != nil {
			t.Fatal(err)
		}
		pool := sql.OpenDB(probe)
		pool.SetMaxOpenConns(1)
		defer pool.Close()
		old, kind := db, dbType
		db, dbType = pool, "sqlserver"
		defer func() { db, dbType = old, kind }()
		logs := captureServiceLogs(t, slog.LevelDebug)
		tool := MCPToolConfig{Name: "deadline_case", API: "deadline_case"}
		// 状態応答と制御側SPIDが同じなら、期限待ちに入る前に製品が先行INSERTを取り消す。
		start := time.Now()
		reply, err := executeMCPToolForStdio(loaded.Snapshot, tool, map[string]any{"step": "deadline", "observer_spid": 19}, nil)
		if err == nil || err.Error() != "Tool execution failed" || reply != nil || !time.Now().Equal(start) {
			t.Fatal("同一SPIDで対象SQLに到達、または成功応答")
		}
		var stopped []string
		for _, call := range probe.calls {
			stopped = append(stopped, call.op)
		}
		var remaining int
		if !reflect.DeepEqual(stopped, []string{"Begin", "Exec", "RowsAffected(1)", "Query", "Rollback"}) ||
			reader.QueryRow("SELECT COUNT(*) FROM t08_items").Scan(&remaining) != nil || remaining != 0 || pool.Stats().InUse != 0 {
			t.Fatalf("状態不一致後の取消し・接続返却 %v", stopped)
		}
		probe.calls = nil
		logs.Reset()
		start = time.Now()
		reply, err = executeMCPToolForStdio(loaded.Snapshot, tool, map[string]any{"step": "deadline", "observer_spid": 8}, nil)
		if err == nil || err.Error() != "Tool execution failed" || reply != nil || time.Since(start) != 30*time.Second {
			t.Fatalf("stdio期限・部分応答の不一致、経過 %v", time.Since(start))
		}
		synctest.Wait()
		var marks, ops []string
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			var e struct{ Msg, Message string }
			if json.Unmarshal([]byte(line), &e) != nil || e.Msg != "script_console" {
				t.Fatal("想定外のログ")
			}
			marks = append(marks, e.Message)
		}
		for _, call := range probe.calls {
			ops = append(ops, call.op)
		}
		if !reflect.DeepEqual(marks, []string{"prior-one", "enter-target/19", "sql-deadline"}) ||
			!reflect.DeepEqual(ops, []string{"Begin", "Exec", "RowsAffected(1)", "Query", "対象Query", "Rollback"}) {
			t.Fatalf("進捗 %v 操作 %v", marks, ops)
		}
		var n int
		if reader.QueryRow("SELECT COUNT(*) FROM t08_items").Scan(&n) != nil || n != 0 || pool.Stats().InUse != 0 {
			t.Fatal("未確定行・接続返却")
		}
		reply, err = executeMCPToolForStdio(loaded.Snapshot, tool, map[string]any{"step": "recover"}, nil)
		if err != nil || reply["structuredContent"] == nil || pool.Stats().InUse != 0 {
			t.Fatal("同じプールでの回復")
		}
	})
}
