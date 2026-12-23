-- Set-up of the database role split (AC-130). The server never runs this file.
--
-- A person with an administrator login runs it with psql, once in each database, before `dental-server migrate`:
--
--   psql -U postgres -d <database> -v owner=<login that owns the tables> -f roles.sql
--   psql ... -v backup=1 -f roles.sql      production only: also makes the read-only login of the backup job
--
-- then sets the passwords, which are never written to a file here:
--
--   \password dental_app
--   \password dental_backup
--
-- Safe to run again. The rights of dental_app on the tables are in grants.sql, applied by the owner after every
-- migration run. Those of dental_backup are here, because only an administrator may give pg_read_all_data.

\set ON_ERROR_STOP on

\if :{?owner}
\else
    \echo 'Set the login that owns the tables: -v owner=<login>'
    \quit
\endif

BEGIN;

-- The running server: owns nothing, is a member of nothing.
SELECT 'CREATE ROLE dental_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT'
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'dental_app') \gexec

-- The owner keeps what it may have had only through PUBLIC.
GRANT USAGE, CREATE ON SCHEMA public TO :"owner";
GRANT CONNECT, TEMPORARY ON DATABASE :"DBNAME" TO :"owner";
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
REVOKE TEMPORARY ON DATABASE :"DBNAME" FROM PUBLIC;
GRANT CONNECT ON DATABASE :"DBNAME" TO dental_app;

-- The backup job: reads everything, patient data and wrapped keys included, and changes nothing. Its password is as
-- secret as a dump. Restoring needs the owner.
\if :{?backup}
SELECT 'CREATE ROLE dental_backup LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS INHERIT'
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'dental_backup') \gexec
GRANT pg_read_all_data TO dental_backup;
ALTER ROLE dental_backup SET default_transaction_read_only = on;
GRANT CONNECT ON DATABASE :"DBNAME" TO dental_backup;
\endif

COMMIT;
