UPDATE [T06_ITEMS] SET label = /*label*/'y'
OUTPUT DELETED.id, DELETED.code, DELETED.label INTO [T06_AUDIT] (id, code, prior_label)
WHERE code = /*key*/'x';
