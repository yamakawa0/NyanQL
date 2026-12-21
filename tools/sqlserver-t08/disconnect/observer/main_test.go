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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type sqlCounts struct{ Begin, Query, Exec, Drop, Commit, Rollback int }

type mockConn struct {
	checks, failCheck, connects int
	firstCtx                    context.Context
	spidClosed                  bool
	onClose                     func(string) error
	counts                      sqlCounts
	closed                      int
	originalID                  driver.Value
	mode                        string
	id                          driver.Value
	sqls                        int
	faults                      map[string]error
	values                      map[string][]driver.Value
	calls                       []string
}
type connector struct{ conn *mockConn }

func (c connector) Connect(context.Context) (driver.Conn, error) {
	c.conn.connects++
	return c.conn, nil
}
func (connector) Driver() driver.Driver                 { return nil }
func (c *mockConn) Close() error                        { c.closed++; return nil }
func (c *mockConn) Prepare(string) (driver.Stmt, error) { return nil, mismatch }
func (c *mockConn) hit(stage string) error {
	c.calls = append(c.calls, stage)
	return c.faults[stage]
}
func (c *mockConn) Begin() (driver.Tx, error) {
	c.counts.Begin++
	c.sqls++
	c.originalID = c.id
	return c, c.hit("begin")
}
func (c *mockConn) Commit() error {
	c.counts.Commit++
	if err := c.hit("commit"); err != nil {
		return err
	}
	if c.mode == "commit" {
		return mismatch
	}
	return nil
}
func (c *mockConn) Rollback() error {
	c.counts.Rollback++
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
	closeRow func() error
}

