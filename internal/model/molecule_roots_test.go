package model

import (
	"slices"
	"testing"
)

// TestMoleculeRootsDeclaredByListsEachPourersRootsOnceInOrder is M1: the
// roots come back de-duplicated, in first-declaration order, per pourer, and
// a declaration with an empty root names nothing.
func TestMoleculeRootsDeclaredByListsEachPourersRootsOnceInOrder(t *testing.T) {
	board := Board{}.WithMoleculeDeclarations([]MoleculeDeclaration{
		{Root: "r1", PouredBy: "A"},
		{Root: "r2", PouredBy: "B"},
		{Root: "r1", PouredBy: "A"},
		{Root: "", PouredBy: "A"},
		{Root: "r3", PouredBy: "A"},
	})
	if got, want := board.MoleculeRootsDeclaredBy("A"), []string{"r1", "r3"}; !slices.Equal(got, want) {
		t.Errorf("MoleculeRootsDeclaredBy(A) = %v, want %v", got, want)
	}
	if got, want := board.MoleculeRootsDeclaredBy("B"), []string{"r2"}; !slices.Equal(got, want) {
		t.Errorf("MoleculeRootsDeclaredBy(B) = %v, want %v", got, want)
	}
}

// TestMoleculeRootsDeclaredByIsNilWhenNothingIsDeclared is M2: an empty run
// id and a run that poured nothing both read nil.
func TestMoleculeRootsDeclaredByIsNilWhenNothingIsDeclared(t *testing.T) {
	board := Board{}.WithMoleculeDeclarations([]MoleculeDeclaration{{Root: "r1", PouredBy: "A"}})
	for _, runID := range []string{"", "unknown"} {
		if got := board.MoleculeRootsDeclaredBy(runID); got != nil {
			t.Errorf("MoleculeRootsDeclaredBy(%q) = %v, want nil", runID, got)
		}
	}
}

// TestMoleculeRootsDeclaredByAnswersThroughForDomain is M3: narrowing a board
// to a domain carries the declaration history unnarrowed.
func TestMoleculeRootsDeclaredByAnswersThroughForDomain(t *testing.T) {
	board := Board{}.WithMoleculeDeclarations([]MoleculeDeclaration{{Root: "r1", PouredBy: "A"}})
	if got, want := board.ForDomain("x").MoleculeRootsDeclaredBy("A"), []string{"r1"}; !slices.Equal(got, want) {
		t.Errorf("ForDomain(x).MoleculeRootsDeclaredBy(A) = %v, want %v", got, want)
	}
}
