package api

import (
	"encoding/json"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"petalbook.app/core/engine/space"
)

// Not parallel: what it measures is of the whole process.
func TestAChangeOfTooManyFilesIsReadNoFurther(t *testing.T) {
	head := `{"form":1,"change":"c","files":[`
	for _, x := range []struct {
		name, body string
		most       uint64 // MiB it may take
	}{
		{"empty files", head + strings.Repeat("{},", 8<<20/3) + "{}]}", 40},
		{"text", head + strings.Repeat(`{"content":"`+strings.Repeat("a", 1<<20)+`"},`, 100) + "{}]}", 300},
	} {
		raw := []byte(x.body)
		var was, is runtime.MemStats
		runtime.ReadMemStats(&was)
		rec := httptest.NewRecorder()
		_, ok := readChange(rec, raw)
		runtime.ReadMemStats(&is)
		if ok || rec.Code != 413 || !strings.Contains(rec.Body.String(), "change_too_large") {
			t.Errorf("%s: %v %d %s", x.name, ok, rec.Code, rec.Body)
		}
		if took := (is.TotalAlloc - was.TotalAlloc) >> 20; took > x.most {
			t.Errorf("%s: %d MiB for a body of %d MiB", x.name, took, len(raw)>>20)
		}
	}
	for _, body := range []string{head + strings.Repeat("{},", space.MaxApplyFiles-1) + "{}]}", `{"form":1,"files":null}`, `{"form":1}`} {
		if _, ok := readChange(httptest.NewRecorder(), []byte(body)); !ok {
			t.Errorf("refused: %.80s", body)
		}
	}
	for _, body := range []string{`{"form":1,"files":{}}`, `{"form":1,"files":3}`, head + `3]}`, head + `{"content":3}]}`} {
		rec := httptest.NewRecorder()
		if _, ok := readChange(rec, []byte(body)); ok || rec.Code != 400 || !json.Valid(rec.Body.Bytes()) {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
}
