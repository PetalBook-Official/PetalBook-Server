package backup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"slices"
	"sort"
	"strings"

	"petalbook.app/server/internal/store"
)

// Verify checks that this build can restore a backup file, and the file itself, without
// unpacking anything: the structure, the
// SHA-256 of every entry, that every table's rows decode and add up to the
// manifest's count, that every ref a repository records points at an object the
// backup holds, and that the attachments are those of their rows, both ways. It
// returns the manifest.
func Verify(ctx context.Context, path string) (*Manifest, error) {
	return verify(ctx, path, store.ThisSchema())
}

func verify(ctx context.Context, path string, schema *store.Schema) (*Manifest, error) {
	a, err := openArchive(path)
	if err != nil {
		return nil, err
	}
	defer a.Close()
	m := a.m
	version, err := schemaOf(schema, m)
	if err != nil {
		return nil, err
	}
	want, err := schema.Tables(ctx, version)
	if err != nil {
		return nil, err
	}
	tables := map[string]TableInfo{}
	for _, t := range m.Tables {
		tables[t.Name] = t
		for _, c := range t.Columns {
			if !slices.Contains(want[t.Name], c) {
				return nil, invalid("the table %s with the column %s is not one of its schema", t.Name, c)
			}
		}
	}
	for n := range want {
		if _, ok := tables[n]; !ok {
			return nil, invalid("the table %s is missing", n)
		}
	}
	if len(tables) != len(want) || len(m.Tables) != len(want) {
		return nil, invalid("%d tables, its schema has %d", len(m.Tables), len(want))
	}

	// What each repository must hold: its ref tips.
	type need struct {
		oids  map[string]bool
		found map[string]bool
	}
	repos := map[string]*need{}
	for _, r := range m.Repos {
		n := &need{oids: map[string]bool{}, found: map[string]bool{}}
		for _, ref := range r.Refs {
			n.oids[ref[1]] = true
		}
		if r.HeadOID != "" {
			n.oids[r.HeadOID] = true
		}
		repos[r.Prefix] = n
	}
	for _, e := range m.Entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if strings.HasPrefix(e.Name, attachmentsDir+"/") {
			continue // read below
		}
		rc, err := a.open(e.Name)
		if err != nil {
			return nil, err
		}
		err = func() error {
			defer rc.Close()
			switch {
			case strings.HasPrefix(e.Name, "db/"):
				name := strings.TrimSuffix(strings.TrimPrefix(e.Name, "db/"), ".rows")
				t, ok := tables[name]
				if !ok || !strings.HasSuffix(e.Name, ".rows") {
					return invalid("an entry %s is not a table of this schema", e.Name)
				}
				return checkRows(rc, t)
			}
			prefix, rel, ok := splitRepoEntry(e.Name)
			if n := repos[prefix]; ok && n != nil {
				switch {
				case rel == "loose":
					return scanLoose(rc, n.oids, n.found)
				case strings.HasPrefix(rel, "pack/") && strings.HasSuffix(rel, ".idx"):
					return scanIdx(rc, n.oids, n.found)
				}
			}
			_, err := io.Copy(io.Discard, rc)
			return err
		}()
		if err != nil {
			return nil, err
		}
	}
	if id, err := a.attachmentStoreID(); err != nil {
		return nil, err
	} else if id == "" && m.Attachments.Files > 0 {
		return nil, invalid("it has attachments and no id of their folder")
	}
	if err := a.attachments(ctx, func(string, string, string, io.Reader) error { return nil }); err != nil {
		return nil, err
	}
	for _, r := range m.Repos {
		n := repos[r.Prefix]
		for oid := range n.oids {
			if !n.found[oid] {
				return nil, invalid("%s: the object %s that a ref names is not in the backup", r.Prefix, oid)
			}
		}
	}
	return m, nil
}

// splitRepoEntry cuts spaces/<id>/rest or recycle/<id>/rest into the prefix and the rest.
func splitRepoEntry(name string) (prefix, rel string, ok bool) {
	parts := strings.SplitN(name, "/", 3)
	if len(parts) != 3 || (parts[0] != "spaces" && parts[0] != "recycle") {
		return "", "", false
	}
	return parts[0] + "/" + parts[1], parts[2], true
}

func checkRows(r io.Reader, t TableInfo) error {
	rr := store.NewRowReader(r, len(t.Columns))
	var n int64
	for {
		_, err := rr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return invalid("table %s: %v", t.Name, err)
		}
		n++
	}
	if n != t.Rows {
		return invalid("table %s has %d rows, the manifest says %d", t.Name, n, t.Rows)
	}
	return nil
}

// scanLoose reads a loose entry and notes which of the wanted objects it holds.
func scanLoose(r io.Reader, want, found map[string]bool) error {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		n, err := binary.ReadUvarint(br)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return invalid("loose objects: %v", err)
		}
		if n > 100 {
			return invalid("loose objects: a name of %d bytes", n)
		}
		name := make([]byte, n)
		if _, err := io.ReadFull(br, name); err != nil {
			return invalid("loose objects: %v", unexpected(err))
		}
		size, err := binary.ReadUvarint(br)
		if err != nil {
			return invalid("loose objects: %v", unexpected(err))
		}
		if oid := strings.Replace(string(name), "/", "", 1); want[oid] {
			found[oid] = true
		}
		if got, err := io.CopyN(io.Discard, br, int64(size)); err != nil {
			return invalid("loose objects: %d of %d bytes: %v", got, size, unexpected(err))
		}
	}
}

// scanIdx reads a pack index (version 2) as a stream and notes which of the wanted
// objects it lists: the sorted name table is walked once against the sorted wanted
// ids, and the rest is read past (so that the entry's checksum is checked), never
// held in memory.
func scanIdx(r io.Reader, want, found map[string]bool) error {
	br := bufio.NewReaderSize(r, 1<<20)
	const head = 8 + 256*4
	var h [head]byte
	if _, err := io.ReadFull(br, h[:]); err != nil || string(h[:4]) != "\377tOc" || binary.BigEndian.Uint32(h[4:8]) != 2 {
		return invalid("a pack index is not of version 2")
	}
	n := int64(binary.BigEndian.Uint32(h[head-4:]))
	var raws [][]byte
	for oid := range want {
		if found[oid] {
			continue
		}
		raw, err := hex.DecodeString(oid)
		if err != nil || len(raw) == 0 {
			return invalid("an object id %q", oid)
		}
		raws = append(raws, raw)
	}
	sort.Slice(raws, func(i, j int) bool { return bytes.Compare(raws[i], raws[j]) < 0 })
	if len(raws) > 0 {
		size := len(raws[0])
		buf := make([]byte, size)
		j := 0
		for i := int64(0); i < n && j < len(raws); i++ {
			if _, err := io.ReadFull(br, buf); err != nil {
				return invalid("a pack index is cut off")
			}
			for j < len(raws) && (len(raws[j]) != size || bytes.Compare(raws[j], buf) < 0) {
				j++
			}
			if j < len(raws) && bytes.Equal(raws[j], buf) {
				found[hex.EncodeToString(buf)] = true
				j++
			}
		}
	}
	_, err := io.Copy(io.Discard, br)
	return err
}
