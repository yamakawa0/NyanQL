-- 承認後の専用MySQL用。C-1では実行しない。
CREATE TABLE items(id INT PRIMARY KEY,label VARCHAR(64) NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
INSERT INTO items VALUES (1,'日本語'),(2,'山田');
CREATE TABLE typed(
  txt VARCHAR(32), empty_text VARCHAR(4), missing TEXT, n INT, whole BIGINT,
  amount DECIMAL(24,4), fraction DOUBLE, bit_col BIT(1), flag BOOLEAN,
  day DATE, clock TIME, stamp DATETIME, zoned TIMESTAMP, fixed_text CHAR(4),
  raw_fixed BINARY(2), raw_var VARBINARY(8), raw_blob BLOB, empty_blob BLOB,
  json_text TEXT, json_blob BLOB, doc JSON
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
INSERT INTO typed VALUES ('猫🌸','',NULL,-2,9007199254740991,
  1234567890123456.2500,1.25,b'1',TRUE,'2026-01-02','03:04:05',
  '2026-01-02 03:04:05','2026-01-02 03:04:05','A',X'41',X'00',X'6162',X'',
  '{"k":1}',X'7B226B223A317D',JSON_ARRAY(1));
