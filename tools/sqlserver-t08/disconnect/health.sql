SELECT CAST(1 AS int) AS probe, CAST(@@SPID AS int) AS spid, @@TRANCOUNT AS depth, XACT_STATE() AS state
