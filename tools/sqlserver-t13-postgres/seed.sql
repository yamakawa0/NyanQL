CREATE TABLE items(id integer CONSTRAINT items_pkey PRIMARY KEY, label text NOT NULL);
INSERT INTO items VALUES (1,'日本語'),(2,'山田');
CREATE TABLE typed(unicode_text text,empty_text text,missing text,n integer,whole bigint,
    amount numeric(12,4),flag boolean,stamp timestamp,zoned timestamptz,ordinary bytea,
    json_bytes bytea,json_text text,doc json,docb jsonb);
INSERT INTO typed VALUES ('猫🌸','',NULL,-2,9007199254740991,1.2500,true,
    TIMESTAMP '2026-01-02 03:04:05',TIMESTAMPTZ '2026-01-02 12:04:05+09',
    decode('6162','hex'),convert_to('{"k":1}','UTF8'),'{"k":1}','[1]','{"k":1}');
