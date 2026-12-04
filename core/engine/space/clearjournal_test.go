package space

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClearJournalLeavesStateClean(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "pending.journal")
	os.WriteFile(path, framed(`{"op":"rp","rev":"`+strings.Repeat("a", 40)+`"}`+"\n"+`{"op":"k","tx":3}`+"\n"), 0o644)
	// Content too big for the record is staged in a file beside the journal, and so is a half made one.
	os.WriteFile(filepath.Join(dir, "tx-7.blob"), []byte("staged"), 0o644)
	os.WriteFile(filepath.Join(dir, "tx-staging-9.part"), []byte("half"), 0o644)
	os.WriteFile(filepath.Join(dir, "index.db"), []byte("the index is not the journal"), 0o644)
	if StateClean(dir) == "" {
		t.Fatal("the journal is not empty")
	}
	n, err := ClearJournal(dir)
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	if why := StateClean(dir); why != "" {
		t.Fatal(why)
	}
	for _, left := range []string{"tx-7.blob", "tx-staging-9.part"} {
		if _, err := os.Stat(filepath.Join(dir, left)); !os.IsNotExist(err) {
			t.Fatalf("%s is left (%v)", left, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "index.db")); len(b) == 0 {
		t.Fatal("the index went with the journal")
	}
	// Opened again it holds nothing, and doing it twice, or with no journal at all, is fine.
	j, recs, err := openJournal(path, slog.New(slog.DiscardHandler))
	if err != nil || len(recs) != 0 {
		t.Fatalf("%v %v", recs, err)
	}
	j.f.Close()
	if n, err := ClearJournal(dir); err != nil || n != 0 {
		t.Fatalf("%d %v", n, err)
	}
	if n, err := ClearJournal(filepath.Join(dir, "none")); err != nil || n != 0 {
		t.Fatalf("%d %v", n, err)
	}
}
