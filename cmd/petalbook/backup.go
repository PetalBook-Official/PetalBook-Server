package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"petalbook.app/server/internal/backup"
	"petalbook.app/server/internal/store"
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
every item in the recycle bin), the index of each evicted space, the attachments
kept on this server's disk (those a cleanup removed too, while they can be
brought back), and the plain files that belong to people's data (avatars, the
drop area, images of reported pages, feedback screenshots, SSH host keys,
lost-git). What it leaves out is
rebuilt or fetched again: the work tree and index of a space, published pages,
finished exports, caches of attachments, the database of places for addresses.
The app files of --interface-dir are outside DIR and not in it. A space that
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
database. Attachments are those the database names in that snapshot: a page saved
while the backup runs may name one that was added after it. The server deletes no
attachment file while they are copied, and a second backup waits until then. --offline instead takes the data lock, so it fails while a server
runs, and refuses spaces a crash left uncommitted changes in.

A restored server holds back what it would do by itself: mail that waited,
reminders, publishing, syncs, moves of repositories, deletions, and saving drafts
that were left alone (they are kept and can be saved by hand). "backup held"
shows what waits and "backup release" lets it go.

A restore also undoes deletions: an account deleted after the backup was made is
there again and has to be deleted again. Keep backups for a limited time, the one
the privacy policy of the site states.`,
	}
	cmd.AddCommand(newBackupCreate(), newBackupVerify(), newBackupRestore(), newBackupHeld(), newBackupRelease())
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
		noFsck              bool
		overwrite, quiet    bool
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

A space that is damaged on the disk (an object that is lost, a file a power cut
emptied) does not stop the backup of the others: what can be read of it is in the
file. Each repository is checked for that with git fsck unless --no-fsck. Nor does
an attachment that is missing, or is not the file that was stored. What is
missing or damaged is printed to standard error, also with --quiet.

Exit status 0 means that the backup is whole, 3 that the file was written and is
incomplete (a space or an attachment is missing or damaged), 1 that there is no file.

The file holds the server's secret key and is not encrypted: see "petalbook backup --help".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signalContext(cmd)
			defer stop()
			o := backup.CreateOptions{Data: data, Database: database, Out: out, Stdout: cmd.OutOrStdout(), Overwrite: overwrite,
				Offline: offline, LockWait: lockWait, Fast: fast, NoFsck: noFsck, Version: version}
			if !quiet {
				o.Progress = cmd.ErrOrStderr()
			}
			m, err := backup.Create(ctx, o)
			if err != nil {
				return err
			}
			if quiet { // else they are in the summary
				printProblems(cmd, m)
			}
			return incomplete(cmd, m, "the backup was written and is incomplete")
		},
	}
	cmd.Flags().StringVar(&data, "data", "", "the data directory of the server (required)")
	cmd.Flags().StringVar(&database, "database", "", "state database, if not DATA/petalbook.db: a SQLite path or a postgres:// URL")
	cmd.Flags().StringVarP(&out, "output", "o", "", "the backup file, a directory to make it in, or - for standard output (required)")
	cmd.Flags().BoolVar(&offline, "offline", false, "take the data lock first: fails while a server runs, and refuses spaces a crash left uncommitted changes in")
	cmd.Flags().DurationVar(&lockWait, "lock-wait", 0, "with --offline, how long to wait for the lock (0: do not wait)")
	cmd.Flags().BoolVar(&fast, "fast", false, "do not rest between chunks (for a quiet machine or a maintenance window)")
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "replace the file if it exists")
	cmd.Flags().BoolVar(&noFsck, "no-fsck", false, "do not check each repository with git fsck")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "no progress and no summary: only what is missing, damaged or to be warned of")
	cmd.MarkFlagRequired("data")
	cmd.MarkFlagRequired("output")
	return cmd
}

// exitIncomplete is the exit status of create, verify and restore when the work was done and
// the backup lacks something of the site.
const exitIncomplete = 3

// printProblems prints what is missing or damaged, and the warnings, to standard error.
func printProblems(cmd *cobra.Command, m *backup.Manifest) {
	for _, s := range m.Problems() {
		fmt.Fprintln(cmd.ErrOrStderr(), s)
	}
}

// incomplete is the exit status of a backup that lacks something, with what it means.
func incomplete(cmd *cobra.Command, m *backup.Manifest, what string) error {
	if !m.Incomplete() {
		return nil
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "%s: %d missing, %d damaged\n", what, len(m.Missing), len(m.Damaged()))
	return exitError{exitIncomplete}
}

func newBackupVerify() *cobra.Command {
	var quiet bool
	cmd := &cobra.Command{
		Use:   "verify FILE",
		Short: "Check a backup file without unpacking it",
		Long: `Check a backup file: the ZIP is whole, the SHA-256 of every entry matches the
