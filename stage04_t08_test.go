package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

// 実際のCommit/Rollbackが戻った時点の要求・接続・成否。
type t08End struct {
	request   *t08Request
	session   int64
	operation string
	succeeded bool
}
type t08HTTPWrite struct {
	physical  *t08SQLiteConn
	query     string
	args      []driver.NamedValue
	afterGate bool
}

type t08HTTPPool struct {
	*t08SQLiteConnector
	mu     sync.Mutex
	ends   []t08End
	writes map[*t08Request][]t08HTTPWrite
}

func (p *t08HTTPPool) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := p.t08SQLiteConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &t08HTTPConn{c.(*t08SQLiteConn), p}, nil
}

type t08HTTPConn struct {
	*t08SQLiteConn
	pool *t08HTTPPool
}

// r07Traceの成否・主キー違反判定は維持し、HTTP経路の文字列を含む別引数を補う。
func (c *t08HTTPConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if r, ok := ctx.Value(t08Key{}).(*t08Request); ok {
		copied := append([]driver.NamedValue(nil), args...)
		for i, arg := range copied {
			if b, ok := arg.Value.([]byte); ok {
				copied[i].Value = bytes.Clone(b)
			}
		}
		call := t08HTTPWrite{c.t08SQLiteConn, query, copied, len(r.reads) == 1 && len(r.reads[0].row) > 0}
		c.pool.mu.Lock()
		c.pool.writes[r] = append(c.pool.writes[r], call)
		c.pool.mu.Unlock()
	}
	return c.t08SQLiteConn.ExecContext(ctx, query, args)
}

func (c *t08HTTPConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.t08SQLiteConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	req, _ := ctx.Value(t08Key{}).(*t08Request)
	return &t08HTTPTx{tx, c, req}, nil
}

type t08HTTPTx struct {
	driver.Tx
	conn    *t08HTTPConn
	request *t08Request
}

func (t *t08HTTPTx) record(op string, err error) error {
	p := t.conn.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ends = append(p.ends, t08End{t.request, t.conn.session, op, err == nil})
	return err
}
func (t *t08HTTPTx) Commit() error   { return t.record("commit", t.Tx.Commit()) }
func (t *t08HTTPTx) Rollback() error { return t.record("rollback", t.Tx.Rollback()) }

// HTTP JSONの数値はドライバ引数ではfloat64、SQLiteのCAST後の行ではint64となる。
func t08CheckHTTPBindings(t *testing.T, side string, read *t08Read, writes []t08HTTPWrite,
	keys [2]float64, labels [2]string) {
	t.Helper()
	if read.query != "SELECT CAST(@p1 AS INT) AS request_id\n" {
		t.Error(side, "SELECT文")
	}
	if !reflect.DeepEqual(read.args, []driver.NamedValue{{Ordinal: 1, Value: keys[0]}}) {
		t.Error(side, "SELECT引数")
	}
	if !reflect.DeepEqual(read.row, []driver.Value{int64(keys[0])}) {
		t.Error(side, "SELECT返却行")
	}
	if len(writes) != 2 {
		t.Fatal(side, "INSERT計測件数")
	}
	for i, write := range writes {
		if !write.afterGate || write.physical != read.physical {
			t.Error(side, "SELECT後の同一物理接続")
		}
		if write.query != "INSERT INTO t08_items (id,label) VALUES (@p1, @p2)\n" {
			t.Error(side, "INSERT文")
		}
		want := []driver.NamedValue{{Ordinal: 1, Value: keys[i]}, {Ordinal: 2, Value: labels[i]}}
		if !reflect.DeepEqual(write.args, want) {
			t.Errorf("%s INSERT%d引数", side, i+1)
		}
	}
}

