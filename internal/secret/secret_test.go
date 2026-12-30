package secret

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSealOpenAndBinding(t *testing.T) {
	t.Setenv(EnvKey, "")
	dir := t.TempDir()
	b := NewBox(dir)
	sealed, err := b.Seal("SPACE00001", "token", []byte("ghp_secret"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "ghp_secret") {
		t.Fatal("plaintext in the sealed text")
	}
	if got, err := b.Open("SPACE00001", "token", sealed); err != nil || string(got) != "ghp_secret" {
		t.Fatalf("%q %v", got, err)
	}
	// Bound to the space and to the purpose.
	if _, err := b.Open("SPACE00002", "token", sealed); !errors.Is(err, ErrCannotDecrypt) {
		t.Fatalf("another space: %v", err)
	}
	if _, err := b.Open("SPACE00001", "ssh-key", sealed); !errors.Is(err, ErrCannotDecrypt) {
		t.Fatalf("another purpose: %v", err)
	}
	// Sealing twice gives different texts (fresh nonce).
	again, _ := b.Seal("SPACE00001", "token", []byte("ghp_secret"))
	if again == sealed {
		t.Fatal("same nonce twice")
	}
	// Tampering, truncation and junk fail cleanly.
	raw := []byte(sealed)
	raw[len(raw)/2] ^= 1
	for _, bad := range []string{string(raw), sealed[:10], "", "!!!not base64!!!"} {
		if _, err := b.Open("SPACE00001", "token", bad); !errors.Is(err, ErrCannotDecrypt) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// Seal leaves the colon to the formats and the keys that come later: a value without one
// is known to be of the first (see Seal), and one with it is none of them.
func TestSealedValuesLeaveRoomForAnotherFormat(t *testing.T) {
	t.Setenv(EnvKey, "")
	b := NewBox(t.TempDir())
	for n := range 100 {
		sealed, err := b.Seal("S", "token", bytes.Repeat([]byte{0xff}, n))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := base64.StdEncoding.Strict().DecodeString(sealed); err != nil || strings.Contains(sealed, ":") {
			t.Fatalf("%q: %v", sealed, err)
		}
		if _, err := b.Open("S", "token", "2:"+sealed); !errors.Is(err, ErrCannotDecrypt) {
			t.Fatalf("a value of another format: %v", err)
		}
	}
}

func TestKeyFileIsCreatedPrivateAndReused(t *testing.T) {
	t.Setenv(EnvKey, "")
	dir := t.TempDir()
	b := NewBox(dir)
	sealed, err := b.Seal("S", "token", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", fi, err)
	}
	// A new Box (a restart) reads the same key.
	if got, err := NewBox(dir).Open("S", "token", sealed); err != nil || string(got) != "x" {
		t.Fatalf("%q %v", got, err)
	}
	// Another data directory has another key.
	if _, err := NewBox(t.TempDir()).Open("S", "token", sealed); !errors.Is(err, ErrCannotDecrypt) {
		t.Fatalf("%v", err)
	}
}

func TestKeyFromTheEnvironmentWinsAndNoFileIsWritten(t *testing.T) {
	dir := t.TempDir()
	for _, v := range []string{strings.Repeat("ab", 32), "a passphrase of some length"} {
		t.Setenv(EnvKey, v)
		b := NewBox(dir)
		sealed, err := b.Seal("S", "ssh-key", []byte("k"))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := NewBox(dir).Open("S", "ssh-key", sealed); err != nil || !bytes.Equal(got, []byte("k")) {
			t.Fatalf("%q %v", got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); err == nil {
		t.Fatal("a key file was written although the environment gave the key")
	}
}

func TestConcurrentFirstUseAgreesOnOneKey(t *testing.T) {
	t.Setenv(EnvKey, "")
	dir := t.TempDir()
	var wg sync.WaitGroup
	sealed := make([]string, 8)
	for i := range sealed {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := NewBox(dir).Seal("S", "token", []byte("same"))
			if err != nil {
				t.Error(err)
			}
			sealed[i] = s
		}()
	}
	wg.Wait()
	b := NewBox(dir)
	for _, s := range sealed {
		if got, err := b.Open("S", "token", s); err != nil || string(got) != "same" {
			t.Fatalf("%q %v", got, err)
		}
	}
}

func TestDeriveGivesAKeyForEachPurposeFromTheBoxKey(t *testing.T) {
	t.Setenv(EnvKey, "")
	dir := t.TempDir()
	a, err := NewBox(dir).Derive("one")
	if err != nil || len(a) != 32 {
		t.Fatalf("%v %d", err, len(a))
	}
	again, _ := NewBox(dir).Derive("one") // another run, the same key file
	other, _ := NewBox(dir).Derive("two")
	elsewhere, _ := NewBox(t.TempDir()).Derive("one")
	if !bytes.Equal(a, again) || bytes.Equal(a, other) || bytes.Equal(a, elsewhere) {
		t.Fatal("a derived key is the box's and the purpose's")
	}
}

func TestFingerprintNeverMakesAKey(t *testing.T) {
	t.Setenv(EnvKey, "")
	dir := t.TempDir()
	fp, src, err := Fingerprint(dir)
	if err != nil || fp != "" || src != SourceNone {
		t.Fatalf("no key: %q %q %v", fp, src, err)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Fingerprint made a key file: %v", err)
	}
	// With a key file: its source, and the same fingerprint as another box on the same key.
	if _, err := NewBox(dir).Derive("x"); err != nil {
		t.Fatal(err)
	}
	fp, src, err = Fingerprint(dir)
	if err != nil || src != SourceFile || len(fp) != 32 {
		t.Fatalf("file key: %q %q %v", fp, src, err)
	}
	if fp2, _, _ := Fingerprint(dir); fp2 != fp {
		t.Errorf("fingerprint changes: %q %q", fp, fp2)
	}
	// The key from the environment wins, and has its own fingerprint.
	t.Setenv(EnvKey, "a passphrase")
	fpe, src, err := Fingerprint(t.TempDir())
	if err != nil || src != SourceEnv || len(fpe) != 32 || fpe == fp {
		t.Fatalf("env key: %q %q %v", fpe, src, err)
	}
}

func TestFingerprintOfFileIgnoresTheEnvironment(t *testing.T) {
	t.Setenv(EnvKey, "")
	dir := t.TempDir()
	if _, err := NewBox(dir).Derive("x"); err != nil {
		t.Fatal(err)
	}
	want, _, _ := Fingerprint(dir)
	t.Setenv(EnvKey, "another key")
	got, err := FingerprintOfFile(dir)
	if err != nil || got != want {
		t.Fatalf("%q %v, want %q", got, err, want)
	}
	if _, err := FingerprintOfFile(t.TempDir()); err == nil {
		t.Error("no file, no fingerprint")
	}
}
