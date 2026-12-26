/*
 * ESSENTIAL PROCESS:
 * Initializes canonical ecosystem databases (maindb, obsidiandb, testdb) and required
 * extensions (timescaledb, vector) inside the sandbox-testing PostgreSQL container.
 *
 * DATA FLOW:
 * 1. Creates maindb, obsidiandb, and testdb idempotently on first container boot.
 * 2. Enables timescaledb on all three databases and pgvector on obsidiandb and testdb.
 *
 * KEY PARAMETERS:
 * - testdb: Dedicated ecosystem test database for all DB tests and test schemas.
 */

SELECT 'CREATE DATABASE maindb'
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'maindb')\gexec

SELECT 'CREATE DATABASE obsidiandb'
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'obsidiandb')\gexec

SELECT 'CREATE DATABASE testdb'
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'testdb')\gexec

-- -----------------------------------------------------------------------------

\c maindb
DO $$ BEGIN
    CREATE EXTENSION IF NOT EXISTS timescaledb CASCADE;
EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'timescaledb extension not present in image, skipping.';
END $$;

-- -----------------------------------------------------------------------------

\c obsidiandb
CREATE EXTENSION IF NOT EXISTS vector;
DO $$ BEGIN
    CREATE EXTENSION IF NOT EXISTS timescaledb CASCADE;
EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'timescaledb extension not present in image, skipping.';
END $$;

-- -----------------------------------------------------------------------------

\c testdb
CREATE EXTENSION IF NOT EXISTS vector;
DO $$ BEGIN
    CREATE EXTENSION IF NOT EXISTS timescaledb CASCADE;
EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'timescaledb extension not present in image, skipping.';
END $$;
