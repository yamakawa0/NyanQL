SELECT CAST(/*request_id*/1 AS INT) AS request_id, id, label
FROM t08_items WHERE id IN (/*ids*/1) AND label=/*label*/'x' ORDER BY id
