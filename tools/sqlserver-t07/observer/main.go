// T07の観測専用。親とは固定コマンドだけを交換し、同じ物理接続を最後まで保持する。
package main

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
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

const database = "nyanql_sqlserver_test"
const login = "nyanql_probe_login"
const timeout = 8 * time.Second

var stopped = errors.New("観測停止")

// sql.Openの設定解析には固定sqlserverドライバと同じコネクタを使う。
// 初回ConnectがErrBadConnを含んでもdatabase/sqlに再接続させない。
type observerDriver struct{ mssql.Driver }

func (*observerDriver) OpenConnector(dsn string) (driver.Connector, error) {
	connector, err := mssql.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return noConnectRetry{connector}, nil
}

type noConnectRetry struct{ driver.Connector }

func (c noConnectRetry) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if errors.Is(err, driver.ErrBadConn) {
		return nil, fixedCause(failureCode("connect", err))
	}
	return conn, err
}

type observer struct {
	conn       *sql.Conn
	diag       *diagnostics
	readOnly   bool
	token      string
	session    int
	authorized bool
	failed     bool
	owned      map[string]int
	pending    string
}

func (o *observer) name(route string) string { return "##nyanql_t07_" + o.token + "_" + route }

func (o *observer) identity(ctx context.Context) (map[string]any, error) {
	var db, user, version, edition string
	var level int
	o.diag.begin("identity_sql")
	err := o.conn.QueryRowContext(ctx, `SELECT DB_NAME(), ORIGINAL_LOGIN(), @@SPID,
		CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(128)), CAST(SERVERPROPERTY('Edition') AS nvarchar(128)), compatibility_level
		FROM sys.databases WHERE database_id=DB_ID()`).Scan(&db, &user, &o.session, &version, &edition, &level)
	if !o.diag.finish("identity_sql", err) {
		return nil, err
	}
	o.diag.begin("identity_validate")
	switch {
	case db != database:
		err = fixedCause("db_mismatch")
	case user != login:
		err = fixedCause("login_mismatch")
	case o.session <= 0:
		err = fixedCause("spid_invalid")
	case version != "17.0.5065.9":
		err = fixedCause("version_mismatch")
	case edition != "Standard Developer Edition (64-bit)":
		err = fixedCause("edition_mismatch")
	case level != 170:
		err = fixedCause("compatibility_mismatch")
	}
	if !o.diag.finish("identity_validate", err) {
		return nil, err
	}
	return map[string]any{"session": o.session, "reference_match": true}, nil
}

const lookup = "SELECT OBJECT_ID(N'tempdb..'+@p1,N'U')"

