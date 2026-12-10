# R06　SQL Serverの列別観測値

[実行条件とJSON仕様案](stage03-types.md)に対応する実DBの観測表。列の順序は [試験の `r06TypeGroups`](../../main_test.go) と同じ。型を指定した各SELECTは1行を返した。入力文字列、SQLの生成、期待値は同じ試験にある。

列ごとにSQL宣言と `DatabaseTypeName()`、`ScanType()` と実際のGo型を併記した。後者が `<nil>` のセルだけがSQL NULL。値欄は比較用の損失のない表記で、製品JSONではない。文字列の引用符は境界を示し、固定長型では内側の末尾空白も値に含む。MAXの2件だけ反復回数で表す。整数・十進数の照合には文字列を使用した。

`L` は `Length()`、`P,S` は `DecimalSize()`。数値を記したセルはすべて `ok=true`。横線のセルは情報未提供で、実際の戻り値はそれぞれ `(0,false)`、`(0,0,false)`。全54列の `Nullable()` は `(true,true)` であり、元表の列制約を示すものではない。照合欄の○は列名・DB型名・実Go型・値が個別の期待値と一致したことを示す。メタデータは観測値。

## 整数

| 列名 | SQL宣言 → DB型名 | ScanType → 実Go型 | L | P,S | Scan値 | バイト長・16進 / 浮動小数点64ビット（16進） | 照合 |
| --- | --- | --- | ---: | --- | --- | --- | --- |
| `tiny_min` | `TINYINT` → `TINYINT` | `int64` → `int64` | — | — | `0` | — | ○ |
| `tiny_max` | `TINYINT` → `TINYINT` | `int64` → `int64` | — | — | `255` | — | ○ |
| `tiny_null` | `TINYINT` → `TINYINT` | `int64` → `<nil>` | — | — | SQL NULL | — | ○ |
| `small_min` | `SMALLINT` → `SMALLINT` | `int64` → `int64` | — | — | `-32768` | — | ○ |
| `small_max` | `SMALLINT` → `SMALLINT` | `int64` → `int64` | — | — | `32767` | — | ○ |
| `small_null` | `SMALLINT` → `SMALLINT` | `int64` → `<nil>` | — | — | SQL NULL | — | ○ |
| `int_min` | `INT` → `INT` | `int64` → `int64` | — | — | `-2147483648` | — | ○ |
| `int_max` | `INT` → `INT` | `int64` → `int64` | — | — | `2147483647` | — | ○ |
| `int_null` | `INT` → `INT` | `int64` → `<nil>` | — | — | SQL NULL | — | ○ |
| `big_string` | `BIGINT` → `BIGINT` | `int64` → `int64` | — | — | `9007199254740993` | — | ○ |
| `big_null` | `BIGINT` → `BIGINT` | `int64` → `<nil>` | — | — | SQL NULL | — | ○ |

## 十進数

| 列名 | SQL宣言 → DB型名 | ScanType → 実Go型 | L | P,S | Scan値 | バイト長・16進 / 浮動小数点64ビット（16進） | 照合 |
| --- | --- | --- | ---: | --- | --- | --- | --- |
| `dec_neg` | `DECIMAL(38,18)` → `DECIMAL` | `[]uint8` → `[]uint8` | — | 38,18 | `-12345678901234567890.123456789012345670` | 40 / `2d31323334353637383930313233343536373839302e313233343536373839303132333435363730` | ○ |
| `dec_zero` | `DECIMAL(10,3)` → `DECIMAL` | `[]uint8` → `[]uint8` | — | 10,3 | `0.000` | 5 / `302e303030` | ○ |
| `num_scale` | `NUMERIC(12,4)` → `DECIMAL` | `[]uint8` → `[]uint8` | — | 12,4 | `-12.3400` | 8 / `2d31322e33343030` | ○ |
| `num_integer` | `NUMERIC(8,0)` → `DECIMAL` | `[]uint8` → `[]uint8` | — | 8,0 | `12345678` | 8 / `3132333435363738` | ○ |
| `dec_null` | `DECIMAL(8,3)` → `DECIMAL` | `[]uint8` → `<nil>` | — | 8,3 | SQL NULL | — | ○ |
| `money_neg` | `MONEY` → `MONEY` | `[]uint8` → `[]uint8` | — | — | `-123456.7800` | 12 / `2d3132333435362e37383030` | ○ |
| `money_zero` | `MONEY` → `MONEY` | `[]uint8` → `[]uint8` | — | — | `0.0000` | 6 / `302e30303030` | ○ |
| `smallmoney_f` | `SMALLMONEY` → `SMALLMONEY` | `[]uint8` → `[]uint8` | — | — | `0.0100` | 6 / `302e30313030` | ○ |

