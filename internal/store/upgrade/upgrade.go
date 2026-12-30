// Package upgrade holds the steps that bring a state database of an earlier
// release to the schema of this one (docs/design/database.md, "5.6 Upgrading
// the database"). internal/store runs them.
//
// schema.sql always describes a new database. Every version of it that a release
// has carries a number, First and up; a step makes one version of the one before.
//
// Until the first release there is no step and Released is empty: schema.sql is
// edited in place, and "make schema-sample" makes the samples anew. From then on a
// change of schema.sql is made together with a step, in a file of its own here:
//
//	var addNote = Step{
//		Name:   "a note for each host",
//		SQL:    `ALTER TABLE remote_hosts ADD COLUMN note TEXT COLLATE "C" NOT NULL DEFAULT '';`,
//		Schema: "0123456789abcdef", // the test of the steps says what goes here
//	}
//
// and added at the end of Steps.
package upgrade

import (
	"context"
	_ "embed"

	"petalbook.app/core/client/userstate"
)

// First is the version of the first release's schema, and the earliest this build
// upgrades from. It rises only when the steps of an old major version are dropped:
// FirstSchema and the samples are then those of the new First.
const First = 1

// FirstSchema is schema.sql as it was in version First, without its comments.
// "make schema-sample" writes it; it never changes after the release.
//
//go:embed samples/first.sql
var FirstSchema string

// Released are the hashes of the schemas that a release has, from First on. A
// release adds the one of its version when it has a new one (the release's tests
// ask for it); a line that is there is never changed or removed. While it is empty
// nothing was released.
var Released = []string{}

// Steps are in order: the first makes version First+1.
var Steps = []Step{}

// Q is the transaction a step runs in.
type Q = userstate.Q

// Step makes one version of the schema of the version before it.
//
// All steps a database needs run in one transaction, together: a step that fails, or
// a process that ends in the middle, leaves the database as it was. On SQLite the
// foreign keys are not enforced meanwhile, so that a table can be made again (new
// table, copy the rows, drop, rename) without the rows that name its rows going with
// it; they are checked at the end. A step names tables and columns in SQL of its own
// and calls no function of internal/store, which is about the schema of today.
type Step struct {
	// Name says what it does, for the log.
	Name string
	// SQL are its statements, written as in schema.sql: a semicolon ends one and is
	// nowhere else, COLLATE "C" on every text column, and "-- dialect: postgres" (or
	// sqlite) before a statement for one database alone.
	SQL string
	// Go, if set, runs after SQL, for what SQL cannot do.
	Go func(ctx context.Context, q Q, postgres bool) error
	// Schema is the hash of schema.sql as this step leaves the database.
	Schema string
}
