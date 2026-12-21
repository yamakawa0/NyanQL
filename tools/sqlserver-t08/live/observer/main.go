// T08の制御・観測には1本の専有接続を使う。親からSQL・表名は受け取らない。
package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

const timeout = 8 * time.Second
const holdLimit = 110 * time.Second
const lookup = "SELECT OBJECT_ID(N'tempdb..'+@p1,N'U')"

var mismatch = errors.New("固定条件不一致")

type reply map[string]any
type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ロックTxの終了は一方向。失敗後は同じ接続にSQLを発行しない。
type lockState string

const (
	notStarted       lockState = "not_started"
	lockHeld         lockState = "held"
	released         lockState = "released"
	beginUnknown     lockState = "begin_unconfirmed"
	rollbackFailed   lockState = "rollback_failed"
	rollbackUnknown  lockState = "rollback_unconfirmed"
	stateMismatch    lockState = "state_mismatch"
	stateQueryFailed lockState = "state_query_failed"
)

type control struct {
	conn         *sql.Conn
	prefix       string
	session      int
	authorized   bool
	readOnly     bool
	ids          map[string]int
	pending      bool
	lockState    lockState
	tables       map[string]string
	ddlUncertain bool
	held         *sql.Tx
	cancel       context.CancelFunc
}

func (c *control) state() lockState {
	if c.lockState == "" {
		return notStarted
	}
	return c.lockState
}
func (c *control) safe() bool {
	switch c.state() {
	case notStarted, lockHeld, released:
		return !c.ddlUncertain
	}
	return false
}

// Commitを試みた後は応答不明でも追加のDDLを行わない。
func (c *control) finishDDL(tx *sql.Tx, commitAttempted *bool) {
	if !*commitAttempted && tx.Rollback() != nil {
		c.ddlUncertain = true
	}
}
func (c *control) name(side string) string { return c.prefix + side }
func (c *control) ident(ctx context.Context) (reply, error) {
	var db, user, ver, edition string
	var level, spid int
	err := c.conn.QueryRowContext(ctx, `SELECT DB_NAME(),ORIGINAL_LOGIN(),@@SPID,CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(128)),CAST(SERVERPROPERTY('Edition') AS nvarchar(128)),compatibility_level FROM sys.databases WHERE database_id=DB_ID()`).Scan(&db, &user, &spid, &ver, &edition, &level)
	if err != nil {
		return nil, err
	}
	if db != "nyanql_sqlserver_test" || user != "nyanql_probe_login" || ver != "17.0.5065.9" || edition != "Standard Developer Edition (64-bit)" || level != 170 || spid <= 0 {
		return nil, mismatch
	}
	c.session = spid
	return reply{"session": spid, "reference_match": true}, nil
}
func (c *control) owned(ctx context.Context, q queryer, side string) error {
	var current int
	if err := q.QueryRowContext(ctx, lookup, c.name(side)).Scan(&current); err != nil {
		return err
	}
	if current == 0 || current != c.ids[side] {
		return mismatch
	}
	return nil
}

var sides = []string{"items", "gate"}

func (c *control) create(ctx context.Context) (reply, error) {
	tx, err := c.conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	commitAttempted := false
	defer c.finishDDL(tx, &commitAttempted)
	ids := map[string]int{}
	for _, side := range sides {
		name := c.name(side)
		var old sql.NullInt64
		if err := tx.QueryRowContext(ctx, lookup, name).Scan(&old); err != nil || old.Valid {
			return nil, mismatch
		}
	}
	c.pending = true
	for _, side := range sides {
		name := c.name(side)
		ddl := "CREATE TABLE [" + name + "] (id int NOT NULL PRIMARY KEY,label nvarchar(100) NOT NULL)"
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return nil, err
		}
		var id int
		if err := tx.QueryRowContext(ctx, lookup, name).Scan(&id); err != nil || id == 0 {
			return nil, mismatch
		}
		ids[side] = id
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO ["+c.name("items")+"] VALUES (10,@p1),(11,@p1),(21,@p2),(22,@p2),(23,@p2),(24,@p2)", "左・山田'O", "右・佐藤'O")
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO ["+c.name("gate")+"] VALUES (1,N'制御')"); err != nil {
		return nil, err
	}
	commitAttempted = true
	if err := tx.Commit(); err != nil {
		c.ddlUncertain = true
		return nil, err
	}
	c.ids = ids
	c.pending = false
	return reply{"objects": ids}, nil
}

