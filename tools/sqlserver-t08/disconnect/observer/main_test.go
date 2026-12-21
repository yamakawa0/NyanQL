// 専有接続のDDLに失敗を注入し、結果不明時のSQL停止と所有確認を検査する。
package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	mssql "github.com/microsoft/go-mssqldb"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

type mockConn struct {
	originalID  driver.Value
	mode        string
	id          driver.Value
	sqls, drops int
	faults      map[string]error
	values      map[string][]driver.Value
	calls       []string
}
type connector struct{ *mockConn }

func (c connector) Connect(context.Context) (driver.Conn, error) { return c.mockConn, nil }
func (connector) Driver() driver.Driver                          { return nil }
func (c *mockConn) Close() error                                 { return nil }
func (c *mockConn) Prepare(string) (driver.Stmt, error)          { return nil, mismatch }
func (c *mockConn) hit(stage string) error {
	c.calls = append(c.calls, stage)
	return c.faults[stage]
}
func (c *mockConn) Begin() (driver.Tx, error) {
	c.sqls++
	c.originalID = c.id
	return c, c.hit("begin")
}
func (c *mockConn) Commit() error {
	if err := c.hit("commit"); err != nil {
		return err
	}
	if c.mode == "commit" {
		return mismatch
	}
	return nil
}
func (c *mockConn) Rollback() error {
	if err := c.hit("rollback"); err != nil {
		return err
	}
	if c.mode == "rollback" {
		return mismatch
	}
	c.id = c.originalID
	return nil
}

type resultRow struct {
	v        []driver.Value
	consumed bool
}

