package postgres

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// The sections of a schema file. `dbdr restore` runs pre-data, loads
// the rows, then runs the rest, so that rows are loaded into tables
// that have no foreign keys to check and no triggers to fire, and
// indexes are built once (issue #24). Each section starts at a line
// "-- dbdr:section <name>". The statements before the first one create
// the database.
const (
	sectionPreData  = "pre-data"
	sectionPostData = "post-data"
	sectionOwners   = "owners"
	sectionGrants   = "grants"
)

// emptySearchPath empties search_path for the rest of the snapshot
// transaction and returns a function that puts it back.
//
// The catalog functions a schema dump calls (format_type, pg_get_expr,
// pg_get_viewdef, pg_get_functiondef, ...) leave a schema name off any
// object the session's search_path would find. With an empty path they
// write every name outside pg_catalog in full, so the file means the
// same thing whatever search_path the role that restores it has.
func emptySearchPath(ctx context.Context, conn *pgx.Conn) (restore func(), err error) {
	var old string
	if err := conn.QueryRow(ctx, "SELECT current_setting('search_path')").Scan(&old); err != nil {
		return nil, fmt.Errorf("read search_path: %w", err)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_catalog.set_config('search_path', '', true)"); err != nil {
		return nil, fmt.Errorf("empty search_path: %w", err)
	}
	return func() {
		// Best effort: if the transaction has failed there is nothing
		// left to read through it anyway.
		_, _ = conn.Exec(ctx, "SELECT pg_catalog.set_config('search_path', $1, true)", old)
	}, nil
}

// schemaContents is everything a schema file is written from.
type schemaContents struct {
	entities   []*entity
	schemas    []pgSchema
	extensions []pgExtension
	items      []*schemaItem // types, routines, sequences, tables, views: in creation order
	itemCycle  []string
	fkCycle    []string
	triggers   []trigger
	rls        []rowSecurity
	policies   []policy
	owners     []ownedObject
	grants     []grant
	identity   []identitySeq
	missing    []leftOut
}

// ordered returns the tables, views and sequences in creation order.
func (c *schemaContents) ordered() []*entity {
	var out []*entity
	for _, it := range c.items {
		if it.Entity != nil {
			out = append(out, it.Entity)
		}
	}
	return out
}

func relationItem(e *entity) *schemaItem {
	it := &schemaItem{ID: relationID(e.key()), Rank: rankRelation, Label: entityLabel(e), Name: e.qualifiedName(), Create: createStatement(e), Entity: e}
	switch e.Kind {
	case kindSequence:
		it.Rank = rankSequence
		it.Drop = "DROP SEQUENCE IF EXISTS " + e.qualifiedName()
	case kindTable:
		it.Drop = "DROP TABLE IF EXISTS " + e.qualifiedName()
	}
	// A view or materialized view is dropped by writeDropPreamble.
	return it
}

