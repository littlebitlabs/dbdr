package dumper

import (
	"context"

	"github.com/littlebitlabs/dbdr/internal/config"
)

// TableRef names one table that a native archive holds data for.
type TableRef struct {
	Database string
	Table    string
}

// RowChecker is implemented by a backend that can tell whether a
// destination table already holds rows. `dbdr restore` asks before it
// loads a native archive: loading into a table that is not empty adds to
// it, and doing so by accident doubles the data without any error
// (bug 0015).
type RowChecker interface {
	// HasRows reports whether database.table holds at least one row.
	HasRows(ctx context.Context, cfg *config.Config, database, table string) (bool, error)
}

// LoadGuard is implemented by a backend that has to prepare the
// destination for a native load and undo that afterwards. ClickHouse
// uses it to keep a materialized view from firing while the data it
// would produce is itself being loaded from the archive (bug 0013).
type LoadGuard interface {
	// BeforeLoad is called once, before the first table of the archive
	// is loaded. tables are the archive's entries. The returned after
	// function is called once the load has ended, whether it succeeded or
	// not, with a context that is still usable if the load's was
	// cancelled. after may be nil when there is nothing to undo.
	BeforeLoad(ctx context.Context, cfg *config.Config, tables []TableRef) (after func(context.Context) error, err error)
}

// TableProfiler is implemented by a backend that can say which server
// it is connected to and profile a table there: its row count and,
// when asked, a checksum of its content. A dump uses it for the
// manifest (--manifest-checksums) and `dbdr verify` to compare a
// restored database with one (issue #21).
//
// table is spelled as the manifest spells it: "table" on ClickHouse,
// "schema.table" on Postgres. Two tables with the same rows have the
// same checksum on the same engine, whatever the order of the rows; a
// checksum says nothing across engines.
type TableProfiler interface {
	ServerVersion(ctx context.Context) (string, error)
	ProfileTable(ctx context.Context, cfg *config.Config, database, table string, checksum bool) (rows int64, sum string, err error)
}

// RoleChecker is implemented by a backend whose schema files name
// server-wide roles that no dump creates (PostgreSQL). A restore asks it
// before it changes anything.
type RoleChecker interface {
	// CheckRoles returns the roles of roles the server does not have,
	// and the roles of owners that exist but that the login could not
	// make the owner of an object.
	CheckRoles(ctx context.Context, roles, owners []string) (missing, notMember []string, err error)
}
