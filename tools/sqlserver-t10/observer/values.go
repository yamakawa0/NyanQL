package observer

import (
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed columns.json
var schema []byte
var types map[string]string
var columns []string

func init() {
	if err := json.Unmarshal(schema, &types); err != nil {
		panic(err)
	}
	for col := range types {
		columns = append(columns, col)
	}
	sort.Strings(columns)
}

// 識別子と型は同梱の固定定義からだけ取得する。
func columnList(ddl bool) string {
	parts := make([]string, 0, len(columns))
	for _, col := range columns {
		s := "[" + col + "]"
		if ddl {
			s += " " + types[col] + " NULL"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ",")
}

// Goの公開JSON変換を通さず、日時の生の現地成分をナノ秒まで観測する。
func writeCell(h hash.Hash, typ string, v any) error {
	if v == nil {
		h.Write([]byte{'N'})
		return nil
	}
	var text string
	switch x := v.(type) {
	case string:
		if !strings.Contains(typ, "CHAR") {
			return mismatch
		}
		text = x
	case int64:
		if typ != "INT" {
			return mismatch
		}
		text = strconv.FormatInt(x, 10)
	case bool:
		if typ != "BIT" {
			return mismatch
		}
		text = "0"
		if x {
			text = "1"
		}
	case time.Time:
		switch {
		case typ == "DATE":
			text = x.Format("2006-01-02")
		case strings.HasPrefix(typ, "TIME("):
			text = x.Format("15:04:05.000000000")
		case strings.HasPrefix(typ, "DATETIMEOFFSET("):
			text = x.Format("2006-01-02T15:04:05.000000000-07:00")
		case strings.HasPrefix(typ, "DATETIME") || typ == "SMALLDATETIME":
			text = x.Format("2006-01-02T15:04:05.000000000")
		default:
			return mismatch
		}
	default:
		return mismatch
	}
	if len(text) > 32768 {
		return mismatch
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(text)))
	h.Write([]byte{'V'})
	h.Write(size[:])
	h.Write([]byte(text))
	return nil
}

func observeRows(rows *sql.Rows) (int, string, error) {
	h := sha256.New()
	values := make([]any, 1+len(columns))
	dest := make([]any, len(values))
	for i := range values {
		dest[i] = &values[i]
	}
	count := 0
	for rows.Next() {
		if count >= 100 {
			return 0, "", mismatch
		}
		if err := rows.Scan(dest...); err != nil {
			return 0, "", err
		}
		if _, ok := values[0].(int64); !ok {
			return 0, "", mismatch
		}
		if err := writeCell(h, "INT", values[0]); err != nil {
			return 0, "", err
		}
		for i, col := range columns {
			if err := writeCell(h, types[col], values[i+1]); err != nil {
				return 0, "", err
			}
		}
		count++
	}
	return count, hex.EncodeToString(h.Sum(nil)), rows.Err()
}