// 同一ハンドラ・同一プール。各Tx内の最初のSELECTを読み取った地点で合流する。
// SQL・APIは固定候補のstdio予行と共通。既存C04の空表条件に既存行の保全を加える。
func TestT08HTTPIsolation(t *testing.T) {
	cfg, err := loadAPIConfigFile(filepath.Join("tools", "sqlserver-t08", "api.json"))
	if err != nil {
		t.Fatal(err)
	}
	connector := &t08SQLiteConnector{r07SQLiteConnector: r07SQLiteConnector(filepath.Join(t.TempDir(), "http.db") + "?_busy_timeout=5000")}
	probe := &t08HTTPPool{t08SQLiteConnector: connector, writes: make(map[*t08Request][]t08HTTPWrite)}
	pool := sql.OpenDB(probe)
	pool.SetMaxOpenConns(2)
	pool.SetMaxIdleConns(2)
	old, kind := db, dbType
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() {
		defer func() { db, dbType = old, kind }()
		if err := pool.Close(); err != nil || pool.Stats().OpenConnections != 0 {
			t.Error("プールの終了")
		}
	})
	_, err = pool.Exec("CREATE TABLE t08_items (id INTEGER PRIMARY KEY,label TEXT NOT NULL); INSERT INTO t08_items VALUES (10,'保全')")
	if err != nil {
		t.Fatal(err)
	}
	handle := func(body string, expectedStatus int) t08Run {
		return func(ctx context.Context) ([]byte, error) {
			req := httptest.NewRequestWithContext(ctx, "POST", "/pair", bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handleRequestWithSnapshot(cfg.Snapshot, w, req)
			if w.Code != expectedStatus {
				return nil, fmt.Errorf("HTTP状態 %d", w.Code)
			}
			return w.Body.Bytes(), nil
		}
	}
	g := t08NewGroup(t.Context())
	defer g.close()
	good := g.start(handle(`{"key1":31,"label1":"正常一","key2":32,"label2":"正常二"}`, 200), true, "")
	bad := g.start(handle(`{"key1":41,"label1":"取消一","key2":41,"label2":"取消二"}`, 500), true, "")
	goodID, badID := good.first(t), bad.first(t)
	t08Overlap(t, goodID, badID)
	close(good.release)
	close(bad.release)
	good.wait(t)
	bad.wait(t)
	for _, tc := range []struct {
		r      *t08Request
		id     int64
		status int
		fail   bool
		side   string
		keys   [2]float64
		labels [2]string
	}{
		{good, goodID, 200, false, "HTTP正常側", [2]float64{31, 32}, [2]string{"正常一", "正常二"}},
		{bad, badID, 500, true, "HTTP違反側", [2]float64{41, 41}, [2]string{"取消一", "取消二"}},
	} {
		r := tc.r
		if r.err != nil || r.begins != 1 || len(r.reads) != 1 || r.reads[0].session != tc.id || len(r.inserts) != 2 {
			t.Fatal("要求別の開始・読取り・書込み回数", r.err)
		}
		t08CheckHTTPBindings(t, tc.side, r.reads[0], probe.writes[r], tc.keys, tc.labels)
		for i, call := range r.inserts {
			failed := tc.fail && i == 1
			if call.session != tc.id || call.failed != failed || call.primaryKey != failed {
				t.Fatal("要求別の接続・制約違反分類")
			}
		}
		want := map[string]any{"success": !tc.fail, "status": float64(tc.status)}
		if tc.fail {
			want["error"] = map[string]any{"message": "Error executing SQL query"}
		} else {
			want["result"] = map[string]any{}
		}
		if !reflect.DeepEqual(decodeTestJSONObject(t, r.body), want) {
			t.Fatal("HTTP応答の不一致")
		}
	}
	// 両要求の終了通知後なので、この2件の終了順は問わず内容を照合できる。
	wantEnds := map[t08End]int{{good, goodID, "commit", true}: 1, {bad, badID, "rollback", true}: 1}
	gotEnds := map[t08End]int{}
	for _, end := range probe.ends {
		gotEnds[end]++
	}
	if !reflect.DeepEqual(gotEnds, wantEnds) {
		t.Fatal("要求別の確定・取消し")
	}
	t08Recovery(t, t08MakeFiles(t), nil)
	rows, err := pool.Query("SELECT id,label FROM t08_items ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var actual []string
	for rows.Next() {
		var id int
		var label string
		if err := rows.Scan(&id, &label); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		actual = append(actual, fmt.Sprintf("%d/%s", id, label))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, []string{"10/保全", "31/正常一", "32/正常二"}) {
		t.Fatal("確定行の不一致")
	}
	r03LiveInUse(t, pool, 0)
}
