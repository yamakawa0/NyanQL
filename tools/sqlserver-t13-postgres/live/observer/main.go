// T13-B専用。固定lib/pqの独立接続で型・確定行を読む。接続設定は親からstdinで1回受け取る。
package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/lib/pq"
)

type target struct {
	Host, DB, Role, Password, Cluster string
	OIDs                              [4]int64 // DB、fixture、items、typed
}

var invalid = errors.New("観測条件不一致")

func (t target) valid() bool {
	return regexp.MustCompile(`^/private/tmp/t13b-[a-z0-9_]+/s$`).MatchString(t.Host) &&
		regexp.MustCompile(`^t13_[bc][0-9]{2}$`).MatchString(t.DB) &&
		(t.Role == t.DB+"_r" || t.Role == t.DB+"_p") &&
		regexp.MustCompile(`^[0-9a-f]{48}$`).MatchString(t.Password) &&
		regexp.MustCompile(`^t13_[0-9a-f]{16}$`).MatchString(t.Cluster)
}

func identity(ctx context.Context, conn *sql.Conn, t target) (int, error) {
	var pid int
	var ok bool
	err := conn.QueryRowContext(ctx, `SELECT pg_backend_pid(),
	current_database()=$1 AND current_user=$2 AND current_schema()='fixture'
	AND current_setting('cluster_name')=$3 AND current_setting('server_version_num')='140012'
	AND inet_server_addr() IS NULL AND current_setting('listen_addresses')=''
	AND inet_client_addr() IS NULL AND current_setting('port')='55431'
	AND (SELECT oid FROM pg_database WHERE datname=current_database())=$4::oid
	AND 'fixture'::regnamespace::oid=$5::oid AND 'items'::regclass::oid=$6::oid AND 'typed'::regclass::oid=$7::oid`,
		t.DB, t.Role, t.Cluster, t.OIDs[0], t.OIDs[1], t.OIDs[2], t.OIDs[3]).Scan(&pid, &ok)
	if err != nil || !ok || pid <= 0 {
		return 0, invalid
	}
	return pid, nil
}

func sample(ctx context.Context, conn *sql.Conn, op string) (any, error) {
	switch op {
	case "duplicate":
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO fixture.items(id,label) VALUES (1,'違反')")
		var pe *pq.Error
		match := errors.As(err, &pe) && pe.Code == "23505" && pe.Constraint == "items_pkey" &&
			pe.Message == `duplicate key value violates unique constraint "items_pkey"`
		if err := tx.Rollback(); err != nil || !match {
			return nil, invalid
		}
		return map[string]any{"code": "23505", "constraint": "items_pkey", "message_match": true, "rollback": true}, nil
	case "rows":
		rows, err := conn.QueryContext(ctx, "SELECT id,label FROM fixture.items ORDER BY id LIMIT 9")
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		items := []map[string]any{}
		for rows.Next() {
			var id int
			var label string
			if rows.Scan(&id, &label) != nil || len(items) == 8 || len(label) > 128 {
				return nil, invalid
			}
			items = append(items, map[string]any{"id": id, "label": label})
		}
		return items, rows.Err()
	case "types":
		rows, err := conn.QueryContext(ctx, "SELECT unicode_text,empty_text,missing,n,whole,amount,flag,stamp,zoned,ordinary,json_bytes,json_text,doc,docb FROM fixture.typed LIMIT 2")
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		cols, err := rows.ColumnTypes()
		if err != nil || !rows.Next() {
			return nil, invalid
		}
		values, dest := make([]any, len(cols)), make([]any, len(cols))
		for i := range dest {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		result := []map[string]any{}
		for i, col := range cols {
			value := values[i]
			raw := value
			switch v := value.(type) {
			case []byte:
				raw = string(v)
			case time.Time:
				raw = v.Format(time.RFC3339Nano)
			}
			result = append(result, map[string]any{"name": col.Name(), "db": col.DatabaseTypeName(),
				"scan": col.ScanType().String(), "go": fmt.Sprintf("%T", value), "value": raw})
		}
		if rows.Next() {
			return nil, invalid
		}
		return result, rows.Err()
	}
	return nil, invalid
}

func run() error {
	in := bufio.NewScanner(os.Stdin)
	var t target
	if !in.Scan() || json.Unmarshal(in.Bytes(), &t) != nil || !t.valid() {
		return invalid
	}
	db, err := sql.Open("postgres", fmt.Sprintf("host=%s port=55431 user=%s password=%s dbname=%s sslmode=disable connect_timeout=5",
		t.Host, t.Role, t.Password, t.DB))
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	conn, err := db.Conn(ctx)
	cancel()
	if err != nil {
		return err
	}
	defer conn.Close()
	out := json.NewEncoder(os.Stdout)
	for in.Scan() {
		op := in.Text()
		if op == "close" {
			if conn.Close() != nil || db.Close() != nil {
				return invalid
			}
			return out.Encode(map[string]any{"op": op, "released": true})
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		pid, err := identity(ctx, conn, t)
		var v any
		if err == nil && op != "identity" {
			if (op == "duplicate") != (t.Role == t.DB+"_p") {
				err = invalid
			} else {
				v, err = sample(ctx, conn, op)
			}
		}
		cancel()
		if err != nil || out.Encode(map[string]any{"op": op, "pid": pid, "value": v}) != nil {
			return invalid
		}
	}
	return invalid
}

func main() {
	if run() != nil {
		fmt.Fprintln(os.Stderr, "固定ドライバ観測失敗")
		os.Exit(1)
	}
}
