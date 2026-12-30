package backup

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Backups and the server itself (internal/spaces): its sweeper deletes while they copy,
// and it reads what they brought back.

// serve opens the server's spaces on a data directory; the sweeper runs from then on.
func serve(t *testing.T, st *store.Store, data string) *spaces.Manager {
	t.Helper()
	m, err := spaces.NewAccounts(spaces.Options{Store: st, DataDir: data, Committer: "Svc <svc@example.test>", CommitIdle: time.Hour, CommitMax: time.Hour, NewSpacesOnDisk: true, Serve: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

// served is a site made by the server alone, with one space of n attachments; the
// attachment i has the contents "file i".
type served struct {
	backend, data, target string
	st                    *store.Store
	m                     *spaces.Manager
	user                  store.User
	space                 string
	rels                  []string
}

func newServed(t *testing.T, backend string, n int) *served {
	t.Helper()
	needGit(t)
	ctx := context.Background()
	s := &served{backend: backend, data: filepath.Join(t.TempDir(), "data"), target: storetest.Target(t, backend, true)}
	var err error
	if s.st, err = store.Open(ctx, s.target); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.st.Close() })
	s.user = store.User{ID: "U1", Username: "ada", Name: "Ada", Role: "member", Created: time.Now()}
	if err := store.InsertUser(ctx, s.st.Q(), s.user); err != nil {
		t.Fatal(err)
	}
	s.m = serve(t, s.st, s.data)
	in, err := s.m.Create(ctx, "U1", "Notes")
	if err != nil {
		t.Fatal(err)
	}
	s.space = in.ID
	h, err := s.m.Open(ctx, s.user, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A page"}}, Body: "Text.\n"})
	if err != nil {
		t.Fatal(err)
	}
	var files []space.AssetFile
	for i := range n {
		files = append(files, space.AssetFile{Rel: fmt.Sprintf("%s/%04d.txt", p.ID, i), Data: []byte(fmt.Sprint("file ", i))})
		s.rels = append(s.rels, files[i].Rel)
	}
	if err := h.Space.StoreAssets(ctx, space.Author{}, files); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *served) options(out string) CreateOptions {
	return CreateOptions{Data: s.data, Database: s.target, Out: out, Fast: true}
}

func readServed(m *spaces.Manager, u store.User, id, rel string) (string, error) {
	h, err := m.Open(context.Background(), u, id)
	if err != nil {
		return "", err
	}
	defer h.Release()
	f, _, err := h.Space.Assets().Open(context.Background(), rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	return string(b), err
}

func count(t *testing.T, st *store.Store, where string) (n int) {
	t.Helper()
	if err := st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM attachments WHERE `+where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The server's own sweeper has 350 files to delete while backups follow one another
// without a pause: it gets through, and no backup misses a file its rows name.
func TestTheServersSweeperAmongBackups(t *testing.T) {
	t.Parallel()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			const all, due = 400, 350
			s := newServed(t, backend, all)
			s.m.Close()
			for _, rel := range s.rels[:due] {
				if _, err := s.st.Q().Exec(ctx, `UPDATE attachments SET state = 'removed', due = 1 WHERE path = ?`, rel); err != nil {
					t.Fatal(err)
				}
			}
			stop, ended := make(chan struct{}), make(chan int)
			for w := range 2 {
				dir := t.TempDir()
				go func() {
					n := 0
					defer func() { ended <- n }()
					for {
						select {
						case <-stop:
							return
						default:
						}
						file := filepath.Join(dir, fmt.Sprintf("%d-%d.zip", w, n))
						m, err := Create(ctx, s.options(file))
						if err != nil {
							t.Error(err)
							return
						}
						if a := m.Attachments; a.Missing != 0 || a.Different != 0 || a.Files < all-due || strings.Contains(fmt.Sprint(m.Warnings), "held off") {
							t.Errorf("a backup during the sweep: %+v %q", a, m.Warnings)
						}
						if _, err := Verify(ctx, file); err != nil {
							t.Error(err)
						}
						os.Remove(file)
						n++
					}
				}()
			}
			m := serve(t, s.st, s.data)
			for begun := time.Now(); count(t, s.st, `state <> 'live'`) > 0; time.Sleep(20 * time.Millisecond) {
				if time.Since(begun) > 2*time.Minute {
					t.Errorf("%d files still wait", count(t, s.st, `state <> 'live'`))
					break
				}
				if got, err := readServed(m, s.user, s.space, s.rels[due]); err != nil || got != fmt.Sprint("file ", due) {
					t.Errorf("read %q %v", got, err)
				}
			}
			close(stop)
			t.Logf("%d and %d backups were made meanwhile", <-ended, <-ended)
			files, err := os.ReadDir(filepath.Join(s.data, "attachments", s.space))
			if err != nil || len(files) != all-due {
				t.Errorf("%d files are left: %v", len(files), err)
			}
		})
	}
}

// A server that stops does not wait for the backup its sweeper waits for.
func TestAServerStopsWhileItsSweeperWaitsForABackup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newServed(t, "sqlite", 1)
	s.m.Close()
	if _, err := s.st.Q().Exec(ctx, `UPDATE attachments SET state = 'removed', due = 1`); err != nil {
		t.Fatal(err)
	}
	id, err := store.AttachmentStoreID(ctx, s.st.Q())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := attachstore.Open(filepath.Join(s.data, attachmentsDir), attachstore.Options{StoreID: id})
	if err != nil {
		t.Fatal(err)
	}
	backup, err := shareDeletes(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Release()
	m := serve(t, s.st, s.data)
	time.Sleep(500 * time.Millisecond) // the sweeper is at the lock
	begun := time.Now()
	m.Close()
	if d := time.Since(begun); d > 5*time.Second {
		t.Errorf("the stop took %s", d)
	}
	if n := count(t, s.st, `state = 'removed'`); n != 1 {
		t.Errorf("deleted during a backup")
	}
}

// A server on a restored data directory reads the attachments, brings a removed one back
// and takes new ones; it deletes nothing before the hold ends, and then what is due.
func TestAServerOnRestoredAttachments(t *testing.T) {
	t.Parallel()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := newServed(t, backend, 20)
			s.m.Close()
			later := time.Now().Add(24 * time.Hour).UnixMilli()
			for rel, due := range map[string]int64{s.rels[0]: later, s.rels[1]: 1} {
				if _, err := s.st.Q().Exec(ctx, `UPDATE attachments SET state = 'removed', due = ? WHERE path = ?`, due, rel); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(t.TempDir(), "site.zip")
			if _, err := Create(ctx, s.options(file)); err != nil {
				t.Fatal(err)
			}
			data, target, err := restoreSite(t, file, backend, RestoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if target == "" {
				target = filepath.Join(data, "petalbook.db")
			}
			st, err := store.Open(ctx, target)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			m := serve(t, st, data)
			defer m.Close()
			for i, rel := range s.rels[2:] {
				if got, err := readServed(m, s.user, s.space, rel); err != nil || got != fmt.Sprint("file ", i+2) {
					t.Errorf("%s: %q %v", rel, got, err)
				}
			}
			h, err := m.Open(ctx, s.user, s.space)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Release()
			c := h.Space.Assets().(space.AssetCleaner)
			if _, err := c.Restore(ctx, []space.AssetRestore{{Rel: s.rels[0]}}, "", gitstore.Identity{}, gitstore.Identity{}); err != nil {
				t.Error(err)
			}
			fresh := strings.TrimSuffix(s.rels[0], "0000.txt") + "new.txt"
			if err := h.Space.StoreAssets(ctx, space.Author{}, []space.AssetFile{{Rel: fresh, Data: []byte("new")}}); err != nil {
				t.Error(err)
			}
			for rel, want := range map[string]string{s.rels[0]: "file 0", fresh: "new"} {
				if got, err := readServed(m, s.user, s.space, rel); err != nil || got != want {
					t.Errorf("%s: %q %v", rel, got, err)
				}
			}
			if n, _ := m.LostAttachments(); n != 0 {
				t.Errorf("%d files are missing", n)
			}
			time.Sleep(300 * time.Millisecond)
			if n := count(t, st, `state <> 'live'`); n != 1 {
				t.Errorf("%d wait during the hold", n)
			}
			if _, err := st.ReleaseHold(ctx, false, time.Now()); err != nil {
				t.Fatal(err)
			}
			for begun := time.Now(); count(t, st, `state <> 'live'`) > 0; time.Sleep(50 * time.Millisecond) {
				if time.Since(begun) > 30*time.Second {
					t.Fatal("what is due is not deleted after the hold")
				}
			}
		})
	}
}
