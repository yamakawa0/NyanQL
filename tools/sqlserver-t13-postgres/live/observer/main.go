// T13-B専用。固定lib/pqの独立接続で型・確定行を読む。接続設定は親からstdinで1回受け取る。
package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/lib/pq"
)

type target struct {
	Host, DB, Role, Password, Cluster string
	OIDs                              [4]int64 // DB、fixture、items、typed
}

var invalid = errors.New("観測条件不一致")

func (t target) valid() bool {
	for _, oid := range t.OIDs {
		if oid <= 0 {
			return false
		}
	}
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

type request struct {
	ID        int
	Op, Token string
	Target    target
}

// JSONオブジェクトのキーを正確に比較し、重複・余分なJSON値も拒否する。
func fields(data []byte, keys ...string) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return nil, invalid
	}
	values := make(map[string]json.RawMessage)
	for d.More() {
		token, err := d.Token()
		name, ok := token.(string)
		if err != nil || !ok || values[name] != nil {
			return nil, invalid
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, invalid
		}
		values[name] = v
	}
	if _, err := d.Token(); err != nil || d.Decode(new(any)) != io.EOF || len(keys) != len(values) {
		return nil, invalid
	}
	for _, key := range keys {
		if values[key] == nil {
			return nil, invalid
		}
	}
	return values, nil
}

var tokenFormat = regexp.MustCompile("^[a-f0-9]{32}$")

func readRequest(in *bufio.Reader, next int) (request, error) {
	var r request
	line, err := in.ReadSlice('\n')
	if err != nil || !utf8.Valid(line) {
		return r, invalid
	}
	keys := []string{"id", "op", "token"}
	if next == 1 {
		keys = append(keys, "target")
	}
	obj, err := fields(line, keys...)
	if err != nil || json.Unmarshal(obj["id"], &r.ID) != nil || r.ID != next ||
		json.Unmarshal(obj["op"], &r.Op) != nil || json.Unmarshal(obj["token"], &r.Token) != nil || !tokenFormat.MatchString(r.Token) {
		return r, invalid
	}
	if next == 1 {
		cfg, err := fields(obj["target"], "DB", "Role", "Host", "Cluster", "Password", "OIDs")
		var oids []int64
		if err != nil || r.Op != "config" || json.Unmarshal(cfg["OIDs"], &oids) != nil || len(oids) != 4 ||
			json.Unmarshal(obj["target"], &r.Target) != nil || !r.Target.valid() {
			return r, invalid
		}
	}
	return r, nil
}

func openTarget(t target) (*sql.DB, error) {
	return sql.Open("postgres", fmt.Sprintf("host=%s port=55431 user=%s password=%s dbname=%s sslmode=disable connect_timeout=5",
		t.Host, t.Role, t.Password, t.DB))
}

func serve(input io.Reader, output io.Writer, open func(target) (*sql.DB, error)) error {
	in := bufio.NewReaderSize(input, 4096)
	r, err := readRequest(in, 1)
	if err != nil {
		return err
	}
	t := r.Target
	db, err := open(t)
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
	out := json.NewEncoder(output)
	var backend int
	for {
		reply := map[string]any{"op": r.Op, "id": r.ID, "token": r.Token}
		if r.Op == "close" {
			if conn.Close() != nil || db.Close() != nil {
				return invalid
			}
			reply["pid"], reply["released"] = backend, true
			if err := out.Encode(reply); err != nil {
				return err
			}
			// 親がcloseを受理してstdinを閉じる。後続入力へのSQLは実行しない。
			if _, err := in.ReadByte(); err != io.EOF {
				return invalid
			}
			return nil
		}
		switch r.Op {
		case "config":
			if r.ID != 1 {
				return invalid
			}
		case "identity":
		case "rows", "types":
			if t.Role != t.DB+"_r" {
				return invalid
			}
		case "duplicate":
			if t.Role != t.DB+"_p" {
				return invalid
			}
		default:
			return invalid
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		pid, err := identity(ctx, conn, t)
		var value any
		if err == nil && (backend == 0 || pid == backend) {
			backend = pid
			if r.Op != "config" && r.Op != "identity" {
				value, err = sample(ctx, conn, r.Op)
			}
		} else {
			err = invalid
		}
		cancel()
		if err != nil {
			return invalid
		}
		reply["pid"], reply["value"] = pid, value
		if err := out.Encode(reply); err != nil {
			return err
		}
		r, err = readRequest(in, r.ID+1)
		if err != nil {
			return err
		}
	}
}

func main() {
	if serve(os.Stdin, os.Stdout, openTarget) != nil {
		fmt.Fprintln(os.Stderr, "固定ドライバ観測失敗")
		os.Exit(1)
	}
}
