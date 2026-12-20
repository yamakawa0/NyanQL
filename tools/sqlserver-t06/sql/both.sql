;WITH chosen AS (SELECT id, code, label FROM [T06_ITEMS])
UPDATE chosen SET label = /*label*/'y'
OUTPUT DELETED.id, DELETED.code, DELETED.label INTO [T06_AUDIT] (id, code, prior_label)
OUTPUT INSERTED.id AS id, INSERTED.code AS code, INSERTED.label AS label
WHERE code = /*key*/'x';
