package resume

import (
	"slices"
	"time"
)

// Restore is the state of a restore made with --resume. A nil *Restore
// is a restore made without: nothing is recorded.
type Restore struct {
	f     *file
	state restoreState
	found bool
	kept  bool // a state has been written, by this run or an earlier one
	dirty bool // the state in memory is ahead of the file

	// Expect is how many rows a table should have after its load, by
	// "<database>/<table>", as far as that is known.
	Expect map[string]int64

	at    map[string]int  // steps seen by this run, by phase
	first map[string]bool // the step after the last recorded one was taken
}

type restoreState struct {
	head
	// Steps is how many statements of each phase were applied.
	Steps  map[string]int     `json:"steps"`
	Tables map[string]*Loaded `json:"finished_tables"`
	// Current is the table being loaded. It was empty before.
	Current string `json:"current,omitempty"`
	// Sessions are the Config.SessionName of every run so far. A session may
	// still be there, and hold its locks, when its run is not. The runs before
	// the last are kept because one with another login may not have been able
	// to end theirs.
	Sessions []string `json:"sessions,omitempty"`
	// Detached are ClickHouse materialized views, as SQL names, that
	// the run took off for the load.
	Detached []string `json:"detached,omitempty"`
	// Stopped are refreshable views that the run stopped for the load.
	Stopped []StoppedView `json:"stopped,omitempty"`
	// LargeObjects is how far the load of each database's large objects got.
	LargeObjects map[string]LargeLoad `json:"large_objects,omitempty"`
}

// LargeLoad is how far a load of large objects got. They are created in the
// order of their numbers, in transactions.
type LargeLoad struct {
	// Last is the last object of the last transaction that is known to be
	// committed. That one and those before it are there; any later one that
	// is there is not this restore's.
	Last uint32 `json:"last_oid"`
	// Digest is a checksum of all that the archive has of the objects up to
	// Last. An archive with another one is not the one they are from.
	Digest string `json:"digest,omitempty"`
	// TxID is the ID of a transaction whose COMMIT was about to be sent,
	// TxLast its last object, and TxDigest the Digest up to that. What became
	// of it, the objects say.
	TxID     int64  `json:"txid,omitempty"`
	TxLast   uint32 `json:"txid_last_oid,omitempty"`
	TxDigest string `json:"txid_digest,omitempty"`
}

// StoppedView is a ClickHouse view whose schedule is off.
type StoppedView struct {
	Database string `json:"database"`
	Table    string `json:"view"`
	// Replicated: it was stopped on every replica of its database.
	Replicated bool `json:"replicated,omitempty"`
}

// Loaded is what is recorded of a table whose load is complete.
type Loaded struct {
	// Rows is how many the server counted after the load.
	Rows int64 `json:"rows"`
}

// OpenRestore opens the state at path, or prepares one.
func OpenRestore(path, dbdrVersion string, now time.Time, s Settings) (*Restore, error) {
	r := &Restore{at: map[string]int{}, first: map[string]bool{}}
	want := head{Version: version, Command: "restore", DbdrVersion: dbdrVersion, Settings: s, Runs: []time.Time{now}}
	var err error
	if r.f, r.found, err = open(path, &r.state, &r.state.head, want); err != nil {
		return nil, err
	}
	r.kept = r.found
	if r.state.Steps == nil {
		r.state.Steps = map[string]int{}
	}
	if r.state.Tables == nil {
		r.state.Tables = map[string]*Loaded{}
	}
	return r, nil
}

// Continues reports whether an earlier run is being gone on with.
func (r *Restore) Continues() bool { return r != nil && r.found }

// Sessions are the names of the earlier runs' sessions.
func (r *Restore) Sessions() []string { return r.state.Sessions }

// AddSession records the name of this run's.
func (r *Restore) AddSession(name string) error {
	r.state.Sessions = append(r.state.Sessions, name)
	if !r.kept {
		return nil // written with the first step, before which nothing is locked
	}
	return r.save()
}

