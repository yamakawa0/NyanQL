SELECT CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(128)) AS product_version,
       CAST(SERVERPROPERTY('Edition') AS nvarchar(128)) AS edition,
       compatibility_level, DB_NAME() AS db_name, ORIGINAL_LOGIN() AS login_name,
       @@SPID AS session_id,
       HAS_PERMS_BY_NAME(NULL, NULL,
           CASE WHEN CAST(SERVERPROPERTY('ProductMajorVersion') AS int) >= 16
                THEN 'VIEW SERVER PERFORMANCE STATE' ELSE 'VIEW SERVER STATE' END
       ) AS can_view_connections
FROM sys.databases WHERE database_id = DB_ID();
