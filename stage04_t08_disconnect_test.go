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
	fault      string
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

// 固定ドライバの短い無名NVARCHAR引数を、宣言長と送信長の境界で読む。
func t08cRPCText(data []byte) (text, rest []byte, err error) {
	if len(data) < 12 || !bytes.Equal(data[:3], []byte{0, 0, 0xe7}) {
		return nil, nil, errors.New("模擬RPCの文字列引数")
	}
	// 型と最大長に続く5バイトは照合順序。実長と本文がその直後に来る。
	length := int(binary.LittleEndian.Uint16(data[10:12]))
	if length%2 != 0 || length > len(data)-12 || length > int(binary.LittleEndian.Uint16(data[3:5])) {
		return nil, nil, errors.New("模擬RPCの文字列境界")
	}
	return data[12 : 12+length], data[12+length:], nil
}

func t08cWrite(data []byte) (key, value int, err error) {
	if len(data) < 28 || !bytes.Equal(data[22:28], []byte{0xff, 0xff, 10, 0, 0, 0}) {
		return 0, 0, errors.New("模擬RPCのsp_executesql")
	}
	query, tail, err := t08cRPCText(data[28:])
	if err != nil {
		return 0, 0, err
	}
	declaration, argument, err := t08cRPCText(tail)
	if err != nil {
		return 0, 0, err
	}
	table := "##nyanql_t08c_" + strings.Repeat("1", 32)
	for _, n := range []int{11, 22} {
		want := fmt.Sprintf("INSERT INTO [%s] (logical_id,item_value)\nSELECT @p1,%d WHERE OBJECT_ID(N'tempdb..%s',N'U')=33", table, n, table)
		if bytes.Equal(query, sqlServerTestWide(want)) || bytes.Equal(query, sqlServerTestWide(want+"\n")) {
			value = n
			break
		}
	}
	if value == 0 {
		return 0, 0, errors.New("模擬INSERTの変換SQL・所有ID条件")
	}
	prefix := append([]byte{3}, sqlServerTestWide("@p1")...)
	prefix = append(prefix, 0, 0x26, 8, 8)
	if !bytes.Equal(declaration, sqlServerTestWide("@p1 bigint")) || len(argument) != len(prefix)+8 || !bytes.HasPrefix(argument, prefix) {
		return 0, 0, errors.New("模擬INSERTの単一引数宣言・BIGINT型")
	}
	key = int(int64(binary.LittleEndian.Uint64(argument[len(prefix):])))
	if key != 201 && key != 202 && key != 501 {
		return 0, 0, errors.New("模擬論理ID")
	}
	return key, value, nil
}

// 固定ドライバのトランザクション記述子ヘッダーを照合する。
func t08cTxHeader(data []byte, desc int) bool {
	return len(data) >= 22 && binary.LittleEndian.Uint32(data[4:]) == 18 &&
		binary.LittleEndian.Uint16(data[8:]) == 2 && binary.LittleEndian.Uint64(data[10:]) == uint64(desc)
}

func t08cTestSQLError() []byte {
	// 数値情報だけの模擬サーバーエラー。
	return []byte{0xaa, 14, 0, 0x43, 0x0a, 0, 0, 1, 16, 0, 0, 0, 0, 1, 0, 0, 0}
}

