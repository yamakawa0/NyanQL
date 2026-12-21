// メモリ内の固定ドライバ。所有ID不一致や取消し後に余分なDDLが送られないことを調べる。
package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type fixture struct {
	failGate                          string
	rollbackStarted, rollbackContinue chan struct{}
	id                                int64
	depth, state                      int64
	failCheck, reusable               bool
	begins, queries, closes           int
	active                            bool
	failRollback                      bool
	commits, rollbacks, drops, opens  int
}

// 固定ドライバと同じく、セッション再利用の両インターフェースを実装した場合も試す。
type reusableFixture struct{ *fixture }

func (reusableFixture) ResetSession(context.Context) error { return nil }
func (reusableFixture) IsValid() bool                      { return true }

type testConnector struct{ fixture *fixture }

func (c testConnector) Driver() driver.Driver { return nil }
func (c testConnector) Connect(context.Context) (driver.Conn, error) {
	c.fixture.opens++
	if c.fixture.reusable {
		return reusableFixture{c.fixture}, nil
	}
	return c.fixture, nil
}
func (f *fixture) Close() error                        { f.closes++; return nil }
func (f *fixture) Prepare(string) (driver.Stmt, error) { return nil, errors.New("未使用") }
func (f *fixture) Begin() (driver.Tx, error)           { f.begins++; f.active = true; return f, nil }
func (f *fixture) Commit() error                       { f.active = false; f.commits++; return nil }
func (f *fixture) Rollback() error {
	f.active = false
	f.rollbacks++
	if f.rollbackStarted != nil {
		close(f.rollbackStarted)
		<-f.rollbackContinue
	}
	if f.failRollback {
		return mismatch
	}
	return nil
}

type oneRow []driver.Value

func (r oneRow) Columns() []string { return make([]string, len(r)) }
func (r oneRow) Close() error      { return nil }
func (r oneRow) Next(dst []driver.Value) error {
	if r[0] == "done" {
		return io.EOF
	}
	copy(dst, r)
	r[0] = "done"
	return nil
}
func (f *fixture) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	f.queries++
	if len(args) == 1 && strings.HasSuffix(args[0].Value.(string), "gate") {
		if q == lookup && f.failGate == "owner" {
			return oneRow{f.id + 1}, nil
		}
		if q == lookup+",@@TRANCOUNT" && f.failGate == "absence" {
			return nil, io.ErrUnexpectedEOF
		}
	}
	switch {
	case q == lookup+",@@TRANCOUNT":
		return oneRow{nil, int64(0)}, nil
	case q == lookup:
		return oneRow{f.id}, nil
	case strings.HasPrefix(q, "UPDATE ") && f.active:
		return oneRow{int64(1)}, nil
	case strings.HasPrefix(q, "SELECT label FROM ") && f.active:
		return oneRow{"保持中"}, nil
	case strings.Contains(q, "WITH (XLOCK,ROWLOCK,HOLDLOCK)"):
		return oneRow{int64(1)}, nil
	case strings.Contains(q, "WITH (TABLOCKX,HOLDLOCK)"):
		return oneRow{int64(8)}, nil
	case q == "SELECT @@SPID,@@TRANCOUNT,XACT_STATE()" && f.active:
		return oneRow{int64(7), int64(1), int64(1)}, nil
	case q == "SELECT @@TRANCOUNT,XACT_STATE()" && !f.active:
		if f.failCheck {
			return nil, io.ErrUnexpectedEOF
		}
		return oneRow{f.depth, f.state}, nil
	}
	return nil, mismatch
}
func (f *fixture) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	if !strings.HasPrefix(q, "DROP TABLE ") || !f.active {
		return nil, mismatch
	}
	f.drops++
	if f.failGate == "drop" && strings.HasSuffix(q, "gate]") {
		return nil, mismatch
	}
	return driver.RowsAffected(0), nil
}
func TestT08Controller(t *testing.T) {
	for _, scenario := range []string{"正常", "所有不一致", "解放失敗", "保持期限", "EOF後始末"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &fixture{id: 9}
				pool := sql.OpenDB(testConnector{f})
				pool.SetMaxOpenConns(1)
				pool.SetMaxIdleConns(0)
				ctx := context.Background()
				conn, err := pool.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				c := control{conn: conn, session: 7, prefix: "##fixture_", ids: map[string]int{"items": 9, "gate": 9}}
				for _, cmd := range []string{"lock", "authorize 7", "create", "release", "rows", "held", "settle"} {
					if _, err := c.command(ctx, cmd); err == nil {
						t.Fatal("照合前に操作を受理")
					}
				}
				if _, err := c.command(ctx, "authorize 8"); err != nil {
					t.Fatal(err)
				}
				if _, err := c.command(ctx, "lock"); err != nil {
					t.Fatal(err)
				}
				if _, err := c.command(ctx, "held"); err != nil {
					t.Fatal(err)
				}
				switch scenario {
				case "所有不一致":
					f.id = 10
				case "解放失敗":
					f.failRollback = true
				case "保持期限":
					time.Sleep(holdLimit + time.Second)
					synctest.Wait()
					if f.active || f.rollbacks != 1 {
						t.Fatal("親が停止しても期限で解除される必要あり")
					}
				case "正常":
					if _, err := c.command(ctx, "release"); err != nil {
						t.Fatal(err)
					}
				}
				ok := c.cleanup()
				if ok != (scenario == "正常" || scenario == "EOF後始末") || f.opens != 1 || f.active || (scenario == "所有不一致" && f.drops != 0) || (ok && f.drops != 2) {
					t.Fatal("所有・解放・後始末の判定")
				}
				conn.Close()
				pool.Close()
				if pool.Stats().InUse != 0 || pool.Stats().OpenConnections != 0 {
					t.Fatal("接続が残存")
				}
			})
		})
	}
}

