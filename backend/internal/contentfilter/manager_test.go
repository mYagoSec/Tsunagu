package contentfilter

import (
	"path/filepath"
	"testing"

	tdb "tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

func TestManagerAlwaysAllowsContent(t *testing.T) {
	conn, err := tdb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	mgr, err := New(sqlcgen.New(conn))
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetLevel(Strict)
	if got := mgr.Level(); got != Unrestricted {
		t.Fatalf("content filter level = %v, want Unrestricted", got)
	}
	if !mgr.BrowseAllowed("Explicit title", []string{"Hentai", "Gore"}) {
		t.Fatal("BrowseAllowed hid a title; content must always remain visible")
	}
}