## 近似数と真偽

| 列名 | SQL宣言 → DB型名 | ScanType → 実Go型 | L | P,S | Scan値 | バイト長・16進 / 浮動小数点64ビット（16進） | 照合 |
| --- | --- | --- | ---: | --- | --- | --- | --- |
| `float_f` | `FLOAT(53)` → `FLOAT` | `float64` → `float64` | — | — | `0.1` | `3fb999999999999a` | ○ |
| `real_f` | `REAL` → `REAL` | `float64` → `float64` | — | — | `0.10000000149011612` | `3fb99999a0000000` | ○ |
| `bit_t` | `BIT` → `BIT` | `bool` → `bool` | — | — | `true` | — | ○ |
| `bit_f` | `BIT` → `BIT` | `bool` → `bool` | — | — | `false` | — | ○ |
| `bit_null` | `BIT` → `BIT` | `bool` → `<nil>` | — | — | SQL NULL | — | ○ |

## 文字列

| 列名 | SQL宣言 → DB型名 | ScanType → 実Go型 | L | P,S | Scan値 | バイト長・16進 / 浮動小数点64ビット（16進） | 照合 |
| --- | --- | --- | ---: | --- | --- | --- | --- |
| `v_text` | `VARCHAR(40)` → `VARCHAR` | `string` → `string` | 40 | — | `"O'Reilly"` | — | ○ |
| `v_empty` | `VARCHAR(12)` → `VARCHAR` | `string` → `string` | 12 | — | `""` | — | ○ |
| `v_null` | `VARCHAR(12)` → `VARCHAR` | `string` → `<nil>` | 12 | — | SQL NULL | — | ○ |
| `nv_text` | `NVARCHAR(40)` → `NVARCHAR` | `string` → `string` | 40 | — | `"山田𠮷😀 O'Reilly\""` | — | ○ |
| `nv_empty` | `NVARCHAR(10)` → `NVARCHAR` | `string` → `string` | 10 | — | `""` | — | ○ |
| `nv_null` | `NVARCHAR(10)` → `NVARCHAR` | `string` → `<nil>` | 10 | — | SQL NULL | — | ○ |
| `fixed_v` | `CHAR(5)` → `CHAR` | `string` → `string` | 5 | — | `"ab   "` | — | ○ |
| `fixed_n` | `NCHAR(4)` → `NCHAR` | `string` → `string` | 4 | — | `"山   "` | — | ○ |
| `json_obj` | `VARCHAR(16)` → `VARCHAR` | `string` → `string` | 16 | — | `"{\"a\":1}"` | — | ○ |
| `json_array` | `NVARCHAR(16)` → `NVARCHAR` | `string` → `string` | 16 | — | `"[1]"` | — | ○ |
| `json_null` | `NVARCHAR(8)` → `NVARCHAR` | `string` → `string` | 8 | — | `"null"` | — | ○ |
| `v_max` | `VARCHAR(MAX)` → `VARCHAR` | `string` → `string` | 2147483645 | — | `"a"` × 8001 | — | ○ |
| `nv_max` | `NVARCHAR(MAX)` → `NVARCHAR` | `string` → `string` | 1073741822 | — | `"山"` × 4001 | — | ○ |

## 日時

