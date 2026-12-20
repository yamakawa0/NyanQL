SELECT d.id FROM (VALUES (10),(20),(30)) AS d(id)
/*BEGIN*/ WHERE
  /*IF ids != null*/ AND d.id IN (/*ids*/1) /*END*/
  /*IF minimum != null*/ OR d.id >= /*minimum*/0 /*END*/
/*END*/
ORDER BY d.id;
