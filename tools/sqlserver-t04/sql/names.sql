SELECT d.id FROM (VALUES (1,N'山田'),(2,N'O''Brien'),(3,N'amount = total'),
                         (4,N'/*note*/'),(5,N'@p17'),(6,N'other')) AS d(id,name)
WHERE d.name = /*name*/'sample'
ORDER BY d.id;
