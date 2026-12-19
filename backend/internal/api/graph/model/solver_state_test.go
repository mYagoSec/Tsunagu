package model

import "testing"

func TestSolverStateStartingIsValid(t *testing.T) {
	var state SolverState
	if err := state.UnmarshalGQL("STARTING"); err != nil {
		t.Fatalf("UnmarshalGQL(STARTING): %v", err)
	}
	if state != SolverStateStarting {
		t.Fatalf("state = %q, want %q", state, SolverStateStarting)
	}
	if !state.IsValid() {
		t.Fatal("STARTING should be a valid GraphQL SolverState")
	}
}
