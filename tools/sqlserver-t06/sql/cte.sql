;WITH chosen AS (SELECT id, code, label FROM [T06_ITEMS] WHERE code = /*key*/'x')
UPDATE chosen SET label = /*label*/'y'
OUTPUT INSERTED.id AS id, INSERTED.code AS code, INSERTED.label AS label;
