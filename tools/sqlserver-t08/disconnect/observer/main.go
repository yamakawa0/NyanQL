// T08-Cの独立観測。実行固有表を一つだけ所有し、受け付けるSQLと接続先を固定する。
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
	"regexp"
	"strconv"
	"strings"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

const lookup = "SELECT OBJECT_ID(N'tempdb..'+@p1,N'U')"
const deadline = 4 * time.Second

var mismatch = errors.New("観測条件不一致")
var invalidCommand = errors.New("観測要求不正")

type reply map[string]any
type observer struct {
	c                  *sql.Conn
	name               string
	id, spid           int
	authorized, unsafe bool
	table              string
	trace              []diagnostic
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

func (o *observer) ddl(ctx context.Context, create bool) error {
	if create {
		if err := o.checkState(ctx, "precreate"); err != nil {
			o.unsafe = true
			return err
		}
	}
	start := time.Now()
	tx, err := o.c.BeginTx(ctx, nil)
	if o.finish("begin", start, err) != nil {
		o.unsafe = true
		return err
	}
	commitStarted := false
	defer func() {
		if !commitStarted {
			start := time.Now()
			if o.finish("rollback", start, tx.Rollback()) != nil || o.checkState(ctx, "rollback") != nil {
				o.unsafe = true
			}
		}
	}()
	name := "[" + o.name + "]"
	var id sql.NullInt64
	if create {
		if err = o.lookupID(ctx, tx, "before_lookup", &id); err != nil {
			return err
		}
		if err = o.check("absent", !id.Valid, "already_exists"); err != nil {
			return err
		}
		o.table = "creation_unconfirmed"
		if err = o.exec(ctx, tx, "create_table", "CREATE TABLE "+name+" (row_id INT IDENTITY PRIMARY KEY, logical_id INT NOT NULL, item_value INT NOT NULL)"); err != nil {
			return err
		}
		if err = o.lookupID(ctx, tx, "after_lookup", &id); err != nil {
			return err
		}
		if err = o.check("id_valid", id.Valid && id.Int64 != 0 && id.Int64 >= -1<<31 && id.Int64 < 1<<31, "invalid_id"); err != nil {
			return err
		}
		if err = o.exec(ctx, tx, "seed", "INSERT INTO "+name+" (logical_id,item_value) VALUES (100,7)"); err != nil {
			return err
		}
	} else {
		var count int64
		start = time.Now()
		if err = o.finish("lock", start, oneRow(ctx, tx, "SELECT COUNT_BIG(*) FROM "+name+" WITH (TABLOCKX,HOLDLOCK)", nil, &count)); err != nil {
			return err
		}
		if err = o.lookupID(ctx, tx, "owner_lookup", &id); err != nil {
			return err
		}
		if err = o.check("owner", id.Valid && id.Int64 == int64(o.id), "owner_mismatch"); err != nil {
			return err
		}
		o.table = "owner_verified"
		if err = o.exec(ctx, tx, "drop", "DROP TABLE "+name); err != nil {
			return err
		}
	}
	commitStarted = true
	start = time.Now()
	if err = o.finish("commit", start, tx.Commit()); err != nil {
		o.unsafe = true
		return err
	}
	if err = o.checkState(ctx, "commit"); err != nil {
		o.unsafe = true
		return err
	}
	if create {
		start = time.Now()
		o.id = int(id.Int64)
		o.table = "owned"
		o.finish("register", start, nil)
	} else {
		o.table = "drop_committed"
	}
	return nil
}

func (o *observer) readRows(ctx context.Context, mode string) (reply, error) {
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
		return nil, invalidCommand
	}
	if cmd == "identity" && o.spid == 0 {
		return o.identity(ctx)
	}
	if strings.HasPrefix(cmd, "authorize ") && !o.authorized && o.spid > 0 {
		id, err := strconv.Atoi(strings.TrimPrefix(cmd, "authorize "))
		if err != nil || id < 1 || id > 32767 || id == o.spid || cmd != "authorize "+strconv.Itoa(id) {
			return nil, invalidCommand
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
			if err := o.checkState(ctx, "observe"); err != nil {
				o.unsafe = true
				return nil, err
			}
			startRead := time.Now()
			r, err := o.readRows(ctx, cmd)
			if err != nil {
				o.finish("read_rows", startRead, err)
			}
			return r, err
		}
	}
	return nil, invalidCommand
}

func (o *observer) cleanup(ctx context.Context) bool {
	if o.check("safe", !o.unsafe, "tx_unconfirmed") != nil {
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
	if o.lookupID(ctx, o.c, "final_lookup", &id) != nil || o.check("final_absent", !id.Valid, "table_present") != nil {
		return false
	}
	if o.checkState(ctx, "final") != nil {
		o.unsafe = true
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
	return serve(db, conn, "##nyanql_t08c_"+os.Args[1], os.Stdin, os.Stdout)
}

// 親との要求・応答を専有接続上で処理する。模擬ドライバでも同じ応答形式を検査する。
func serve(db *sql.DB, conn *sql.Conn, name string, input io.Reader, output io.Writer) bool {
	o := observer{c: conn, name: name, table: "not_created"}
	out := json.NewEncoder(output)
	reader := bufio.NewReader(input)
	ack, failed := false, false
	if out.Encode(reply{"ok": true, "ready": true}) == nil {
		for {
			line, err := reader.ReadSlice('\n')
			if err != nil {
				break
			}
			cmd := strings.TrimSuffix(string(line[:len(line)-1]), "\r")
			if cmd == "cleanup" {
				ack = true
				break
			}
			if failed {
				break
			}
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			o.trace = nil
			response, err := o.command(ctx, cmd)
			cancel()
			if err != nil {
				response = reply{"ok": false}
				failed = true
			} else {
				response["ok"] = true
			}
			if cmd == "create" || cmd == "rows" || cmd == "pending" || cmd == "visible" {
				response["trace"] = o.trace
			}
			if out.Encode(response) != nil || err == invalidCommand {
				break
			}
		}
	}
	o.trace = nil
	clean := false
	if ack {
		ctx, cancel := context.WithTimeout(context.Background(), 2*deadline)
		clean = o.cleanup(ctx)
		cancel()
	}
	start := time.Now()
	closeErr := conn.Close()
	freed := (closeErr == nil || errors.Is(closeErr, sql.ErrConnDone)) && db.Stats().InUse == 0
	if freed {
		o.finish("release", start, nil)
	} else {
		o.finish("release", start, condition("release_failed"))
	}
	start = time.Now()
	closed := db.Close() == nil && db.Stats().OpenConnections == 0
	if closed {
		o.finish("pool", start, nil)
	} else {
		o.finish("pool", start, condition("pool_failed"))
	}
	ok := clean && freed && closed
	return ack && out.Encode(reply{"ok": ok, "trace": o.trace, "table": o.table, "tx_safe": !o.unsafe, "connection_released": freed, "pool_closed": closed}) == nil && ok
}
func main() {
	if !run() {
		os.Exit(1)
	}
}
