WITH order_counts AS (
    SELECT o.customer_id, COUNT(*) AS order_count
    FROM (VALUES (103, 2, 20), (101, 1, 10), (102, 1, 20)) AS o(id, customer_id, amount)
    GROUP BY o.customer_id
)
SELECT customer_id, order_count
FROM order_counts
WHERE order_count > 1
ORDER BY customer_id;
