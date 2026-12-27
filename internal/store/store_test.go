package store

import (
	"path/filepath"
	"testing"
)

// P2-1: Store.Open escapes ?, #, % in SQLite file URI paths.
func TestOpenStoreWithSpecialCharsInPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dir#1?q%20test")
	dbPath := filepath.Join(dir, "tarmac#2?v%25.db")
	st, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("Open with special chars failed: %v", err)
	}
	defer st.Close()
	if _, err := st.ListJobs(nil, 10); err != nil {
		t.Fatalf("ListJobs failed: %v", err)
	}
}
