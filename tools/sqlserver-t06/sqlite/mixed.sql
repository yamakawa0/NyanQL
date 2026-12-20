UPDATE [T06_ITEMS] SET label = /*label*/'y' WHERE code = /*key*/'x' RETURNING id, code, label, "OUTPUT" AS marker;
