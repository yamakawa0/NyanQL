// Package tsql はNyanQLが実行する単一のSQL Server文について、結果行の有無を判定する。
package tsql

import (
	"errors"
	"maps"
	"strings"
)

var (
	errUnsupported = errors.New("SQL ServerでこのSQL形式の結果は判定できません")
	errBatch       = errors.New("SQL Serverでは1つのSQLファイルに単一の対応文を指定してください")
)

type token struct {
	key         string // キーワード・記号。引用、文字列、括弧の中はキーワードにならない。
	raw         string
	conditional bool
}

// Result は実行方法と、その文の直接の射影を保持する。
type Result struct {
	Rows       bool
	Dynamic    bool // 2Way SQLの条件で結果形式が変わり得る。
	projection []token
}

func nameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80 || strings.ContainsRune("_$@#", rune(c))
}

// 括弧式は一つのトークンにまとめる。区切りと2Wayディレクティブは引用・コメントの外だけで解釈する。
func tokenize(s string, parameterEnd func(string, string, int) int) ([]token, error) {
	var tokens []token
	depth, conditional, start := 0, 0, 0
	groupConditional := false
	// 未展開のテンプレートに限り、次のテスト値に隣接し得るコメント名を保持する。
	// 条件を取り除いた経路は、その開始位置での候補をENDで合流させる。
	var pending map[string]bool
	var beforeBlock []map[string]bool
	if parameterEnd != nil {
		pending = make(map[string]bool)
	}
	for i := 0; i < len(s); {
		at, c := i, s[i]
		if len(pending) > 0 && !strings.ContainsRune(" \t\r\n", rune(c)) && !strings.HasPrefix(s[i:], "/*") {
			end := -1
			for name := range pending {
				if end = parameterEnd(s, name, i); end > i {
					break
				}
			}
			clear(pending)
			if end > i {
				if depth == 0 {
					tokens = append(tokens, token{"@P1", "@p1", conditional > 0})
				}
				i = end
				continue
			}
		}
		i++
		key := ""
		switch {
		case strings.ContainsRune(" \t\r\n\v\f", rune(c)):
			continue
		case strings.HasPrefix(s[at:], "--"):
			for i < len(s) && s[i] != '\n' && s[i] != '\r' {
				i++
			}
			continue
		case strings.HasPrefix(s[at:], "/*"):
			i++
			for n := 1; n > 0; {
				if i >= len(s) {
					return nil, errUnsupported
				}
				switch {
				case strings.HasPrefix(s[i:], "/*"):
					n++
					i += 2
				case strings.HasPrefix(s[i:], "*/"):
					n--
					i += 2
				default:
					i++
				}
			}
			body := strings.TrimSpace(s[at+2 : i-2])
			if strings.EqualFold(body, "BEGIN") || len(body) > 2 && strings.EqualFold(body[:2], "IF") && strings.ContainsRune(" \t\n\r", rune(body[2])) {
				if parameterEnd != nil {
					beforeBlock = append(beforeBlock, maps.Clone(pending))
				}
				conditional++
				if depth > 0 {
					groupConditional = true
				}
			} else if strings.EqualFold(body, "END") && conditional > 0 {
				conditional--
				if parameterEnd != nil {
					maps.Copy(pending, beforeBlock[conditional])
					beforeBlock = beforeBlock[:conditional]
				}
			} else if parameterEnd != nil {
				clear(pending)
				pending[body] = true
			}
			continue
		case c == '(':
			if depth == 0 {
				start = at
				groupConditional = conditional > 0
			}
			depth++
			continue
		case c == ')':
			if depth == 0 {
				return nil, errUnsupported
			}
			depth--
			if depth == 0 {
				tokens = append(tokens, token{"()", s[start:i], groupConditional})
			}
			continue
		case c == '\'' || c == '"' || c == '[':
			end := c
			key = "identifier"
			if c == '[' {
				end = ']'
			}
			if c == '\'' {
				key = "literal"
			}
			for {
				if i >= len(s) {
					return nil, errUnsupported
				}
				i++
				if s[i-1] != end {
					continue
				}
				if i < len(s) && s[i] == end {
					i++
					continue
				}
				break
			}
		case c >= '0' && c <= '9':
			for i < len(s) && nameByte(s[i]) {
				i++
			}
			if i < len(s) && s[i] == '.' {
				i++
				for i < len(s) && s[i] >= '0' && s[i] <= '9' {
					i++
				}
			}
			key = "number"
		case nameByte(c):
			for i < len(s) && nameByte(s[i]) {
				i++
			}
			key = strings.ToUpper(s[at:i])
		default:
			key = s[at:i]
		}
		if depth == 0 {
			tokens = append(tokens, token{key, s[at:i], conditional > 0})
		}
	}
	if depth != 0 {
		return nil, errUnsupported
	}
	return tokens, nil
}

type stream []token

