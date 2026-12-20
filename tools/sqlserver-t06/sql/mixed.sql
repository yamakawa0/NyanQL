UPDATE [T06_ITEMS] SET label = /*label*/'y' /* OUTPUT INTO */
OUTPUT INSERTED.id AS id, INSERTED.code AS code, INSERTED.label AS label, INSERTED."OUTPUT" AS marker
WHERE code = /*key*/'x';