func (c *control) rows(ctx context.Context) (reply, error) {
	if c.held != nil {
		return nil, mismatch
	}
	for _, side := range sides {
		if err := c.owned(ctx, c.conn, side); err != nil {
			return nil, err
		}
	}
	name := c.name("items")
	rows, err := c.conn.QueryContext(ctx, "SELECT TOP (9) id,label FROM ["+name+"] WHERE OBJECT_ID(N'tempdb..'+@p1,N'U')=@p2 ORDER BY id", name, c.ids["items"])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := [][]any{}
	for rows.Next() {
		var id int
		var label string
		if err := rows.Scan(&id, &label); err != nil {
			return nil, err
		}
		result = append(result, []any{id, label})
	}
	return reply{"rows": result}, rows.Err()
}

func (c *control) lock(ctx context.Context) error {
	lease, cancel := context.WithTimeout(context.Background(), holdLimit)
	tx, err := c.conn.BeginTx(lease, nil)
	if err != nil {
		cancel()
		c.lockState = beginUnknown
		return err
	}
	c.lockState = lockHeld
	c.held = tx
	c.cancel = cancel
	// 行を実際に取得してから所有IDを照合。取消しの対象となる表と先行INSERT先を分ける。
	var id int
	if err := tx.QueryRowContext(ctx, "SELECT id FROM ["+c.name("gate")+"] WITH (XLOCK,ROWLOCK,HOLDLOCK) WHERE id=1").Scan(&id); err != nil {
		return err
	}
	if id != 1 {
		return mismatch
	}
	if err := c.owned(ctx, tx, "gate"); err != nil {
		return err
	}
	var changed int
	err = tx.QueryRowContext(ctx, "UPDATE ["+c.name("gate")+"] SET label=N'保持中' WHERE id=1 AND label=N'制御'; SELECT @@ROWCOUNT").Scan(&changed)
	if err != nil || changed != 1 {
		return mismatch
	}
	return c.heldState(ctx)
}
func (c *control) heldState(ctx context.Context) error {
	if c.held == nil {
		return mismatch
	}
	if err := c.owned(ctx, c.held, "gate"); err != nil {
		return err
	}
	var spid, depth, state int
	if err := c.held.QueryRowContext(ctx, "SELECT @@SPID,@@TRANCOUNT,XACT_STATE()").Scan(&spid, &depth, &state); err != nil {
		return err
	}
	var label string
	if err := c.held.QueryRowContext(ctx, "SELECT label FROM ["+c.name("gate")+"] WHERE id=1").Scan(&label); err != nil || label != "保持中" {
		return mismatch
	}
	if spid != c.session || depth != 1 || state != 1 {
		return mismatch
	}
	return nil
}
func (c *control) release(ctx context.Context) error {
	if c.state() != lockHeld {
		return mismatch
	}
	err := c.held.Rollback()
	c.cancel()
	c.held = nil
	if err != nil {
		c.lockState = rollbackFailed
		if errors.Is(err, sql.ErrTxDone) {
			c.lockState = rollbackUnknown
		}
		return err
	}
	var depth, state int
	if err = c.conn.QueryRowContext(ctx, "SELECT @@TRANCOUNT,XACT_STATE()").Scan(&depth, &state); err != nil {
		c.lockState = stateQueryFailed
		return err
	}
	if depth != 0 || state != 0 {
		c.lockState = stateMismatch
		return mismatch
	}
	c.lockState = released
	return nil
}
func (c *control) drop(ctx context.Context, side string) error {
	tx, err := c.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	commitAttempted := false
	defer c.finishDDL(tx, &commitAttempted)
	var count int64
	name := c.name(side)
	if err := tx.QueryRowContext(ctx, "SELECT COUNT_BIG(*) FROM ["+name+"] WITH (TABLOCKX,HOLDLOCK)").Scan(&count); err != nil {
		return err
	}
	if err := c.owned(ctx, tx, side); err != nil {
		return err
	}
	c.tables[side] = "owner_verified"
	if _, err := tx.ExecContext(ctx, "DROP TABLE ["+name+"]"); err != nil {
		return err
	}
	commitAttempted = true
	if err := tx.Commit(); err != nil {
		c.ddlUncertain = true
		return err
	}
	c.tables[side] = "drop_committed"
	if err := c.absent(ctx, side); err != nil {
		return err
	}
	c.tables[side] = "dropped_absent"
	return nil
}
func (c *control) absent(ctx context.Context, side string) error {
	var id sql.NullInt64
	var depth int
	if err := c.conn.QueryRowContext(ctx, lookup+",@@TRANCOUNT", c.name(side)).Scan(&id, &depth); err != nil {
		return err
	}
	if id.Valid || depth != 0 {
		return mismatch
	}
	return nil
}
func (c *control) cleanup() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*timeout)
	defer cancel()
	c.tables = map[string]string{}
	for _, side := range sides {
		c.tables[side] = "not_created"
		if c.pending || c.ids[side] != 0 {
			c.tables[side] = "unverified"
		}
	}
	if !c.safe() || (c.state() == lockHeld && c.release(ctx) != nil) {
		return false
	}
	for _, side := range sides {
		if c.pending {
			if c.absent(ctx, side) != nil {
				return false
			}
			c.tables[side] = "absent_without_drop"
		} else if c.ids[side] != 0 && c.drop(ctx, side) != nil {
			return false
		}
	}
	return true
}
func (c *control) command(ctx context.Context, cmd string) (reply, error) {
	if !c.safe() {
		return nil, mismatch
	}
	if cmd == "identity" && c.session == 0 {
		return c.ident(ctx)
	}
	if c.readOnly {
		return nil, mismatch
	}
	if strings.HasPrefix(cmd, "authorize ") && !c.authorized && c.session > 0 {
		id, err := strconv.Atoi(strings.TrimPrefix(cmd, "authorize "))
		if err != nil || id < 1 || id > 32767 || id == c.session {
			return nil, mismatch
		}
		c.authorized = true
		return reply{}, nil
	}
	if !c.authorized {
		return nil, mismatch
	}
	if cmd == "create" && len(c.ids) == 0 && !c.pending {
		return c.create(ctx)
	}
	if len(c.ids) != 2 {
		return nil, mismatch
	}
	switch cmd {
	case "rows":
		return c.rows(ctx)
	case "lock":
		if c.state() == notStarted {
			return reply{}, c.lock(ctx)
		}
	case "held":
		return reply{}, c.heldState(ctx)
	case "settle":
		if c.state() == notStarted || c.state() == released {
			return reply{}, nil
		}
		return reply{}, c.release(ctx)
	case "release":
		return reply{}, c.release(ctx)
	}
	return nil, mismatch
}

