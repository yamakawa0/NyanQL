INSERT INTO [T10_TABLE] (case_key, [T10_COLUMN])
SELECT /*case_key*/0, CAST(/*value*/'x' AS T10_TYPE)
WHERE OBJECT_ID(N'tempdb..T10_TABLE', N'U') = T10_OWNER;