// readSchemaContents reads, through conn, everything the schema file of
// cfg.Database is written from.
func readSchemaContents(ctx context.Context, conn *pgx.Conn, cfg *config.Config) (*schemaContents, error) {
	c := &schemaContents{}
	var err error
	if c.entities, err = introspect(ctx, conn); err != nil {
		return nil, err
	}
	seqs, err := introspectStandaloneSequences(ctx, conn)
	if err != nil {
		return nil, err
	}
	c.entities = append(c.entities, seqs...)
	if c.entities, err = applyTableFilter(c.entities, cfg, true); err != nil {
		return nil, err
	}
	inFile := make(map[string]bool, len(c.entities))
	for _, e := range c.entities {
		inFile[e.key()] = true
	}

	if c.missing, err = introspectLeftOut(ctx, conn); err != nil {
		return nil, err
	}
	if c.schemas, err = introspectSchemas(ctx, conn); err != nil {
		return nil, err
	}
	if c.extensions, err = introspectExtensions(ctx, conn); err != nil {
		return nil, err
	}
	types, err := introspectTypes(ctx, conn)
	if err != nil {
		return nil, err
	}
	routines, err := introspectRoutines(ctx, conn)
	if err != nil {
		return nil, err
	}
	deps, err := introspectItemDeps(ctx, conn)
	if err != nil {
		return nil, err
	}

	items := append(types, routines...)
	for _, e := range c.entities {
		it := relationItem(e)
		items = append(items, it)
		for dep := range e.createDeps {
			if deps[it.ID] == nil {
				deps[it.ID] = map[string]bool{}
			}
			deps[it.ID][relationID(dep)] = true
		}
	}
	c.items, c.itemCycle = orderItems(items, deps)
	_, c.fkCycle = topoSort(c.entities)

	triggers, err := introspectTriggers(ctx, conn)
	if err != nil {
		return nil, err
	}
	for _, t := range triggers {
		if inFile[t.Table.key()] {
			c.triggers = append(c.triggers, t)
		}
	}
	rls, policies, err := introspectRowSecurity(ctx, conn)
	if err != nil {
		return nil, err
	}
	for _, r := range rls {
		if inFile[r.Table.key()] {
			c.rls = append(c.rls, r)
		}
	}
	for _, p := range policies {
		if inFile[p.Table.key()] {
			c.policies = append(c.policies, p)
		}
	}

	owners, err := introspectOwners(ctx, conn)
	if err != nil {
		return nil, err
	}
	for _, s := range c.schemas {
		// "public" is in every database, with an owner a restore has
		// no reason to set and may not be allowed to.
		if s.Name == "public" && s.OwnerIsDefault {
			continue
		}
		c.owners = append(c.owners, ownedObject{Kind: "SCHEMA", Name: s.Name, Owner: s.Owner})
	}
	for _, o := range owners {
		if !o.isRelation() || inFile[tablekey.Postgres(o.Schema, o.Name)] {
			c.owners = append(c.owners, o)
		}
	}
	grants, err := introspectGrants(ctx, conn)
	if err != nil {
		return nil, err
	}
	for _, g := range grants {
		if !g.Object.isRelation() || inFile[tablekey.Postgres(g.Object.Schema, g.Object.Name)] {
			c.grants = append(c.grants, g)
		}
	}

	// GENERATED ... AS IDENTITY columns get their backing sequence
	// created by CREATE TABLE itself, and COPY does not advance it, so
	// its counter is restored with a setval(). Only for the tables this
	// file creates: a setval() for a table left out by a table filter
	// would name a sequence the restore never made.
	idSeqs, err := introspectIdentitySequences(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("introspect identity sequences: %w", err)
	}
	for _, s := range idSeqs {
		if inFile[s.TableKey] {
			c.identity = append(c.identity, s)
		}
	}
	return c, nil
}

// roles returns, per section, the roles the section's statements name,
// each once and in order.
func (c *schemaContents) roles() map[string][]string {
	out := map[string][]string{}
	seen := map[string]bool{}
	add := func(section, role string) {
		if role == "" || seen[section+"\x00"+role] {
			return
		}
		seen[section+"\x00"+role] = true
		out[section] = append(out[section], role)
	}
	for _, p := range c.policies {
		for _, r := range p.Roles {
			add(sectionPostData, r)
		}
	}
	for _, o := range c.owners {
		add(sectionOwners, o.Owner)
	}
	for _, g := range c.grants {
		if g.Column == "" {
			add(sectionGrants, g.Object.Owner)
		}
		add(sectionGrants, g.Grantee)
	}
	for _, roles := range out {
		sort.Strings(roles)
	}
	return out
}

func banner(w io.Writer, lines ...string) {
	fmt.Fprintf(w, "-- ----------------------------\n")
	for _, l := range lines {
		fmt.Fprintf(w, "-- %s\n", safe.Line(l))
	}
	fmt.Fprintf(w, "-- ----------------------------\n")
}

// block writes a titled run of statements; nothing if there are none.
func block(w io.Writer, title string, stmts []string) {
	if len(stmts) == 0 {
		return
	}
	banner(w, title)
	for _, s := range stmts {
		fmt.Fprintf(w, "%s;\n", s)
	}
	fmt.Fprintln(w)
}

