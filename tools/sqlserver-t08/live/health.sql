SELECT @@SPID AS spid, @@TRANCOUNT AS depth, XACT_STATE() AS state, @@LOCK_TIMEOUT AS lock_wait