manifest, every table decodes and has the rows the manifest counts, every ref of
every repository points at an object the backup holds, and the attachments and
their rows agree, both ways. Nothing is unpacked, so
the history behind those refs is not walked: that is done when the backup is made
and again by the restore. What the backup lacks (spaces that were missing or
damaged, the key) is printed to standard error, also with --quiet.
A backup of an earlier version is checked as that version's, and the output says
that a restore upgrades its database. One of a newer version is refused.
Exit status 0 means valid and whole, 3 valid and incomplete, 1 invalid, or of a
version that this one cannot restore.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signalContext(cmd)
			defer stop()
			m, err := backup.Verify(ctx, args[0])
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				what := "invalid:"
				if backup.Unreadable(err) {
					what = "cannot be checked or restored by this version:"
				}
				fmt.Fprintln(cmd.ErrOrStderr(), what, err)
				return exitError{1}
			}
			if !quiet {
				t := m.Totals
				fmt.Fprintf(cmd.OutOrStdout(), "ok: %s backup of %s, made %s by petalbook %s; %d tables (%d rows), %d spaces, %d recycled, %d evicted, %d on their remote only, %d files, %d attachments\n",
					m.Mode, m.DB, m.Created, m.Petalbook, len(m.Tables), t.Rows, t.Spaces, t.Recycled, t.Evicted, t.Referenced, t.Files, m.Attachments.Files)
				if now := store.ThisSchema().Version(); m.Schema == now {
					fmt.Fprintf(cmd.OutOrStdout(), "this version can restore it: its database has schema %d, the one of this version\n", now)
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "this version can restore it: its database has schema %d, and the restore upgrades it to %d\n", m.Schema, now)
				}
				if n := len(m.Uncommitted); n > 0 {
					fmt.Fprintf(cmd.OutOrStdout(), "note: %d spaces had changes that were not yet committed; those changes are not in the backup: %s\n", n, strings.Join(m.Uncommitted, ", "))
				}
			}
			printProblems(cmd, m)
			return incomplete(cmd, m, "the backup is valid and incomplete")
		},
	}
	cmd.Flags().BoolVar(&quiet, "quiet", false, "print nothing when the file is valid and whole")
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
final place and moved there when whole. It holds a file named
.petalbook-restoring until the database is loaded and everything is on the disk,
and the server refuses to start there meanwhile.

What the backup lacks is printed first. A space that is damaged is restored as far
as it goes, and does not stop the others: it is named at the end, and the pages
that are lost of it are not taken for deleted ones. Exit status 0 means that the
site was restored whole, 3 that it was restored and something is missing or
damaged, 1 that it was not restored.

The database of a backup of an earlier version is upgraded as it is loaded. A
backup of a newer version is refused: use that version, or a later one.

If the backup was made with a key from PETALBOOK_SECRET_KEY, the key is not in
it: set the variable to the same value. A key that does not match the backup's
fingerprint is refused unless --ignore-key.

The restored server sends and publishes nothing by itself until "petalbook backup
release" lets it go. People can sign in and work meanwhile, and what they do is
done as usual, codes for signing in and pushes of what they save included.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signalContext(cmd)
			defer stop()
			o := backup.RestoreOptions{Data: data, Database: database, NoFsck: noFsck, IgnoreKey: ignoreKey, Warn: cmd.ErrOrStderr()}
			if !quiet {
				o.Progress = cmd.ErrOrStderr()
			}
			m, err := backup.Restore(ctx, args[0], o)
			if err != nil {
				return err
			}
			return incomplete(cmd, m, "the site was restored and is incomplete")
		},
	}
	cmd.Flags().StringVar(&data, "data", "", "the new data directory (required)")
	cmd.Flags().StringVar(&database, "database", "", "the new state database, if not DATA/petalbook.db: a SQLite path or a postgres:// URL")
	cmd.Flags().BoolVar(&noFsck, "no-fsck", false, "do not check each repository with git fsck")
	cmd.Flags().BoolVar(&ignoreKey, "ignore-key", false, "restore although the secret key is not the one the backup was made with")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "no progress: only what is missing, damaged or to be warned of")
	cmd.MarkFlagRequired("data")
	return cmd
}