func (r *resultRow) Columns() []string { return make([]string, len(r.v)) }
func (r *resultRow) Close() error      { return nil }
func (r *resultRow) Next(dst []driver.Value) error {
	if r.v == nil || r.consumed {
		return io.EOF
	}
	copy(dst, r.v)
	r.consumed = true
	return nil
}
func (c *mockConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	c.sqls++
	switch {
	case q == lookup:
		stage := "lookup_before"
		if c.id != nil {
			stage = "lookup_after"
		}
		if err := c.hit(stage); err != nil {
			return nil, err
		}
		if values, ok := c.values[stage]; ok {
			return &resultRow{v: values}, nil
		}
		return &resultRow{v: []driver.Value{c.id}}, nil
	case strings.Contains(q, "SERVERPROPERTY"):
		return &resultRow{v: []driver.Value{"nyanql_sqlserver_test", "nyanql_probe_login", int64(59), "17.0.5065.9", "Standard Developer Edition (64-bit)", int64(170)}}, nil
	case strings.HasPrefix(q, "SELECT TOP (7)"):
		return &resultRow{v: []driver.Value{int64(1), int64(100), int64(7)}}, nil
	case strings.Contains(q, "TABLOCKX"):
		return &resultRow{v: []driver.Value{int64(1)}}, nil
	case q == "SELECT @@SPID,@@TRANCOUNT,XACT_STATE()":
		if err := c.hit("state"); err != nil {
			return nil, err
		}
		if values, ok := c.values["state"]; ok {
			return &resultRow{v: values}, nil
		}
		if c.mode == "state" {
			return nil, mismatch
		}
		return &resultRow{v: []driver.Value{int64(59), int64(0), int64(0)}}, nil
	}
	return nil, mismatch
}
func (c *mockConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	c.sqls++
	if strings.HasPrefix(q, "CREATE TABLE ") {
		if err := c.hit("create"); err != nil {
			return nil, err
		}
		c.id = int64(77)
		return driver.RowsAffected(0), nil
	}
	if strings.HasPrefix(q, "INSERT INTO ") {
		if err := c.hit("seed"); err != nil {
			return nil, err
		}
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

// 初回原本と両立する経路を同じ専有接続の模擬ドライバで比較する。
func TestT08CCreationUnconfirmed(t *testing.T) {
	for _, stages := range [][]string{{"seed", "rollback"}, {"seed", "state"}, {"commit"}, {"state"}} {
		t.Run(strings.Join(stages, "_"), func(t *testing.T) {
			f := &mockConn{faults: map[string]error{}}
			for _, stage := range stages {
				f.faults[stage] = mismatch
			}
			db := sql.OpenDB(connector{f})
			defer db.Close()
			ctx := context.Background()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			o := observer{c: conn, spid: 59, authorized: true, name: "##fixture", table: "not_created"}
			_, err = o.command(ctx, "create")
			n := f.sqls
			if err == nil || o.table != "creation_unconfirmed" || !o.unsafe || o.id != 0 || o.cleanup(ctx) || f.sqls != n || f.drops != 0 {
				t.Fatal("初回失敗と同じ未確認状態を保持できない")
			}
		})
	}
}

// 実際のコマンド処理・JSON出力・接続解放を通し、任意のエラー本文を外へ出さない。
func TestT08CDiagnosticWire(t *testing.T) {
	secret := "synthetic-private-marker"
	textErr := errors.New(secret)
	server := mssql.Error{Number: 3621, State: 2, Class: 16, Message: secret,
		All: []mssql.Error{{Number: 515, State: 1, Class: 16, Message: secret}, {Number: 3621, State: 2, Class: 16, Message: secret}}}
	var frames [][2]json.RawMessage
	type faults = map[string]error
	type values = map[string][]driver.Value
	for _, tc := range []struct {
		name     string
		faults   faults
		values   values
		failures string
		final    string
		safe     bool
	}{
		{"正常", nil, nil, "", "dropped_absent", true},
		{"開始失敗", faults{"begin": driver.ErrBadConn}, nil, "begin/bad_connection", "not_created", false},
		{"事前照会", faults{"lookup_before": context.DeadlineExceeded}, nil, "before_lookup/deadline", "not_created", true},
		{"同名表", nil, values{"lookup_before": {int64(42)}}, "absent/already_exists", "not_created", true},
		{"作表", faults{"create": server}, nil, "create_table/sql_server", "creation_absent", true},
		{"ID照会", faults{"lookup_after": context.Canceled}, nil, "after_lookup/canceled", "creation_absent", true},
		{"行なし", nil, values{"lookup_after": nil}, "after_lookup/no_rows", "creation_absent", true},
		{"型変換", nil, values{"lookup_after": {secret}}, "after_lookup/scan", "creation_absent", true},
		{"NULL", nil, values{"lookup_after": {nil}}, "id_valid/invalid_id", "creation_absent", true},
		{"ゼロ", nil, values{"lookup_after": {int64(0)}}, "id_valid/invalid_id", "creation_absent", true},
		{"初期行", faults{"seed": textErr}, nil, "seed/unclassified", "creation_absent", true},
		{"初期行とRollback", faults{"seed": textErr, "rollback": sql.ErrTxDone}, nil, "seed/unclassified rollback/tx_done", "creation_unconfirmed", false},
		{"Rollback後照会", faults{"seed": textErr, "state": io.ErrUnexpectedEOF}, nil, "seed/unclassified rollback_state/transport", "creation_unconfirmed", false},
		{"Rollback後状態", faults{"seed": textErr}, values{"state": {int64(59), int64(0), int64(-1)}}, "seed/unclassified rollback_state/state_mismatch", "creation_unconfirmed", false},
		{"Commit", faults{"commit": mssql.Error{Message: secret}}, nil, "commit/mssql_unspecified", "creation_unconfirmed", false},
		{"Commit後照会", faults{"state": context.Canceled}, nil, "commit_state/canceled", "creation_unconfirmed", false},
		{"SPID", nil, values{"state": {int64(62), int64(0), int64(0)}}, "commit_state/spid_mismatch", "creation_unconfirmed", false},
		{"深さ", nil, values{"state": {int64(59), int64(1), int64(0)}}, "commit_state/depth_mismatch", "creation_unconfirmed", false},
		{"状態", nil, values{"state": {int64(59), int64(0), int64(-1)}}, "commit_state/state_mismatch", "creation_unconfirmed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &mockConn{faults: tc.faults, values: tc.values}
			db := sql.OpenDB(connector{f})
			db.SetMaxOpenConns(1)
			defer db.Close()
			conn, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			success := serve(db, conn, "##fixture", strings.NewReader("identity\nauthorize 70\ncreate\ncleanup\n"), &out)
			if success != tc.safe || strings.Contains(out.String(), secret) {
				t.Fatal("後始末・非露出")
			}
			lines := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
			if len(lines) != 5 {
				t.Fatal("応答数")
			}
			var made, clean struct {
				OK       bool
				ObjectID int  `json:"object_id"`
				Safe     bool `json:"tx_safe"`
				Released bool `json:"connection_released"`
				Closed   bool `json:"pool_closed"`
				Table    string
				Trace    []diagnostic
			}
			if json.Unmarshal(lines[3], &made) != nil || json.Unmarshal(lines[4], &clean) != nil {
				t.Fatal("応答形式")
			}
			frames = append(frames, [2]json.RawMessage{lines[3], lines[4]})
			if made.OK != (tc.failures == "") || clean.Table != tc.final || clean.Safe != tc.safe || !clean.Released || !clean.Closed || clean.OK != tc.safe {
				t.Fatal("作表・Tx・解放判定")
			}
			var failures, stages []string
			for _, e := range made.Trace {
				stages = append(stages, e.Stage)
				if e.Cause != "" {
					failures = append(failures, e.Stage+"/"+e.Cause)
				}
				if e.Cause == "sql_server" && (e.Representative == nil || e.Representative.Number != 3621 || e.Count != 2 || len(e.Chain) != 2 || e.Chain[0].Number != 515 || e.Chain[1] != *e.Representative) {
					t.Fatal("代表とエラー列")
				}
			}
			if strings.Join(failures, " ") != tc.failures {
				t.Fatalf("観測段階 %v", failures)
			}
			if made.OK {
				if made.ObjectID != 77 || strings.Join(stages, " ") != "begin before_lookup absent create_table after_lookup id_valid seed commit commit_state register" || f.drops != 1 {
					t.Fatal("正常な所有と解放")
				}
			} else if made.ObjectID != 0 || f.drops != 0 {
				t.Fatal("所有未確認")
			}
			if slices.Contains(stages, "commit") && slices.Contains(stages, "rollback") {
				t.Fatal("Commit後にRollback")
			}
			if !tc.safe && (len(clean.Trace) != 3 || clean.Trace[0].Cause != "tx_unconfirmed") {
				t.Fatal("不明後に追加操作")
			}
			for _, op := range []string{"create", "seed"} {
				count := 0
				for _, s := range f.calls {
					if s == op {
						count++
					}
				}
				if count > 1 {
					t.Fatal("作表・初期化の再送")
				}
			}
		})
	}
	t.Run("親実行器との応答照合", func(t *testing.T) {
		python, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("Pythonがない環境")
		}
		if exec.Command(python, "-EsB", "-c", "import cryptography").Run() != nil {
			t.Skip("親実行器のPython依存がない環境")
		}
		cmd := exec.Command(python, "-EsB", "-c", "from test_ddl_trace import check_go_frames; check_go_frames()")
		cmd.Dir = ".."
		raw, err := json.Marshal(frames)
		if err != nil {
			t.Fatal("模擬応答生成")
		}
		cmd.Stdin = bytes.NewReader(raw)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("GoとPythonの照合: %s", output)
		}
	})

}