// CREATE、ID取得を同じトランザクションに置く。Commitの結果不明時は削除も再作成もしない。
func (o *observer) create(ctx context.Context, route string) (map[string]any, error) {
	name := o.name(route)
	tx, err := o.conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var prior sql.NullInt64
	if err = tx.QueryRowContext(ctx, lookup, name).Scan(&prior); err != nil || prior.Valid {
		return nil, stopped
	}
	// DDL送信後、所有確定までは名前だけを保留し、後始末では存在照会のみに使う。
	o.pending = route
	if _, err = tx.ExecContext(ctx, "CREATE TABLE ["+name+"] (id nvarchar(12) NOT NULL PRIMARY KEY, label nvarchar(100) NOT NULL)"); err != nil {
		return nil, err
	}
	var id int
	if err = tx.QueryRowContext(ctx, lookup, name).Scan(&id); err != nil || id == 0 {
		return nil, stopped
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	o.pending = ""
	o.owned[route] = id
	return map[string]any{"object_id": id}, nil
}

func (o *observer) rows(ctx context.Context, route string) (map[string]any, error) {
	name := o.name(route)
	var id int
	if err := o.conn.QueryRowContext(ctx, lookup, name).Scan(&id); err != nil || o.owned[route] != id || id == 0 {
		return nil, stopped
	}
	rows, err := o.conn.QueryContext(ctx, "SELECT TOP (17) id,label FROM ["+name+"] ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([][]any, 0)
	for rows.Next() {
		var key string
		var label string
		if err := rows.Scan(&key, &label); err != nil {
			return nil, err
		}
		result = append(result, []any{key, label})
	}
	return map[string]any{"rows": result}, rows.Err()
}

func (o *observer) drop(ctx context.Context, route string, id int) error {
	name := o.name(route)
	// 照合とDROPの間の同名表への差し替えを防ぐ。空表でもテーブルロックを保持する。
	tx, err := o.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT_BIG(*) FROM ["+name+"] WITH (TABLOCKX,HOLDLOCK)").Scan(&count); err != nil {
		return err
	}
	var current int
	if err := tx.QueryRowContext(ctx, lookup, name).Scan(&current); err != nil || current != id {
		return stopped
	}
	if _, err := tx.ExecContext(ctx, "DROP TABLE ["+name+"]"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if !o.absent(ctx, name) {
		return stopped
	}
	delete(o.owned, route)
	return nil
}

func (o *observer) absent(ctx context.Context, name string) bool {
	var remaining sql.NullInt64
	var depth int
	err := o.conn.QueryRowContext(ctx, lookup+", @@TRANCOUNT", name).Scan(&remaining, &depth)
	return err == nil && !remaining.Valid && depth == 0
}

func (o *observer) cleanup() bool {
	ok := true
	if o.pending != "" {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		ok = o.absent(ctx, o.name(o.pending))
		cancel()
	}
	if id, exists := o.owned["items"]; exists {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		err := o.drop(ctx, "items", id)
		cancel()
		if err != nil {
			ok = false
		}
	}
	return ok
}

func (o *observer) command(ctx context.Context, fields []string) (map[string]any, error) {
	if o.failed {
		return nil, stopped
	}
	if len(fields) == 1 && fields[0] == "identity" && o.session == 0 {
		o.diag.event("identity_received", "ok", "")
		return o.identity(ctx)
	}
	if o.readOnly || len(fields) != 2 {
		return nil, stopped
	}
	action, arg := fields[0], fields[1]
	if action == "authorize" && !o.authorized && o.session > 0 {
		o.diag.begin("independence")
		product, err := strconv.Atoi(arg)
		if err != nil || product <= 0 || product == o.session {
			err = fixedCause("spid_invalid")
			o.diag.finish("independence", err)
			return nil, err
		}
		o.diag.finish("independence", nil)
		o.authorized = true
		return map[string]any{}, nil
	}
	if !o.authorized || arg != "items" {
		return nil, stopped
	}
	_, owned := o.owned[arg]
	if action == "create" && !owned {
		o.diag.begin("create")
		result, err := o.create(ctx, arg)
		o.diag.finish("create", err)
		return result, err
	}
	if action == "rows" && owned {
		o.diag.begin("rows")
		result, err := o.rows(ctx, arg)
		o.diag.finish("rows", err)
		return result, err
	}
	return nil, stopped
}

func run(args []string, password string, in io.Reader, out io.Writer, d *diagnostics, open func(string, string) (*sql.DB, error)) (success bool) {
	d.event("startup", "ok", "")
	d.begin("validate")
	if len(args) != 3 || !regexp.MustCompile("^[a-f0-9]{32}$").MatchString(args[0]) || args[1] == "" || (args[2] != "live" && args[2] != "check") || password == "" {
		return d.finish("validate", fixedCause("configuration"))
	}
	d.finish("validate", nil)
	d.begin("config")
	options := url.Values{"database": {database}, "protocol": {"tcp"}, "encrypt": {"true"}, "TrustServerCertificate": {"false"}, "certificate": {args[1]}}
	address := url.URL{Scheme: "sqlserver", Host: "127.0.0.1:11433", User: url.UserPassword(login, password), RawQuery: options.Encode()}
	dsn := address.String()
	d.finish("config", nil)
	d.begin("open")
	pool, err := open("t07-observer", dsn)
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && pathErr.Path == args[1] {
		err = fixedCause("ca_read")
	}
	if !d.finish("open", err) {
		return false
	}
	defer func() {
		d.begin("pool_release")
		if !d.finish("pool_release", pool.Close()) {
			success = false
		}
	}()
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	d.begin("connect")
	conn, err := pool.Conn(ctx)
	cancel()
	if !d.finish("connect", err) {
		return false
	}
	defer func() {
		d.begin("conn_release")
		if !d.finish("conn_release", conn.Close()) {
			success = false
		}
	}()
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	d.begin("session_setup")
	_, err = conn.ExecContext(ctx, "SET IMPLICIT_TRANSACTIONS OFF; SET TRANSACTION ISOLATION LEVEL READ COMMITTED")
	cancel()
	if !d.finish("session_setup", err) {
		return false
	}
	o := observer{conn: conn, token: args[0], diag: d, readOnly: args[2] == "check", owned: map[string]int{}}
	scanner := bufio.NewScanner(in)
	encoder := json.NewEncoder(out)
	send := func(reply map[string]any) bool {
		d.begin("respond")
		return d.finish("respond", encoder.Encode(reply))
	}
	cleanup := func() bool {
		d.begin("cleanup")
		if !o.cleanup() {
			return d.finish("cleanup", fixedCause("cleanup_failed"))
		}
		return d.finish("cleanup", nil)
	}
	for scanner.Scan() {
		if scanner.Text() == "cleanup" {
			ok := cleanup()
			return send(map[string]any{"ok": ok}) && ok
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		reply, err := o.command(ctx, strings.Fields(scanner.Text()))
		cancel()
		if err != nil {
			o.failed = true
			reply = map[string]any{"ok": false}
		} else {
			reply["ok"] = true
		}
		if !send(reply) {
			break
		}
	}
	cleanup()
	return false
}

func main() {
	// 親が応答を読めなくなった場合も、書込みエラーを処理して所有表の後始末に進む。
	signal.Ignore(syscall.SIGPIPE)
	sql.Register("t07-observer", &observerDriver{})
	fd, err := strconv.Atoi(os.Getenv("T07_DIAGNOSTIC_FD"))
	if err != nil || fd < 3 {
		os.Exit(1)
	}
	trace := os.NewFile(uintptr(fd), "t07-diagnostics")
	if trace == nil {
		os.Exit(1)
	}
	ok := run(os.Args[1:], os.Getenv("NYANQL_SQLSERVER_LIVE_PASSWORD"), os.Stdin, os.Stdout, newDiagnostics(trace), sql.Open)
	trace.Close()
	if !ok {
		os.Exit(1)
	}
}
