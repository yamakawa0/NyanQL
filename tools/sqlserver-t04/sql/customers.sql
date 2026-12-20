SELECT c.id, c.name FROM (VALUES (10,N'山田'),(20,N'山田'),(30,N'佐藤')) AS c(id,name)
WHERE c.id IN (/*ids*/1) AND c.name = /*name*/'sample'
ORDER BY c.id;
