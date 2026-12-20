SELECT CAST(/*v*/NULL AS VARCHAR(16)) AS text_value,
       CASE WHEN CAST(/*v*/NULL AS VARCHAR(16)) IS NULL THEN 1 ELSE 0 END AS is_null,
       0 /*IF v != null*/ + 1 /*END*/ AS included;
