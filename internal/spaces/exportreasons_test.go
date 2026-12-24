package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

func TestTheCodeOfWhyAnExportFailed(t *testing.T) {
	t.Parallel()
	// What the handler found: the code and the sentence are of the same error.
	for _, c := range []struct {
		err  error
		code string
	}{
		{fmt.Errorf("x: %w", ErrExportsFull), export.FailedFull},
		{export.ErrEmpty, export.FailedNoPages},
		{space.ErrNotFound, export.FailedNotFound},
		{ErrNotFound, export.FailedNotFound},
		{ErrExportDenied, export.FailedForbidden},
		{ErrDisabled, export.FailedDisabled},
		{context.Canceled, export.FailedCanceled},
		{errors.New("open /srv/data/x: permission denied"), export.FailedOther},
	} {
		if code, msg := exportFailure(c.err); code != c.code || msg == "" || strings.Contains(msg, "/") {
			t.Errorf("%v: %q, %q", c.err, code, msg)
		}
	}
	kept, _ := json.Marshal(store.ExportResult{ErrorCode: export.FailedNoPages})
	for _, c := range []struct {
		job  store.Job
		want string
	}{
		{store.Job{State: store.JobQueued}, ""},
		{store.Job{State: store.JobRunning}, ""},
		{store.Job{State: store.JobDone}, ""},
		{store.Job{State: store.JobFailed, Error: "s", Result: kept}, export.FailedNoPages},
		{store.Job{State: store.JobCancelled, Result: kept}, export.FailedCanceled},
		{store.Job{State: store.JobInterrupted}, export.FailedInterrupted},
		// The third start that a stop broke: nothing was written but the state.
		{store.Job{State: store.JobFailed}, export.FailedInterrupted},
		{store.Job{State: store.JobFailed, Failed: []store.JobFailure{{ID: "*", Code: "internal"}}}, export.FailedOther},
		{store.Job{State: store.JobFailed, Error: "an internal error stopped the job"}, export.FailedOther},
	} {
		if got := ExportErrorCode(&c.job); got != c.want {
			t.Errorf("%+v: %q, want %q", c.job, got, c.want)
		}
	}
}

func TestTheResultKeepsALackForEachLine(t *testing.T) {
	t.Parallel()
	var lacks []export.Lack
	for i := range maxWarnings + 7 {
		lacks = append(lacks, export.Lack{Code: export.LackBucket, Space: "No\ntes", Path: fmt.Sprintf("assets/a\r%d", i)})
	}
	r := exportResult("E", linesOf(lacks), lacks, len(lacks))
	lines := strings.Split(r.Warnings, "\n")
	if len(lines) != maxWarnings+1 || len(r.Lacks) != len(lines) || r.Missing != maxWarnings+7 {
		t.Fatalf("%d lines, %d lacks, %d missing", len(lines), len(r.Lacks), r.Missing)
	}
	if last := r.Lacks[maxWarnings]; last != (export.Lack{Code: export.LackMore, Count: 7}) || lines[maxWarnings] != last.Line() {
		t.Fatalf("the last: %+v, %q", last, lines[maxWarnings])
	}
	for i, l := range r.Lacks[:maxWarnings] {
		if l.Space != "No tes" || l.Path != fmt.Sprintf("assets/a %d", i) || lines[i] != l.Line() {
			t.Fatalf("%d: %+v, %q", i, l, lines[i])
		}
	}
	// A person's lines are paths only.
	r = exportResult("E", []string{"a.md: assets/x.png"}, make([]export.Lack, 1), 1)
	if r.Warnings != "a.md: assets/x.png" || len(r.Lacks) != 1 || r.Lacks[0] != (export.Lack{}) {
		t.Fatalf("%+v", r)
	}
}
