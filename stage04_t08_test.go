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

// 実際のCommit/Rollbackが戻った時点の要求・接続・成否だけを記録する。
type t08End struct {
	request   *t08Request
	session   int64
	operation string
	succeeded bool
}
type t08HTTPPool struct {
	*t08SQLiteConnector
	mu   sync.Mutex
	ends []t08End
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

// 同一ハンドラ・同一プール。各Tx内の最初のSELECTを読み取った地点で合流する。
// SQL・APIは固定候補のstdio予行と共通。既存C04の空表条件に既存行の保全を加える。
func TestT08HTTPIsolation(t *testing.T) {
	cfg, err := loadAPIConfigFile(filepath.Join("tools", "sqlserver-t08", "api.json"))
	if err != nil {
		t.Fatal(err)
	}
	connector := &t08SQLiteConnector{r07SQLiteConnector: r07SQLiteConnector(filepath.Join(t.TempDir(), "http.db") + "?_busy_timeout=5000")}
	probe := &t08HTTPPool{t08SQLiteConnector: connector}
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
	for _, tc := range []struct {
		r      *t08Request
		id     int64
		status int
		fail   bool
	}{{good, goodID, 200, false}, {bad, badID, 500, true}} {
		r := tc.r
		r.wait(t)
		if r.err != nil || r.begins != 1 || len(r.reads) != 1 || r.reads[0].session != tc.id || len(r.inserts) != 2 {
			t.Fatal("要求別の開始・読取り・書込み回数", r.err)
		}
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
