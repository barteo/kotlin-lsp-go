package features

import (
	"slices"
	"strings"
	"unique"

	"github.com/barteo/kotlin-compiler-go/analysis"
	"github.com/barteo/kotlin-compiler-go/psi"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// Sources gives a file of the workspace by its path: the current one, or
// an Analysis's. It returns nil for a file it doesn't have.
type Sources interface {
	File(path string) *File
}

// Refs are what the names in a file refer to, taken from an analysis that
// checked it: enough to answer where a declaration is referred to, what
// extends a class and what a name in the file is, in a fraction of the
// analysis's memory, so that the analysis can go.
//
// Refs hold while the file is the same and no Change of the others affects
// it. Such changes still move declarations, so one in another file is kept
// as its ID there (File.decls), which it doesn't change.
type Refs struct {
	File    *File
	refs    []ref // by node
	classes []classRef
}

// ref is a name in the file.
type ref struct {
	node psi.NodeID // the identifier, reference or named argument's name
	occ  int8       // its Occurrence kind, or notOccurrence
	key  unique.Handle[refKey]
	// name is the class a type reference or a qualifier names, or the
	// qualified name an import directive imports or names on the way.
	name unique.Handle[string]
}

// notOccurrence is the kind of a ref that says what its name is but isn't
// one of a declaration's Occurrences.
const notOccurrence = -1

// refKey is a Key that outlives changes of other files: id and owner are
// the IDs of the declarations at Offset and Owner in another file, whose
// offsets are then 0; 0 for a declaration that has none.
type refKey struct {
	Key
	id, owner uint64
}

// classRef is a class, interface or object the file declares.
type classRef struct {
	node               psi.NodeID
	fq                 string
	supertypes, direct []string // all, and those it lists
}

var noName = unique.Make("")

// NewRefs returns the references of f, a file a checked.
func NewRefs(a *Analysis, f *File) *Refs {
	r := &Refs{File: f}
	path := f.Snapshot.Path()
	seen := map[Key]unique.Handle[refKey]{}
	intern := func(k Key) unique.Handle[refKey] {
		h, ok := seen[k]
		if !ok {
			h = unique.Make(portable(a, path, k))
			seen[k] = h
		}
		return h
	}
	syms := map[uint32]Key{}
	add := func(node psi.NodeRef, occ int8, t target, ok bool, name string) {
		var k Key
		if ok {
			if t.fact.Call == nil && t.sym.ID != 0 {
				var have bool
				if k, have = syms[t.sym.ID]; !have {
					k = t.key(a)
					syms[t.sym.ID] = k
				}
			} else {
				k = t.key(a)
			}
		}
		h := noName
		if name != "" {
			h = unique.Make(name)
		}
		if occ != notOccurrence || k.Valid() {
			r.refs = append(r.refs, ref{node: node.ID(), occ: occ, key: intern(k), name: h})
		}
	}
	fact := func(n psi.NodeRef) (analysis.Fact, bool) {
		return a.Result.Fact(analysis.ElementID{Snapshot: f.Snapshot.ID(), Node: n.ID()})
	}
	psi.WalkNodes(f.Snapshot.RootNode(), func(n psi.NodeRef) bool {
		if n.IsLeaf() {
			return false
		}
		switch kind := n.NumericKind(); kind {
		case psi.KindPACKAGE_DIRECTIVE:
			return false
		case psi.KindIMPORT_DIRECTIVE:
			// Each class in the path, and the name it imports.
			fq, names := "", importNames(n)
			for i, x := range names {
				fq = strings.TrimPrefix(fq+"."+strings.Trim(x.Name(), "`"), ".")
				last := i == len(names)-1 && !n.IsAllUnder()
				cls, class := a.Class(fq)
				if !last && !class && !capitalized(strings.Trim(x.Name(), "`")) {
					continue // a package
				}
				var t target
				ok := class && a.declared(cls.ID)
				if ok {
					t.sym = cls
				} else if leaf := x.FirstChild(); last && leaf.Valid() {
					t, ok = targetOf(a, f, leaf) // a member's or a function's
				}
				add(x, OccurrenceImport, t, ok, fq)
			}
			return false
		case psi.KindREFERENCE_EXPRESSION:
			leaf := n.FirstChild()
			t, ok := target{}, false
			if leaf.Valid() && leaf.IsLeaf() {
				t, ok = targetOf(a, f, leaf)
			}
			if p := n.Parent(); p.NumericKind() == psi.KindVALUE_ARGUMENT_NAME {
				if ok {
					add(n, OccurrenceNamedArgument, t, ok, "")
				}
				return false
			} else if p.NumericKind() == psi.KindUSER_TYPE && p.ChildKind(psi.KindREFERENCE_EXPRESSION) == n {
				occ, name := int8(notOccurrence), t.class
				if name != "" {
					occ = OccurrenceRead
				} else if fa, ok := fact(p); ok && fa.Type != nil && strings.HasSuffix("."+fa.Type.Name, "."+strings.Trim(n.Name(), "`")) {
					// Not by an alias.
					occ, name = OccurrenceRead, fa.Type.Name
				}
				add(n, occ, t, ok, name)
				return true
			}
			if ok && t.class != "" {
				add(n, OccurrenceRead, t, ok, t.class)
				return true
			}
			occ := int8(notOccurrence)
			if ok && t.node == n && (t.fact.Symbol != 0 || t.fact.Call != nil) {
				occ = OccurrenceRead
				if isAssigned(n) {
					occ = OccurrenceWrite
				}
			}
			add(n, occ, t, ok, "")
			return true
		case psi.KindCLASS, psi.KindOBJECT_DECLARATION:
			if fa, ok := fact(n); ok && fa.Symbol != 0 {
				if sym, ok := a.Result.Symbol(fa.Symbol); ok && sym.Kind == "class" {
					r.classes = append(r.classes, classRef{node: n.ID(), fq: intr(sym.QualifiedName), supertypes: intrAll(sym.Supertypes), direct: intrAll(directSupertypes(a, f, n))})
				}
			}
		}
		if isDeclaration(n) || n.NumericKind() == psi.KindENUM_ENTRY {
			if id := n.NameIdentifier(); id.Valid() {
				if t, ok := targetOf(a, f, id); ok {
					add(id, OccurrenceDeclaration, t, ok, "")
				}
			}
		}
		return true
	})
	slices.SortFunc(r.refs, func(a, b ref) int { return int(a.node) - int(b.node) })
	r.refs = slices.Clip(r.refs)
	return r
}

// intr returns a copy of s shared by all equal strings, which doesn't keep
// the analysis s is of.
func intr(s string) string { return unique.Make(s).Value() }

func intrAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = intr(s)
	}
	return out
}