func (d *Dumper) dumpSchema(ctx context.Context, w io.Writer, cfg *config.Config) error {
	conn, err := d.snapshot(ctx, cfg.Database)
	if err != nil {
		return err
	}
	restorePath, err := emptySearchPath(ctx, conn)
	if err != nil {
		return fmt.Errorf("postgres: database %q: %w", cfg.Database, err)
	}
	defer restorePath()

	c, err := readSchemaContents(ctx, conn, cfg)
	if err != nil {
		return fmt.Errorf("postgres: introspect database %q: %w", cfg.Database, err)
	}

	// What the database has and this file will not: said on the
	// terminal and in the file's header, by name, and with
	// --strict-schema an error before anything is written (issue #39).
	if cfg.StrictSchema {
		if err := leftOutError(cfg.Database, c.missing); err != nil {
			return err
		}
	}

	fmt.Fprintf(w, "-- dbdr: Postgres dump of database %q\n", cfg.Database)
	fmt.Fprintf(w, "-- generated: %s\n", time.Now().Format(time.RFC3339))
	fmt.Fprintf(w, "-- entities: %d\n", len(c.entities))
	if len(c.missing) > 0 {
		fmt.Fprintf(safe.Stderr, "note: database %q has objects this schema dump does not write (--strict-schema makes this an error):\n", cfg.Database)
		fmt.Fprintf(w, "--\n-- NOT IN THIS FILE: the source database has these objects, and dbdr does\n")
		fmt.Fprintf(w, "-- not dump them. Recreate them yourself (pg_dump --schema-only writes them).\n")
		for _, line := range leftOutLines(c.missing) {
			cfg.Report.AddLeftOut(cfg.Database, line)
			fmt.Fprintf(safe.Stderr, "  %s\n", line)
			fmt.Fprintf(w, "--   %s\n", safe.Line(line))
		}
		fmt.Fprintf(w, "--\n")
	}

	// The roles the file names. Roles belong to the server, not to a
	// database, and no dump creates them; `dbdr restore` reads these
	// lines and checks that each role exists before it changes anything.
	roles := c.roles()
	for _, section := range []string{sectionPostData, sectionOwners, sectionGrants} {
		for _, r := range roles[section] {
			fmt.Fprintf(w, "-- dbdr:role %s %s\n", section, quoteIdent(safe.Line(r)))
		}
	}

	// Postgres has no CREATE DATABASE IF NOT EXISTS -- Exec() special-cases
	// this statement (creating the database via the maintenance connection
	// and treating "already exists" as success) to stay idempotent like
	// the other backends despite the raw SQL text differing. See Exec.
	fmt.Fprintf(w, "-- note: Postgres has no CREATE DATABASE IF NOT EXISTS; dbdr restore\n")
	fmt.Fprintf(w, "-- makes this idempotent on its own (see README), but replaying this file\n")
	fmt.Fprintf(w, "-- with a different SQL client against an existing database will error here.\n")
	fmt.Fprintln(w)
	fmt.Fprintf(w, "CREATE DATABASE %s;\n\n", quoteIdent(cfg.Database))

	ordered := c.ordered()

	// ---- pre-data: what has to exist before a row can be loaded ----
	fmt.Fprintf(w, "-- dbdr:section %s\n", sectionPreData)
	// Every name in this file is written in full (see emptySearchPath),
	// so the file is applied with an empty search_path too: a name can
	// then only mean the object it was dumped as. Function bodies are
	// not checked when the function is created; a body may mention a
	// table that is created further down.
	fmt.Fprintf(w, "SELECT pg_catalog.set_config('search_path', '', false);\n")
	fmt.Fprintf(w, "SET standard_conforming_strings = on;\n")
	fmt.Fprintf(w, "SET check_function_bodies = false;\n\n")

	var schemaStmts []string
	for _, s := range c.schemas {
		if s.Name != "public" {
			schemaStmts = append(schemaStmts, "CREATE SCHEMA IF NOT EXISTS "+quoteIdent(s.Name))
		}
	}
	block(w, "Schemas", schemaStmts)

	var extStmts []string
	for _, e := range c.extensions {
		extStmts = append(extStmts, extensionStatement(e))
	}
	block(w, "Extensions", extStmts)

	if len(c.items) == 0 {
		fmt.Fprintf(w, "-- database %q has no tables, views, materialized views, types or functions\n\n", cfg.Database)
	}
	if len(c.fkCycle) > 0 {
		// A cycle does not stop the file from being applied, nor the
		// rows from being loaded when schema and data are restored in
		// one run: the foreign keys are in the post-data section. A
		// data-only load into a database that already has them is
		// checked against them row by row, and can be refused.
		note := fmt.Sprintf("foreign-key cycle among: %v (restore the schema and the data in one run: the foreign keys are added after the rows. A data-only load into tables that already have them can be refused by those foreign keys)", c.fkCycle)
		fmt.Fprintf(w, "-- note: %s\n\n", safe.Line(note))
		fmt.Fprintf(safe.Stderr, "note: %s\n", note)
	}
	if len(c.itemCycle) > 0 {
		note := fmt.Sprintf("these objects need each other to exist first, and are written in name order: %v. If the file does not apply, create them by hand", c.itemCycle)
		fmt.Fprintf(w, "-- note: %s\n\n", safe.Line(note))
		fmt.Fprintf(safe.Stderr, "note: %s\n", note)
	}

	fmt.Fprintf(w, "-- note: materialized views are created WITH NO DATA and populated by\n")
	fmt.Fprintf(w, "-- `dbdr restore`'s Finalize step after base table data is loaded --\n")
	fmt.Fprintf(w, "-- Postgres has no live-trigger repopulation the way ClickHouse does, and\n")
	fmt.Fprintf(w, "-- COPY is rejected against a materialized view (see README).\n\n")

	if cfg.AddDropStatement {
		writeDropPreamble(w, ordered)
		// Everything else, last created first, so that nothing is
		// dropped while something that needs it is still there.
		var drops []string
		for i := len(c.items) - 1; i >= 0; i-- {
			if c.items[i].Drop != "" {
				drops = append(drops, c.items[i].Drop)
			}
		}
		block(w, "Drop what this file creates, last created first", drops)
	}

	for _, it := range c.items {
		banner(w, it.Label+": "+it.Name)
		fmt.Fprintf(w, "%s;\n\n", it.Create)
	}

	// Partitions and inheritance children are created above as complete
	// tables of their own; here each goes back under its parent, so the
	// restored database is partitioned as the source was (bug 0016).
	block(w, "Attach partitions and inheritance children to their parents", attachStatements(ordered))

	// ALTER SEQUENCE ... OWNED BY needs the owning table to already exist
	// (the opposite ordering requirement from the sequence's own CREATE,
	// which must precede the table for its DEFAULT nextval() to resolve)
	// -- see ownedByStatement.
	var ownedBy []string
	for _, e := range ordered {
		if e.Kind == kindSequence && !e.standalone() {
			ownedBy = append(ownedBy, ownedByStatement(e))
		}
	}
	block(w, "Link sequences to their owning column (needs the table to already exist)", ownedBy)

	var setvals []string
	for _, s := range c.identity {
		setvals = append(setvals, fmt.Sprintf("SELECT pg_catalog.setval(%s, %d, true)", quoteLiteral(s.SeqName), s.LastValue))
	}
	block(w, "Restore identity column sequence counters (COPY doesn't advance them)", setvals)

	// The rows are loaded by the same session, with the search_path the
	// restoring role has: a default or a generated column may call a
	// function whose body counts on it.
	fmt.Fprintf(w, "RESET search_path;\n\n")

	// ---- post-data: what is better, or only possible, once the rows are in ----
	fmt.Fprintf(w, "-- dbdr:section %s\n", sectionPostData)
	fmt.Fprintf(w, "SET standard_conforming_strings = on;\n")
	fmt.Fprintf(w, "SELECT pg_catalog.set_config('search_path', '', false);\n\n")

	block(w, "Indexes (built once, after the rows are loaded)", indexStatements(ordered))

	var notValid []string
	for _, it := range c.items {
		notValid = append(notValid, it.NotValid...)
	}
	block(w, "Constraints that are not valid (the rows were never checked against them)", append(notValid, notValidStatements(ordered)...))

	// Foreign keys go in once every table exists, every partition is
	// attached and the rows are loaded, so neither the order of the
	// tables nor a cycle among them decides whether the file can be
	// applied or the rows loaded (bug 0018, issue #24). A foreign key
	// on a partitioned table reaches its partitions from here.
	block(w, "Foreign keys", foreignKeyStatements(ordered))

	// A trigger that does not exist yet cannot fire for a loaded row.
	var trigStmts []string
	for _, t := range c.triggers {
		trigStmts = append(trigStmts, triggerStatements(t)...)
	}
	block(w, "Triggers", trigStmts)

	var rlsStmts []string
	for _, p := range c.policies {
		rlsStmts = append(rlsStmts, policyStatement(p))
	}
	for _, r := range c.rls {
		rlsStmts = append(rlsStmts, rowSecurityStatements(r)...)
	}
	block(w, "Row-level security", rlsStmts)
	fmt.Fprintf(w, "RESET search_path;\n\n")

	// ---- owners, then grants: last, so that the role that restores
	// keeps the rights it needs until everything else is done ----
	fmt.Fprintf(w, "-- dbdr:section %s\n", sectionOwners)
	var ownerStmts []string
	for _, o := range c.owners {
		ownerStmts = append(ownerStmts, ownerStatement(o))
	}
	block(w, "Owners (dbdr restore --no-owner leaves these out)", ownerStmts)

	fmt.Fprintf(w, "-- dbdr:section %s\n", sectionGrants)
	block(w, "Privileges (dbdr restore --no-privileges leaves these out)", grantStatements(c.grants))

	return nil
}
