SELECT case_key, [T10_COLUMN] AS cell FROM [T10_TABLE]
WHERE case_key = /*case_key*/0 AND OBJECT_ID(N'tempdb..T10_TABLE', N'U') = T10_OWNER;
