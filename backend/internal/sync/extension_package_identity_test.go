package sync

import (
	"errors"
	"database/sql"
	"testing"
)

func TestUniqueExtensionIDForPackageName(t *testing.T) {
	t.Run("no match", func(t *testing.T) {
		if _, err := uniqueExtensionIDForPackageName("org.example.reader", nil); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("no-match error = %v, want sql.ErrNoRows", err)
		}
	})
	t.Run("exactly one match", func(t *testing.T) {
		id, err := uniqueExtensionIDForPackageName("org.example.reader", []int64{42})
		if err != nil || id != 42 {
			t.Fatalf("unique match = (%d, %v), want (42, nil)", id, err)
		}
	})
	t.Run("duplicate across repositories", func(t *testing.T) {
		if _, err := uniqueExtensionIDForPackageName("org.example.reader", []int64{42, 91}); !errors.Is(err, ErrAmbiguousExtensionPackageName) {
			t.Fatalf("ambiguous error = %v, want ErrAmbiguousExtensionPackageName", err)
		}
	})
	t.Run("invalid local ID", func(t *testing.T) {
		if _, err := uniqueExtensionIDForPackageName("org.example.reader", []int64{0}); err == nil {
			t.Fatal("invalid local extension ID was accepted")
		}
	})
}