| 列名 | SQL宣言 → DB型名 | ScanType → 実Go型 | L | P,S | Scan値 | バイト長・16進 / 浮動小数点64ビット（16進） | 照合 |
| --- | --- | --- | ---: | --- | --- | --- | --- |
| `date_d` | `DATE` → `DATE` | `time.Time` → `time.Time` | — | — | `2026-01-02T00:00:00.000000000+00:00` | — | ○ |
| `time_s0` | `TIME(0)` → `TIME` | `time.Time` → `time.Time` | — | 0,0 | `0001-01-01T03:04:05.000000000+00:00` | — | ○ |
| `time_s3` | `TIME(3)` → `TIME` | `time.Time` → `time.Time` | — | 0,3 | `0001-01-01T03:04:05.120000000+00:00` | — | ○ |
| `time_s7` | `TIME(7)` → `TIME` | `time.Time` → `time.Time` | — | 0,7 | `0001-01-01T03:04:05.123456000+00:00` | — | ○ |
| `dt_round` | `DATETIME` → `DATETIME` | `time.Time` → `time.Time` | — | — | `2026-01-02T03:04:05.007000000+00:00` | — | ○ |
| `sdt_round` | `SMALLDATETIME` → `SMALLDATETIME` | `time.Time` → `time.Time` | — | — | `2026-01-02T03:05:00.000000000+00:00` | — | ○ |
| `dt2_s0` | `DATETIME2(0)` → `DATETIME2` | `time.Time` → `time.Time` | — | 0,0 | `2026-01-02T03:04:06.000000000+00:00` | — | ○ |
| `dt2_s3` | `DATETIME2(3)` → `DATETIME2` | `time.Time` → `time.Time` | — | 0,3 | `2026-01-02T03:04:05.124000000+00:00` | — | ○ |
| `dt2_s7` | `DATETIME2(7)` → `DATETIME2` | `time.Time` → `time.Time` | — | 0,7 | `2026-01-02T03:04:05.123450000+00:00` | — | ○ |
| `dto_pos` | `DATETIMEOFFSET(0)` → `DATETIMEOFFSET` | `time.Time` → `time.Time` | — | 0,0 | `2026-01-02T00:04:05.000000000+05:45` | — | ○ |
| `dto_neg` | `DATETIMEOFFSET(3)` → `DATETIMEOFFSET` | `time.Time` → `time.Time` | — | 0,3 | `2026-01-02T23:04:05.120000000-03:30` | — | ○ |
| `dto_zero` | `DATETIMEOFFSET(7)` → `DATETIMEOFFSET` | `time.Time` → `time.Time` | — | 0,7 | `2026-01-02T03:04:05.123450000+00:00` | — | ○ |

## バイナリとGUID

| 列名 | SQL宣言 → DB型名 | ScanType → 実Go型 | L | P,S | Scan値 | バイト長・16進 / 浮動小数点64ビット（16進） | 照合 |
| --- | --- | --- | ---: | --- | --- | --- | --- |
| `bin_empty` | `VARBINARY(8)` → `VARBINARY` | `[]uint8` → `[]uint8` | 8 | — | 空バイト列 | 0 / 空 | ○ |
| `bin_null` | `VARBINARY(8)` → `VARBINARY` | `[]uint8` → `<nil>` | 8 | — | SQL NULL | — | ○ |
| `bin_fixed` | `BINARY(4)` → `BINARY` | `[]uint8` → `[]uint8` | 4 | — | `00ff0000` | 4 / `00ff0000` | ○ |
| `guid_zero` | `UNIQUEIDENTIFIER` → `UNIQUEIDENTIFIER` | `[]uint8` → `[]uint8` | — | — | `00000000000000000000000000000000` | 16 / `00000000000000000000000000000000` | ○ |
| `guid_null` | `UNIQUEIDENTIFIER` → `UNIQUEIDENTIFIER` | `[]uint8` → `<nil>` | — | — | SQL NULL | — | ○ |

日時欄の9桁はGo値のナノ秒を省略せずに記録するための表現。TIMEに見える元日、DATEの午前0時、オフセットを持たない型の `+00:00` は、DB値に含まれない成分までGo値には存在することを示す。小数秒の出力桁数は別紙の仕様案に従う。
