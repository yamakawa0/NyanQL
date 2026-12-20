SELECT d.id FROM (VALUES (1),(1049),(2097),(2098),(2099),(2100)) AS d(id)
WHERE d.id IN (/*ids*/1) /*IF minimum != null*/ AND d.id >= /*minimum*/0 /*END*/
ORDER BY d.id;
