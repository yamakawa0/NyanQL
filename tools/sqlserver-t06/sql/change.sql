UPDATE [T06_ITEMS] SET label = /*label*/'y'
OUTPUT INSERTED.id AS id, INSERTED.code AS code, DELETED.label AS old_label, INSERTED.label AS new_label
WHERE code = /*key*/'x';