// heldStore opens the state database of a restored site, for the two commands of the hold.
func heldStore(ctx context.Context, data, database string) (*store.Store, error) {
	if database == "" {
		database = filepath.Join(data, "petalbook.db")
		if _, err := os.Stat(database); err != nil {
			return nil, err // Open would make a new one
		}
	}
	return store.Open(ctx, database)
}

func newBackupHeld() *cobra.Command {
	var data, database string
	cmd := &cobra.Command{
		Use:   "held --data DIR",
		Short: "Show what a restored server holds back",
		Long: `Show whether the server on DIR was restored from a backup and still holds back what
it would send or do by itself, and how much waits. It changes nothing, and works
while the server runs.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signalContext(cmd)
			defer stop()
			st, err := heldStore(ctx, data, database)
			if err != nil {
				return err
			}
			defer st.Close()
			w := cmd.OutOrStdout()
			h, held := st.Held()
			if !held {
				fmt.Fprintln(w, "nothing is held: the server works as usual")
				return nil
			}
			n, err := store.ReadHeldWork(ctx, st.Q(), h, time.Now())
			if err != nil {
				return err
			}
			fmt.Fprintf(w, "restored %s from a backup finished %s; the server holds back:\n", h.Since.Format(time.RFC3339), h.Backup.Format(time.RFC3339))
			for _, l := range []struct {
				n    int64
				what string
			}{
				{n.Mails, "messages that waited in the mail queue"},
				{n.TermsNotices, "notices of changed terms that were going out"},
				{n.Reminders, "reminders that are due"},
				{n.Drafts, "drafts to be saved to their pages"},
				{n.Jobs, "jobs, among them moves of repositories and exports"},
				{n.Publishing, "spaces published to GitHub Pages"},
				{n.DiskDeletes, "deletions of attachments on this server's disk"},
				{n.BucketDeletes, "deletions in object storage"},
				{n.AccountDeletions, "accounts whose deletion is due"},
			} {
				fmt.Fprintf(w, "%8d  %s\n", l.n, l.what)
			}
			fmt.Fprintln(w, "It also syncs no remote and empties nothing from the recycle bin. Let it go with 'petalbook backup release'.")
			return nil
		},
	}
	cmd.Flags().StringVar(&data, "data", "", "the data directory of the restored server (required)")
	cmd.Flags().StringVar(&database, "database", "", "state database, if not DATA/petalbook.db: a SQLite path or a postgres:// URL")
	cmd.MarkFlagRequired("data")
	return cmd
}

func newBackupRelease() *cobra.Command {
	var (
		data, database string
		sendMail       bool
	)
	cmd := &cobra.Command{
		Use:   "release --data DIR",
		Short: "Let a restored server send, publish and move again",
		Long: `End the hold of a restored server. Before this, stop the server the backup was made
from for good, or cut it off: two servers on the same remotes and mail accounts
publish over each other and tell people twice.

The messages the backup brought are dropped, since the first server may have sent
them: what waited in the mail queue, notices of changed terms that were going
out, and the mails of reminders that came due meanwhile (they are shown in the
app). --send-mail sends them instead; messages older than a day are never sent.
Everything else goes on where it was: drafts, syncs, publishing, moves and other jobs,
deletions of accounts and attachments that are due, the recycle bin.

It works while the server runs, which goes on within seconds.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signalContext(cmd)
			defer stop()
			st, err := heldStore(ctx, data, database)
			if err != nil {
				return err
			}
			defer st.Close()
			ok, err := st.ReleaseHold(ctx, sendMail, time.Now())
			if err != nil {
				return err
			}
			if !ok {
				fmt.Fprintln(cmd.OutOrStdout(), "nothing was held")
				return nil
			}
			fmt.Fprintln(cmd.OutOrStdout(), "released: the server works as usual")
			return nil
		},
	}
	cmd.Flags().StringVar(&data, "data", "", "the data directory of the restored server (required)")
	cmd.Flags().StringVar(&database, "database", "", "state database, if not DATA/petalbook.db: a SQLite path or a postgres:// URL")
	cmd.Flags().BoolVar(&sendMail, "send-mail", false, "send the messages that waited in the backup instead of dropping them")
	cmd.MarkFlagRequired("data")
	return cmd
}
