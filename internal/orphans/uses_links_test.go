package orphans

import (
	"testing"

	"github.com/enola-labs/enola/internal/facts"
)

// A symbol named only through uses_type or uses_value, by a declaration or by
// module-level code, is used.
func TestDetect_UseLinksCountAsReferences(t *testing.T) {
	sym := func(name, kind string, rels ...facts.Relation) facts.Fact {
		return facts.Fact{Kind: facts.KindSymbol, Name: name, File: "src/a.ts",
			Props: map[string]any{"symbol_kind": kind, "exported": true}, Relations: rels}
	}
	store := facts.NewStore()
	store.Add(
		sym("src.typed", facts.SymbolFunc),
		sym("src.passed", facts.SymbolFunc),
		sym("src.fileLevel", facts.SymbolFunc),
		sym("src.lost", facts.SymbolFunc),
		sym("src.user", facts.SymbolFunc,
			facts.Relation{Kind: facts.RelUsesType, Target: "src.typed"},
			facts.Relation{Kind: facts.RelUsesValue, Target: "src.passed"}),
		facts.Fact{Kind: facts.KindFileRef, Name: "src/b.ts", File: "src/b.ts",
			Relations: []facts.Relation{{Kind: facts.RelUsesValue, Target: "src.fileLevel"}}},
	)
	orphan := map[string]bool{}
	for _, o := range Detect(store) {
		orphan[o.Name] = true
	}
	for _, used := range []string{"src.typed", "src.passed", "src.fileLevel"} {
		if orphan[used] {
			t.Errorf("%s reported as orphan", used)
		}
	}
	if !orphan["src.lost"] {
		t.Errorf("unused symbol not reported; orphans=%v", orphan)
	}
}
