//go:build darwin

// T08-C固定候補の予行。試験プロセスが作った模擬接続先の待受FDだけを子に渡す。
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

type t08cMockDB struct {
	Rows       [][3]int `json:"rows"`
	Pending    [][3]int `json:"pending"`
	path       string
	next       int
	operations []string
}

func (db *t08cMockDB) publish() error {
	b, err := json.Marshal(db)
	if err != nil {
		return err
	}
	if err = os.WriteFile(db.path+".tmp", b, 0600); err != nil {
		return err
	}
	return os.Rename(db.path+".tmp", db.path)
}

func t08cLogicalID(data []byte) (int, bool) {
	if n, ok := disconnectPeerInt(data, "@p1"); ok {
		return int(n), true
	}
	// MCPのJSON数値はfloat64を通る経路もある。
	field := append([]byte{3}, sqlServerTestWide("@p1")...)
	field = append(field, 0, 0x6d, 8, 8)
	i := bytes.LastIndex(data, field)
	if i < 0 || len(data)-i-len(field) < 8 {
		return 0, false
	}
	n := math.Float64frombits(binary.LittleEndian.Uint64(data[i+len(field):]))
	return int(n), float64(int(n)) == n
}

func (db *t08cMockDB) serve(c net.Conn, gen int) error {
	if err := c.SetDeadline(time.Now().Add(35 * time.Second)); err != nil {
		return err
	}
	active := false
	for {
		kind, data, err := readSQLServerTestPacket(c)
		if err != nil {
			return err
		}
		done := make([]byte, 13)
		done[0] = 0xfd
		var body []byte
		contains := func(s string) bool { return bytes.Contains(data, sqlServerTestWide(s)) }
		switch kind {
		case 1:
			switch {
			case contains("AS probe") && active:
				body = sqlServerTestIntRow([]string{"probe", "spid", "depth", "state"}, 1, 70, 1, 1)
				db.operations = append(db.operations, fmt.Sprintf("%d:health", gen))
			case contains("select 1;"):
			default:
				return errors.New("模擬SQLバッチ不一致")
			}
		case 14:
			op, env, err := sqlServerTestTxReply(gen, data)
			if err != nil {
				return err
			}
			if op == "Commit" {
				db.Rows = append(db.Rows, db.Pending...)
			}
			db.Pending = nil
			active = op == "Begin"
			body = env
			db.operations = append(db.operations, fmt.Sprintf("%d:%s", gen, op))
		case 3:
			key, ok := t08cLogicalID(data)
			if !ok || !contains("INSERT INTO [##nyanql_t08c_") || !contains("OBJECT_ID(") {
				return errors.New("模擬INSERT・固定引数不一致")
			}
			if key != 201 && key != 202 && key != 501 {
				return errors.New("模擬論理ID")
			}
			if active != (key == 201 || key == 202 || key == 501) || active != contains("@@TRANCOUNT=1") {
				return errors.New("模擬Tx経路")
			}
			val := 11
			if contains(",22 WHERE") {
				val = 22
			} else if !contains(",11 WHERE") {
				return errors.New("模擬値")
			}
			db.next++
			row := [3]int{db.next, key, val}
			if active {
				db.Pending = append(db.Pending, row)
			} else {
				db.Rows = append(db.Rows, row)
			}
			done[1], done[5] = 0x10, 1
			db.operations = append(db.operations, fmt.Sprintf("%d:%d/%d", gen, key, val))
		default:
			return errors.New("模擬TDS種別")
		}
		if active {
			done[1] |= 4
		}
		if err := db.publish(); err != nil {
			return err
		}
		if err := writeSQLServerTestPacket(c, 4, append(body, done...)); err != nil {
			return err
		}
	}
}

func TestT08CandidateDisconnect(t *testing.T) {
	// 配布候補を保管しているMacで明示した場合だけ実行する。
	if os.Getenv("NYANQL_T08C_OFFLINE") != "1" || runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("固定Mac候補のオフライン予行")
	}
	listener, _ := startSQLServerTestListener(t)
	if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(90 * time.Second)); err != nil {
		t.Fatal(err)
	}
	cert, ca := sqlServerTestCertificates(t, false)
	work := t.TempDir()
	db := t08cMockDB{Rows: [][3]int{{1, 100, 7}}, next: 1, path: filepath.Join(work, "synthetic.json")}
	if err := db.publish(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		for gen := 1; gen <= 4; gen++ {
			c, err := listener.Accept()
			if err != nil {
				finished <- err
				return
			}
			err = serveSQLServerTestSession(c, cert, "", nil, func(c net.Conn) error { return db.serve(c, gen) })
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				finished <- err
				return
			}
			db.Pending = nil
			if err = db.publish(); err != nil {
				finished <- err
				return
			}
		}
		finished <- nil
	}()
	rawListener, err := listener.(*net.TCPListener).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var duplicate int
	var dupErr error
	err = rawListener.Control(func(raw uintptr) { duplicate, dupErr = syscall.Dup(int(raw)) })
	if dupErr != nil {
		t.Fatal(dupErr)
	}
	fd := os.NewFile(uintptr(duplicate), "mock-listener")
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(home, ".cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"), "-EsB", "tools/sqlserver-t08/disconnect/offline_peer.py", work, ca)
	cmd.ExtraFiles = []*os.File{fd}
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin"}
	out, runErr := cmd.CombinedOutput()
	t.Logf("固定候補の予行: %s", out)
	listener.Close()
	err = <-finished
	if runErr != nil || err != nil {
		t.Fatalf("予行失敗: %v / %v", runErr, err)
	}
	want := "[1:Begin 1:health 1:Commit 1:Begin 1:201/11 2:Begin 2:health 2:Commit 2:Begin 2:202/11 3:Begin 3:health 3:Commit 3:Begin 3:501/11 3:501/22 3:Commit 4:Begin 4:health 4:Commit 4:Begin 4:health 4:Commit]"
	if fmt.Sprint(db.operations) != want || len(db.Rows) != 3 || len(db.Pending) != 0 {
		t.Fatal("模擬接続先の世代別SQL回数・最終行不一致")
	}
}

func TestT08StdioDirectSQLRegistration(t *testing.T) {
	api := APIConfig{Transport: "stdio", Tools: []MCPToolConfig{{API: "direct"}}}
	defs := map[string]APIConfig{"direct": {SQL: []string{"single.sql"}}}
	err := validateMCPServerConfig("t08", api, defs)
	if err == nil || !strings.Contains(err.Error(), "tool references invalid backing API") {
		t.Fatal("SQLのみのツールの登録条件")
	}
}
