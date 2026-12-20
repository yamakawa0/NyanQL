INSERT INTO [T06_ITEMS] (code, label)
OUTPUT INSERTED.id AS id, INSERTED.code AS code, INSERTED.label AS label
VALUES (/*key*/'x', /*label*/'y'), (/*key2*/'z', /*label2*/'v');
