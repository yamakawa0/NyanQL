package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

const (
	amount  = "12345678901234567890.123456789012345670"
	instant = "2026-01-02T03:04:05.1234567+09:00"
	guid    = "00112233-4455-6677-8899-aabbccddeeff"
)

func main() {
	probe, timeout := run, 30*time.Second
	if len(os.Args) > 1 {
		if len(os.Args) != 2 || os.Args[1] != "-boundary" {
			fmt.Fprintln(os.Stderr, "通常試験は引数なし、境界試験は -boundary を指定してください")
			os.Exit(2)
		}
		probe, timeout = runBoundary, 2*time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	err := probe(ctx)
	if err != nil && ctx.Err() == context.DeadlineExceeded {
		err = errors.New("試験全体で時間切れ")
	}
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type probeDialer struct {
	probeCtx context.Context
	host     string
}

// HostDialerを実装し、DNSの名前解決もDialContextの期限内で行う。
func (d probeDialer) HostName() string { return d.host }

func (d probeDialer) DialContext(dialCtx context.Context, network, addr string) (net.Conn, error) {
	deadline, _ := d.probeCtx.Deadline()
	dialer := net.Dialer{Deadline: deadline, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(dialCtx, network, addr)
	if err != nil {
		return nil, err
	}
	// dialCtxは接続完了時にドライバが取り消す。ソケットの寿命には試験全体の期限を使う。
	stop := context.AfterFunc(d.probeCtx, func() { conn.Close() })
	return &probeConn{Conn: conn, stop: stop}, nil
}

type probeConn struct {
	net.Conn
	stop func() bool
}

func (c *probeConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func connectionURL() (string, error) {
	const prefix = "NYANQL_PROBE_"
	for _, name := range []string{"HOST", "DATABASE", "USER", "PASSWORD"} {
		value := os.Getenv(prefix + name)
		if value == "" || (name != "PASSWORD" && strings.TrimSpace(value) == "") {
			return "", fmt.Errorf("%s%s が未設定または空です", prefix, name)
		}
	}
	port := "1433"
	if value, set := os.LookupEnv(prefix + "PORT"); set {
		port = value
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return "", errors.New("NYANQL_PROBE_PORT には1〜65535のポート番号を指定してください")
	}
	options := url.Values{}
	options.Set("database", os.Getenv(prefix+"DATABASE"))
	options.Set("protocol", "tcp")
	options.Set("encrypt", "true")
	options.Set("TrustServerCertificate", "false")
	if ca := os.Getenv(prefix + "CA_FILE"); ca != "" {
		options.Set("certificate", ca)
	}
	u := url.URL{
		Scheme:   "sqlserver",
		User:     url.UserPassword(os.Getenv(prefix+"USER"), os.Getenv(prefix+"PASSWORD")),
		Host:     net.JoinHostPort(os.Getenv(prefix+"HOST"), strconv.Itoa(portNumber)),
		RawQuery: options.Encode(),
	}
	return u.String(), nil
}

// ドライバの原文には接続先や入力値が入ることがあるため、段階と安全な分類だけを返す。
func dbError(step string, err error) error {
	var certErr *tls.CertificateVerificationError
	var serverErr mssql.Error
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%sで時間切れ", step)
	case errors.As(err, &certErr):
		return fmt.Errorf("%sで証明書の検証に失敗", step)
	case errors.As(err, &serverErr):
		return fmt.Errorf("%sでSQL Serverエラー（番号 %d）", step, serverErr.Number)
	case errors.As(err, &netErr):
		return fmt.Errorf("%sでネットワークエラー", step)
	default:
		return fmt.Errorf("%sに失敗しました", step)
	}
}

func openProbeDB(ctx context.Context) (*sql.DB, error) {
	dsn, err := connectionURL()
	if err != nil {
		return nil, err
	}
	connector, err := mssql.NewConnector(dsn)
	if err != nil {
		return nil, dbError("接続設定の読込", err)
	}
	connector.Dialer = probeDialer{probeCtx: ctx, host: os.Getenv("NYANQL_PROBE_HOST")}
	return sql.OpenDB(connector), nil
}

func run(ctx context.Context) error {
	db, err := openProbeDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(2)
	writer, err := db.Conn(ctx)
	if err != nil {
		return dbError("接続", err)
	}
	defer writer.Close()
	if err := writer.PingContext(ctx); err != nil {
		return dbError("Ping", err)
	}
	var one int
	if err := writer.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return dbError("SELECT 1", err)
	}
	if one != 1 {
		return errors.New("SELECT 1 の値が一致しません")
	}
	var versionInfo, productVersion string
	var level, writerID int
	const metadata = `SELECT @@VERSION, CONVERT(varchar(64), SERVERPROPERTY('ProductVersion')),
		compatibility_level, @@SPID FROM sys.databases WHERE database_id = DB_ID() AND name = @p1`
	if err := writer.QueryRowContext(ctx, metadata, os.Getenv("NYANQL_PROBE_DATABASE")).Scan(
		&versionInfo, &productVersion, &level, &writerID); err != nil {
		return dbError("接続先DBと製品情報の確認", err)
	}
	if versionInfo == "" || productVersion == "" || level <= 0 {
		return errors.New("製品バージョンまたは互換性レベルを取得できません")
	}
	fmt.Printf("Ping・SELECT 1 成功。製品バージョン %s、互換性レベル %d\n", productVersion, level)

	const sample = "試験用 O'Reilly"
	var echoed string
	if err := writer.QueryRowContext(ctx, "SELECT CAST(@p1 AS nvarchar(64))", sample).Scan(&echoed); err != nil {
		return dbError("パラメータの受渡し", err)
	}
	if echoed != sample {
		return errors.New("パラメータの値が一致しません")
	}

	var nonce [16]byte
	rand.Read(nonce[:])
	runID := hex.EncodeToString(nonce[:])
	fmt.Printf("パラメータ受渡し成功。試験ID %s\n", runID)
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return dbError("トランザクション開始", err)
	}
	defer tx.Rollback()
	const insert = `INSERT INTO dbo.nyanql_probe
		(run_id, min_id, max_id, amount, occurred_at, guid_value, payload)
		VALUES (@p1, @p2, @p3, CAST(@p4 AS decimal(38,18)), CAST(@p5 AS datetimeoffset(7)),
			CAST(@p6 AS uniqueidentifier), @p7)`
	payload := []byte{0x00, 0xff, 0x80}
	if _, err := tx.ExecContext(ctx, insert, runID, int64(math.MinInt64), int64(math.MaxInt64), amount, instant, guid, payload); err != nil {
		return dbError("試験行のINSERT", err)
	}
	if err := verifyRow(ctx, tx, runID, payload); err != nil {
		return err
	}
	if err := tx.Rollback(); err != nil {
		return dbError("ROLLBACK", err)
	}

	// writerを予約したまま別の物理接続を確保し、サーバー側のセッション番号も突き合わせる。
	reader, err := db.Conn(ctx)
	if err != nil {
		return dbError("確認用セッションの取得", err)
	}
	defer reader.Close()
	var readerID int
	var remaining int64
	const count = `SELECT @@SPID, COUNT_BIG(*) FROM dbo.nyanql_probe WHERE run_id = @p1`
	if err := reader.QueryRowContext(ctx, count, runID).Scan(&readerID, &remaining); err != nil {
		return dbError("ROLLBACK後の照合", err)
	}
	if readerID == writerID || remaining != 0 {
		return errors.New("別セッションで試験行の残存0件を確認できません")
	}
	fmt.Printf("ROLLBACK成功。セッション %d → %d、試験行の残存0件\n", writerID, readerID)
	return nil
}

func verifyRow(ctx context.Context, tx *sql.Tx, runID string, payload []byte) error {
	const query = `SELECT min_id, max_id, amount, occurred_at, guid_value, payload
		FROM dbo.nyanql_probe WHERE run_id = @p1`
	rows, err := tx.QueryContext(ctx, query, runID)
	if err != nil {
		return dbError("試験行のSELECT", err)
	}
	defer rows.Close()
	columns, err := rows.ColumnTypes()
	if err != nil {
		return dbError("列型の取得", err)
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return dbError("試験行の読取", err)
		}
		return errors.New("同一トランザクション内で試験行が見つかりません")
	}
	// *any に読み、Scanによる文字列化の前にドライバが返したGo型を観測する。
	var minID, maxID, dec, stamp, uuid, bin any
	if err := rows.Scan(&minID, &maxID, &dec, &stamp, &uuid, &bin); err != nil {
		return dbError("試験行のScan", err)
	}
	expectedTypes := []string{"BIGINT", "BIGINT", "DECIMAL", "DATETIMEOFFSET", "UNIQUEIDENTIFIER", "VARBINARY"}
	values := []any{minID, maxID, dec, stamp, uuid, bin}
	for i, column := range columns {
		if column.DatabaseTypeName() != expectedTypes[i] {
			return fmt.Errorf("列 %s のDB型が %s と一致しません", column.Name(), expectedTypes[i])
		}
		fmt.Printf("列 %s　DB型 %s　Go型 %T\n", column.Name(), column.DatabaseTypeName(), values[i])
	}
	precision, scale, ok := columns[2].DecimalSize()
	if !ok || precision != 38 || scale != 18 {
		return errors.New("decimalの精度・スケールが (38,18) と一致しません")
	}
	if minID != int64(math.MinInt64) || maxID != int64(math.MaxInt64) {
		return errors.New("bigintの最小値・最大値が一致しません")
	}
	decimalBytes, ok := dec.([]byte)
	if !ok || string(decimalBytes) != amount {
		return errors.New("decimalの桁列が一致しません")
	}
	t, ok := stamp.(time.Time)
	if !ok || t.Format(time.RFC3339Nano) != instant {
		return errors.New("日時の小数秒またはオフセットが一致しません")
	}
	var id mssql.UniqueIdentifier
	if err := id.Scan(uuid); err != nil || !strings.EqualFold(id.String(), guid) {
		return errors.New("GUIDの値が一致しません")
	}
	raw, ok := bin.([]byte)
	if !ok || !bytes.Equal(raw, payload) {
		return errors.New("バイナリの値が一致しません")
	}
	if rows.Next() {
		return errors.New("試験IDの行が複数あります")
	}
	if err := rows.Err(); err != nil {
		return dbError("試験行の読取完了", err)
	}
	if err := rows.Close(); err != nil {
		return dbError("試験行のクローズ", err)
	}
	fmt.Printf("値を照合しました。bigint %d / %d、decimal(%d,%d) %s、日時 %s、GUID %s、バイナリ %x\n",
		minID, maxID, precision, scale, decimalBytes, t.Format(time.RFC3339Nano), id.String(), raw)
	return nil
}
