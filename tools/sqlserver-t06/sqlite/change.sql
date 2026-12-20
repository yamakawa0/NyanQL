UPDATE [T06_ITEMS] SET old_label = label, label = /*label*/'y' WHERE code = /*key*/'x'
RETURNING id, code, old_label, label AS new_label;