func run() bool {
	if len(os.Args) != 4 || (os.Args[3] != "check" && os.Args[3] != "live") || !regexp.MustCompile("^[a-f0-9]{32}$").MatchString(os.Args[1]) {
		return false
	}
	enc := json.NewEncoder(os.Stdout)
	fail := func(stage string) bool { _ = enc.Encode(reply{"ok": false, "stage": stage}); return false }
	secret := os.Getenv("NYANQL_SQLSERVER_LIVE_PASSWORD")
	if secret == "" {
		return fail("config")
	}
	opts := url.Values{"database": {"nyanql_sqlserver_test"}, "protocol": {"tcp"}, "encrypt": {"true"}, "TrustServerCertificate": {"false"}, "certificate": {os.Args[2]}}
	addr := url.URL{Scheme: "sqlserver", Host: "127.0.0.1:11433", User: url.UserPassword("nyanql_probe_login", secret), RawQuery: opts.Encode()}
	connector, err := mssql.NewConnector(addr.String())
	if err != nil {
		return fail("config")
	}
	pool := sql.OpenDB(connector)
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(0)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	conn, err := pool.Conn(ctx)
	cancel()
	if err != nil {
		pool.Close()
		return fail("connect")
	}
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	_, err = conn.ExecContext(ctx, "SET IMPLICIT_TRANSACTIONS OFF; SET TRANSACTION ISOLATION LEVEL READ COMMITTED")
	cancel()
	if err != nil {
		conn.Close()
		pool.Close()
		return fail("setup")
	}
	c := control{conn: conn, readOnly: os.Args[3] == "check", prefix: "##nyanql_t08_" + os.Args[1] + "_"}
	return c.serve(os.Stdin, enc, pool)
}

func (c *control) serve(in io.Reader, enc *json.Encoder, pool *sql.DB) bool {
	finish := func(send bool) bool {
		ok := c.cleanup()
		connErr := c.conn.Close()
		connReleased := (connErr == nil || errors.Is(connErr, sql.ErrConnDone)) && pool.Stats().InUse == 0
		poolClosed := pool.Close() == nil && pool.Stats().OpenConnections == 0
		ok = ok && connReleased && poolClosed
		evidence := reply{"lock_state": c.state(), "tables": c.tables, "connection_released": connReleased, "pool_closed": poolClosed}
		return send && enc.Encode(reply{"ok": ok, "cleanup": evidence}) == nil && ok
	}
	if enc.Encode(reply{"ok": true, "ready": true}) != nil {
		return finish(false)
	}
	scan := bufio.NewScanner(in)
	failed := false
	for scan.Scan() {
		cmd := scan.Text()
		if cmd == "cleanup" {
			return finish(true)
		}
		if failed {
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		res, err := c.command(ctx, cmd)
		cancel()
		if err != nil {
			failed = true
			res = reply{"ok": false, "stage": "command"}
		} else {
			res["ok"] = true
		}
		if cmd == "release" || cmd == "settle" || cmd == "lock" {
			res["lock_state"] = c.state()
		}
		if enc.Encode(res) != nil {
			break
		}
	}
	return finish(false)
}
func main() {
	signal.Ignore(syscall.SIGPIPE)
	if !run() {
		os.Exit(1)
	}
}
