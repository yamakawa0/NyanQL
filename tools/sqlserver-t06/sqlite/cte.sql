WITH chosen AS (SELECT id FROM [T06_ITEMS] WHERE code = /*key*/'x')
UPDATE [T06_ITEMS] SET label = /*label*/'y' WHERE id IN (SELECT id FROM chosen) RETURNING id, code, label;
