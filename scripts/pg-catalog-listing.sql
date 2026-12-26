-- What a PostgreSQL database is made of, one object per line: every kind
-- of object dbdr dumps, with its definition, its owner and who holds
-- which privilege on it. scripts/integration.sh compares this listing of
-- a source with that of its restore (issue #23).

-- Who holds what, without who granted it: a restore grants everything as
-- the role that runs it.
CREATE FUNCTION pg_temp.acl_text(a aclitem[]) RETURNS text LANGUAGE sql AS $$
  SELECT CASE WHEN a IS NULL THEN 'default' ELSE coalesce((
    SELECT string_agg(g, ',' ORDER BY g) FROM (
      SELECT CASE x.grantee WHEN 0 THEN 'PUBLIC' ELSE x.grantee::regrole::text END
             || ':' || x.privilege_type || CASE WHEN x.is_grantable THEN '*' ELSE '' END AS g
      FROM aclexplode(a) x) s), 'nobody') END
$$;
SET search_path = '';

WITH ns AS (
  SELECT * FROM pg_namespace
  WHERE nspname NOT IN ('pg_catalog', 'information_schema') AND nspname NOT LIKE 'pg\_%'
)
SELECT 'extension ' || extname || ' in ' || extnamespace::regnamespace AS line FROM pg_extension
UNION ALL
SELECT 'schema ' || nspname || ' owner=' || nspowner::regrole || ' acl=' || pg_temp.acl_text(nspacl) FROM ns
UNION ALL
SELECT 'type ' || t.oid::regtype || ' kind=' || t.typtype::text || ' owner=' || t.typowner::regrole || ' acl=' || pg_temp.acl_text(t.typacl)
  || ' labels=' || coalesce((SELECT string_agg(enumlabel, ',' ORDER BY enumsortorder) FROM pg_enum WHERE enumtypid = t.oid), '')
  || ' base=' || CASE WHEN t.typtype = 'd' THEN format_type(t.typbasetype, t.typtypmod) || ' notnull=' || t.typnotnull || ' default=' || coalesce(t.typdefault, '') ELSE '' END
  || ' checks=' || coalesce((SELECT string_agg(conname || ' ' || pg_get_constraintdef(oid), ',' ORDER BY conname) FROM pg_constraint WHERE contypid = t.oid), '')
  || ' attrs=' || coalesce((SELECT string_agg(attname || ' ' || format_type(atttypid, atttypmod), ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = t.typrelid AND attnum > 0), '')
  || ' range=' || coalesce((SELECT format_type(rngsubtype, NULL) || ' ' || rngsubdiff || ' ' || rngmultitypid::regtype FROM pg_range WHERE rngtypid = t.oid), '')
FROM pg_type t JOIN ns ON ns.oid = t.typnamespace
WHERE (t.typtype IN ('e', 'd', 'r') OR (t.typtype = 'c' AND (SELECT relkind FROM pg_class WHERE oid = t.typrelid) = 'c'))
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e')
UNION ALL
SELECT 'routine ' || p.oid::regprocedure || ' owner=' || p.proowner::regrole || ' acl=' || pg_temp.acl_text(p.proacl) || ' def='
  || CASE WHEN p.prokind = 'a'
       THEN (SELECT aggtransfn || ' ' || format_type(aggtranstype, NULL) || ' ' || coalesce(agginitval, '-') FROM pg_aggregate WHERE aggfnoid = p.oid)
       ELSE replace(pg_get_functiondef(p.oid), E'\n', ' ') END
FROM pg_proc p JOIN ns ON ns.oid = p.pronamespace
WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype IN ('e', 'i'))
UNION ALL
SELECT 'sequence ' || schemaname || '.' || sequencename || ' ' || data_type || ' start=' || start_value || ' min=' || min_value || ' max=' || max_value
  || ' inc=' || increment_by || ' cycle=' || cycle || ' cache=' || cache_size || ' last=' || coalesce(last_value::text, 'never called')
FROM pg_sequences
UNION ALL
SELECT 'relation ' || c.oid::regclass || ' kind=' || c.relkind::text || ' owner=' || c.relowner::regrole || ' acl=' || pg_temp.acl_text(c.relacl)
  || ' options=' || coalesce(c.reloptions::text, '')
  || ' rls=' || c.relrowsecurity || ' force=' || c.relforcerowsecurity
  || ' view=' || CASE WHEN c.relkind IN ('v', 'm') THEN replace(pg_get_viewdef(c.oid), E'\n', ' ') ELSE '' END
FROM pg_class c JOIN ns ON ns.oid = c.relnamespace WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S')
UNION ALL
SELECT 'column ' || c.oid::regclass || '.' || a.attname || ' #' || a.attnum || ' ' || format_type(a.atttypid, a.atttypmod) || ' notnull=' || a.attnotnull
  || ' identity=' || a.attidentity::text || ' generated=' || a.attgenerated::text || ' default=' || coalesce(pg_get_expr(d.adbin, d.adrelid), '')
  || ' acl=' || pg_temp.acl_text(a.attacl)
FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN ns ON ns.oid = c.relnamespace
LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
WHERE c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped
UNION ALL
SELECT 'constraint ' || con.conrelid::regclass || ' ' || con.conname || ' ' || pg_get_constraintdef(con.oid) || ' validated=' || con.convalidated
FROM pg_constraint con JOIN ns ON ns.oid = con.connamespace WHERE con.conrelid <> 0
UNION ALL
SELECT 'index ' || pg_get_indexdef(ix.indexrelid) || ' valid=' || ix.indisvalid
FROM pg_index ix JOIN pg_class c ON c.oid = ix.indrelid JOIN ns ON ns.oid = c.relnamespace
UNION ALL
SELECT 'trigger ' || pg_get_triggerdef(t.oid) || ' enabled=' || t.tgenabled::text
FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN ns ON ns.oid = c.relnamespace WHERE NOT t.tgisinternal
UNION ALL
SELECT 'policy ' || schemaname || '.' || tablename || '.' || policyname || ' ' || permissive || ' ' || cmd || ' to=' || roles::text
  || ' using=' || coalesce(qual, '') || ' check=' || coalesce(with_check, '')
FROM pg_policies
ORDER BY 1;
