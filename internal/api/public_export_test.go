package api_test

import (
	"os"
	"path/filepath"
)

func removeAllPublished(a *acc, sid string) error {
	return os.RemoveAll(filepath.Join(a.dir, "published", sid))
}
