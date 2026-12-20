// T06の観測専用。親とは固定コマンドだけを交換し、同じ物理接続を最後まで保持する。
package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	_ "github.com/microsoft/go-mssqldb"
)

const database = "nyanql_sqlserver_test"
const login = "nyanql_probe_login"
const timeout = 8 * time.Second

var stopped = errors.New("観測停止")

type observer struct {
	conn       *sql.Conn
	token      string
	session    int
	authorized bool
	failed     bool
	owned      map[string]int
	pending    string
}

func (o *observer) name(route string) string { return "##nyanql_t06_" + o.token + "_" + route }

func (o *observer) identity(ctx context.Context) (map[string]any, error) {
	var db, user, version, edition string
	var level int
	err := o.conn.QueryRowContext(ctx, `SELECT DB_NAME(), ORIGINAL_LOGIN(), @@SPID,
		CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(128)), CAST(SERVERPROPERTY('Edition') AS nvarchar(128)), compatibility_level
		FROM sys.databases WHERE database_id=DB_ID()`).Scan(&db, &user, &o.session, &version, &edition, &level)
	if err != nil || db != database || user != login || o.session <= 0 || version != "17.0.5065.9" || edition != "Standard Developer Edition (64-bit)" || level != 170 {
		return nil, stopped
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
	columns := "id int IDENTITY(1,1) PRIMARY KEY, code nvarchar(12) NOT NULL UNIQUE, label nvarchar(60) NOT NULL, [OUTPUT] int NOT NULL DEFAULT 7"
	if route == "audit" {
		columns = "id int NOT NULL, code nvarchar(12) NOT NULL, prior_label nvarchar(60) NOT NULL"
	}
	if _, err = tx.ExecContext(ctx, "CREATE TABLE ["+name+"] ("+columns+")"); err != nil {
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
	projection := "id, code, label"
	if route == "audit" {
		projection = "id, code, prior_label"
	}
	rows, err := o.conn.QueryContext(ctx, "SELECT TOP (5) "+projection+" FROM ["+name+"] ORDER BY code, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([][]any, 0)
	for rows.Next() {
		var key int
		var code, label string
		if err := rows.Scan(&key, &code, &label); err != nil {
			return nil, err
		}
		result = append(result, []any{key, code, label})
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
	for _, route := range []string{"items", "audit"} {
		if id, exists := o.owned[route]; exists {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			err := o.drop(ctx, route, id)
			cancel()
			if err != nil {
				ok = false
			}
		}
	}
	return ok
}

func (o *observer) command(ctx context.Context, fields []string) (map[string]any, error) {
	if o.failed {
		return nil, stopped
	}
	if len(fields) == 1 && fields[0] == "identity" && o.session == 0 {
		return o.identity(ctx)
	}
	if len(fields) != 2 {
		return nil, stopped
	}
	action, arg := fields[0], fields[1]
	if action == "authorize" && !o.authorized && o.session > 0 {
		product, err := strconv.Atoi(arg)
		if err != nil || product <= 0 || product == o.session {
			return nil, stopped
		}
		o.authorized = true
		return map[string]any{}, nil
	}
	if !o.authorized || (arg != "items" && arg != "audit") {
		return nil, stopped
	}
	_, owned := o.owned[arg]
	if action == "create" && !owned {
		return o.create(ctx, arg)
	}
	if action == "rows" && owned {
		return o.rows(ctx, arg)
	}
	return nil, stopped
}

func run() bool {
	if len(os.Args) != 3 || !regexp.MustCompile("^[a-f0-9]{32}$").MatchString(os.Args[1]) {
		return false
	}
	password := os.Getenv("NYANQL_SQLSERVER_LIVE_PASSWORD")
	if password == "" {
		return false
	}
	options := url.Values{"database": {database}, "protocol": {"tcp"}, "encrypt": {"true"}, "TrustServerCertificate": {"false"}, "certificate": {os.Args[2]}}
	address := url.URL{Scheme: "sqlserver", Host: "127.0.0.1:11433", User: url.UserPassword(login, password), RawQuery: options.Encode()}
	pool, err := sql.Open("sqlserver", address.String())
	if err != nil {
		return false
	}
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	conn, err := pool.Conn(ctx)
	cancel()
	if err != nil {
		return false
	}
	defer conn.Close()
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	_, err = conn.ExecContext(ctx, "SET IMPLICIT_TRANSACTIONS OFF; SET TRANSACTION ISOLATION LEVEL READ COMMITTED")
	cancel()
	if err != nil {
		return false
	}
	o := observer{conn: conn, token: os.Args[1], owned: map[string]int{}}
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		if scanner.Text() == "cleanup" {
			ok := o.cleanup()
			return encoder.Encode(map[string]any{"ok": ok}) == nil && ok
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
		if encoder.Encode(reply) != nil {
			break
		}
	}
	o.cleanup()
	return false
}

func main() {
	if !run() {
		fmt.Fprintln(os.Stderr, "T06観測器を停止しました")
		os.Exit(1)
	}
}