// FinishedTables is how many tables are loaded.
func (r *Restore) FinishedTables() int { return len(r.state.Tables) }

func (r *Restore) save() error {
	if err := r.f.save(&r.state); err != nil {
		return err
	}
	r.kept, r.dirty = true, false
	return nil
}

// Step applies one statement of a phase, unless an earlier run has. The
// statements of a phase must come in the same order each time.
//
// The first statement after the recorded ones may have been applied by a
// run that was killed before it could say so. For that one, an error
// exists accepts is success. A statement that sets the session is run each
// time.
func (r *Restore) Step(phase string, session bool, do func() error, exists func(error) bool) error {
	if r == nil {
		return do()
	}
	i := r.at[phase]
	r.at[phase]++
	if i < r.state.Steps[phase] {
		if session {
			return do()
		}
		return nil
	}
	first := r.found && !r.first[phase]
	r.first[phase] = true
	if err := do(); err != nil && !(first && exists != nil && exists(err)) {
		return err
	}
	r.state.Steps[phase]++
	return r.save()
}

// Finished returns what is recorded of a table, or nil if it is still to
// be loaded.
func (r *Restore) Finished(database, table string) *Loaded {
	if r == nil {
		return nil
	}
	return r.state.Tables[key(database, table)]
}

// InProgress reports whether an earlier run had begun to load the table:
// what it holds now is part of that load, and may be removed.
func (r *Restore) InProgress(database, table string) bool {
	return r != nil && r.state.Current == key(database, table)
}

// Begin records that rows are about to be sent to a table, which is
// empty. It is on disk before Begin returns.
func (r *Restore) Begin(database, table string) error {
	if r == nil {
		return nil
	}
	r.state.Current = key(database, table)
	return r.save()
}

// Done records that a table's load is complete. The file says so with the
// next step; until then a killed run would load the table again.
func (r *Restore) Done(database, table string, rows int64) {
	if r == nil {
		return
	}
	r.state.Tables[key(database, table)] = &Loaded{Rows: rows}
	r.state.Current, r.dirty = "", true
}

// Detached are the views an earlier run took off and did not put back.
func (r *Restore) Detached() []string {
	if r == nil {
		return nil
	}
	return r.state.Detached
}

// SetDetached records the views that are about to be taken off, or none
// once they are back.
func (r *Restore) SetDetached(views []string) error {
	if r == nil {
		return nil
	}
	r.state.Detached = views
	return r.save()
}

// Begun reports whether a run has begun to load rows.
func (r *Restore) Begun() bool {
	return r != nil && (len(r.state.Tables) > 0 || r.state.Current != "" || len(r.state.LargeObjects) > 0)
}

// Stopped are the views an earlier run stopped and did not start again.
func (r *Restore) Stopped() []StoppedView {
	if r == nil {
		return nil
	}
	return r.state.Stopped
}

// SetStopped is SetDetached for views that are stopped.
func (r *Restore) SetStopped(views []StoppedView) error {
	if r == nil {
		return nil
	}
	r.state.Stopped = slices.Clone(views)
	return r.save()
}

// LargeObjects returns how far the load of database's large objects got.
func (r *Restore) LargeObjects(database string) LargeLoad {
	if r == nil {
		return LargeLoad{}
	}
	return r.state.LargeObjects[database]
}

// SetLargeObjects records it. The file says so before this returns.
func (r *Restore) SetLargeObjects(database string, l LargeLoad) error {
	if r == nil {
		return nil
	}
	if r.state.LargeObjects == nil {
		r.state.LargeObjects = map[string]LargeLoad{}
	}
	r.state.LargeObjects[database] = l
	return r.save()
}

// Fail ends a run that failed. It reports whether there is something for
// a later run to go on with.
func (r *Restore) Fail() bool {
	if r.dirty {
		_ = r.save()
	}
	r.f.close(!r.kept)
	return r.kept
}

// Succeed ends a run that is complete.
func (r *Restore) Succeed() { r.f.close(true) }
