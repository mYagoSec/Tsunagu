package graph

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/ast"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
)

func TestInstanceIDIsCreatedOnceAndKept(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	r := &Resolver{Q: sqlcgen.New(conn)}

	first, err := r.instanceID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 32 {
		t.Fatalf("want a 32-char hex id, got %q", first)
	}
	again, err := r.instanceID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again != first {
		t.Fatalf("id changed between calls: %q then %q", first, again)
	}
}

func aboutSelectionContext(selections ast.SelectionSet) context.Context {
	ctx := graphql.WithOperationContext(context.Background(), &graphql.OperationContext{})
	return graphql.WithFieldContext(ctx, &graphql.FieldContext{
		Object: "Query",
		Field:  graphql.CollectedField{Selections: selections},
	})
}

func TestAboutDoesNotRequireSQLiteWhenInstanceIDIsNotSelected(t *testing.T) {
	r := &Resolver{Name: "Tsunagu", Version: "test-version", BuildTime: "test-build"}
	ctx := aboutSelectionContext(ast.SelectionSet{
		&ast.Field{Name: "name"},
		&ast.Field{Name: "version"},
		&ast.Field{Name: "buildTime"},
	})

	about, err := r.Query().About(ctx)
	if err != nil {
		t.Fatalf("About() should not require SQLite when instanceId is not selected: %v", err)
	}
	if about.Name != "Tsunagu" || about.Version != "test-version" || about.BuildTime != "test-build" {
		t.Fatalf("unexpected About payload: %+v", about)
	}
	if about.InstanceID != "" {
		t.Fatalf("unrequested instanceId should not be loaded, got %q", about.InstanceID)
	}
}

func TestAboutLoadsInstanceIDWhenSelected(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "about.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	r := &Resolver{Q: sqlcgen.New(conn), Name: "Tsunagu"}
	ctx := aboutSelectionContext(ast.SelectionSet{&ast.Field{Name: "instanceId"}})

	about, err := r.Query().About(ctx)
	if err != nil {
		t.Fatalf("About() should load instanceId when selected: %v", err)
	}
	if len(about.InstanceID) != 32 {
		t.Fatalf("want a 32-character instanceId, got %q", about.InstanceID)
	}
}

func TestAboutWithoutGraphQLContextDoesNotRequireSQLite(t *testing.T) {
	r := &Resolver{Name: "Tsunagu"}
	if _, err := r.Query().About(context.Background()); err != nil {
		t.Fatalf("About() without a GraphQL field context should not require SQLite: %v", err)
	}
}
