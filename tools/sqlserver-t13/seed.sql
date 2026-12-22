CREATE TABLE items(id INTEGER PRIMARY KEY,label VARCHAR NOT NULL);
INSERT INTO items VALUES (1,'日本語'),(2,'山田');
CREATE TABLE typed(unicode_text VARCHAR,missing VARCHAR,empty_text VARCHAR,zero_n INTEGER,flag BOOLEAN,whole BIGINT,fraction DOUBLE,precise DECIMAL(8,2),stamp TIMESTAMP,date_text VARCHAR,ordinary BLOB,empty_blob BLOB,object_blob BLOB,array_blob BLOB,null_blob BLOB,broken_blob BLOB,object_text VARCHAR,array_text VARCHAR,null_text VARCHAR);
INSERT INTO typed VALUES ('猫🌸',NULL,'',0,TRUE,9007199254740991,1.25,1.25,'2026-01-02 03:04:05','2026-01-02 03:04:05',CAST('ab' AS BLOB),CAST('' AS BLOB),CAST('{"x":1}' AS BLOB),CAST('[1]' AS BLOB),CAST('null' AS BLOB),CAST('{bad' AS BLOB),'{"x":1}','[1]','null');