func (db *t08cMockDB) serve(c net.Conn, gen int) error {
	if err := c.SetDeadline(time.Now().Add(35 * time.Second)); err != nil {
		return err
	}
	active := false
	desc, txNumber := 0, 0
	checked := false
	for {
		kind, data, err := readSQLServerTestPacket(c)
		if err != nil {
			return err
		}
		done := make([]byte, 13)
		done[0] = 0xfd
		var body []byte
		contains := func(s string) bool { return bytes.Contains(data, sqlServerTestWide(s)) }
		if !t08cTxHeader(data, desc) {
			return errors.New("同一接続のTx記述子不一致")
		}
		switch kind {
		case 1:
			switch {
			case contains("AS probe") && active:
				expected := "SELECT CAST(1 AS int) AS probe, CAST(@@SPID AS int) AS spid, @@TRANCOUNT AS depth, XACT_STATE() AS state"
				if !bytes.Equal(data[22:], sqlServerTestWide(expected)) && !bytes.Equal(data[22:], sqlServerTestWide(expected+"\n")) {
					return errors.New("模擬先の共有Tx照会SQL")
				}
				names := []string{"probe", "spid", "depth", "state"}
				values := []uint32{1, uint32(70 + gen), 1, 1}
				label := "health"
				if txNumber == 2 && gen != 4 {
					checked = true
					label = "guard"
					switch db.fault {
					case "depth0":
						values[2] = 0
					case "depth2":
						values[2] = 2
					case "state0":
						values[3] = 0
					case "state-1":
						values[3] = ^uint32(0)
					case "state2":
						values[3] = 2
					case "spid0":
						values[1] = 0
					case "spid-high":
						values[1] = 32768
					case "spid-other":
						values[1]++
					case "spid-observer":
						values[1] = 59
					case "spid-missing":
						names[1] = "missing"
					}
				}
				body = sqlServerTestIntRow(names, values...)
				if label == "guard" && db.fault == "spid-type" {
					// 第2列をTDSのBIT型にし、他の3列はINT4のまま返す。
					column := bytes.Index(body, sqlServerTestWide("spid"))
					body[column-2] = 0x32
					spid := len(body) - 12
					body[spid] = 1
					body = append(body[:spid+1], body[spid+4:]...)
				}
				if label == "guard" && db.fault == "select-error" {
					body = t08cTestSQLError()
					done[1] = 2
				}
				db.operations = append(db.operations, fmt.Sprintf("%d:%s", gen, label))
			case contains("select 1;"):
			default:
				return errors.New("模擬SQLバッチ不一致")
			}
		case 14:
			id := desc
			if !active {
				id = 16*gen + txNumber + 1
			}
			op, env, err := sqlServerTestTxReply(id, data)
			if err != nil {
				return err
			}
			if op == "Commit" {
				db.Rows = append(db.Rows, db.Pending...)
			}
			db.Pending = nil
			active = op == "Begin"
			desc = 0
			if active {
				txNumber++
				desc = id
				checked = false
			}
			body = env
			db.operations = append(db.operations, fmt.Sprintf("%d:%s", gen, op))
		case 3:
			key, val, err := t08cWrite(data)
			if err != nil {
				return err
			}
			if !active || !checked {
				return errors.New("書込み前の共有Tx照合なし")
			}
			db.operations = append(db.operations, fmt.Sprintf("%d:%d/%d", gen, key, val))
			// SQL本文の所有条件はt08cWriteで=33と照合済み。模擬OBJECT_IDだけを変える。
			ownerID := 33
			if db.fault == "owner" {
				ownerID = 34
			}
			count := 1
			switch {
			case ownerID != 33 || db.fault == "zero" || db.fault == "multi-zero" || db.fault == "js-zero" || (db.fault == "second-zero" && val == 22):
				count = 0
			case db.fault == "many":
				count = 2
			case db.fault == "first-error" || (db.fault == "second-error" && val == 22):
				body = t08cTestSQLError()
				done[1] = 2
				break
			}
			if len(body) == 0 {
				for i := 0; i < count; i++ {
					db.next++
					db.Pending = append(db.Pending, [3]int{db.next, key, val})
				}
				done[1], done[5] = 0x10, byte(count)
			}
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
	for _, fault := range []string{"normal", "depth0", "depth2", "state0", "state-1", "state2", "spid0", "spid-high", "spid-other", "spid-observer", "spid-missing", "spid-type", "select-error", "owner", "zero", "many", "first-error", "second-error", "second-zero", "multi-zero", "js-zero", "early-normal"} {
		t.Run(fault, func(t *testing.T) { t08cCandidate(t, fault) })
	}
}

func t08cCandidate(t *testing.T, fault string) {
	listener, _ := startSQLServerTestListener(t)
	if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(90 * time.Second)); err != nil {
		t.Fatal(err)
	}
	cert, ca := sqlServerTestCertificates(t, false)
	work := t.TempDir()
	db := t08cMockDB{Rows: [][3]int{{1, 100, 7}}, next: 1, fault: fault, path: filepath.Join(work, "synthetic.json")}
	if err := db.publish(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		generations := 1
		if fault == "normal" {
			generations = 4
		}
		for gen := 1; gen <= generations; gen++ {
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
	cmd := exec.CommandContext(ctx, filepath.Join(home, ".cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"), "-EsB", "tools/sqlserver-t08/disconnect/offline_peer.py", work, ca, fault)
	cmd.ExtraFiles = []*os.File{fd}
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin"}
	out, runErr := cmd.CombinedOutput()
	t.Logf("固定候補の予行: %s", out)
	listener.Close()
	err = <-finished
	if runErr != nil || err != nil {
		t.Fatalf("予行失敗: %v / %v", runErr, err)
	}
	want := "[1:Begin 1:health 1:Commit 1:Begin 1:guard 1:201/11 2:Begin 2:health 2:Commit 2:Begin 2:guard 2:202/11 3:Begin 3:health 3:Commit 3:Begin 3:guard 3:501/11 3:501/22 3:Commit 4:Begin 4:health 4:Commit 4:Begin 4:health 4:Commit]"
	rows := 3
	if fault != "normal" {
		rows = 1
		tail := ""
		switch fault {
		case "owner", "zero", "many", "first-error":
			tail = " 1:501/11"
		case "multi-zero":
			tail = " 1:201/11"
		case "js-zero":
			tail = " 1:202/11"
		case "second-zero", "second-error", "early-normal":
			tail = " 1:501/11 1:501/22"
		}
		end := " 1:Rollback]"
		if fault == "early-normal" {
			rows = 3
			end = " 1:Commit]"
		} else if fault == "multi-zero" {
			// 親が次の上りを転送せずに停止した。模擬先は接続終了時に未確定行を破棄する。
			end = "]"
		}
		want = "[1:Begin 1:health 1:Commit 1:Begin 1:guard" + tail + end
	}
	if fmt.Sprint(db.operations) != want || len(db.Rows) != rows || len(db.Pending) != 0 {
		t.Fatalf("模擬接続先の世代別SQL回数・最終行不一致 %v", db.operations)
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
