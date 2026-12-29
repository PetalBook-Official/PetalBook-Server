package periodic

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestARunIsRecorded(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	l := New(func() time.Time { return now })
	l.Add("a", time.Hour, time.Hour)
	w := l.All()[0]
	if w.Ran || !w.Started.IsZero() || !w.Next.Equal(now.Add(time.Hour)) || w.Late(now) {
		t.Fatalf("before its first run: %+v", w)
	}
	if !w.Late(now.Add(2 * time.Hour)) {
		t.Fatal("a run that never came is not late")
	}
	now = now.Add(time.Hour)
	began := now
	_ = l.Run(context.Background(), "a", func() error {
		if !l.All()[0].Running {
			t.Error("not running while it runs")
		}
		now = now.Add(3 * time.Second)
		return errors.New("no answer from https://ann:hunter2@git.example/x?token=abc")
	})
	w = l.All()[0]
	if w.Running || !w.Ran || !w.Started.Equal(began) || w.Took != 3*time.Second || !w.Next.Equal(began.Add(time.Hour)) {
		t.Fatalf("%+v", w)
	}
	if w.Error != "no answer from https://git.example/x" {
		t.Fatalf("the error shown: %q", w.Error)
	}
	_ = l.Run(context.Background(), "a", func() error { return nil })
	if w = l.All()[0]; w.Error != "" {
		t.Fatalf("a run that worked keeps the error of the one before: %+v", w)
	}
}

func TestARunTheServersStopCutShortIsNoFailure(t *testing.T) {
	l := New(nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = l.Run(ctx, "a", func() error { return ctx.Err() })
	if w := l.All()[0]; w.Ran || w.Error != "" || w.Running {
		t.Fatalf("%+v", w)
	}
}

func TestANilLogRunsTheWork(t *testing.T) {
	var l *Log
	ran := false
	l.Add("a", 0, 0)
	l.Next("a", time.Time{})
	if err := l.Run(context.Background(), "a", func() error { ran = true; return nil }); err != nil || !ran || l.All() != nil {
		t.Fatal(err, ran)
	}
}

func TestWorkThatCouldNotGoOnFailed(t *testing.T) {
	l := New(nil)
	l.Add("x", 0, 0)
	l.Fail("x", errors.New("no database"))
	if w := l.All()[0]; !w.Ran || w.Error != "no database" || !w.Started.IsZero() {
		t.Fatalf("%+v", w)
	}
	var none *Log
	none.Fail("x", errors.New("no"))
}

func TestPlainKeepsNoPassword(t *testing.T) {
	for in, want := range map[string]string{
		"get https://ann:pw@host/x?token=1 refused": "get https://host/x refused",
		"get https://ann:p@ss@host/x":               "get https://host/x",
		"get https://ann:p/w@host/x":                "get https://host/x",
	} {
		if got := Plain(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestPlainIsShort(t *testing.T) {
	if s := Plain("a\nb " + strings.Repeat("宽", 400)); len([]rune(s)) != maxError+1 || strings.Contains(s, "\n") {
		t.Fatalf("%q", s)
	}
}
