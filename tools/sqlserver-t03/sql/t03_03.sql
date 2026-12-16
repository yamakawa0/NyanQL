SELECT c.name AS customer_name, SUM(o.amount) AS total_amount
FROM (VALUES (2, N'佐藤'), (3, N'鈴木'), (1, N'山田')) AS c(id, name)
INNER JOIN (VALUES (103, 2, 20), (101, 1, 10), (102, 1, 20)) AS o(id, customer_id, amount)
    ON o.customer_id = c.id
GROUP BY c.id, c.name
ORDER BY c.id;
