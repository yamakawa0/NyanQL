// T13-C-2専用。改行・連番・要求識別値を確認してから専有接続に触れる。
package observer

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
)

type Target struct{ DB, Role, Password, UUID string }

var invalid = errors.New("MySQL観測条件不一致")

func (t Target) valid() bool {
	return regexp.MustCompile(`^t13_[bc][0-9]{2}$`).MatchString(t.DB) && (t.Role == t.DB+"_p" || t.Role == t.DB+"_r") &&
		regexp.MustCompile(`^[0-9a-f]{48}$`).MatchString(t.Password) && regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`).MatchString(t.UUID)
}
func identity(ctx context.Context, conn *sql.Conn, t Target) (int, error) {
	var id int
	var ok bool
	err := conn.QueryRowContext(ctx, `SELECT CONNECTION_ID(),DATABASE()=? AND CURRENT_USER()=? AND @@server_uuid=?
    AND VERSION()='8.3.0' AND @@port=55432 AND @@session.time_zone='+00:00'
    AND @@character_set_connection='utf8mb4' AND @@collation_connection='utf8mb4_general_ci'
    AND @@session.sql_mode='STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION'`, t.DB, t.Role+"@127.0.0.1", t.UUID).Scan(&id, &ok)
	if err != nil || !ok || id <= 0 {
		return 0, invalid
	}
	return id, nil
}
func sample(ctx context.Context, conn *sql.Conn, op string) (any, error) {
	switch op {
	case "duplicate":
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		var counts [2]int64
		for i, id := range []int{1, 90} {
			res, err := tx.ExecContext(ctx, "UPDATE items SET label=? WHERE id=?", "日本語", id)
			if err != nil {
				return nil, invalid
			}
			n, err := res.RowsAffected()
			counts[i] = n
			if err != nil || n != 0 {
				return nil, invalid
			}
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO items(id,label) VALUES (1,'違反')")
		var me *mysql.MySQLError
		if !errors.As(err, &me) || me.Number != 1062 || string(me.SQLState[:]) != "23000" ||
			me.Message != "Duplicate entry '1' for key 'items.PRIMARY'" || tx.Rollback() != nil {
			return nil, invalid
		}
		return map[string]any{"same": counts[0], "absent": counts[1], "code": me.Number, "state": string(me.SQLState[:]), "message_match": true, "rollback": true}, nil
	case "rows":
		rows, err := conn.QueryContext(ctx, "SELECT id,label FROM items ORDER BY id LIMIT 9")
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
		rows, err := conn.QueryContext(ctx, "SELECT txt,empty_text,missing,n,whole,amount,fraction,bit_col,flag,day,clock,stamp,zoned,fixed_text,raw_fixed,raw_var,raw_blob,empty_blob,json_text,json_blob,doc FROM typed LIMIT 2")
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		cols, err := rows.ColumnTypes()
		if err != nil || len(cols) != 21 || !rows.Next() {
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
	Target    Target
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
		_, err := fields(obj["target"], "DB", "Role", "Password", "UUID")
		if err != nil || r.Op != "config" || json.Unmarshal(obj["target"], &r.Target) != nil || !r.Target.valid() {
			return r, invalid
		}
	}
	return r, nil
}

func Open(t Target) (*sql.DB, error) {
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr, cfg.DBName, cfg.User, cfg.Passwd = "tcp", "127.0.0.1:55432", t.DB, t.Role, t.Password
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 4*time.Second, 8*time.Second, 8*time.Second
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector), nil
}

func Serve(input io.Reader, output io.Writer, open func(Target) (*sql.DB, error)) error {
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
