SELECT c.id AS customer_id, c.name AS customer_name, CAST(NULL AS int) AS note_code
FROM (VALUES (2, N'佐藤'), (3, N'鈴木'), (1, N'山田')) AS c(id, name)
ORDER BY c.id;
