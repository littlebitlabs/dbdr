package dumper

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
)

// TableRef names one table that a native archive holds data for.
type TableRef struct {
	Database string
	Table    string
}

// RowChecker is implemented by a backend that can tell whether a
// destination table already holds rows. `dbdr restore` asks before it
// loads data: loading into a table that is not empty adds to
// it, and doing so by accident doubles the data without any error
// (bug 0015).
type RowChecker interface {
	// HasRows reports whether database.table holds at least one row.
	// The error is a *NotReadable if the login may not look.
	HasRows(ctx context.Context, cfg *config.Config, database, table string) (bool, error)
	// Writing says which of tables something else is writing to, or is about
	// to empty, a sentence for each: rows that are not committed do not count
	// for HasRows, and are there a moment later (bug 0034). It is asked first,
	// because the look at a table can wait for what it finds. A table that
	// does not exist is passed over.
	Writing(ctx context.Context, cfg *config.Config, tables []TableRef) ([]string, error)
}

// NotReadable is the error of a login that may not read a table.
type NotReadable struct {
	Grant string // the statement that would let it
	Err   error
}

func (e *NotReadable) Error() string { return e.Err.Error() }
func (e *NotReadable) Unwrap() error { return e.Err }

// SessionEnder is implemented by a backend whose server can keep the session
// of a client that is gone, with its locks (PostgreSQL).
type SessionEnder interface {
	// EndSessions ends the sessions of a run, by its Config.SessionName, and
	// waits until they are gone.
	EndSessions(ctx context.Context, name string) error
}

// LoadGuard is implemented by a backend that has to prepare the
// destination for a native load and undo that afterwards. ClickHouse
// uses it to keep a materialized view from firing while the data it
// would produce is itself being loaded from the archive (bug 0013).
type LoadGuard interface {
	// PutBack undoes what a run that --resume goes on with, and that was
	// killed, had prepared. It is called before anything looks at the
	// tables.
	PutBack(ctx context.Context, cfg *config.Config) error
	// CheckLoad is called before anything is changed. It refuses a load
	// of tables that cannot be right at this destination, once the
	// statements of the schema file, if there is one, are applied. empty
	// says which tables have no rows in the archive. leaveOut are those
	// of them that are not to be loaded.
	CheckLoad(ctx context.Context, cfg *config.Config, statements []string, tables []TableRef, empty func(TableRef) bool) (leaveOut []TableRef, err error)
	// BeforeLoad is called once, before the first table of the archive
	// is loaded. tables are the archive's entries. The returned after
	// function is called once the load has ended, whether it succeeded or
	// not, with a context that is still usable if the load's was
	// cancelled. after may be nil when there is nothing to undo.
	BeforeLoad(ctx context.Context, cfg *config.Config, tables []TableRef) (after func(context.Context) error, err error)
}

// SchemaEditor is implemented by a backend that changes statements of a
// schema file if the same run loads rows after them. ClickHouse uses it to
// keep a view with a schedule from running as soon as it is created
// (bug 0025).
type SchemaEditor interface {
	BeforeRows(statement string) string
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
	// CheckRoles looks up the roles that roles names.
	CheckRoles(ctx context.Context, roles RolesNeeded) (RolesLacking, error)
}

// RolesNeeded are the roles that a restore names.
type RolesNeeded struct {
	All    []string // each one
	Owners []string // those of All that it would make the owner of something
	// Creators are those of All as which it would create something: the
	// owners of large objects.
	Creators []string
}

// RolesLacking is what is in the way.
type RolesLacking struct {
	Missing   []string // the server does not have them
	NotMember []string // owners and creators the login is not a member of
	// NotSet are creators the login is a member of, and may not become;
	// Grants are the statements that change that.
	NotSet, Grants []string
}

