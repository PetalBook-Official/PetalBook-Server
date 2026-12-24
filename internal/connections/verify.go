package connections

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"strconv"
)

// verifyTail is how much of a file is held back until its hash agrees.
const verifyTail = 32 << 10

type verifier struct {
	rc    io.ReadCloser
	h     hash.Hash
	id    string
	early int64 // still to be given out before the tail
	tail  int
	last  *bytes.Reader // the tail, once it was checked
	err   error
}

// VerifyContents checks a whole file of size bytes against its blob id (SHA-1
// or SHA-256, by the id's length) as it is read. The last bytes are given out
// only when the hash agrees; otherwise the reading ends with an error that has
// ErrContentMismatch under it. It is for whole files only, not parts.
func VerifyContents(rc io.ReadCloser, id string, size int64) (io.ReadCloser, error) {
	if !IsBlobID(id) || size < 0 {
		return nil, errors.New("connections: a file is checked by its blob id and size")
	}
	h := sha1.New()
	if len(id) == 64 {
		h = sha256.New()
	}
	h.Write([]byte("blob " + strconv.FormatInt(size, 10) + "\x00"))
	tail := min(size, verifyTail)
	return &verifier{rc: rc, h: h, id: id, early: size - tail, tail: int(tail)}, nil
}

func (v *verifier) mismatch(cause error) error {
	e := MismatchError("")
	if cause != nil {
		e.Err = errors.Join(ErrContentMismatch, cause)
	}
	return e
}

// finish reads the tail, makes sure nothing follows and compares the hash.
func (v *verifier) finish() error {
	b := make([]byte, v.tail+1)
	n, err := io.ReadFull(v.rc, b[:v.tail])
	if n < v.tail {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return v.mismatch(io.ErrUnexpectedEOF)
		}
		return err
	}
	switch n, err := io.ReadFull(v.rc, b[v.tail:]); {
	case n > 0:
		return v.mismatch(nil)
	case err != io.EOF:
		return err
	}
	v.h.Write(b[:v.tail])
	if hex.EncodeToString(v.h.Sum(nil)) != v.id {
		return v.mismatch(nil)
	}
	v.last = bytes.NewReader(b[:v.tail])
	return nil
}

func (v *verifier) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	if v.early > 0 {
		n, err := v.rc.Read(p[:min(int64(len(p)), v.early)])
		v.early -= int64(n)
		v.h.Write(p[:n])
		if err == io.EOF {
			err = v.mismatch(io.ErrUnexpectedEOF)
		}
		v.err = err
		return n, err
	}
	if v.last == nil {
		if v.err = v.finish(); v.err != nil {
			return 0, v.err
		}
	}
	return v.last.Read(p)
}

func (v *verifier) Close() error { return v.rc.Close() }
