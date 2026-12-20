package main

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// 配布候補と同じMCP設定・JS・SQLを読み、SQL Serverドライバ境界のSQLと全引数を測る。
// 計測ドライバは固定行を返す。データから得る行集合は別途配布候補で照合する。
func TestT04LoadedBindings(t *testing.T) {
	resetJavascriptInclude(t)
	c := &r06Connector{columns: []string{"observed"}, meta: []r06Meta{{name: "INT"}}, row: []driver.Value{int64(1)}}
	r08UseProbe(t, c)
	dir := filepath.Join("tools", "sqlserver-t04")
	loaded, err := loadAPIConfigFile(filepath.Join(dir, "api.json"))
	if err != nil {
		t.Fatal(err)
	}
	send := r08MCPClient(t, loaded.Snapshot, "t04")
	source := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, "sql", name+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	// 定数のデータ部はSQL資材をそのまま使う。可変の射影とWHERE句は期待記号を直接記述する。
	where := func(file, clause string) string {
		s := source(file)
		from, _, ok := strings.Cut(s, "WHERE")
		if !ok {
			t.Fatal(file)
		}
		_, order, ok := strings.Cut(s, "ORDER BY")
		if !ok {
			t.Fatal(file)
		}
		return from + clause + " ORDER BY" + order
	}
	cond := func(clause string) string {
		from, _, _ := strings.Cut(source("conditional"), "/*BEGIN*/")
		return from + clause + " ORDER BY d.id;"
	}
	const nullable = "SELECT CAST(@p1 AS VARCHAR(16)) AS text_value, CASE WHEN CAST(@p2 AS VARCHAR(16)) IS NULL THEN 1 ELSE 0 END AS is_null, 0 AS included;"
	type check struct {
		id, query string
		args      []any
	}
	num := func(n int) any { return int64(n) }
	cs := []check{
		{"01-single", "SELECT CAST(@p1 AS INTEGER) AS id;", []any{num(47)}},
		{"01-mixed", "SELECT CAST(@p1 AS INTEGER) AS id, @p2 AS name, CAST(@p3 AS INTEGER) AS flag_value;", []any{num(71), "山田", true}},
		{"02-repeat", where("repeat", "WHERE d.id IN (@p1,@p2) AND d.id >= @p3 AND d.id IN (@p4,@p5) AND d.id <= @p6 AND d.id >= @p7"), []any{num(20), num(10), num(10), num(20), num(10), num(25), num(10)}},
		{"03-empty", where("customers", "WHERE c.id IN (NULL) AND c.name = @p1"), []any{"山田"}},
		{"03-one", where("customers", "WHERE c.id IN (@p1) AND c.name = @p2"), []any{num(20), "山田"}},
		{"03-author", where("customers", "WHERE c.id IN (@p1,@p2) AND c.name = @p3"), []any{num(10), num(20), "山田"}},
		{"03-duplicates", where("customers", "WHERE c.id IN (@p1,@p2,@p3) AND c.name = @p4"), []any{num(20), num(20), num(30), "山田"}},
		{"04-both", cond("WHERE d.id IN (@p1) OR d.id >= @p2"), []any{num(10), num(30)}},
		{"04-first", cond("WHERE d.id IN (@p1)"), []any{num(20)}},
		{"04-second", cond("WHERE d.id >= @p1"), []any{num(30)}},
		{"04-neither", cond(""), nil},
		{"04-adjacent", "SELECT @p1 AS chosen FROM (VALUES ('fallback')) AS d(sample);", []any{"chosen"}},
		{"04-default", `SELECT "sample" AS chosen FROM (VALUES ('fallback')) AS d(sample);`, nil},
		{"05-null", nullable, []any{nil, nil}},
		{"05-missing", nullable, []any{nil, nil}},
		{"05-empty", nullable, []any{"", ""}},
		{"05-zero", "SELECT CAST(@p1 AS INTEGER) AS bound_value, 0 + 1 AS included;", []any{num(0)}},
		{"05-false", "SELECT CAST(@p1 AS INTEGER) AS bound_value, 0 + 1 AS included;", []any{false}},
		{"06-quoted", strings.Replace(source("quoted"), "/*real*/0", "@p1", 1), []any{num(37)}},
	}
	for _, item := range []struct{ id, value string }{{"japanese", "山田"}, {"apostrophe", "O'Brien"}, {"condition", "amount = total"}, {"comment", "/*note*/"}, {"symbol", "@p17"}, {"no-match", "unknown"}} {
		cs = append(cs, check{"07-" + item.id, where("names", "WHERE d.name = @p1"), []any{item.value}})
	}

	call := func(id string) map[string]any {
		return send(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"two_way","arguments":{"case_id":%q}}}`, id))
	}
	checked := map[string]bool{}
	run := func(t *testing.T, tc check) {
		t.Helper()
		before, execs := c.calls, c.execCalls
		res := call(tc.id)
		if res["isError"] == true || res["structuredContent"] == nil || c.calls != before+1 || c.execCalls != execs {
			t.Fatalf("%s の正常経路 Query=%d Exec=%d", tc.id, c.calls-before, c.execCalls-execs)
		}
		norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
		if norm(c.query) != norm(tc.query) || (tc.id == "06-quoted" && strings.TrimSpace(c.query) != strings.TrimSpace(tc.query)) {
			t.Fatalf("%s の変換SQL不一致: %q", tc.id, c.query)
		}
		if len(c.args) != len(tc.args) {
			t.Fatalf("%s の引数=%d 期待=%d", tc.id, len(c.args), len(tc.args))
		}
		for i, arg := range tc.args {
			want := driver.NamedValue{Ordinal: i + 1, Value: arg}
			if !reflect.DeepEqual(c.args[i], want) {
				t.Fatalf("%s 第%d引数の型・値・順番: 実測=%#v 期待=%#v", tc.id, i+1, c.args[i], want)
			}
		}
		checked[tc.id] = true
	}
	for _, tc := range cs {
		t.Run(tc.id, func(t *testing.T) { run(t, tc) })
	}

	for _, tc := range []struct {
		id, file string
		count    int
		extra    bool
	}{
		{"2097", "boundary", 2097, false}, {"2098", "boundary", 2098, false}, {"over-array", "boundary", 2099, false}, {"recover-array", "boundary", 2098, false},
		{"extra", "boundary_extra", 2097, true}, {"over-extra", "boundary_extra", 2098, true}, {"recover-extra", "boundary_extra", 2097, true},
		{"exclude", "boundary_if", 2098, false}, {"include-control", "boundary_if", 2097, true}, {"over-if", "boundary_if", 2098, true}, {"recover-if", "boundary_if", 2098, false},
	} {
		id := "08-" + tc.id
		t.Run(id, func(t *testing.T) {
			marks := make([]string, tc.count)
			ids := make([]any, tc.count)
			for i := range ids {
				marks[i] = fmt.Sprintf("@p%d", i+1)
				ids[i] = num(i + 1)
			}
			args := append([]any(nil), ids...)
			params := map[string]any{"ids": ids}
			clause := "WHERE d.id IN (" + strings.Join(marks, ",") + ")"
			if tc.extra {
				params["minimum"] = num(2)
				args = append(args, num(2))
				clause += fmt.Sprintf(" AND d.id >= @p%d", len(args))
			}
			if len(args) <= 2098 {
				run(t, check{id, where(tc.file, clause), args})
				return
			}
			q := processConditionals(processWhereBlock(source(tc.file), params), params)
			got, vals, err := prepareQueryWithParams(q, params)
			if got != "" || vals != nil || err == nil || err.Error() != "SQL Serverのパラメータ数が上限2098件を超えています（必要2099件）" {
				t.Fatal("拒否原因、SQLまたは引数が不一致")
			}
			before, execs := c.calls, c.execCalls
			res := call(id)
			want := map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "Tool execution failed"}}}
			if !reflect.DeepEqual(res, want) || c.calls != before || c.execCalls != execs {
				t.Fatalf("拒否応答または送信回数が不一致 Query=%d Exec=%d", c.calls-before, c.execCalls-execs)
			}
			checked[id] = true
		})
	}
	raw, err := os.ReadFile(filepath.Join(dir, "expected.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ ID string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(checked) != len(cases) {
		t.Fatal("配布ケース数不一致")
	}
	for _, tc := range cases {
		if !checked[tc.ID] {
			t.Fatalf("未計測 %s", tc.ID)
		}
	}
}

// 字句の直後にある正規のパラメータまで誤って読み飛ばさないことをバインド前後で比較する。
func TestT04FollowingParameter(t *testing.T) {
	old := dbType
	dbType = "sqlserver"
	t.Cleanup(func() { dbType = old })
	for _, prefix := range []string{
		"'a''/*IF x != null*/ /*fake*/1'",
		`"a""/*BEGIN*/ /*fake*/1"`,
		"[a]]/*END*/ /*fake*/1]",
		"-- /*IF x != null*/ /*fake*/1\n",
		"/* 通常コメント */",
		"/* 外側 /* 内側 */ /*fake*/1 /*END*/ */",
	} {
		sqlText := prefix + "/*real*/7"
		params := map[string]any{"real": 79}
		q, args, err := prepareQueryWithParams(processConditionals(processWhereBlock(sqlText, params), params), params)
		if err != nil || q != prefix+"@p1" || !reflect.DeepEqual(args, []any{79}) {
			t.Fatalf("引用またはコメント直後の変換: %q %#v %v", q, args, err)
		}
	}
}