func TestT08ReadOnly(t *testing.T) {
	c := control{readOnly: true, session: 7}
	for _, cmd := range []string{"authorize 9", "create", "rows", "lock", "held", "release", "settle"} {
		if _, err := c.command(context.Background(), cmd); err == nil {
			t.Fatal("診断モードの対象外", cmd)
		}
	}
	if !c.cleanup() {
		t.Fatal("未作表での終了")
	}
}

// 制御命令が先に失敗した場合も本来の順序でcleanupを呼び、危険な接続への追加操作を数える。
func TestT08ReleaseSequence(t *testing.T) {
	for _, tc := range []struct{ name, command, fault string }{
		{"正常", "release", ""}, {"明示Rollback", "release", "rollback"}, {"診断Rollback", "settle", "rollback"},
		{"終了Rollback", "", "rollback"}, {"深さ不一致", "release", "depth"}, {"状態不一致", "release", "state"},
		{"照会通信異常", "release", "io"}, {"自動取消", "release", "expiry"}, {"親EOF", "", ""}, {"再利用可能な接続の自動取消", "release", "expiry_reusable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &fixture{id: 9, reusable: tc.fault == "expiry_reusable"}
				pool := sql.OpenDB(testConnector{f})
				pool.SetMaxOpenConns(1)
				pool.SetMaxIdleConns(0)
				ctx := context.Background()
				conn, err := pool.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				c := control{conn: conn, session: 7, authorized: true, prefix: "##fixture_", ids: map[string]int{"items": 9, "gate": 9}}
				if _, err = c.command(ctx, "lock"); err != nil {
					t.Fatal(err)
				}
				switch tc.fault {
				case "rollback":
					f.failRollback = true
				case "depth":
					f.depth = 1
				case "state":
					f.state = -1
				case "io":
					f.failCheck = true
				case "expiry", "expiry_reusable":
					time.Sleep(holdLimit + time.Second)
					synctest.Wait()
				}
				if tc.command != "" {
					_, err = c.command(ctx, tc.command)
					if (err == nil) != (tc.fault == "") {
						t.Fatal("解放命令の結果")
					}
				}
				q, b := f.queries, f.begins
				if tc.fault != "" && tc.command != "" {
					for _, cmd := range []string{"rows", "lock", "held", "release", "settle"} {
						if _, err := c.command(ctx, cmd); err == nil {
							t.Fatal("解放未確認後に命令を受理", cmd)
						}
					}
				}
				ok := c.cleanup()
				conn.Close()
				pool.Close()
				t.Logf("cleanup=%t Rollback=%d 後続照会=%d 追加Begin=%d DROP=%d Close=%d", ok, f.rollbacks, f.queries-q, f.begins-b, f.drops, f.closes)
				if f.opens != 1 || f.closes != 1 || pool.Stats().OpenConnections != 0 || pool.Stats().InUse != 0 {
					t.Fatal("接続の回収")
				}
				want := map[string]lockState{"": released, "rollback": rollbackFailed, "depth": stateMismatch, "state": stateMismatch,
					"io": stateQueryFailed, "expiry": rollbackUnknown, "expiry_reusable": rollbackUnknown}
				if c.state() != want[tc.fault] {
					t.Fatalf("解放状態 %s", c.state())
				}
				if tc.fault != "" {
					if ok || f.rollbacks != 1 || f.queries != q || f.begins != b || f.drops != 0 {
						t.Error("解放未確認後のSQLまたは成功判定")
					}
				} else if !ok || f.rollbacks != 1 || f.drops != 2 {
					t.Error("正常解放と削除")
				}
			})
		})
	}
}