func (s stream) key(i int) string {
	if i < 0 || i >= len(s) {
		return ""
	}
	return s[i].key
}
func (s stream) name(i int) bool {
	if i < 0 || i >= len(s) {
		return false
	}
	c := s[i].raw[0]
	return s[i].key == "identifier" || nameByte(c) && !(c >= '0' && c <= '9')
}
func (s stream) afterName(i int) int {
	if !s.name(i) {
		return i
	}
	i++
	for s.key(i) == "." {
		i++
		if s.key(i) == "." {
			continue
		} // db..table
		if !s.name(i) {
			break
		}
		i++
	}
	return i
}
func (s stream) afterTop(i int) int {
	if s.key(i) == "TOP" {
		i += 2
		if s.key(i) == "PERCENT" {
			i++
		}
		if s.key(i) == "WITH" && s.key(i+1) == "TIES" {
			i += 2
		}
	}
	return i
}
func (s stream) afterTarget(i int) int {
	i = s.afterName(i)
	if s.key(i) == "WITH" && s.key(i+1) == "()" {
		i += 2
	}
	return i
}
func (s stream) afterCTE() (int, error) {
	if s.key(0) != "WITH" {
		return 0, nil
	}
	for i := 1; ; i++ {
		if !s.name(i) {
			return 0, errUnsupported
		}
		i++
		if s.key(i) == "()" {
			i++
		}
		if s.key(i) != "AS" || s.key(i+1) != "()" {
			return 0, errUnsupported
		}
		i += 2
		if s.key(i) != "," {
			return i, nil
		}
	}
}

func (s stream) clauseEnd(i int) int {
	for ; i < len(s); i++ {
		// OFFSETは列名・別名にもなる。ページング時の列一覧は先行するORDER BYまで。
		switch s.key(i) {
		case "INTO", "FROM", "WHERE", "VALUES", "DEFAULT", "SELECT", "OPTION", "ORDER", "GROUP", "HAVING", "UNION", "EXCEPT", "INTERSECT", "FOR":
			return i
		}
	}
	return i
}

// OUTPUTの位置に来られるのは変更対象または完結したSET代入式の後だけ。
func (s stream) afterAssignments(i int) int {
	for ; i < len(s); i++ {
		switch s.key(i) {
		case "FROM", "WHERE", "OPTION":
			return i
		case "OUTPUT":
			switch s.key(i - 1) {
			case "SET", "WHEN", "THEN", "ELSE", "CASE", "COLLATE", "AS", "AND", "OR", "NOT", "IS", "LIKE", "BETWEEN", "IN":
				continue
			}
			prev := s.key(i - 1)
			if s.key(i+1) != "=" && (prev == "()" || prev == "literal" || s.name(i-1) || prev == "number") {
				return i
			}
		}
	}
	return i
}

func (s stream) output(i int, r *Result) (int, error) {
	for pass := 0; s.key(i) == "OUTPUT"; pass++ {
		if pass > 1 {
			return i, errUnsupported
		}
		r.Dynamic = r.Dynamic || s[i].conditional
		e := s.clauseEnd(i + 1)
		if e == i+1 {
			return i, errUnsupported
		}
		if s.key(e) != "INTO" {
			r.Rows, r.projection = true, s[i+1:e]
			return e, nil
		}
		if pass != 0 || !s.name(e+1) {
			return i, errUnsupported
		}
		r.Dynamic = r.Dynamic || s[e].conditional
		i = s.afterName(e + 1)
		if s.key(i) == "()" {
			i++
		}
	}
	return i, nil
}

// Analyze は対応する主文とOUTPUTの位置を確認する。文法全体の妥当性はSQL Serverが検証する。
func Analyze(source string) (Result, error) {
	return AnalyzeTemplate(source, nil)
}