// portable returns k, in an analysis of files of src, as a file at path
// keeps it.
func portable(src Sources, path string, k Key) refKey {
	rk := refKey{Key: k}
	if k.Path == "" || k.Path == path {
		return rk
	}
	f := src.File(k.Path)
	if f == nil {
		return rk
	}
	if rk.id = f.decls().id(k.Offset); rk.id != 0 {
		rk.Offset = 0
	}
	if k.Owner >= 0 {
		if rk.owner = f.decls().id(k.Owner); rk.owner != 0 {
			rk.Owner = 0
		}
	}
	return rk
}

// current returns the key rk stands for among src's current files.
func (rk refKey) current(src Sources) (Key, bool) {
	k := rk.Key
	if rk.id == 0 {
		return k, k.Valid()
	}
	f := src.File(k.Path)
	if f == nil {
		return Key{}, false
	}
	var ok bool
	if k.Offset, ok = f.decls().byID[rk.id]; !ok {
		return Key{}, false
	}
	if rk.owner != 0 {
		if k.Owner, ok = f.decls().byID[rk.owner]; !ok {
			return Key{}, false
		}
	}
	return k, true
}

// Query is a declaration to look for in Refs.
type Query struct {
	k  Key
	id uint64 // k's ID among its file's declarations, or 0
}

// NewQuery returns the query for k, whose file is one of src's.
func NewQuery(src Sources, k Key) Query {
	return Query{k: k, id: portable(src, "", k).id}
}

// matches reports whether the key kk of a name in the file at path is the
// query's declaration.
func (q Query) matches(path string, kk refKey) bool {
	k := q.k
	switch {
	case kk.Path != k.Path:
		return false
	case kk.Path == "":
		return kk.Lib == k.Lib
	case kk.Path == path || kk.id == 0:
		return kk.Offset == k.Offset
	}
	return kk.id == q.id
}

// Occurrences returns the occurrences of the query's declaration in the
// file, in order, as Occurrences does from an analysis.
func (r *Refs) Occurrences(q Query) []Occurrence {
	if !q.k.Valid() {
		return nil
	}
	path := r.File.Snapshot.Path()
	k := q.k
	var out []Occurrence
	// A file's keys are few and repeat: each handle is compared once.
	known := map[unique.Handle[refKey]]bool{}
	fq := noName
	if k.FQ != "" {
		fq = unique.Make(k.FQ)
	}
	for _, x := range r.refs {
		if x.occ == notOccurrence {
			continue
		}
		hit := false
		switch {
		case x.occ == OccurrenceImport:
			kk := x.key.Value()
			hit = fq != noName && x.name == fq || kk.Valid() && kk.Kind == k.Kind && q.matches(path, kk)
		case x.name != noName:
			hit = k.Kind == "class" && x.name == fq
		default:
			var ok bool
			if hit, ok = known[x.key]; !ok {
				kk := x.key.Value()
				hit = q.matches(path, kk) || k.Kind == "class" && kk.Kind == "constructor" && kk.Class == k.Class && k.Class != ""
				known[x.key] = hit
			}
			if hit && x.occ == OccurrenceDeclaration {
				// The declaration itself, not a class's constructor.
				kk := x.key.Value()
				hit = q.matches(path, kk)
			}
		}
		if hit {
			out = append(out, Occurrence{File: r.File, Node: r.File.Snapshot.Node(x.node), Kind: int(x.occ)})
		}
	}
	return out
}

// KeyAt returns the key of the declaration that the name at pos refers to
// or declares, among src's current files. It knows fewer names than an
// analysis does: not this, super and operators.
func (r *Refs) KeyAt(src Sources, pos protocol.Position) (Key, bool) {
	off, err := r.File.Mapper.Offset(pos)
	if err != nil {
		return Key{}, false
	}
	leaf := identifierAt(r.File.Snapshot, off)
	if !leaf.Valid() {
		return Key{}, false
	}
	for _, n := range []psi.NodeRef{leaf, leaf.Parent()} {
		if k, ok := r.keyOf(src, n.ID()); ok {
			return k, true
		}
	}
	return Key{}, false
}

func (r *Refs) keyOf(src Sources, n psi.NodeID) (Key, bool) {
	i, ok := slices.BinarySearchFunc(r.refs, n, func(x ref, n psi.NodeID) int { return int(x.node) - int(n) })
	if !ok {
		return Key{}, false
	}
	return r.refs[i].key.Value().current(src)
}

// declKey returns the key of the declaration n in the file.
func (r *Refs) declKey(src Sources, n psi.NodeRef) (Key, bool) {
	id := n.NameIdentifier()
	if !id.Valid() {
		return Key{}, false
	}
	return r.keyOf(src, id.ID())
}
