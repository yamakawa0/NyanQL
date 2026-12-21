// 診断に出せるのは固定分類・段階の経過時間・ドライバの数値メタデータに限る。
package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

type condition string

func (c condition) Error() string { return string(c) }

type sqlCode struct {
	Number int32 `json:"number"`
	State  uint8 `json:"state"`
	Class  uint8 `json:"class"`
}

func code(e mssql.Error) sqlCode { return sqlCode{e.Number, e.State, e.Class} }

// 照合値は取得が完了した段階だけに付ける。
type diagnostic struct {
	SPIDMatch      *bool     `json:"spid_match,omitempty"`
	DepthMatch     *bool     `json:"depth_match,omitempty"`
	XactState      string    `json:"xact_state,omitempty"`
	Stage          string    `json:"stage"`
	Micros         int64     `json:"us"`
	Cause          string    `json:"cause,omitempty"`
	Representative *sqlCode  `json:"representative,omitempty"`
	Chain          []sqlCode `json:"chain,omitempty"`
	Count          int       `json:"count,omitempty"`
}

func classify(d *diagnostic, err error) {
	var server mssql.Error
	var network net.Error
	var stream mssql.StreamError
	var check condition
	switch {
	case errors.As(err, &check):
		d.Cause = string(check)
	case errors.As(err, &server):
		if server.Number == 0 && len(server.All) == 0 {
			d.Cause = "mssql_unspecified"
			return
		}
		d.Cause = "sql_server"
		rep := code(server)
		d.Representative = &rep
		d.Count = len(server.All)
		for _, e := range server.All[:min(d.Count, 4)] {
			d.Chain = append(d.Chain, code(e))
		}
	case errors.Is(err, context.DeadlineExceeded):
		d.Cause = "deadline"
	case errors.Is(err, context.Canceled):
		d.Cause = "canceled"
	case errors.Is(err, driver.ErrBadConn), errors.Is(err, sql.ErrConnDone):
		d.Cause = "bad_connection"
	case errors.Is(err, sql.ErrTxDone):
		d.Cause = "tx_done"
	case errors.Is(err, sql.ErrNoRows):
		d.Cause = "no_rows"
	case errors.As(err, &network), errors.As(err, &stream), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed), errors.Is(err, io.ErrClosedPipe):
		d.Cause = "transport"
	default:
		d.Cause = "unclassified"
	}
}

func (o *observer) finish(stage string, start time.Time, err error) error {
	d := diagnostic{Stage: stage, Micros: time.Since(start).Microseconds()}
	if err != nil {
		classify(&d, err)
	}
	o.trace = append(o.trace, d)
	return err
}

func (o *observer) check(stage string, ok bool, cause condition) error {
	start := time.Now()
	if !ok {
		return o.finish(stage, start, cause)
	}
	return o.finish(stage, start, nil)
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Query、最初の行の取得、列の型変換を分け、SQLや変換元の値を外へ出さない。
func oneRow(ctx context.Context, q queryer, stmt string, args []any, dest ...any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	if err := rows.Scan(dest...); err != nil {
		if readErr := rows.Err(); readErr != nil {
			return readErr
		}
		return condition("scan")
	}
	if rows.Next() {
		return condition("extra_rows")
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return rows.Close()
}

func (o *observer) lookupID(ctx context.Context, q queryer, stage string, id *sql.NullInt64) error {
	start := time.Now()
	return o.finish(stage, start, oneRow(ctx, q, lookup, []any{o.name}, id))
}

// 固定ドライバの整数列だけを受理し、文字列や真偽値の暗黙変換を避ける。
type sqlInteger int64

func (n *sqlInteger) Scan(src any) error {
	v, ok := src.(int64)
	if !ok {
		return condition("scan")
	}
	*n = sqlInteger(v)
	return nil
}

// 1文目のRowsを閉じた後、同じ専有接続と同じ期限で2文目を実行する。
func (o *observer) checkState(ctx context.Context, phase string) error {
	var spid, depth, state sqlInteger
	start := time.Now()
	err := oneRow(ctx, o.c, "SELECT CAST(@@SPID AS int)", nil, &spid)
	if err != nil {
		return o.finish(phase+"_spid", start, err)
	}
	same := spid >= 1 && spid <= 32767 && int(spid) == o.spid
	if !same {
		err = condition("spid_mismatch")
	}
	o.finish(phase+"_spid", start, err)
	o.trace[len(o.trace)-1].SPIDMatch = &same
	if err != nil {
		return err
	}

	start = time.Now()
	err = oneRow(ctx, o.c, "SELECT @@TRANCOUNT, XACT_STATE()", nil, &depth, &state)
	if err != nil {
		return o.finish(phase+"_state", start, err)
	}
	zero := depth == 0
	class := "other"
	switch state {
	case -1:
		class = "-1"
	case 0:
		class = "0"
	case 1:
		class = "1"
	}
	if !zero {
		err = condition("depth_mismatch")
	} else if state != 0 {
		err = condition("state_mismatch")
	}
	o.finish(phase+"_state", start, err)
	d := &o.trace[len(o.trace)-1]
	d.DepthMatch, d.XactState = &zero, class
	return err
}

func (o *observer) exec(ctx context.Context, tx *sql.Tx, stage, stmt string) error {
	start := time.Now()
	_, err := tx.ExecContext(ctx, stmt)
	return o.finish(stage, start, err)
}
