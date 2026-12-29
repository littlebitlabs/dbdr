-- dbdr: ClickHouse dump of database "it_mat"
-- generated: 2026-12-29T16:57:00Z
-- entities: 1
-- mode: schema-only
-- mode: no DROP statements (see --add-drop-statement in the README).
-- CREATE will fail loudly on any object that already exists at the
-- destination, rather than silently replacing it.

CREATE DATABASE IF NOT EXISTS `it_mat`;

-- ----------------------------
-- Table: it_mat.t (MergeTree)
-- ----------------------------
CREATE TABLE it_mat.t (`id` UInt32, `m` UInt32 MATERIALIZED id + 100) ENGINE = MergeTree ORDER BY id SETTINGS index_granularity = 8192;

