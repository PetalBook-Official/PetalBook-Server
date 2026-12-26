package store

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// A batch of a load is cut by the size of its texts as well as by its rows, so that
// large drafts are neither all in memory at once nor in one message of the database.
func TestLoadBatchesAreCutBySize(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	w := NewRowWriter(&b)
	sizes := []int{10, 10, 400, 10, 2000, 10, 10, 10, 10, 10}
	for i, n := range sizes {
		if err := w.Write([]any{int64(i), strings.Repeat("x", n), nil}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	r := NewRowReader(&b, 3)
	var got []int
	next := int64(0)
	for {
		args, n, err := readBatch(r, 4, 300)
		if err != nil && err != io.EOF {
			t.Fatal(err)
		}
		if len(args) != 3*n {
			t.Fatalf("%d values for %d rows", len(args), n)
		}
		for i := 0; i < len(args); i += 3 {
			if args[i] != next || len(args[i+1].(string)) != sizes[next] {
				t.Fatalf("row %d: %v", next, args[i])
			}
			next++
		}
		if n > 0 {
			got = append(got, n)
		}
		if err == io.EOF {
			break
		}
	}
	// By size after the third and after the fifth row, then by rows.
	want := []int{3, 2, 4, 1}
	if len(got) != len(want) {
		t.Fatalf("batches %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("batches %v, want %v", got, want)
		}
	}
	if next != int64(len(sizes)) {
		t.Errorf("%d rows read", next)
	}
}
