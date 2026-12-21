// 実ネットワークを使わず、観測器の本来の起動・照合・終了順を検査する。
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"

	mssql "github.com/microsoft/go-mssqldb"
)

const privateSample = "t07-test-private"

type probe struct {
	openErr, connectErr, setupErr, queryErr error
	values                                  []driver.Value
	calls                                   []string
}

type connector struct{ probe *probe }

func (c connector) Driver() driver.Driver { return nil }
func (c connector) Connect(context.Context) (driver.Conn, error) {
	p := c.probe
	p.calls = append(p.calls, "connect")
	if p.connectErr != nil {
		return nil, p.connectErr
	}
	return p, nil
}
func (p *probe) Prepare(string) (driver.Stmt, error) { panic("予定外のPrepare") }
func (p *probe) Begin() (driver.Tx, error)           { panic("予定外のBegin") }
func (p *probe) Close() error                        { p.calls = append(p.calls, "close"); return nil }
func (p *probe) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if query != "SET IMPLICIT_TRANSACTIONS OFF; SET TRANSACTION ISOLATION LEVEL READ COMMITTED" {
		panic("予定外のSQL")
	}
	p.calls = append(p.calls, "setup")
	return driver.RowsAffected(0), p.setupErr
}
func (p *probe) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if !strings.HasPrefix(query, "SELECT DB_NAME(), ORIGINAL_LOGIN(), @@SPID,") {
		panic("予定外の照会")
	}
	p.calls = append(p.calls, "identity")
	return &identityRows{p.values}, p.queryErr
}

type identityRows struct{ values []driver.Value }

func (*identityRows) Columns() []string {
	return []string{"db", "login", "spid", "version", "edition", "level"}
}
func (*identityRows) Close() error { return nil }
func (r *identityRows) Next(dest []driver.Value) error {
	if r.values == nil {
		return io.EOF
	}
	copy(dest, r.values)
	r.values = nil
	return nil
}
func (p *probe) open(name, _ string) (*sql.DB, error) {
	if name != "t07-observer" {
		panic("方言不一致")
	}
	p.calls = append(p.calls, "open")
	if p.openErr != nil {
		return nil, p.openErr
	}
	return sql.OpenDB(noConnectRetry{connector{p}}), nil
}

