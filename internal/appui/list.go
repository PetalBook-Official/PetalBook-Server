package appui

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The apps' limits, in bytes: what is larger they refuse.
const (
	maxList    = 1_000_000
	maxArchive = 100_000_000
)

// list is what follows the signature in <platform>.list.
type list struct {
	Platform   string  `json:"platform"`
	Serial     int64   `json:"serial"`
	Interfaces []offer `json:"interfaces"`
}

type offer struct {
	Version string `json:"version"`
	App     struct {
		From   string  `json:"from"`
		Before *string `json:"before"`
	} `json:"app"`
	Engine int    `json:"engine"`
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func readList(root *os.Root, name string) ([]byte, error) {
	info, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("the list is not a file")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxList+1))
	if err == nil && len(b) > maxList {
		err = fmt.Errorf("the list has more than %d bytes", maxList)
	}
	return b, err
}

// parse checks the signature before it reads anything of the list, and then
// that every app can read all of it: one wrong offer refuses the whole.
func parse(file []byte, platform string, keys Keys) (l list, signer ed25519.PublicKey, err error) {
	line, signed, _ := bytes.Cut(file, []byte("\n"))
	signature, err := base64.StdEncoding.Strict().DecodeString(string(line))
	if err != nil || len(line) != base64.StdEncoding.EncodedLen(ed25519.SignatureSize) || len(signature) != ed25519.SignatureSize {
		return l, nil, errors.New("the list does not begin with a signature")
	}
	for _, key := range []ed25519.PublicKey{keys.First, keys.Reserve} {
		if key != nil && ed25519.Verify(key, signed, signature) {
			signer = key
		}
	}
	if signer == nil {
		return l, nil, errors.New("the signature of the list is of neither key, or the list is cut or changed")
	}
	if err := json.Unmarshal(signed, &l); err != nil || l.Interfaces == nil {
		return l, nil, errors.New("what is signed is not a list")
	}
	if l.Platform != platform {
		return l, nil, fmt.Errorf("the list is for the platform %q", l.Platform)
	}
	if l.Serial < 1 {
		return l, nil, fmt.Errorf("the serial %d is not above 0", l.Serial)
	}
	for _, i := range l.Interfaces {
		if err := i.check(platform); err != nil {
			return l, nil, fmt.Errorf("the interface %q: %w", i.Version, err)
		}
	}
	return l, signer, nil
}

var isSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString

func (i offer) check(platform string) error {
	if _, err := version(i.Version); err != nil {
		return err
	}
	from, err := version(i.App.From)
	if err != nil {
		return err
	}
	if i.App.Before != nil {
		before, err := version(*i.App.Before)
		if err != nil {
			return err
		}
		if slices.Compare(from[:], before[:]) >= 0 {
			return errors.New("it is for no version of the app")
		}
	}
	switch {
	case i.Engine < 0:
		return errors.New("its engine is below 0")
	case i.URL != Prefix+platform+"/"+i.Version+".zip":
		return fmt.Errorf("its address is not %s%s/%s.zip", Prefix, platform, i.Version)
	case i.Size < 1 || i.Size > maxArchive:
		return fmt.Errorf("its size is not 1 to %d bytes", maxArchive)
	case !isSHA256(i.SHA256):
		return errors.New("its hash is not a SHA-256 in lower case")
	}
	return nil
}

// version reads 1 to 4 numbers of at most 9 digits with points between them,
// as the apps do; what is left out is zero.
func version(s string) (v [4]int, err error) {
	parts := strings.Split(s, ".")
	for n, part := range parts {
		number, err := strconv.ParseUint(part, 10, 32)
		if n >= len(v) || len(part) > 9 || err != nil {
			return v, fmt.Errorf("%q is not a version", s)
		}
		v[n] = int(number)
	}
	return v, nil
}
