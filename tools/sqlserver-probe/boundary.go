package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

// 番号8003を返したSQLも測定済み。別のエラーは境界の証拠にしない。
func runBoundary(ctx context.Context) error {
	for _, n := range []int{1, 2097, 2098, 2099, 2100, 2101} {
		for _, method := range []string{"QueryContext", "ExecContext"} {
			fmt.Printf("利用者引数 %d　%s　", n, method)
			if err := boundaryCase(ctx, method, n); err != nil {
				fmt.Println("未判定")
				return err
			}
		}
	}
	fmt.Println("調査完了（各SQLの成否は上記のとおり）")
	return nil
}

func boundaryCase(parent context.Context, method string, n int) error {
	// RPC拒否で接続が切断されても次の計測に影響しないよう、ケースごとに接続する。
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	db, err := openProbeDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return dbError("境界試験の接続", err)
	}
	defer conn.Close()
	var edition, version string
	const metadata = `SELECT CONVERT(nvarchar(128), SERVERPROPERTY('Edition')),
		CONVERT(varchar(64), SERVERPROPERTY('ProductVersion')) WHERE DB_NAME() = @p1`
	if err := conn.QueryRowContext(ctx, metadata, os.Getenv("NYANQL_PROBE_DATABASE")).Scan(&edition, &version); err != nil {
		return dbError("対象DBと製品情報の確認", err)
	}
	fmt.Printf("エディション %q　製品版 %q　", edition, version)
	names, args := make([]string, n), make([]any, n)
	for i := range names {
		names[i], args[i] = "@p"+strconv.Itoa(i+1), int64(i+1)
	}
	// 最後の引数だけが一致する。1列・1行のSELECTを両経路でそのまま実行する。
	query := "SELECT 1 WHERE " + strconv.Itoa(n) + " IN (" + strings.Join(names, ",") + ")"
	if method == "QueryContext" {
		err = boundaryQuery(ctx, conn, query, args)
	} else {
		_, err = conn.ExecContext(ctx, query, args...)
	}
	if ctx.Err() != nil {
		return dbError("境界SQL", ctx.Err())
	}
	if err != nil {
		var serverErr mssql.Error
		if errors.As(err, &serverErr) && serverErr.Number == 8003 {
			fmt.Println("SQL失敗　SQL Server番号 8003")
			return nil
		}
		return dbError("境界SQL", err)
	}
	fmt.Println("SQL成功　SQL Server番号 なし")
	return nil
}

func boundaryQuery(ctx context.Context, conn *sql.Conn, query string, args []any) error {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var value int
	if rows.Next() {
		if err := rows.Scan(&value); err != nil {
			return err
		}
	}
	extra := rows.Next()
	if err := rows.Err(); err != nil {
		return err
	}
	if extra || value != 1 {
		return errors.New("SELECTの結果が1行・値1と一致しません")
	}
	return rows.Close()
}
