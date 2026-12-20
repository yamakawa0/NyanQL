DELETE FROM [T06_ITEMS]
OUTPUT DELETED.id AS id, DELETED.code AS code, DELETED.label AS label
WHERE code = /*key*/'x';
