-- dbdr: Postgres dump of database "it_dot_old"
-- generated: 2026-12-29T22:12:52+05:30
-- entities: 2
-- dbdr:role owners "postgres"
-- note: Postgres has no CREATE DATABASE IF NOT EXISTS; dbdr restore
-- makes this idempotent on its own (see README), but replaying this file
-- with a different SQL client against an existing database will error here.

CREATE DATABASE "it_dot_old";

-- dbdr:section pre-data
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies = false;

-- ----------------------------
-- Schemas
-- ----------------------------
CREATE SCHEMA IF NOT EXISTS "a";
CREATE SCHEMA IF NOT EXISTS "x%y";

-- note: materialized views are created WITH NO DATA and populated by
-- `dbdr restore`'s Finalize step after base table data is loaded --
-- Postgres has no live-trigger repopulation the way ClickHouse does, and
-- COPY is rejected against a materialized view (see README).

-- ----------------------------
-- Table: "a"."b.c"
-- ----------------------------
CREATE TABLE "a"."b.c" (
    "id" integer NOT NULL,
    "v" text,
    CONSTRAINT "b.c_pkey" PRIMARY KEY (id)
);

-- ----------------------------
-- Table: "x%y"."t"
-- ----------------------------
CREATE TABLE "x%y"."t" (
    "id" integer NOT NULL,
    "v" text,
    CONSTRAINT "t_pkey" PRIMARY KEY (id)
);

RESET search_path;

-- dbdr:section post-data
SELECT pg_catalog.set_config('search_path', '', false);

RESET search_path;

-- dbdr:section owners
-- ----------------------------
-- Owners (dbdr restore --no-owner leaves these out)
-- ----------------------------
ALTER SCHEMA "a" OWNER TO "postgres";
ALTER SCHEMA "x%y" OWNER TO "postgres";
ALTER TABLE "a"."b.c" OWNER TO "postgres";
ALTER TABLE "x%y"."t" OWNER TO "postgres";

-- dbdr:section grants
