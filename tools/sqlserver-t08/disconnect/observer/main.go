// T08-Cの独立観測。実行固有表を一つだけ所有し、受け付けるSQLと接続先を固定する。
package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

const lookup = "SELECT OBJECT_ID(N'tempdb..'+@p1,N'U')"
const deadline = 4 * time.Second

var mismatch = errors.New("観測条件不一致")

type reply map[string]any
type observer struct {
	c                  *sql.Conn
	name               string
	id, spid           int
	authorized, unsafe bool
	table              string
}

func (o *observer) identity(ctx context.Context) (reply, error) {
	var id, level int
	var db, user, ver, edition string
	err := o.c.QueryRowContext(ctx, `SELECT DB_NAME(),ORIGINAL_LOGIN(),@@SPID,CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(128)),CAST(SERVERPROPERTY('Edition') AS nvarchar(128)),compatibility_level FROM sys.databases WHERE database_id=DB_ID()`).Scan(&db, &user, &id, &ver, &edition, &level)
	if err != nil || db != "nyanql_sqlserver_test" || user != "nyanql_probe_login" || ver != "17.0.5065.9" || edition != "Standard Developer Edition (64-bit)" || level != 170 || id < 1 || id > 32767 {
		return nil, mismatch
	}
	o.spid = id
	return reply{"spid": id, "match": true}, nil
}

func (o *observer) state(ctx context.Context) bool {
	var id, depth, state int
	return o.c.QueryRowContext(ctx, "SELECT @@SPID,@@TRANCOUNT,XACT_STATE()").Scan(&id, &depth, &state) == nil && id == o.spid && depth == 0 && state == 0
}

func (o *observer) ddl(ctx context.Context, create bool) (err error) {
	tx, err := o.c.BeginTx(ctx, nil)
	if err != nil {
		o.unsafe = true
		return err
	}
	commitStarted := false
	defer func() {
		if !commitStarted {
			if tx.Rollback() != nil || !o.state(ctx) {
				o.unsafe = true
			}
		}
	}()
	name := "[" + o.name + "]"
	var id sql.NullInt64
	if !create {
		var count int64
		if err = tx.QueryRowContext(ctx, "SELECT COUNT_BIG(*) FROM "+name+" WITH (TABLOCKX,HOLDLOCK)").Scan(&count); err != nil {
			return err
		}
	}
	if err = tx.QueryRowContext(ctx, lookup, o.name).Scan(&id); err != nil {
		return err
	}
	if create {
		if id.Valid {
			return mismatch
		}
		o.table = "creation_unconfirmed"
		if _, err = tx.ExecContext(ctx, "CREATE TABLE "+name+" (row_id INT IDENTITY PRIMARY KEY, logical_id INT NOT NULL, item_value INT NOT NULL)"); err != nil {
			return err
		}
		if err = tx.QueryRowContext(ctx, lookup, o.name).Scan(&id); err != nil || !id.Valid || id.Int64 == 0 {
			return mismatch
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO "+name+" (logical_id,item_value) VALUES (100,7)"); err != nil {
			return err
		}
	} else {
		if !id.Valid || int(id.Int64) != o.id {
			return mismatch
		}
		o.table = "owner_verified"
		if _, err = tx.ExecContext(ctx, "DROP TABLE "+name); err != nil {
			return err
		}
	}
	commitStarted = true
	if err = tx.Commit(); err != nil {
		o.unsafe = true
		return err
	}
	if !o.state(ctx) {
		o.unsafe = true
		return mismatch
	}
	if create {
		o.id = int(id.Int64)
		o.table = "owned"
	} else {
		o.table = "drop_committed"
	}
	return nil
}

