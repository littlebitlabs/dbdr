package dumper

import (
	"context"
	"strconv"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

// Check statuses.
const (
	CheckOK   = "ok"
	CheckFail = "fail"
	// CheckNote is something --dry-run could not check, or that the
	// operator should know; it does not fail the dry run.
	CheckNote = "note"
)

// Check is one finding of a --dry-run (issue #29).
type Check struct {
	// Name is the kind of check: login, version, grants, disk, empty,
	// encrypt, decrypt.
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// DumpEstimate is what a dump of one database is expected to write.
type DumpEstimate struct {
	// DataBytes is the size of the selected tables' data as the server
	// reports it, uncompressed where the server knows that.
	DataBytes int64
	// SpoolBytes is the largest range a native dump would hold in its
	// spool file at one time.
	SpoolBytes int64
	// Tables is how many tables hold data to dump.
	Tables int
}

// RestorePlan is what a restore is about to do to one database.
type RestorePlan struct {
	Database string
	// Tables are the tables data would be loaded into, spelled as the
	// destination engine names them.
	Tables []string
	// Columns are those of each table in the files of a portable dump.
	Columns map[string][]schema.Column
	// AppliesSchema is true when the run would create the database's
	// objects (a --schema file is given).
	AppliesSchema bool
	// DataBytes is the uncompressed size of the data to load.
	DataBytes int64
	// Append is --append: tables that already hold rows are accepted.
	Append bool
	// DropsPartitions is true when increments replace partitions.
	DropsPartitions bool
	// SourceEngine and SourceVersion are the server the dump was taken
	// from, read from its manifest; empty if there is none.
	SourceEngine  string
	SourceVersion string

	// Roles is the roles the schema file names in the statements this
	// restore would run, and those of the large objects it would load;
	// OwnerRoles are the ones among them it would make an owner.
	Roles      []string
	OwnerRoles []string

	// LargeObjects opens the list of the large objects that would be
	// loaded; nil if there are none.
	LargeObjects Opener
}

// Preflighter is implemented by a backend that can check, without
// changing anything, whether a dump or a restore would be able to run.
type Preflighter interface {
	// PreflightDump checks a dump of cfg.Database.
	PreflightDump(ctx context.Context, cfg *config.Config) ([]Check, DumpEstimate, error)
	// PreflightRestore checks a restore into plan.Database.
	PreflightRestore(ctx context.Context, cfg *config.Config, plan RestorePlan) ([]Check, error)
}

// versionKey is the part of a server version that decides whether a
// dump can be restored: PostgreSQL's major ("17.10" -> 17), ClickHouse's
// year and month ("26.10.40.7" -> 26, 10).
func versionKey(engine config.DatabaseType, version string) ([]int, bool) {
	want := 1
	if engine == config.ClickHouse {
		want = 2
	}
	parts := strings.FieldsFunc(version, func(r rune) bool { return r < '0' || r > '9' })
	if len(parts) < want {
		return nil, false
	}
	key := make([]int, want)
	for i := range key {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			return nil, false
		}
		key[i] = n
	}
	return key, true
}

// VersionPairCheck says whether a dump taken from sourceEngine at
// sourceVersion can be restored into destEngine at destVersion.
//
// Between engines only the portable format applies, and it does not
// depend on either version. Within one engine, a destination older than
// the source is not supported: a newer server's schema and data can use
// what an older one does not know.
func VersionPairCheck(sourceEngine, sourceVersion string, destEngine config.DatabaseType, destVersion string) Check {
	c := Check{Name: "version"}
	switch {
	case sourceVersion == "" || sourceEngine == "":
		c.Status = CheckNote
		c.Detail = "destination is " + string(destEngine) + " " + destVersion + "; the source version is not known (no manifest beside the dump), so the pair was not checked"
	case sourceEngine != string(destEngine):
		c.Status = CheckOK
		c.Detail = "source " + sourceEngine + " " + sourceVersion + ", destination " + string(destEngine) + " " + destVersion + ": the portable format does not depend on either version"
	default:
		src, ok1 := versionKey(destEngine, sourceVersion)
		dst, ok2 := versionKey(destEngine, destVersion)
		if !ok1 || !ok2 {
			c.Status = CheckNote
			c.Detail = "source " + sourceVersion + ", destination " + destVersion + ": versions not understood, pair not checked"
			return c
		}
		older := false
		for i := range src {
			if dst[i] != src[i] {
				older = dst[i] < src[i]
				break
			}
		}
		if older {
			c.Status = CheckFail
			c.Detail = "the dump was taken from " + sourceEngine + " " + sourceVersion + " and the destination is the older " + destVersion + ": restoring into an older release is not supported. Use the portable format, or a destination at least as new as the source"
		} else {
			c.Status = CheckOK
			c.Detail = "source " + sourceEngine + " " + sourceVersion + ", destination " + destVersion
		}
	}
	return c
}