func (r *resultRow) Columns() []string { return make([]string, len(r.v)) }
func (r *resultRow) Close() error {
	if r.closeRow != nil {
		return r.closeRow()
	}
	return nil
}
func (r *resultRow) Next(dst []driver.Value) error {
	if r.v == nil || r.consumed {
		return io.EOF
	}
	copy(dst, r.v)
	r.consumed = true
	return nil
}
func (c *mockConn) QueryContext(ctx context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	c.counts.Query++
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
		// 段階03の実測に合わせた合成条件。分離版からの使用は検出する。
		c.calls = append(c.calls, "combined")
		return &resultRow{v: []driver.Value{int64(59), int64(0), int64(1)}}, nil
	case q == "SELECT CAST(@@SPID AS int)":
		c.checks++
		c.firstCtx, c.spidClosed = ctx, false
		return c.stateRows("spid", []driver.Value{int64(59)})
	case q == "SELECT @@TRANCOUNT, XACT_STATE()":
		if ctx != c.firstCtx || !c.spidClosed {
			return nil, errors.New("専有接続・期限・Rows解放順序")
		}
		return c.stateRows("state", []driver.Value{int64(0), int64(0)})
	}
	return nil, mismatch
}
func (c *mockConn) stateRows(stage string, values []driver.Value) (driver.Rows, error) {
	c.calls = append(c.calls, stage)
	if c.failCheck == 0 || c.checks == c.failCheck {
		if err := c.faults[stage]; err != nil {
			return nil, err
		}
		if stage == "state" && c.mode == "state" {
			return nil, mismatch
		}
		if v, ok := c.values[stage]; ok {
			values = v
		}
	}
	return &resultRow{v: values, closeRow: func() error {
		if stage == "spid" {
			c.spidClosed = true
		}
		if c.onClose != nil {
			return c.onClose(stage)
		}
		return nil
	}}, nil
}
func (c *mockConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	c.counts.Exec++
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
	c.counts.Drop++
	if err := c.hit("drop"); err != nil {
		return nil, err
	}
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
			if (mode == "owner" && f.counts.Drop != 0) || (mode == "ok" && (f.counts.Drop != 1 || o.table != "dropped_absent")) {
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
	if !o.cleanup(ctx) || o.table != "dropped_absent" || f.counts.Drop != 1 {
		t.Fatal("所有表回収")
	}
}

// 初回原本と両立する経路を同じ専有接続の模擬ドライバで比較する。
func TestT08CCreationUnconfirmed(t *testing.T) {
	for _, stages := range [][]string{{"seed", "rollback"}, {"seed", "state"}, {"commit"}, {"state"}} {
		t.Run(strings.Join(stages, "_"), func(t *testing.T) {
			f := &mockConn{failCheck: 2, faults: map[string]error{}}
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
			if err == nil || o.table != "creation_unconfirmed" || !o.unsafe || o.id != 0 || o.cleanup(ctx) || f.sqls != n || f.counts.Drop != 0 {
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
		{"状態1", nil, values{"state": {int64(0), int64(1)}}, "commit_state/state_mismatch", "creation_unconfirmed", false},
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
		{"Rollback後状態", faults{"seed": textErr}, values{"state": {int64(0), int64(-1)}}, "seed/unclassified rollback_state/state_mismatch", "creation_unconfirmed", false},
		{"Commit", faults{"commit": mssql.Error{Message: secret}}, nil, "commit/mssql_unspecified", "creation_unconfirmed", false},
		{"Commit後照会", faults{"state": context.Canceled}, nil, "commit_state/canceled", "creation_unconfirmed", false},
		{"SPID", nil, values{"spid": {int64(62)}}, "commit_spid/spid_mismatch", "creation_unconfirmed", false},
		{"深さ", nil, values{"state": {int64(1), int64(0)}}, "commit_state/depth_mismatch", "creation_unconfirmed", false},
		{"状態", nil, values{"state": {int64(0), int64(-1)}}, "commit_state/state_mismatch", "creation_unconfirmed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &mockConn{failCheck: 2, faults: tc.faults, values: tc.values}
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
			if tc.name == "初期行" {
				// identity 1、作表要求 6（最後はRollback後の2文）、不存在と最終状態のcleanup 3。
				want := sqlCounts{Begin: 1, Query: 10, Exec: 2, Rollback: 1}
				if f.counts != want || f.connects != 1 {
					t.Fatalf("Rollback成功・不存在確認のSQL %+v", f.counts)
				}
			}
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
				if made.ObjectID != 77 || strings.Join(stages, " ") != "precreate_spid precreate_state begin before_lookup absent create_table after_lookup id_valid seed commit commit_spid commit_state register" || f.counts.Drop != 1 {
					t.Fatal("正常な所有と解放")
				}
			} else if made.ObjectID != 0 || f.counts.Drop != 0 {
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

// 指定した応答の書出しを境界に、以降にドライバが受けた呼出しだけを数える。
type boundaryWriter struct {
	conn *mockConn
	io.Writer
	at, replies     int
	fail, wrongSPID bool
}

func (w *boundaryWriter) Write(p []byte) (int, error) {
	w.replies++
	if w.replies == w.at {
		w.conn.counts = sqlCounts{}
		if w.fail {
			return 0, io.ErrClosedPipe
		}
		if w.wrongSPID {
			var frame reply
			if err := json.Unmarshal(p, &frame); err != nil {
				return 0, err
			}
			frame["spid"] = 70
			if err := json.NewEncoder(w.Writer).Encode(frame); err != nil {
				return 0, err
			}
			return len(p), nil
		}
	}
	return w.Writer.Write(p)
}

func TestT08CCleanupBoundary(t *testing.T) {
	const cleanup = "cleanup\n"
	dropped := sqlCounts{Begin: 1, Query: 7, Exec: 1, Drop: 1, Commit: 1}
	absent := sqlCounts{Query: 3}
	for _, tc := range []struct {
		name, tail          string
		faults              map[string]error
		checkpoint          int
		failOutput, success bool
		expected            sqlCounts
	}{
		{"所有後EOF", "", nil, 4, false, false, sqlCounts{}},
		{"作表応答出力失敗", cleanup, nil, 4, true, false, sqlCounts{}},
		{"観測応答出力失敗", "rows\n" + cleanup, nil, 5, true, false, sqlCounts{}},
		{"Rollback確認後EOF", "", map[string]error{"seed": mismatch}, 4, false, false, sqlCounts{}},
		{"所有後明示cleanup", cleanup, nil, 4, false, true, dropped},
		{"Rollback確認後明示cleanup", cleanup, map[string]error{"seed": mismatch}, 4, false, true, absent},
		{"Commit不明", cleanup, map[string]error{"commit": mismatch}, 4, false, false, sqlCounts{}},
		{"Rollback失敗", cleanup, map[string]error{"seed": mismatch, "rollback": mismatch}, 4, false, false, sqlCounts{}},
		{"Tx状態不一致", cleanup, nil, 4, false, false, sqlCounts{}},
		{"cleanup行の途中EOF", "cleanup", nil, 4, false, false, sqlCounts{}},
		{"入力異常後のcleanup", "invalid\n" + cleanup, nil, 4, false, false, sqlCounts{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &mockConn{failCheck: 2, faults: tc.faults}
			if tc.name == "Tx状態不一致" {
				f.values = map[string][]driver.Value{"state": {int64(1), int64(0)}}
			}
			db := sql.OpenDB(connector{f})
			conn, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			writer := &boundaryWriter{conn: f, Writer: &output, at: tc.checkpoint, fail: tc.failOutput}
			ok := serve(db, conn, "##fixture", strings.NewReader("identity\nauthorize 70\ncreate\n"+tc.tail), writer)
			t.Logf("応答境界後 %+v、成功=%t、専有接続使用=%d、物理接続閉鎖=%d", f.counts, ok, db.Stats().InUse, f.closed)
			if writer.replies < tc.checkpoint || ok != tc.success || f.counts != tc.expected ||
				db.Stats().OpenConnections != 0 || f.closed != 1 {
				t.Fatal("SQLまたは接続解放の実測不一致")
			}
			// 明示要求が成立したときだけ解放結果を応答する。
			wantAck := tc.tail == cleanup && !tc.failOutput
			if bytes.Contains(output.Bytes(), []byte(`"pool_closed"`)) != wantAck {
				t.Fatal("後始末応答の有無")
			}
		})
	}
}

// 実際のPython親とGo観測器をパイプで結び、観測SPIDを変えた後のSQLを測る。
func TestT08CParentBoundary(t *testing.T) {
	if path := os.Getenv("T08C_MOCK_COUNTS"); path != "" {
		f := &mockConn{}
		db := sql.OpenDB(connector{f})
		conn, err := db.Conn(context.Background())
		if err != nil {
			os.Exit(2)
		}
		var writer io.Writer = os.Stdout
		switch os.Getenv("T08C_MOCK_SCENARIO") {
		case "wire":
			writer = &boundaryWriter{conn: f, Writer: os.Stdout, at: 5, wrongSPID: true}
		case "precreate":
			f.values = map[string][]driver.Value{"state": {int64(0), int64(1)}}
		case "observe":
			f.failCheck = 3
			f.values = map[string][]driver.Value{"state": {int64(0), int64(-1)}}
		case "normal":
		default:
			os.Exit(2)
		}
		ok := serve(db, conn, "##fixture", os.Stdin, writer)
		if db.Stats().OpenConnections != 0 || f.closed != 1 || f.connects != 1 {
			os.Exit(2)
		}
		raw, err := json.Marshal(f.counts)
		if err != nil || os.WriteFile(path, raw, 0600) != nil {
			os.Exit(2)
		}
		if ok {
			os.Exit(0)
		}
		os.Exit(1)
	}
	python, err := exec.LookPath("python3")
	if err != nil || exec.Command(python, "-EsB", "-c", "import cryptography").Run() != nil {
		t.Skip("親実行器のPython依存がない環境")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for scenario, expected := range map[string]sqlCounts{
		"wire": {}, "precreate": {Query: 3}, "observe": {Begin: 1, Query: 9, Exec: 2, Commit: 1},
		"normal": {Begin: 2, Query: 26, Exec: 3, Drop: 1, Commit: 2},
	} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "counts.json")
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, python, "-EsB", "-c", "import sys; from test_observation import run_go_peer; run_go_peer(*sys.argv[1:])", exe, path, scenario)
			cmd.Dir = ".."
			out, runErr := cmd.CombinedOutput()
			var counts sqlCounts
			raw, err := os.ReadFile(path)
			if err != nil || json.Unmarshal(raw, &counts) != nil {
				t.Fatalf("観測器の計測結果欠落 %s", out)
			}
			t.Logf("SQL計測 %+v", counts)
			if runErr != nil || counts != expected {
				t.Fatalf("親の判定または子のSQL実測不一致 %s", out)
			}
		})
	}
}

// 同時取得だけが状態1となる模擬接続で、各操作が発行したSQLを直接数える。
func TestT08CSplitLifecycle(t *testing.T) {
	f := &mockConn{}
	db := sql.OpenDB(connector{f})
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var spid, depth, state int
	if err := c.QueryRowContext(ctx, "SELECT @@SPID,@@TRANCOUNT,XACT_STATE()").Scan(&spid, &depth, &state); err != nil || spid != 59 || depth != 0 || state != 1 {
		t.Fatal("同時取得の模擬対照")
	}
	o := observer{c: c, name: "##fixture", table: "not_created"}
	for _, step := range []struct {
		cmd    string
		counts sqlCounts
	}{
		{"identity", sqlCounts{Query: 1}}, {"authorize 70", sqlCounts{}},
		{"create", sqlCounts{Query: 6, Begin: 1, Exec: 2, Commit: 1}},
		{"rows", sqlCounts{Query: 4}}, {"pending", sqlCounts{Query: 4}}, {"visible", sqlCounts{Query: 4}},
		{"cleanup", sqlCounts{Query: 7, Begin: 1, Exec: 1, Drop: 1, Commit: 1}},
	} {
		f.counts = sqlCounts{}
		if step.cmd == "cleanup" {
			if !o.cleanup(ctx) || o.table != "dropped_absent" {
				t.Fatal("所有表削除・不存在未確認")
			}
		} else {
			if _, err := o.command(ctx, step.cmd); err != nil {
				t.Fatalf("%s: %v", step.cmd, err)
			}
		}
		if f.counts != step.counts || f.connects != 1 {
			t.Fatalf("%s の照合回数 %+v、接続数 %d", step.cmd, f.counts, f.connects)
		}
		t.Logf("%s %+v", step.cmd, f.counts)
	}
	if f.checks != 7 || slices.Index(f.calls[1:], "combined") >= 0 {
		t.Fatal("分離SQLの使用箇所")
	}
}

// 故障位置までの全呼出しを数える。検査失敗後の観測・cleanupにはSQLを一つも許さない。
func TestT08CSplitFailures(t *testing.T) {
	for _, site := range []string{"precreate", "commit", "rollback", "rows", "pending", "visible", "drop_commit", "drop_rollback", "final", "absent_final"} {
		for _, fault := range []struct {
			name, query, cause string
			value              []driver.Value
			err, closeErr      error
		}{
			{"SPID取得失敗", "spid", "transport", nil, io.ErrUnexpectedEOF, nil},
			{"SPID違い", "spid", "spid_mismatch", []driver.Value{int64(60)}, nil, nil},
			{"SPID範囲外", "spid", "spid_mismatch", []driver.Value{int64(32768)}, nil, nil},
			{"SPID行なし", "spid", "no_rows", nil, nil, nil},
			{"SPID型", "spid", "scan", []driver.Value{"59"}, nil, nil},
			{"SPID解放失敗", "spid", "transport", nil, nil, io.ErrClosedPipe},
			{"深さ1", "state", "depth_mismatch", []driver.Value{int64(1), int64(0)}, nil, nil},
			{"状態1", "state", "state_mismatch", []driver.Value{int64(0), int64(1)}, nil, nil},
			{"状態-1", "state", "state_mismatch", []driver.Value{int64(0), int64(-1)}, nil, nil},
			{"状態範囲外", "state", "state_mismatch", []driver.Value{int64(0), int64(42)}, nil, nil},
			{"状態取得期限", "state", "deadline", nil, context.DeadlineExceeded, nil},
			{"状態行なし", "state", "no_rows", nil, nil, nil},
			{"状態型", "state", "scan", []driver.Value{int64(0), true}, nil, nil},
			{"状態解放失敗", "state", "transport", nil, nil, io.ErrClosedPipe},
		} {
			t.Run(site+"/"+fault.name, func(t *testing.T) {
				f := &mockConn{failCheck: 1, faults: map[string]error{}, values: map[string][]driver.Value{}}
				db := sql.OpenDB(connector{f})
				defer db.Close()
				ctx, cancel := context.WithTimeout(context.Background(), deadline)
				defer cancel()
				c, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				o := observer{c: c, spid: 59, authorized: true, name: "##fixture", table: "not_created"}
				phase := site
				cmd := "create"
				expected := sqlCounts{Query: 1}
				if fault.query == "state" {
					expected.Query++
				}
				switch site {
				case "commit", "rollback":
					f.failCheck = 2
					expected.Query += 4
					expected.Begin, expected.Exec = 1, 2
					if site == "rollback" {
						f.faults["seed"] = mismatch
						expected.Rollback = 1
					} else {
						expected.Commit = 1
					}
				case "rows", "pending", "visible":
					cmd, phase = site, "observe"
					o.table, o.id, f.id = "owned", 77, int64(77)
				case "absent_final":
					o.table = "creation_unconfirmed"
					cmd, phase = "cleanup", "final"
					expected.Query++
				case "drop_commit", "drop_rollback", "final":
					cmd = "cleanup"
					o.table, o.id, f.id = "owned", 77, int64(77)
					expected.Begin, expected.Exec, expected.Drop, expected.Commit = 1, 1, 1, 1
					expected.Query += 2
					if site == "final" {
						f.failCheck = 2
						expected.Query += 3
					} else if site == "drop_rollback" {
						phase = "rollback"
						f.faults["drop"] = mismatch
						expected.Commit, expected.Rollback = 0, 1
					} else {
						phase = "commit"
					}
				}
				if fault.closeErr != nil {
					f.onClose = func(query string) error {
						if f.checks == f.failCheck && query == fault.query {
							return fault.closeErr
						}
						return nil
					}
				} else if fault.err != nil {
					f.faults[fault.query] = fault.err
				} else {
					f.values[fault.query] = fault.value
				}
				if cmd == "cleanup" {
					if o.cleanup(ctx) {
						t.Fatal("状態未確認を受理")
					}
				} else if _, err = o.command(ctx, cmd); err == nil {
					t.Fatal("状態未確認を受理")
				}
				event := o.trace[len(o.trace)-1]
				if event.Stage != phase+"_"+fault.query || event.Cause != fault.cause || !o.unsafe || f.counts != expected || f.connects != 1 {
					t.Fatalf("段階 %s/%s 回数 %+v (期待 %+v)", event.Stage, event.Cause, f.counts, expected)
				}
				switch fault.cause {
				case "spid_mismatch":
					if event.SPIDMatch == nil || *event.SPIDMatch || event.DepthMatch != nil || event.XactState != "" {
						t.Fatal("SPID不一致で未実施の状態照合を記録")
					}
				case "depth_mismatch", "state_mismatch":
					want := map[string]string{"深さ1": "0", "状態1": "1", "状態-1": "-1", "状態範囲外": "other"}[fault.name]
					if event.SPIDMatch != nil || event.DepthMatch == nil || *event.DepthMatch != (fault.cause != "depth_mismatch") || event.XactState != want {
						t.Fatal("深さ照合または状態分類が模擬値と不一致")
					}
				default:
					if event.SPIDMatch != nil || event.DepthMatch != nil || event.XactState != "" {
						t.Fatal("取得失敗で未確認の値を記録")
					}
				}
				if cmd == "create" && o.id != 0 {
					t.Fatal("安全未確認で所有登録")
				}
				if o.cleanup(ctx) {
					t.Fatal("安全未確認でcleanup成功")
				}
				for _, q := range []string{"rows", "visible", "pending", "create"} {
					if _, err = o.command(ctx, q); err == nil {
						t.Fatal("失敗後の要求を受理")
					}
				}
				if f.counts != expected {
					t.Fatal("失敗後に追加SQL")
				}
			})
		}
	}
}

func TestT08CSplitContext(t *testing.T) {
	for _, expired := range []bool{false, true} {
		f := &mockConn{}
		db := sql.OpenDB(connector{f})
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		o := observer{c: c, spid: 59, authorized: true, name: "##fixture", table: "not_created"}
		limit := deadline
		if expired {
			limit = -time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		f.onClose = func(stage string) error {
			if stage == "spid" {
				cancel()
			}
			return nil
		}
		_, err = o.command(ctx, "create")
		cancel()
		expected := 1
		if expired {
			expected = 0
		}
		if err == nil || !o.unsafe || f.counts != (sqlCounts{Query: expected}) || slices.Contains(f.calls, "state") {
			t.Fatalf("期限・途中取消し後のSQL %+v", f.counts)
		}
		c.Close()
		db.Close()
	}
}
