SELECT 'a''/*fake*/1 /*BEGIN*/' AS literal_value,
       d."a""/*IF x != null*/" AS quoted_value, d.[b]]/*END*/] AS bracket_value,
       -- /*line*/9 /*IF x != null*/
       /* 外側 /* 内側 */ /*fake*/1 /*END*/ */ CAST(/*real*/0 AS INTEGER) AS bound_value
FROM (VALUES (11,22)) AS d("a""/*IF x != null*/", [b]]/*END*/]);
