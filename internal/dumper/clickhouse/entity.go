package clickhouse

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// entity is one dumpable object in a ClickHouse database: a table, view,
// materialized view, dictionary, or distributed/other special table.
type entity struct {
	Database    string
	Name        string
	Engine      string
	EngineFull  string
	CreateQuery string

	// SortingKey is the table's ORDER BY expression list, as reported by
	// system.tables.sorting_key (e.g. "id" or "toDate(created_at), id").
	// Empty for engines with no sorting key (Log-family, etc.) or an
	// explicit ORDER BY tuple(). Used to paginate large tables' data by
	// key range instead of streaming the whole result set in one query.
	SortingKey string

	// UUID is the table's, or nilUUID in a database of the old kind.
	UUID string

	// MVTarget is the explicit TO-target table name for a
	// MaterializedView, or "" if it uses an implicit internal target.
	MVTarget string

	// dependsOn holds the names (within the same database) of entities
	// that must be created before this one.
	dependsOn map[string]struct{}
}

func (e *entity) addDependency(name string) {
	if name == "" || name == e.Name {
		return
	}
	if e.dependsOn == nil {
		e.dependsOn = map[string]struct{}{}
	}
	e.dependsOn[name] = struct{}{}
}

// isDictionary reports whether this entity is an external dictionary,
// which requires DROP DICTIONARY rather than DROP TABLE.
func (e *entity) isDictionary() bool {
	return e.Engine == "Dictionary"
}

// isView reports whether this entity is a plain (non-materialized) view,
// which has no storage of its own.
func (e *entity) isView() bool {
	return e.Engine == "View"
}

// hasData reports whether this entity's data should be dumped. Plain Views
// have no storage of their own; Distributed/Dictionary/streaming engines
// source their data from elsewhere and dumping them would duplicate or
// misrepresent it. A MaterializedView with an explicit TO-target shares
// storage with that target table, which is dumped separately -- dumping
// the view's data too would insert every row twice on replay.
func (e *entity) hasData() bool {
	switch e.Engine {
	case "View", "Distributed", "Dictionary", "Merge", "Buffer", "LiveView", "WindowView", "GenerateRandom", "Null":
		return false
	}
	if e.Engine == "MaterializedView" && e.MVTarget != "" {
		return false
	}
	if strings.Contains(e.Engine, "Kafka") || strings.Contains(e.Engine, "RabbitMQ") || strings.Contains(e.Engine, "NATS") || strings.Contains(e.Engine, "S3Queue") {
		return false
	}
	return true
}

// isInternal reports whether this entity is a ClickHouse-managed internal
// storage table for an implicit-target materialized view (".inner.<uuid>"
// / ".inner_id.<uuid>"). These are recreated fresh (with a new UUID, no
// longer matching this table's name) whenever the owning materialized
// view's CREATE statement runs, so dumping them standalone would only
// produce an orphaned table on replay -- the MV's own data dump covers it.
func (e *entity) isInternal() bool {
	return strings.HasPrefix(e.Name, ".inner_id.") || strings.HasPrefix(e.Name, ".inner.")
}

func (e *entity) qualifiedName() string {
	return e.Database + "." + e.Name
}

// mvTargetSet returns the set of table names that are the explicit
// TO-target of some materialized view among entities.
func mvTargetSet(entities []*entity) map[string]bool {
	targets := map[string]bool{}
	for _, e := range entities {
		if e.Engine == "MaterializedView" && e.MVTarget != "" {
			targets[e.MVTarget] = true
		}
	}
	return targets
}

// rebuiltByViews lists, for a dump taken with --rebuild-mv-data, every
// entity whose data is being left out, each with the reason, as one line
// for the operator. Leaving data out of a backup is never done silently:
// whatever such a table holds that its source tables no longer do cannot
// be rebuilt, and is not in the dump (bug 0013).
func rebuiltByViews(entities []*entity) []string {
	feeders := map[string][]string{} // target table -> views that write to it
	for _, e := range entities {
		if e.Engine == "MaterializedView" && e.MVTarget != "" {
			feeders[e.MVTarget] = append(feeders[e.MVTarget], e.Name)
		}
	}
	mvTargets := mvTargetSet(entities)

	var lines []string
	for _, e := range entities {
		if !e.hasData() || shouldDumpData(e, false, mvTargets) {
			continue
		}
		if e.Engine == "MaterializedView" {
			lines = append(lines, fmt.Sprintf("%s.%s: data not dumped (--rebuild-mv-data: the materialized view rebuilds it on restore)", e.Database, e.Name))
			continue
		}
		views := feeders[e.Name]
		sort.Strings(views)
		lines = append(lines, fmt.Sprintf("%s.%s: data not dumped (--rebuild-mv-data: filled on restore by materialized view %s)",
			e.Database, e.Name, strings.Join(views, ", ")))
	}
	return lines
}

// warnRebuiltByViews prints rebuiltByViews's lines when the dump leaves
// that data out.
func warnRebuiltByViews(w io.Writer, entities []*entity, dumpMVData bool) {
	if dumpMVData {
		return
	}
	lines := rebuiltByViews(entities)
	if len(lines) == 0 {
		return
	}
	fmt.Fprintln(w) // the caller's progress line is still open
	for _, line := range lines {
		fmt.Fprintf(w, "  %s\n", line)
	}
}

// shouldDumpData decides whether e's data should be written as INSERT
// statements, given the --dump-mv-data setting and which tables are
// materialized-view targets.
//
// When dumpMVData is false (--rebuild-mv-data), no materialized view's own data
// is dumped, and neither is the data of any table that's an explicit
// TO-target of one -- both are left to be repopulated live by the MV's
// trigger when its source table's data is (re)inserted during replay. That
// only produces correct results if every CREATE statement in the dump
// runs before any INSERT does, which is why the caller must also emit
// schema and data in two separate passes when dumpMVData is false.
func shouldDumpData(e *entity, dumpMVData bool, mvTargets map[string]bool) bool {
	if !e.hasData() {
		return false
	}
	if e.Engine == "MaterializedView" {
		return dumpMVData
	}
	if mvTargets[e.Name] && !dumpMVData {
		return false
	}
	return true
}
