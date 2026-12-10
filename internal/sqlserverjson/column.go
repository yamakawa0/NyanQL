// Package sqlserverjson は固定ドライバが公開したSQL Server列をJSONの値に変換する。
package sqlserverjson

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

// Converter は非NULLのScan値を扱う。remainingは出力全体の残りバイト数。
type Converter func(value any, remaining int) (any, error)

var (
	ErrSize   = errors.New("JSONサイズ上限超過")
	errType   = errors.New("Scan値のGo型が不正です")
	errDigits = errors.New("固定小数の桁列が不正です")
)

func Plan(cols []*sql.ColumnType) ([]Converter, error) {
	out := make([]Converter, len(cols))
	for i, col := range cols {
		p, s, ok := col.DecimalSize()
		conv, err := forType(col.DatabaseTypeName(), p, s, ok)
		if err != nil {
			return nil, fmt.Errorf("SQL Serverの結果列%d: %w", i+1, err)
		}
		out[i] = conv
	}
	return out, nil
}

func typed[T any](f func(T) (any, error)) Converter {
	return func(v any, _ int) (any, error) {
		x, ok := v.(T)
		if !ok {
			return nil, errType
		}
		return f(x)
	}
}

func forType(name string, p, s int64, ok bool) (Converter, error) {
	switch name {
	case "BIGINT":
		return typed(func(n int64) (any, error) { return strconv.FormatInt(n, 10), nil }), nil
	case "TINYINT", "SMALLINT", "INT":
		min, max := int64(math.MinInt32), int64(math.MaxInt32)
		switch name {
		case "TINYINT":
			min, max = 0, 255
		case "SMALLINT":
			min, max = math.MinInt16, math.MaxInt16
		}
		return typed(func(n int64) (any, error) {
			if n < min || n > max {
				return nil, errors.New("整数値が型の範囲外です")
			}
			return n, nil
		}), nil
	case "DECIMAL", "NUMERIC", "MONEY", "SMALLMONEY":
		if name == "MONEY" {
			p, s = 19, 4
		} else if name == "SMALLMONEY" {
			p, s = 10, 4
		} else if !ok || p < 1 || p > 38 || s < 0 || s > p {
			return nil, errors.New("固定小数の精度またはscaleが不明・不正です")
		}
		return typed(func(b []byte) (any, error) {
			// 符号・整数の0・小数点を含めても p+3 バイト以内。
			if int64(len(b)) > p+3 {
				return nil, errDigits
			}
			str := string(b)
			if !validDecimal(str, int(p), int(s)) {
				return nil, errDigits
			}
			return str, nil
		}), nil
	case "FLOAT", "REAL":
		return typed(func(n float64) (any, error) {
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return nil, errors.New("非有限の浮動小数点数です")
			}
			return n, nil
		}), nil
	case "BIT":
		return typed(func(b bool) (any, error) { return b, nil }), nil
	case "CHAR", "NCHAR", "VARCHAR", "NVARCHAR":
		return func(v any, remaining int) (any, error) {
			s, ok := v.(string)
			if !ok {
				return nil, errType
			}
			if len(s) > remaining {
				return nil, ErrSize
			}
			return s, nil
		}, nil
	case "DATE", "TIME", "SMALLDATETIME", "DATETIME", "DATETIME2", "DATETIMEOFFSET":
		layout := "2006-01-02T15:04:05"
		switch name {
		case "DATE":
			layout = "2006-01-02"
		case "DATETIME":
			layout += ".000"
		case "TIME", "DATETIME2", "DATETIMEOFFSET":
			if !ok || s < 0 || s > 7 {
				return nil, errors.New("小数秒のscaleが不明・不正です")
			}
			if name == "TIME" {
				layout = "15:04:05"
			}
			if s > 0 {
				layout += "." + strings.Repeat("0", int(s))
			}
			if name == "DATETIMEOFFSET" {
				layout += "-07:00"
			}
		}
		return typed(func(t time.Time) (any, error) { return t.Format(layout), nil }), nil
	case "BINARY", "VARBINARY":
		return func(v any, remaining int) (any, error) {
			b, ok := v.([]byte)
			if !ok {
				return nil, errType
			}
			// 標準Base64は3バイト単位で4文字。乗算前に割り、過大な確保を避ける。
			if len(b) > remaining/4*3 {
				return nil, ErrSize
			}
			return base64.StdEncoding.EncodeToString(b), nil
		}, nil
	case "UNIQUEIDENTIFIER":
		return typed(func(b []byte) (any, error) {
			var id mssql.UniqueIdentifier
			if err := id.Scan(b); err != nil {
				return nil, errors.New("GUIDの長さが不正です")
			}
			return strings.ToLower(id.String()), nil
		}), nil
	default:
		return nil, errors.New("未対応のDB型です")
	}
}

// ドライバの正規形（整数部あり、scale桁固定）を検証する。p=sの先頭0は有効桁に含めない。
func validDecimal(v string, p, s int) bool {
	unsigned := strings.TrimPrefix(v, "-")
	i, f, point := strings.Cut(unsigned, ".")
	if len(i) == 0 || (len(i) > 1 && i[0] == '0') || (i != "0" && len(i) > p-s) || point != (s > 0) || len(f) != s {
		return false
	}
	for _, part := range []string{i, f} {
		for n := 0; n < len(part); n++ {
			if part[n] < '0' || part[n] > '9' {
				return false
			}
		}
	}
	return true
}
