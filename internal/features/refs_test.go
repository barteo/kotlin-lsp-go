package features

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/barteo/kotlin-compiler-go/analysis"
	"github.com/barteo/kotlin-compiler-go/psi"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// TestRefs checks, for every name of the workspace and semantic test
// modules, that its key is the same from Refs as from the analysis they
// are of, and that it is among the occurrences of that key's declaration.
func TestRefs(t *testing.T) {
	jar, err := analysis.FindStdlib()
	if err != nil {
		t.Skipf("no kotlin-stdlib.jar (set KOTLIN_HOME): %v", err)
	}
	lib, err := analysis.OpenLibrary(analysis.Config{NoJDK: true, ClassPath: []string{jar}, ModuleName: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	names, occurrences := 0, 0
	for _, dir := range slices.Concat(glob(t, "testdata/workspace/*"), glob(t, "testdata/semantic/*")) {
		paths := glob(t, filepath.Join(dir, "*.kt"))
		var files []*File
		var snaps []*psi.Snapshot
		for _, p := range paths {
			src, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			f := NewFile(protocol.DocumentURI("file:///"+p), p, string(src), protocol.UTF16)
			files, snaps = append(files, f), append(snaps, f.Snapshot)
		}
		if len(files) == 0 {
			continue
		}
		res, err := lib.Analyze(context.Background(), snaps, analysis.Options{})
		if err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		a := NewAnalysis(res, "test", files, paths, nil)
		var refs []*Refs
		for _, f := range files {
			refs = append(refs, NewRefs(a, f))
		}
		for i, f := range files {
			psi.WalkNodes(f.Snapshot.RootNode(), func(n psi.NodeRef) bool {
				if !n.IsLeaf() || n.IsTrivia() || !isWord(n.Text()) {
					return true
				}
				pos := f.Mapper.Position(n.Range().Start)
				want, ok := KeyAt(a, f, pos)
				got, gotOK := refs[i].KeyAt(a, pos)
				if !gotOK {
					// this, super, operators and keywords are the analysis's.
					if p := n.Parent().NumericKind(); ok && want.Valid() && (p == psi.KindREFERENCE_EXPRESSION || isDeclaration(n.Parent())) {
						t.Errorf("%s: no key at %s (%v), want %+v", f.Snapshot.Path(), n.Text(), pos, want)
					}
					return true
				}
				if !ok {
					// An imported class: an analysis has no fact there.
					if !strings.HasPrefix(strings.TrimSpace(lineAt(f, pos)), "import ") {
						t.Errorf("%s: key %+v at %s (%v), want none", f.Snapshot.Path(), got, n.Text(), pos)
					}
					return true
				}
				names++
				if got != want {
					t.Errorf("%s: key at %s (%v):\n got %+v\nwant %+v", f.Snapshot.Path(), n.Text(), pos, got, want)
				}
				// Asked for its declaration, the file lists the name, and
				// what it lists has that key, or is a constructor's call or
				// an import, which name the class.
				self := false
				for _, o := range refs[i].Occurrences(NewQuery(a, want)) {
					occurrences++
					self = self || o.Node.Range().Start == n.Range().Start
					if k, ok := KeyAt(a, f, f.Mapper.Position(o.Node.Range().Start)); ok && k != want && k.Kind != "constructor" && want.Kind != "constructor" {
						t.Errorf("%s: %+v at %v among the occurrences of %+v", f.Snapshot.Path(), k, f.Mapper.Position(o.Node.Range().Start), want)
					}
				}
				if !self && want.Valid() {
					t.Errorf("%s: %s (%v) isn't among the occurrences of %+v", f.Snapshot.Path(), n.Text(), pos, want)
				}
				return true
			})
		}
	}
	if names < 100 || occurrences < 300 {
		t.Errorf("only %d names and %d occurrences compared", names, occurrences)
	}
}

func glob(t *testing.T, pattern string) []string {
	t.Helper()
	ps, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

func lineAt(f *File, pos protocol.Position) string {
	return strings.Split(f.Mapper.Text(), "\n")[pos.Line]
}
