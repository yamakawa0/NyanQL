SELECT c.id AS customer_id, c.name AS customer_name
FROM (VALUES (2, N'佐藤'), (3, N'鈴木'), (1, N'山田')) AS c(id, name)
WHERE NOT EXISTS (
    SELECT 1
    FROM (VALUES (103, 2, 20), (101, 1, 10), (102, 1, 20)) AS o(id, customer_id, amount)
    WHERE o.customer_id = c.id
)
ORDER BY c.id;
