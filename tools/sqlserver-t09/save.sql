INSERT INTO [T09_TABLE] (case_key, precise_id, amount)
SELECT /*case_key*/0, CAST(/*id*/'0' AS BIGINT), CAST(/*amount*/'0' AS DECIMAL(38,18))
WHERE OBJECT_ID(N'tempdb..T09_TABLE', N'U') = T09_OWNER;
