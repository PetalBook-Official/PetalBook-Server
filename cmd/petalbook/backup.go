package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"petalbook.app/server/internal/backup"
)

func newBackup() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Back up a whole data directory, check a backup, restore one",
		Long: `Back up the whole of an accounts-mode data directory (--data) into one ZIP file,
check such a file, and restore it into a new directory and a new database.

What a backup holds: every table of the state database (a logical dump, so a
backup made from SQLite restores into PostgreSQL and back), the server's secret
key, the Git repository of every space that has a clone on this machine (and of
every item in the recycle bin), the index of each evicted space, and the plain
files that belong to people's data (the drop area, feedback screenshots, SSH
host keys, lost-git). What it leaves out is rebuilt or derived: the work tree
and index of a space, published pages, finished exports, caches. A space that
lives on its remote only (archived, or evicted with no index left) and the
contents of attachment repositories and buckets are referenced by the database
and not copied: if the remote is lost, the backup cannot bring them back.

The file holds the secret key, so it is as sensitive as the data directory. It
is made with mode 0600 and is not encrypted. Encrypt it before it leaves the
machine, for example:

  petalbook backup create --data DIR -o - | age -r KEY > site.zip.age

Backups work while the server runs. The database is read in one snapshot first
and the repositories after it, so every commit the database names is in the
copy. A space is restored as of its last commit at the moment it was copied:
changes still waiting in its journal (up to --commit-max, 10 minutes of
continuous typing) are not in the backup; drafts are, as they are in the
database. --offline instead takes the data lock, so it fails while a server
runs, and refuses spaces a crash left uncommitted changes in.`,
	}
	cmd.AddCommand(newBackupCreate(), newBackupVerify(), newBackupRestore())
	return cmd
}

// signalContext is the command's context, ended by an interrupt or a termination
// request: what a backup has written so far is removed then.
func signalContext(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
}

func newBackupCreate() *cobra.Command {
	var (
		data, database, out string
		offline, fast       bool
		overwrite, quiet        bool
		lockWait            time.Duration
	)
	cmd := &cobra.Command{
		Use:   "create --data DIR -o FILE|DIR|-",
		Short: "Make a backup of a data directory",
		Long: `Make a backup of the data directory DIR. -o gives a file (it must not exist unless
--overwrite), a directory (a file named petalbook-backup-<time>.zip is made in it), or
- for standard output. The file is made beside its final name and moved into place
only when it is whole; on an error or an interrupt nothing is left. A cut-off
stream on standard output has no end and is refused by "backup verify".

The work runs at the lowest priority and rests between chunks, so a server on
the same machine is not slowed; --fast turns that off.

The file holds the server's secret key and is not encrypted: see "petalbook backup --help".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signalContext(cmd)
			defer stop()
			o := backup.CreateOptions{Data: data, Database: database, Out: out, Stdout: cmd.OutOrStdout(), Overwrite: overwrite,
				Offline: offline, LockWait: lockWait, Fast: fast, Version: version}
			if !quiet {
				o.Progress = cmd.ErrOrStderr()
			}
			_, err := backup.Create(ctx, o)
			return err
		},
	}
	cmd.Flags().StringVar(&data, "data", "", "the data directory of the server (required)")
	cmd.Flags().StringVar(&database, "database", "", "state database, if not DATA/petalbook.db: a SQLite path or a postgres:// URL")
	cmd.Flags().StringVarP(&out, "output", "o", "", "the backup file, a directory to make it in, or - for standard output (required)")
	cmd.Flags().BoolVar(&offline, "offline", false, "take the data lock first: fails while a server runs, and refuses spaces a crash left uncommitted changes in")
	cmd.Flags().DurationVar(&lockWait, "lock-wait", 0, "with --offline, how long to wait for the lock (0: do not wait)")
	cmd.Flags().BoolVar(&fast, "fast", false, "do not rest between chunks (for a quiet machine or a maintenance window)")
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "replace the file if it exists")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "no progress and no summary")
	cmd.MarkFlagRequired("data")
	cmd.MarkFlagRequired("output")
	return cmd
}

func newBackupVerify() *cobra.Command {
	var quiet bool
	cmd := &cobra.Command{
		Use:   "verify FILE",
		Short: "Check a backup file without unpacking it",
		Long: `Check a backup file: the ZIP is whole, the SHA-256 of every entry matches the
manifest, every table decodes and has the rows the manifest counts, and every ref
of every repository points at an object the backup holds. Nothing is unpacked.
Exit status 0 means valid, 1 invalid.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signalContext(cmd)
			defer stop()
			m, err := backup.Verify(ctx, args[0])
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				fmt.Fprintln(cmd.ErrOrStderr(), "invalid:", err)
				return exitError{1}
			}
			if !quiet {
				t := m.Totals
				fmt.Fprintf(cmd.OutOrStdout(), "ok: %s backup of %s, made %s by petalbook %s; %d tables (%d rows), %d spaces, %d recycled, %d evicted, %d on their remote only, %d files\n",
					m.Mode, m.DB, m.Created, m.Petalbook, len(m.Tables), t.Rows, t.Spaces, t.Recycled, t.Evicted, t.Referenced, t.Files)
				for _, s := range m.Missing {
					fmt.Fprintln(cmd.OutOrStdout(), "missing:", s)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&quiet, "quiet", false, "print nothing when the file is valid")
	return cmd
}

func newBackupRestore() *cobra.Command {
	var (
		data, database    string
		noFsck, ignoreKey bool
		quiet             bool
	)
	cmd := &cobra.Command{
		Use:   "restore FILE --data DIR",
		Short: "Restore a backup into a new data directory and a new database",
		Long: `Restore a backup file into the data directory DIR, which must not exist or must
be empty, and a new state database: the SQLite file DIR/petalbook.db, or with
--database a SQLite path that does not exist or an empty PostgreSQL database. The
database need not be of the kind the backup was made from. The file must be a
file, not a stream.

Every entry is checked against its SHA-256 as it is unpacked, and each repository
is checked with git fsck unless --no-fsck. The directory is built beside its
final place and moved there when whole. With a database that is not in the
directory, the directory holds a file named .petalbook-restoring until the
database is loaded, and the server refuses to start there meanwhile.

If the backup was made with a key from PETALBOOK_SECRET_KEY, the key is not in
it: set the variable to the same value. A key that does not match the backup's
fingerprint is refused unless --ignore-key.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signalContext(cmd)
			defer stop()
			o := backup.RestoreOptions{Data: data, Database: database, NoFsck: noFsck, IgnoreKey: ignoreKey}
			if !quiet {
				o.Progress = cmd.ErrOrStderr()
			}
			_, err := backup.Restore(ctx, args[0], o)
			return err
		},
	}
	cmd.Flags().StringVar(&data, "data", "", "the new data directory (required)")
	cmd.Flags().StringVar(&database, "database", "", "the new state database, if not DATA/petalbook.db: a SQLite path or a postgres:// URL")
	cmd.Flags().BoolVar(&noFsck, "no-fsck", false, "do not check each repository with git fsck")
	cmd.Flags().BoolVar(&ignoreKey, "ignore-key", false, "restore although the secret key is not the one the backup was made with")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "no progress")
	cmd.MarkFlagRequired("data")
	return cmd
}
