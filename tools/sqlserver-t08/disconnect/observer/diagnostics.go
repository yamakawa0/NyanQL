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

// 三つの照合結果を同じ行から得る。複数の不一致も保持し、未知の整数は転記しない。
type stateMatch struct {
	SPID  bool `json:"spid"`
	Depth bool `json:"depth"`
	State bool `json:"state"`
}

type diagnostic struct {
	Match          *stateMatch `json:"match,omitempty"`
	Stage          string      `json:"stage"`
	Micros         int64       `json:"us"`
	Cause          string      `json:"cause,omitempty"`
	Representative *sqlCode    `json:"representative,omitempty"`
	Chain          []sqlCode   `json:"chain,omitempty"`
	Count          int         `json:"count,omitempty"`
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
	case errors.As(err, &network), errors.As(err, &stream), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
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
	return rows.Close()
}

func (o *observer) lookupID(ctx context.Context, q queryer, stage string, id *sql.NullInt64) error {
	start := time.Now()
	return o.finish(stage, start, oneRow(ctx, q, lookup, []any{o.name}, id))
}

func (o *observer) stateResult(ctx context.Context) (*stateMatch, error) {
	var spid, depth, state int
	if err := oneRow(ctx, o.c, "SELECT @@SPID,@@TRANCOUNT,XACT_STATE()", nil, &spid, &depth, &state); err != nil {
		return nil, err
	}
	match := &stateMatch{SPID: spid == o.spid, Depth: depth == 0, State: state == 0}
	switch {
	case !match.SPID:
		return match, condition("spid_mismatch")
	case !match.Depth:
		return match, condition("depth_mismatch")
	case !match.State:
		return match, condition("state_mismatch")
	}
	return match, nil
}

func (o *observer) endState(ctx context.Context, stage string) error {
	start := time.Now()
	match, err := o.stateResult(ctx)
	o.finish(stage, start, err)
	o.trace[len(o.trace)-1].Match = match
	return err
}

func (o *observer) exec(ctx context.Context, tx *sql.Tx, stage, stmt string) error {
	start := time.Now()
	_, err := tx.ExecContext(ctx, stmt)
	return o.finish(stage, start, err)
}