func TestObserverCheck(t *testing.T) {
	opaque := errors.New(privateSample)
	for _, tc := range []struct {
		name, stage, cause, command string
		fault                       func(*probe)
	}{
		{name: "正常"},
		{name: "接続設定", stage: "open", cause: "configuration", fault: func(p *probe) { p.openErr = opaque }},
		{name: "CA", stage: "open", cause: "ca_read", fault: func(p *probe) { p.openErr = &os.PathError{Op: "open", Path: "synthetic.pem", Err: os.ErrNotExist} }},
		{name: "拒否", stage: "connect", cause: "tcp_refused", fault: func(p *probe) { p.connectErr = fmt.Errorf("%s: %w", privateSample, syscall.ECONNREFUSED) }},
		{name: "ネットワーク", stage: "connect", cause: "network", fault: func(p *probe) { p.connectErr = &net.OpError{Op: "dial", Err: opaque} }},
		{name: "期限", stage: "connect", cause: "deadline", fault: func(p *probe) { p.connectErr = context.DeadlineExceeded }},
		{name: "TLS", stage: "connect", cause: "tls", fault: func(p *probe) { p.connectErr = &tls.CertificateVerificationError{Err: opaque} }},
		{name: "認証", stage: "connect", cause: "authentication_18456", fault: func(p *probe) { p.connectErr = mssql.Error{Number: 18456, Message: privateSample} }},
		{name: "DBアクセス", stage: "connect", cause: "database_access", fault: func(p *probe) { p.connectErr = mssql.Error{Number: 4060, Message: privateSample} }},
		{name: "再接続禁止", stage: "connect", cause: "unclassified", fault: func(p *probe) { p.connectErr = driver.ErrBadConn }},
		{name: "型なし", stage: "connect", cause: "unclassified", fault: func(p *probe) { p.connectErr = errors.New("18456 " + privateSample) }},
		{name: "初期設定", stage: "session_setup", cause: "session_setup_failed", fault: func(p *probe) { p.setupErr = opaque }},
		{name: "照合SQL", stage: "identity_sql", cause: "identity_sql_failed", fault: func(p *probe) { p.queryErr = opaque }},
		{name: "DB", stage: "identity_validate", cause: "db_mismatch", fault: func(p *probe) { p.values[0] = privateSample }},
		{name: "ログイン", stage: "identity_validate", cause: "login_mismatch", fault: func(p *probe) { p.values[1] = privateSample }},
		{name: "SPID", stage: "identity_validate", cause: "spid_invalid", fault: func(p *probe) { p.values[2] = int64(0) }},
		{name: "版", stage: "identity_validate", cause: "version_mismatch", fault: func(p *probe) { p.values[3] = privateSample }},
		{name: "Edition", stage: "identity_validate", cause: "edition_mismatch", fault: func(p *probe) { p.values[4] = privateSample }},
		{name: "互換性", stage: "identity_validate", cause: "compatibility_mismatch", fault: func(p *probe) { p.values[5] = int64(100) }},
		{name: "作表認可禁止", command: "authorize 22"}, {name: "作表禁止", command: "create items"},
		{name: "行観測禁止", command: "rows items"}, {name: "削除禁止", command: "drop items"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := probe{values: []driver.Value{database, login, int64(21), "17.0.5065.9", "Standard Developer Edition (64-bit)", int64(170)}}
			if tc.fault != nil {
				tc.fault(&p)
			}
			requests := "identity\n"
			if tc.command != "" {
				requests += tc.command + "\n"
			}
			var trace, result bytes.Buffer
			ok := run([]string{strings.Repeat("0", 32), "synthetic.pem", "check"}, privateSample, strings.NewReader(requests+"cleanup\n"), &result, newDiagnostics(&trace), p.open)
			if strings.Contains(trace.String()+result.String(), privateSample) || strings.Contains(trace.String()+result.String(), login) {
				t.Fatal("非公開値を検出")
			}
			expected := []string{"open", "connect", "setup", "identity", "close"}
			switch tc.stage {
			case "open":
				expected = expected[:1]
			case "connect":
				expected = expected[:2]
			case "session_setup":
				expected = []string{"open", "connect", "setup", "close"}
			}
			if !reflect.DeepEqual(p.calls, expected) {
				t.Fatalf("呼出し順 %v", p.calls)
			}
			early := tc.stage == "open" || tc.stage == "connect" || tc.stage == "session_setup"
			if ok == early {
				t.Fatal("プロセスの終了判定")
			}
			if tc.cause != "" && !strings.Contains(trace.String(), fmt.Sprintf(`["%s","fail","%s",`, tc.stage, tc.cause)) {
				t.Fatal("原因分類")
			}
			if early && result.Len() != 0 {
				t.Fatal("起動失敗後の応答")
			}
			if !early {
				var response map[string]any
				decoder := json.NewDecoder(&result)
				if decoder.Decode(&response) != nil || response["ok"] != (tc.cause == "") {
					t.Fatal("照合応答")
				}
				if tc.command != "" {
					response = nil
					if decoder.Decode(&response) != nil || !reflect.DeepEqual(response, map[string]any{"ok": false}) {
						t.Fatal("checkで禁止した命令を受理")
					}
				}
				response = nil
				if decoder.Decode(&response) != nil || !reflect.DeepEqual(response, map[string]any{"ok": true}) {
					t.Fatal("後始末応答")
				}
			}
		})
	}
}

func TestObserverSetupAndIndependence(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		password string
	}{
		{nil, privateSample}, {[]string{strings.Repeat("a", 32), "synthetic.pem", "check"}, ""},
		{[]string{privateSample, "synthetic.pem", "check"}, privateSample},
	} {
		var trace bytes.Buffer
		if run(tc.args, tc.password, strings.NewReader(""), io.Discard, newDiagnostics(&trace), nil) || !strings.Contains(trace.String(), `"validate","fail","configuration"`) {
			t.Fatal("入力検証")
		}
	}
	var trace bytes.Buffer
	o := observer{session: 12, diag: newDiagnostics(&trace)}
	if _, err := o.command(context.Background(), []string{"authorize", "12"}); err == nil || o.authorized || !strings.Contains(trace.String(), `"independence","fail","spid_invalid"`) {
		t.Fatal("同一SPID")
	}
	if _, err := o.command(context.Background(), []string{"authorize", "13"}); err != nil || !o.authorized {
		t.Fatal("独立接続")
	}
}

type closedResponse struct{}

func (closedResponse) Write([]byte) (int, error) { return 0, syscall.EPIPE }

func TestObserverResponseFailure(t *testing.T) {
	p := probe{queryErr: errors.New(privateSample)}
	var trace bytes.Buffer
	ok := run([]string{strings.Repeat("0", 32), "synthetic.pem", "check"}, privateSample, strings.NewReader("identity\n"), closedResponse{}, newDiagnostics(&trace), p.open)
	if ok || strings.Contains(trace.String(), privateSample) {
		t.Fatal("応答送信失敗")
	}
	progress := trace.String()
	for _, token := range []string{`"identity_sql","fail","identity_sql_failed"`, `"respond","fail","response_pipe"`, `"cleanup","ok"`, `"conn_release","ok"`, `"pool_release","ok"`} {
		_, rest, found := strings.Cut(progress, token)
		if !found {
			t.Fatal("応答送信失敗後の診断・解放順")
		}
		progress = rest
	}
}
