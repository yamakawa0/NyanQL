SELECT d.id FROM (VALUES (10),(20),(30)) AS d(id)
WHERE d.id IN (/*ids*/1) AND d.id >= /*lo*/0 AND d.id IN (/*ids*/1)
  AND d.id <= /*hi*/0 AND d.id >= /*lo*/0
ORDER BY d.id;
