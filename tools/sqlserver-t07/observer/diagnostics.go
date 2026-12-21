// 観測器専用の診断。イベントには固定語彙とプロセス内の単調時計だけを載せる。
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"time"
)

type fixedCause string

func (c fixedCause) Error() string { return string(c) }

type diagnostics struct {
	start time.Time
	out   *json.Encoder
}

func newDiagnostics(out io.Writer) *diagnostics {
	return &diagnostics{time.Now(), json.NewEncoder(out)}
}

func (d *diagnostics) event(stage, state, cause string) {
	// 診断不能でも所有接続の解放・後始末を妨げない。親は欠落を別に検出する。
	_ = d.out.Encode([4]any{stage, state, cause, time.Since(d.start).Microseconds()})
}

func (d *diagnostics) begin(stage string) { d.event(stage, "start", "") }

func (d *diagnostics) finish(stage string, err error) bool {
	if err != nil {
		d.event(stage, "fail", failureCode(stage, err))
		return false
	}
	d.event(stage, "ok", "")
	return true
}

func failureCode(stage string, err error) string {
	var fixed fixedCause
	if errors.As(err, &fixed) {
		return string(fixed)
	}
	var network net.Error
	var op *net.OpError
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var host x509.HostnameError
	var server interface{ SQLErrorNumber() int32 }
	switch {
	case stage == "respond" && errors.Is(err, syscall.EPIPE):
		return "response_pipe"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout():
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "tcp_refused"
	case errors.As(err, &server):
		switch server.SQLErrorNumber() {
		case 18456:
			return "authentication_18456"
		case 4060, 916:
			return "database_access"
		}
	case errors.As(err, &cert), errors.As(err, &authority), errors.As(err, &host):
		return "tls"
	case errors.As(err, &op), errors.As(err, &dns), errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ECONNRESET):
		return "network"
	case stage == "connect":
		// 固定ドライバの一部経路は型を保持しない。既知のTLS固定文だけを識別する。
		if strings.HasPrefix(err.Error(), "TLS Handshake failed: ") || strings.HasPrefix(err.Error(), "TLS Handshake flush failed: ") || err.Error() == "server does not support encryption" || err.Error() == "encrypt negotiation failed" {
			return "tls"
		}
	}
	switch stage {
	case "open":
		return "configuration"
	case "session_setup", "identity_sql", "cleanup", "respond":
		return stage + "_failed"
	}
	return "unclassified"
}
