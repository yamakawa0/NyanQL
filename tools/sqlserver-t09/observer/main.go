// T09専用。精密値をSQL Serverで十進桁列にし、製品から独立した接続で読む。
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

type response map[string]any

var mismatch = errors.New("観測条件不一致")

const lookup = "SELECT OBJECT_ID(N'tempdb..'+@p1,N'U')"

type observer struct {
	conn                                  *sql.Conn
	name                                  string
	spid, owner                           int
	authorized, unsafe, attempted, absent bool
}

func (o *observer) state(ctx context.Context) error {
	var spid, depth, state int
	if err := o.conn.QueryRowContext(ctx, "SELECT CAST(@@SPID AS int)").Scan(&spid); err != nil || spid != o.spid {
		return mismatch
	}
	if err := o.conn.QueryRowContext(ctx, "SELECT @@TRANCOUNT, XACT_STATE()").Scan(&depth, &state); err != nil || depth != 0 || state != 0 {
		return mismatch
	}
	return nil
}

func (o *observer) ddl(ctx context.Context, create bool) (err error) {
	if o.state(ctx) != nil {
		o.unsafe = true
		return mismatch
	}
	tx, err := o.conn.BeginTx(ctx, nil)
	if err != nil {
		o.unsafe = true
		return err
	}
	commitStarted := false
	defer func() {
		if !commitStarted {
			if tx.Rollback() != nil || o.state(ctx) != nil {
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
		o.attempted = true
		if _, err = tx.ExecContext(ctx, "CREATE TABLE "+name+" (case_key INT NOT NULL PRIMARY KEY, precise_id BIGINT NOT NULL, amount DECIMAL(38,18) NOT NULL)"); err != nil {
			return err
		}
		if err = tx.QueryRowContext(ctx, lookup, o.name).Scan(&id); err != nil || !id.Valid || id.Int64 == 0 {
			return mismatch
		}
	} else {
		if !id.Valid || o.owner == 0 || id.Int64 != int64(o.owner) {
			return mismatch
		}
		if _, err = tx.ExecContext(ctx, "DROP TABLE "+name); err != nil {
			return err
		}
	}
	commitStarted = true
	if err = tx.Commit(); err != nil || o.state(ctx) != nil {
		o.unsafe = true
		return mismatch
	}
	if create {
		o.owner = int(id.Int64)
		return nil
	}
	if err = o.conn.QueryRowContext(ctx, lookup, o.name).Scan(&id); err != nil || id.Valid {
		return mismatch
	}
	o.absent = true
	return nil
}

func (o *observer) command(ctx context.Context, cmd string) (response, error) {
	if o.unsafe {
		return nil, mismatch
	}
	if cmd == "identity" && o.spid == 0 {
		var db, user, ver, edition string
		var compat, id int
		err := o.conn.QueryRowContext(ctx, `SELECT DB_NAME(),ORIGINAL_LOGIN(),CAST(@@SPID AS int),CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(128)),CAST(SERVERPROPERTY('Edition') AS nvarchar(128)),compatibility_level FROM sys.databases WHERE database_id=DB_ID()`).Scan(&db, &user, &id, &ver, &edition, &compat)
		if err != nil || db != "nyanql_sqlserver_test" || user != "nyanql_probe_login" || id < 1 || id > 32767 || ver != "17.0.5065.9" || edition != "Standard Developer Edition (64-bit)" || compat != 170 {
			return nil, mismatch
		}
		o.spid = id
		return response{"spid": id, "match": true}, nil
	}
	if strings.HasPrefix(cmd, "authorize ") && o.spid > 0 && !o.authorized {
		id, err := strconv.Atoi(strings.TrimPrefix(cmd, "authorize "))
		if err != nil || id < 1 || id > 32767 || id == o.spid || cmd != "authorize "+strconv.Itoa(id) {
			return nil, mismatch
		}
		o.authorized = true
		return response{}, nil
	}
	if !o.authorized {
		return nil, mismatch
	}
	if cmd == "create" && !o.attempted && o.owner == 0 {
		if err := o.ddl(ctx, true); err != nil {
			return nil, err
		}
		return response{"object_id": o.owner}, nil
	}
	if cmd != "rows" || o.owner == 0 {
		return nil, mismatch
	}
	if o.state(ctx) != nil {
		o.unsafe = true
		return nil, mismatch
	}
	var id int
	if err := o.conn.QueryRowContext(ctx, lookup, o.name).Scan(&id); err != nil || id != o.owner {
		o.unsafe = true
		return nil, mismatch
	}
	rows, err := o.conn.QueryContext(ctx, "SELECT TOP (25) case_key,CONVERT(varchar(64),precise_id),CONVERT(varchar(64),amount) FROM ["+o.name+"] WITH (READCOMMITTEDLOCK) WHERE OBJECT_ID(N'tempdb..'+@p1,N'U')=@p2 ORDER BY case_key", o.name, o.owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([][3]any, 0)
	for rows.Next() {
		var key int
		var id, amount string
		if err := rows.Scan(&key, &id, &amount); err != nil {
			return nil, err
		}
		values = append(values, [3]any{key, id, amount})
	}
	return response{"spid": o.spid, "rows": values}, rows.Err()
}

func serve(o *observer, db *sql.DB, in io.Reader, out io.Writer) bool {
	encoder := json.NewEncoder(out)
	reader := bufio.NewReaderSize(in, 128)
	if encoder.Encode(response{"ok": true, "ready": true}) != nil {
		return false
	}
	failed := false
	for {
		// LFを含めて最大128バイト。EOF・長さ超過・通信異常の断片は実行しない。
		line, err := reader.ReadSlice('\n')
		if err != nil {
			return false
		}
		cmd := strings.TrimSuffix(string(line[:len(line)-1]), "\r")
		if cmd == "cleanup" {
			clean := !o.unsafe && !o.attempted
			if !o.unsafe && o.owner != 0 {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				clean = o.ddl(ctx, false) == nil && o.absent
				cancel()
			}
			freed := o.conn.Close() == nil && db.Stats().InUse == 0
			closed := db.Close() == nil && db.Stats().OpenConnections == 0
			ok := clean && freed && closed
			return encoder.Encode(response{"ok": ok, "absent": o.absent, "connection_released": freed, "pool_closed": closed}) == nil && ok
		}
		if failed {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		r, err := o.command(ctx, cmd)
		cancel()
		if err != nil {
			failed = true
			r = response{"ok": false}
		} else {
			r["ok"] = true
		}
		if encoder.Encode(r) != nil {
			return false
		}
	}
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
	return runSession(sql.OpenDB(driver), "##nyanql_t09_"+os.Args[1], os.Stdin, os.Stdout)
}

// 通信終了理由にかかわらず、観測器が確保した専有接続とプールを返却する。
func runSession(db *sql.DB, name string, in io.Reader, out io.Writer) bool {
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return false
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "SET IMPLICIT_TRANSACTIONS OFF; SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return false
	}
	return serve(&observer{conn: conn, name: name}, db, in, out)
}
func main() {
	if !run() {
		os.Exit(1)
	}
}
