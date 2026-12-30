package facts

import "testing"

// Use links are traversable but are not change-risk coupling.
func TestUseLinksStayOutOfCouplingDegrees(t *testing.T) {
	s := NewStore()
	s.Add(
		Fact{Kind: KindSymbol, Name: "a.T", File: "a.ts"},
		Fact{Kind: KindSymbol, Name: "a.f", File: "a.ts", Relations: []Relation{
			{Kind: RelUsesType, Target: "a.T"}, {Kind: RelUsesValue, Target: "a.T"},
		}},
	)
	g, err := NewGraph(s.All())
	if err != nil {
		t.Fatal(err)
	}
	if got := g.ArchitecturalFanIn("a.T"); got != 0 {
		t.Errorf("fan-in = %d, want 0", got)
	}
	if got := g.ArchitecturalFanOut("a.f"); got != 0 {
		t.Errorf("fan-out = %d, want 0", got)
	}
	if got := len(g.ReverseEdges("a.T")); got != 2 {
		t.Errorf("reverse edges = %d, want 2", got)
	}
}