// AnalyzeTemplate は未展開のSQLを解析する。parameterEnd はSQL、コメント名、テスト値候補の
// 先頭位置を受け取り、バインド対象なら終了位置、対象外なら -1 を返す。
func AnalyzeTemplate(source string, parameterEnd func(string, string, int) int) (Result, error) {
	ts, err := tokenize(source, parameterEnd)
	var s stream = ts
	var r Result
	if err != nil {
		return r, err
	}
	for s.key(0) == ";" {
		s = s[1:]
	}
	for len(s) > 0 && s.key(len(s)-1) == ";" {
		s = s[:len(s)-1]
	}
	main, err := s.afterCTE()
	if err != nil || main >= len(s) {
		return r, errUnsupported
	}
	verb := s.key(main)
	r.Dynamic = s[main].conditional
	i := s.afterTop(main + 1)
	sourceSelect, set := -1, -1
	switch verb {
	case "SELECT":
		i = main + 1
		if s.key(i) == "ALL" || s.key(i) == "DISTINCT" {
			i++
		}
		i = s.afterTop(i)
		e := s.clauseEnd(i)
		if e <= i || s.key(e) == "INTO" {
			return r, errUnsupported
		}
		for j := i; j < e; j++ {
			if (j == i || s.key(j-1) == ",") && strings.HasPrefix(s[j].raw, "@") && (s.key(j+1) == "=" || s.key(j+2) == "=" && len(s.key(j+1)) == 1 && strings.Contains("+-*/%&^|", s.key(j+1))) {
				return r, errUnsupported
			}
		}
		r.Rows, r.projection = true, s[i:e]
	case "INSERT", "DELETE", "UPDATE":
		if verb == "INSERT" && s.key(i) == "INTO" || verb == "DELETE" && s.key(i) == "FROM" {
			i++
		}
		if !s.name(i) {
			return r, errUnsupported
		}
		i = s.afterTarget(i)
		if verb == "INSERT" && s.key(i) == "()" && i+1 < len(s) {
			i++
		}
		if verb == "UPDATE" {
			if s.key(i) != "SET" {
				return r, errUnsupported
			}
			set = i
			i = s.afterAssignments(i + 1)
		}
		i, err = s.output(i, &r)
		if err != nil {
			return r, err
		}
		if verb == "INSERT" {
			switch s.key(i) {
			case "SELECT":
				sourceSelect = i
			case "VALUES", "DEFAULT", "()":
			default:
				return r, errUnsupported
			}
		} else if i < len(s) && s.key(i) != "FROM" && s.key(i) != "WHERE" && s.key(i) != "OPTION" {
			return r, errUnsupported
		}
	default:
		return r, errUnsupported
	}
	// SELECTはINSERTの入力または集合演算の右辺にも出現する。独立した主文だけを拒否する。
	for j := main + 1; j < len(s); j++ {
		k := s.key(j)
		if k == ";" {
			return r, errBatch
		}
		if s.key(j-1) == "." {
			continue
		}
		switch k {
		case "SELECT":
			p := j - 1
			if s.key(p) == "ALL" {
				p--
			}
			if j != sourceSelect && s.key(p) != "UNION" && s.key(p) != "EXCEPT" && s.key(p) != "INTERSECT" {
				return r, errBatch
			}
		case "FOR":
			if s.key(j+1) == "XML" || s.key(j+1) == "JSON" {
				return r, errUnsupported
			}
		case "SET":
			if j != set {
				return r, errBatch
			}
		case "WITH":
			if s.key(j+1) != "()" && s.key(j+1) != "TIES" {
				return r, errUnsupported
			}
		case "THROW":
			// 文頭とセミコロンは別途検査済み。区切りがなくても、識別子の後には
			// 続かない「エラー番号（数値または変数）、」があれば後続文として拒否する。
			if (s.key(j+1) == "number" || strings.HasPrefix(s.key(j+1), "@")) && s.key(j+2) == "," {
				return r, errBatch
			}
		case "INSERT", "UPDATE", "DELETE", "MERGE", "EXEC", "EXECUTE", "DECLARE", "CREATE", "ALTER", "DROP", "TRUNCATE", "USE", "PRINT", "RAISERROR", "BEGIN", "COMMIT", "ROLLBACK", "RETURN", "IF", "WHILE", "WAITFOR", "GRANT", "REVOKE", "DENY", "DBCC", "BACKUP", "RESTORE", "CHECKPOINT", "BULK", "SHUTDOWN", "RECONFIGURE", "KILL", "GOTO":
			return r, errUnsupported
		}
	}
	return r, nil
}

func columnName(t token) (string, bool) {
	if t.key == "identifier" {
		end := t.raw[len(t.raw)-1:]
		name := strings.ReplaceAll(t.raw[1:len(t.raw)-1], end+end, end)
		return name, name != ""
	}
	switch t.key {
	case "NULL", "DEFAULT", "CURRENT_TIMESTAMP", "CURRENT_USER", "SYSTEM_USER", "SESSION_USER", "USER":
		return "", false
	}
	c := t.raw[0]
	return t.raw, nameByte(c) && !(c >= '0' && c <= '9') && c != '@' && c != '$' && c != '#'
}

// Columns は単純な修飾列または明示的なAS別名だけを保証する。
func (r Result) Columns() ([]string, bool) {
	var cols []string
	seen := make(map[string]bool)
	s := r.projection
	for len(s) > 0 {
		i := 0
		for i < len(s) && s[i].key != "," {
			if s[i].conditional {
				return nil, false
			}
			i++
		}
		if i == 0 || (i < len(s) && (s[i].conditional || i+1 == len(s))) {
			return nil, false
		}
		expr := s[:i]
		last := expr[len(expr)-1]
		name, ok := columnName(last)
		if !ok || seen[name] {
			return nil, false
		}
		if len(expr) < 3 || expr[len(expr)-2].key != "AS" {
			if len(expr)%2 == 0 {
				return nil, false
			}
			for j, t := range expr {
				if j%2 == 1 {
					if t.key != "." {
						return nil, false
					}
				} else if _, ok := columnName(t); !ok {
					return nil, false
				}
			}
		}
		cols = append(cols, name)
		seen[name] = true
		s = s[i:]
		if len(s) > 0 {
			s = s[1:]
		}
	}
	return cols, len(cols) > 0
}
