package clickhouse

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// introspect reads system.tables for database and returns the entities it
// contains, with dependency edges resolved.
func introspect(ctx context.Context, conn driver.Conn, database string) ([]*entity, error) {
	rows, err := conn.Query(ctx, `
		SELECT
			name,
			engine,
			engine_full,
			create_table_query,
			sorting_key,
			dependencies_database,
			dependencies_table,
			toString(uuid)
		FROM system.tables
		WHERE database = $1
		ORDER BY name`, database)
	if err != nil {
		return nil, fmt.Errorf("query system.tables: %w", err)
	}
	defer rows.Close()

	byName := map[string]*entity{}
	var order []*entity

	// dependencies_database/dependencies_table list the entities that
	// DEPEND ON the current row (e.g. materialized views reading from
	// it) -- the reverse of what we need. Collect the raw rows first and
	// apply the (reversed) edges once every entity is known.
	type dependents struct {
		databases []string
		tables    []string
	}
	rawDependents := map[string]dependents{}

	for rows.Next() {
		e := &entity{Database: database}
		var depDatabases, depTables []string

		if err := rows.Scan(&e.Name, &e.Engine, &e.EngineFull, &e.CreateQuery, &e.SortingKey, &depDatabases, &depTables, &e.UUID); err != nil {
			return nil, fmt.Errorf("scan system.tables row: %w", err)
		}

		if e.isInternal() {
			continue // internal storage for an implicit-target MV; the MV's own data dump covers it
		}

		if e.Engine == "MaterializedView" {
			if m := mvToClauseRe.FindStringSubmatch(mvHeader(e.CreateQuery)); m != nil {
				e.MVTarget = resolveQualifiedName(e.Database, m[1], m[2])
			}
		}

		rawDependents[e.Name] = dependents{databases: depDatabases, tables: depTables}
		byName[e.Name] = e
		order = append(order, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate system.tables: %w", err)
	}

	for name, dep := range rawDependents {
		for i, depTableName := range dep.tables {
			if i < len(dep.databases) && dep.databases[i] != database {
				continue // dependent lives in another database; out of scope for this dump
			}
			if depEntity, ok := byName[depTableName]; ok {
				depEntity.addDependency(name)
			}
		}
	}

	// system.tables only tracks materialized-view-reads-table
	// dependencies, and only in that one direction. Plain Views and a
	// materialized view's TO-target aren't tracked at all, so extract
	// those directly from the DDL as well.
	for _, e := range order {
		for _, dep := range extraDependencies(e) {
			if _, ok := byName[dep]; ok {
				e.addDependency(dep)
			}
		}
	}

	return order, nil
}

var (
	distributedEngineRe = regexp.MustCompile(`(?i)Distributed\(\s*'[^']*'\s*,\s*'([^']*)'\s*,\s*'([^']*)'`)
	dictSourceTableRe   = regexp.MustCompile(`(?i)TABLE\s+'([^']+)'`)
	dictSourceDBRe      = regexp.MustCompile(`(?i)\bDB\s+'([^']+)'`)

	mvToClauseRe  = regexp.MustCompile("(?i)\\bTO\\s+(`[^`]+`|\\w+)(?:\\.(`[^`]+`|\\w+))?")
	fromJoinRefRe = regexp.MustCompile("(?i)\\b(?:FROM|JOIN)\\s+(`[^`]+`|\\w+)(?:\\.(`[^`]+`|\\w+))?")
	asSelectRe    = regexp.MustCompile(`(?i)\bAS\s+SELECT\b`)
)

// extraDependencies extracts dependency table names that system.tables'
// dependencies_table column doesn't capture: the target table of a
// Distributed engine, the ClickHouse source table of a Dictionary, the
// TO-target of a materialized view, and the FROM/JOIN sources of any
// View or MaterializedView's SELECT.
func extraDependencies(e *entity) []string {
	var deps []string

	switch e.Engine {
	case "Distributed":
		if m := distributedEngineRe.FindStringSubmatch(e.EngineFull); len(m) == 3 && m[1] == e.Database {
			deps = append(deps, m[2])
		}
	case "Dictionary":
		if tm := dictSourceTableRe.FindStringSubmatch(e.CreateQuery); tm != nil {
			if dm := dictSourceDBRe.FindStringSubmatch(e.CreateQuery); dm == nil || dm[1] == e.Database {
				deps = append(deps, tm[1])
			}
		}
	case "MaterializedView":
		if e.MVTarget != "" {
			deps = append(deps, e.MVTarget)
		}
		deps = append(deps, selectSourceRefs(e)...)
	case "View":
		deps = append(deps, selectSourceRefs(e)...)
	}

	return deps
}

// mvHeader returns the portion of a materialized view's CREATE statement
// before "AS SELECT", i.e. everything up to and including any TO-target --
// searching the full statement for "TO" risks matching table/function names
// inside the SELECT body instead.
func mvHeader(createQuery string) string {
	if loc := asSelectRe.FindStringIndex(createQuery); loc != nil {
		return createQuery[:loc[0]]
	}
	return createQuery
}

// selectSourceRefs extracts table names referenced by FROM/JOIN clauses in
// the SELECT portion of a View/MaterializedView's DDL.
func selectSourceRefs(e *entity) []string {
	body := e.CreateQuery
	if loc := asSelectRe.FindStringIndex(body); loc != nil {
		body = body[loc[0]:]
	}

	var deps []string
	for _, m := range fromJoinRefRe.FindAllStringSubmatch(body, -1) {
		deps = append(deps, resolveQualifiedName(e.Database, m[1], m[2]))
	}
	return deps
}

// resolveQualifiedName interprets a possibly db-qualified identifier match
// (first, second) captured from DDL text, returning the table name if it
// belongs to database, or "" otherwise.
func resolveQualifiedName(database, first, second string) string {
	first = unquoteIdent(first)
	if second != "" {
		db := first
		table := unquoteIdent(second)
		if db != database {
			return ""
		}
		return table
	}
	return first
}

func unquoteIdent(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '`' && s[len(s)-1] == '`' {
		return strings.ReplaceAll(s[1:len(s)-1], "``", "`")
	}
	return s
}