func (o *observer) rows(ctx context.Context, mode string) (reply, error) {
	if !o.state(ctx) {
		o.unsafe = true
		return nil, mismatch
	}
	var id int
	if err := o.c.QueryRowContext(ctx, lookup, o.name).Scan(&id); err != nil || id != o.id {
		return nil, mismatch
	}
	hint := map[string]string{"rows": "READCOMMITTEDLOCK", "visible": "READPAST,READCOMMITTEDLOCK", "pending": "READUNCOMMITTED"}[mode]
	rows, err := o.c.QueryContext(ctx, "SELECT TOP (7) row_id,logical_id,item_value FROM ["+o.name+"] WITH ("+hint+") WHERE OBJECT_ID(N'tempdb..'+@p1,N'U')=@p2 ORDER BY row_id", o.name, o.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([][3]int, 0)
	for rows.Next() {
		var r [3]int
		if err := rows.Scan(&r[0], &r[1], &r[2]); err != nil {
			return nil, err
		}
		values = append(values, r)
	}
	return reply{"rows": values, "spid": o.spid}, rows.Err()
}

func (o *observer) command(ctx context.Context, cmd string) (reply, error) {
	if o.unsafe {
		return nil, mismatch
	}
	if cmd == "identity" && o.spid == 0 {
		return o.identity(ctx)
	}
	if strings.HasPrefix(cmd, "authorize ") && !o.authorized && o.spid > 0 {
		id, err := strconv.Atoi(strings.TrimPrefix(cmd, "authorize "))
		if err != nil || id < 1 || id > 32767 || id == o.spid {
			return nil, mismatch
		}
		o.authorized = true
		return reply{}, nil
	}
	if o.authorized {
		if cmd == "create" && o.table == "not_created" {
			err := o.ddl(ctx, true)
			return reply{"object_id": o.id}, err
		}
		if o.table == "owned" && (cmd == "rows" || cmd == "pending" || cmd == "visible") {
			return o.rows(ctx, cmd)
		}
	}
	return nil, mismatch
}

func (o *observer) cleanup(ctx context.Context) bool {
	if o.unsafe {
		return false
	}
	if o.table == "not_created" {
		return true
	}
	if o.table == "owned" && o.ddl(ctx, false) != nil {
		return false
	}
	if o.table != "creation_unconfirmed" && o.table != "drop_committed" {
		return false
	}
	var id sql.NullInt64
	if err := o.c.QueryRowContext(ctx, lookup, o.name).Scan(&id); err != nil || id.Valid || !o.state(ctx) {
		return false
	}
	if o.table == "drop_committed" {
		o.table = "dropped_absent"
	} else {
		o.table = "creation_absent"
	}
	return true
}

func run() bool {
	if len(os.Args) != 3 || !regexp.MustCompile("^[0-9a-f]{32}$").MatchString(os.Args[1]) {
		return false
	}
	secret := os.Getenv("NYANQL_SQLSERVER_LIVE_PASSWORD")
	if secret == "" {
		return false
	}
	opts := url.Values{"database": {"nyanql_sqlserver_test"}, "protocol": {"tcp"}, "encrypt": {"true"}, "TrustServerCertificate": {"false"}, "certificate": {os.Args[2]}}
	addr := url.URL{Scheme: "sqlserver", Host: "127.0.0.1:11433", User: url.UserPassword("nyanql_probe_login", secret), RawQuery: opts.Encode()}
	driver, err := mssql.NewConnector(addr.String())
	if err != nil {
		return false
	}
	db := sql.OpenDB(driver)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	conn, err := db.Conn(ctx)
	cancel()
	if err != nil {
		return false
	}
	defer conn.Close()
	ctx, cancel = context.WithTimeout(context.Background(), deadline)
	_, err = conn.ExecContext(ctx, "SET IMPLICIT_TRANSACTIONS OFF; SET TRANSACTION ISOLATION LEVEL READ COMMITTED")
	cancel()
	if err != nil {
		return false
	}
	o := observer{c: conn, name: "##nyanql_t08c_" + os.Args[1], table: "not_created"}
	out := json.NewEncoder(os.Stdout)
	scan := bufio.NewScanner(os.Stdin)
	ack, failed := false, false
	if out.Encode(reply{"ok": true, "ready": true}) == nil {
		for scan.Scan() {
			cmd := scan.Text()
			if cmd == "cleanup" {
				ack = true
				break
			}
			if failed {
				break
			}
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			response, err := o.command(ctx, cmd)
			cancel()
			if err != nil {
				response = reply{"ok": false}
				failed = true
			} else {
				response["ok"] = true
			}
			if out.Encode(response) != nil {
				break
			}
		}
	}
	ctx, cancel = context.WithTimeout(context.Background(), 2*deadline)
	clean := o.cleanup(ctx)
	cancel()
	closeErr := conn.Close()
	freed := (closeErr == nil || errors.Is(closeErr, sql.ErrConnDone)) && db.Stats().InUse == 0
	closed := db.Close() == nil && db.Stats().OpenConnections == 0
	ok := clean && freed && closed
	return ack && out.Encode(reply{"ok": ok, "table": o.table, "tx_safe": !o.unsafe, "connection_released": freed, "pool_closed": closed}) == nil && ok
}
func main() {
	if !run() {
		os.Exit(1)
	}
}
