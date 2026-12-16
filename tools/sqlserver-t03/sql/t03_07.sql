SELECT o.id AS order_id, o.amount AS amount
FROM (VALUES (103, 2, 20), (101, 1, 10), (102, 1, 20)) AS o(id, customer_id, amount)
WHERE o.amount > /*minimum*/0
ORDER BY o.id;
