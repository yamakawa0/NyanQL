DELETE FROM [T06_ITEMS] WHERE code = /*key*/'x' RETURNING id, code, label;