// Why says what is lacking, and what helps. It is "" if nothing is.
func (l *RolesLacking) Why() (why, help string) {
	var whys, helps []string
	if len(l.Missing) > 0 {
		whys = append(whys, "the server has no role "+someNames(l.Missing, ", "))
	}
	if len(l.NotMember) > 0 {
		whys = append(whys, "this login is neither a superuser nor a member of "+someNames(l.NotMember, ", ")+", so it cannot make them the owner of anything")
	}
	if len(whys) > 0 {
		helps = append(helps, "Roles belong to the server and no dump creates them: create them first, and make the login a member of the owners")
	}
	if len(l.NotSet) > 0 {
		whys = append(whys, "this login is a member of "+someNames(l.NotSet, ", ")+", but without the SET option, and a large object is created by its owner")
		helps = append(helps, "A role that may can give the login that option: "+someNames(l.Grants, "; "))
	}
	return strings.Join(whys, "; "), strings.Join(helps, ". ")
}

// someNames joins names, and only counts what is after the first 20.
func someNames(names []string, by string) string {
	const most = 20
	if len(names) <= most {
		return strings.Join(names, by)
	}
	return fmt.Sprintf("%s%sand %d more", strings.Join(names[:most], by), by, len(names)-most)
}

// LocaleChecker is implemented by a backend whose databases can compare
// text in different ways (PostgreSQL).
type LocaleChecker interface {
	// LocaleNote compares the source's locale, as the schema file has it,
	// with that of the database restored into, or of the one that would
	// be created. It is "" if they are the same.
	LocaleNote(ctx context.Context, database, source string) (string, error)
}

// Resumer is implemented by a backend whose restores can be resumed
// (issue #36).
type Resumer interface {
	// EmptyTable removes the rows an interrupted load left in a table.
	EmptyTable(ctx context.Context, cfg *config.Config, database, table string) error
	// AlreadyExists reports whether err says that what a statement was
	// to create is there already.
	AlreadyExists(err error) bool
	// SetsSession reports whether a statement of the schema file acts on
	// the session: it chooses the database, or a setting. A run that goes
	// on has to repeat it, though an earlier run has applied it.
	SetsSession(statement string) bool
	// ServerID identifies the server, whatever address it has.
	ServerID(ctx context.Context) (string, error)
}

// ExtensionTeller is implemented by a backend with extensions, whose
// objects are there before a restore gets to them (PostgreSQL).
type ExtensionTeller interface {
	// ExtensionOf returns the extension a table belongs to, or "".
	ExtensionOf(ctx context.Context, cfg *config.Config, database, table string) (string, error)
	// Refused reports whether err is the server's answer to a statement,
	// after which the next one can be sent.
	Refused(err error) bool
}

// LargeObjectStore is implemented by a backend whose databases have large
// objects (PostgreSQL; bug 0033). The functions that open the two entries of
// an archive (see package largeobject) can be called several times.
type LargeObjectStore interface {
	// CheckLargeObjects refuses if the number of an object in the list is
	// taken in database, by one that this restore did not load. Nothing is
	// taken in a database that is not there yet.
	CheckLargeObjects(ctx context.Context, cfg *config.Config, database string, list Opener) error
	// LoadLargeObjects creates the objects.
	LoadLargeObjects(ctx context.Context, cfg *config.Config, database string, list, data Opener) error
	// ProfileLargeObjects says what database has, and, if checksum is set,
	// their checksum. unread is how many of them the login may not read;
	// there is nothing to compare then.
	ProfileLargeObjects(ctx context.Context, cfg *config.Config, database string, checksum bool) (have LargeProfile, unread int64, err error)
}

// Opener opens an entry of an archive.
type Opener = func() (io.ReadCloser, error)

// LargeProfile is what ProfileLargeObjects finds.
type LargeProfile struct {
	Count, Bytes int64
	Checksum     string
}

// PartitionDropper is implemented by a backend whose increments hold
// partitions (issue #35).
type PartitionDropper interface {
	// MayDropPartitions refuses if the partitions of a table cannot be
	// replaced without a trace elsewhere. It is called after BeforeLoad
	// and before anything is loaded.
	MayDropPartitions(ctx context.Context, cfg *config.Config, tables []TableRef) error
	// DropPartitions removes partitions that the running restore has
	// loaded and an increment replaces.
	DropPartitions(ctx context.Context, cfg *config.Config, database, table string, ids []string) error
}
