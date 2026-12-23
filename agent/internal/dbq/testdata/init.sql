-- Test copy of the database roles (the real script lives in dbmgr/init.go).
-- Passwords are throwaway values for a local container only.
CREATE ROLE app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD 'apppw';
CREATE DATABASE app OWNER app;
REVOKE ALL ON DATABASE app FROM PUBLIC;
CREATE ROLE modulo_ro LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT 5 PASSWORD 'ropw';
GRANT pg_read_all_data TO modulo_ro;
GRANT CONNECT ON DATABASE app TO modulo_ro;
ALTER ROLE modulo_ro SET default_transaction_read_only = on;
ALTER ROLE modulo_ro SET statement_timeout = '15s';
ALTER ROLE modulo_ro SET lock_timeout = '2s';
ALTER ROLE modulo_ro SET idle_in_transaction_session_timeout = '10s';
ALTER ROLE modulo_ro SET client_connection_check_interval = '2s';
CREATE ROLE modulo_rw LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT 3 PASSWORD 'rwpw';
GRANT app TO modulo_rw WITH INHERIT TRUE, SET TRUE;
GRANT CONNECT ON DATABASE app TO modulo_rw;
ALTER ROLE modulo_rw SET role = 'app';
ALTER ROLE modulo_rw SET statement_timeout = '60s';
ALTER ROLE modulo_rw SET client_connection_check_interval = '2s';