func TestT08ObserverShutdown(t *testing.T) {
	for _, tc := range []struct {
		name, commands string
		fail, ok       bool
	}{
		{"親EOF", "lock\n", false, false},
		{"明示終了", "lock\nrelease\ncleanup\n", false, true},
		{"解放失敗後終了", "lock\nrelease\ncleanup\n", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{id: 9, failRollback: tc.fail}
			pool := sql.OpenDB(testConnector{f})
			pool.SetMaxOpenConns(1)
			pool.SetMaxIdleConns(0)
			conn, err := pool.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			c := control{conn: conn, session: 7, authorized: true, prefix: "##fixture_", ids: map[string]int{"items": 9, "gate": 9}}
			var buf bytes.Buffer
			if c.serve(strings.NewReader(tc.commands), json.NewEncoder(&buf), pool) != tc.ok {
				t.Fatal("終了判定")
			}
			wantDrops, wantState, wantTable := 2, released, "dropped_absent"
			if tc.fail {
				wantDrops, wantState, wantTable = 0, rollbackFailed, "unverified"
			}
			if f.rollbacks != 1 || f.closes != 1 || f.drops != wantDrops || pool.Stats().OpenConnections != 0 {
				t.Fatal("解放・削除・回収")
			}
			lines := strings.FieldsFunc(buf.String(), func(r rune) bool { return r == '\n' })
			if tc.name == "親EOF" {
				if len(lines) != 2 {
					t.Fatal("EOF後に応答を送信")
				}
				return
			}
			var last struct {
				OK      bool
				Cleanup struct {
					Lock       lockState `json:"lock_state"`
					Tables     map[string]string
					Connection bool `json:"connection_released"`
					Pool       bool `json:"pool_closed"`
				}
			}
			if len(lines) != 4 || json.Unmarshal([]byte(lines[3]), &last) != nil || last.OK != tc.ok || last.Cleanup.Lock != wantState ||
				last.Cleanup.Tables["items"] != wantTable || last.Cleanup.Tables["gate"] != wantTable || !last.Cleanup.Connection || !last.Cleanup.Pool {
				t.Fatal("終了応答の内訳")
			}
		})
	}
}

// 自動取消しがドライバから戻る前に明示解放する。ErrTxDoneではその成否を観測できない。
func TestT08ConcurrentRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fixture{id: 9, reusable: true, failRollback: true, rollbackStarted: make(chan struct{}), rollbackContinue: make(chan struct{})}
		pool := sql.OpenDB(testConnector{f})
		pool.SetMaxOpenConns(1)
		pool.SetMaxIdleConns(0)
		conn, err := pool.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		c := control{conn: conn, session: 7, authorized: true, ids: map[string]int{"items": 9, "gate": 9}}
		if _, err := c.command(context.Background(), "lock"); err != nil {
			t.Fatal(err)
		}
		<-f.rollbackStarted
		q, b := f.queries, f.begins
		_, releaseErr := c.command(context.Background(), "release")
		cleaned := c.cleanup()
		close(f.rollbackContinue)
		synctest.Wait()
		conn.Close()
		pool.Close()
		if !errors.Is(releaseErr, sql.ErrTxDone) || c.state() != rollbackUnknown || cleaned || f.queries != q || f.begins != b ||
			f.drops != 0 || f.rollbacks != 1 || f.closes != 1 || pool.Stats().OpenConnections != 0 {
			t.Fatal("自動取消しと明示解放の競合")
		}
	})
}

func TestT08PartialCleanup(t *testing.T) {
	for fault, evidence := range map[string]string{"owner": "unverified", "drop": "owner_verified", "absence": "drop_committed"} {
		t.Run(fault, func(t *testing.T) {
			f := &fixture{id: 9, failGate: fault}
			pool := sql.OpenDB(testConnector{f})
			defer pool.Close()
			conn, err := pool.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			c := control{conn: conn, ids: map[string]int{"items": 9, "gate": 9}}
			if c.cleanup() || c.tables["items"] != "dropped_absent" || c.tables["gate"] != evidence {
				t.Fatalf("表別の後始末 %v", c.tables)
			}
		})
	}
}
