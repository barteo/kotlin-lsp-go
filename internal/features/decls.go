package features

import (
	"encoding/binary"
	"hash/maphash"
	"slices"
	"strings"
	"sync"

	"github.com/barteo/kotlin-compiler-go/psi"
)

// declTable are the declarations of a file that other files can refer to:
// those outside the bodies skippedBody leaves out.
type declTable struct {
	offs []int          // their nodes' offsets, sorted
	ids  []uint64       // by offs
	byID map[uint64]int // an ID's offset
	sigs []declSig
	pkg  string
	// imports are the names the file's imports give, by the imports'
	// text; "" for all of a package's or class's.
	imports map[string]string

	wordsOnce sync.Once
	words     map[psi.NodeID][]string // see signature
}

// declSig is a declaration that has a signature of its own: a class
// without its members, a function, a property.
type declSig struct {
	// id hashes where it is and its text less bodies.
	id   uint64
	name string // what code that refers to it writes
	kind declKind
	// shape hashes a type's text less what only matters where its name is
	// written: its constructor and visibility.
	shape   uint64
	path    uint64 // the names around it and its own
	infers  bool   // its type is inferred from code
	private bool   // only its file can name it
	// operator is set on a function that code calls without writing its
	// name, on a value of the type owner; "" for any type.
	operator bool
	owner    string
	data     bool // a data class or a property of one, whose values are destructured

	node psi.NodeID
	skip []psi.Range // what of it its words leave out, in order
}

type declKind int8

const (
	valueDecl declKind = iota // a function or property
	typeDecl                  // a class, object or type alias
)

// decls returns the file's declarations.
//
// A declaration's ID is a hash of the names around it, its own signature
// and, among equal ones, its place: it stays the same while they do,
// wherever edits of other declarations move it.
func (f *File) decls() *declTable {
	f.declsOnce.Do(func() { f.declTab = declsOf(f) })
	return f.declTab
}

func declsOf(f *File) *declTable {
	t := &declTable{byID: map[uint64]int{}, imports: map[string]string{}}
	at := map[int]uint64{}
	put := func(n psi.NodeRef, id uint64) uint64 {
		for {
			if _, dup := t.byID[id]; !dup {
				break
			}
			id++
		}
		off := n.Range().Start
		if _, ok := at[off]; !ok {
			at[off] = id
			t.byID[id] = off
		}
		return id
	}
	text := f.Mapper.Text()
	// outer is the hash of the names around, class the type's around.
	var walk func(n psi.NodeRef, outer uint64, class string)
	walk = func(n psi.NodeRef, outer uint64, class string) {
		for c := n.FirstChild(); c.Valid(); c = c.NextSibling() {
			if c.IsLeaf() {
				continue
			}
			kind := c.NumericKind()
			s := declSig{name: strings.Trim(c.Name(), "`"), node: c.ID(), private: hasModifier(c, psi.KindPRIVATE_KEYWORD)}
			r := c.Range()
			var bodies []psi.Range
			body := c.ChildKind(psi.KindCLASS_BODY)
			ctor := c.ChildKind(psi.KindPRIMARY_CONSTRUCTOR)
			switch kind {
			case psi.KindCLASS, psi.KindOBJECT_DECLARATION, psi.KindENUM_ENTRY:
				s.kind = typeDecl
				if kind == psi.KindOBJECT_DECLARATION && hasModifier(c, psi.KindCOMPANION_KEYWORD) {
					s.name = class // code writes Foo.member
				}
				if body.Valid() && !hasModifier(c, psi.KindFUN_KEYWORD) && !c.ChildKind(psi.KindFUN_KEYWORD).Valid() {
					// What a lambda for a fun interface is depends on its
					// function: that one's body counts.
					bodies = []psi.Range{body.Range()}
				}
				s.data = hasModifier(c, psi.KindDATA_KEYWORD)
				shape := quietModifiers(c)
				if ctor.Valid() && !c.ChildKind(psi.KindTYPE_PARAMETER_LIST).Valid() {
					// With type parameters, the constructor's types tell
					// what a call's are.
					shape = append(shape, ctor.Range())
				}
				shape = append(shape, bodies...)
				s.shape, s.skip = hashRange(text, r, shape), shape
			case psi.KindTYPEALIAS:
				s.kind = typeDecl
				s.infers = true // a call of it is one of its class's constructor
				s.shape = hashRange(text, r, nil)
			case psi.KindFUN, psi.KindSECONDARY_CONSTRUCTOR:
				bodies = skippedBodies(c)
				s.skip = bodies
				s.infers = !c.ChildKind(psi.KindBLOCK).Valid() && !c.ReturnType().Valid()
				s.operator = hasModifier(c, psi.KindOPERATOR_KEYWORD) || hasModifier(c, psi.KindOVERRIDE_KEYWORD) && conventions[s.name]
				if !c.ReceiverType().Valid() {
					s.owner = class
				}
				if kind == psi.KindSECONDARY_CONSTRUCTOR {
					s.name = class
				}
			case psi.KindPROPERTY:
				bodies = skippedBodies(c)
				s.skip = bodies
				s.infers = !c.TypeReference().Valid()
			default:
				continue // an initializer, whose code no one else sees
			}
			s.path = declID(outer, uint64(kind), maphash.String(hashSeed, s.name))
			s.id = put(c, declID(outer, uint64(kind), hashRange(text, r, bodies)))
			t.sigs = append(t.sigs, s)
			ps := c.Parameters()
			if ctor.Valid() {
				put(ctor, declID(s.path, uint64(psi.KindPRIMARY_CONSTRUCTOR), 0))
				ps = ctor.Parameters()
			}
			for i, p := range ps {
				if ctor.Valid() {
					id := put(p, declID(s.path, uint64(psi.KindVALUE_PARAMETER), uint64(i)))
					if p.ChildKind(psi.KindVAL_KEYWORD).Valid() || p.ChildKind(psi.KindVAR_KEYWORD).Valid() {
						// A property others see: the parameter's place isn't
						// its signature.
						name := strings.Trim(p.Name(), "`")
						t.sigs = append(t.sigs, declSig{
							id: declID(id, 0, hashRange(text, p.Range(), nil)), path: declID(s.path, uint64(psi.KindVALUE_PARAMETER), maphash.String(hashSeed, name)),
							name: name, node: p.ID(), data: s.data,
							// Others name a data class's in copy.
							private: !s.data && (s.private || hasModifier(p, psi.KindPRIVATE_KEYWORD)),
						})
					}
				} else {
					put(p, declID(s.id, uint64(psi.KindVALUE_PARAMETER), uint64(i)))
				}
			}
			if body.Valid() {
				walk(body, s.path, s.name)
			}
		}
	}
	root := f.Snapshot.RootNode()
	walk(root, 0, "")
	if d := root.ChildKind(psi.KindPACKAGE_DIRECTIVE); d.Valid() {
		t.pkg = d.Path()
	}
	for imp := range imports(root) {
		name := imp.Alias()
		if name == "" && !imp.IsAllUnder() {
			name = imp.Path()[strings.LastIndexByte(imp.Path(), '.')+1:]
		}
		t.imports[imp.Text()] = strings.Trim(name, "`")
	}
	for off := range at {
		t.offs = append(t.offs, off)
	}
	slices.Sort(t.offs)
	for _, off := range t.offs {
		t.ids = append(t.ids, at[off])
	}
	return t
}

// quietModifiers returns the ranges of n's visibility modifiers, which
// change nothing where its name isn't written.
func quietModifiers(n psi.NodeRef) []psi.Range {
	var out []psi.Range
	for c := n.ChildKind(psi.KindMODIFIER_LIST).FirstChild(); c.Valid(); c = c.NextSibling() {
		switch c.NumericKind() {
		case psi.KindPUBLIC_KEYWORD, psi.KindINTERNAL_KEYWORD, psi.KindPRIVATE_KEYWORD, psi.KindPROTECTED_KEYWORD:
		default:
			if !c.IsTrivia() {
				continue
			}
		}
		out = append(out, c.Range())
	}
	return out
}

// conventions are the names of functions that code calls without writing
// them, when they are operators; an override needn't say it is one.
var conventions = map[string]bool{
	"invoke": true, "get": true, "set": true, "iterator": true, "next": true, "hasNext": true, "contains": true,
	"getValue": true, "setValue": true, "provideDelegate": true, "compareTo": true, "equals": true, "rangeTo": true, "rangeUntil": true,
	"plus": true, "minus": true, "times": true, "div": true, "rem": true, "not": true, "unaryPlus": true, "unaryMinus": true, "inc": true, "dec": true,
	"plusAssign": true, "minusAssign": true, "timesAssign": true, "divAssign": true, "remAssign": true,
}

// skippedBodies returns the ranges of the bodies in n that skippedBody
// leaves out, in order.
func skippedBodies(n psi.NodeRef) []psi.Range {
	var out []psi.Range
	psi.WalkNodes(n, func(c psi.NodeRef) bool {
		if c.IsLeaf() {
			return false
		}
		if skippedBody(c) {
			out = append(out, c.Range())
			return false
		}
		return true
	})
	return out
}

func declID(outer, kind, sig uint64) uint64 {
	var b [24]byte
	binary.LittleEndian.PutUint64(b[:], outer)
	binary.LittleEndian.PutUint64(b[8:], kind)
	binary.LittleEndian.PutUint64(b[16:], sig)
	return maphash.Bytes(hashSeed, b[:]) | 1 // 0 is none
}

var hashSeed = maphash.MakeSeed()

// hashRange hashes the words of the text in r outside skip (ordered,
// disjoint ranges in it), whatever the space between them.
func hashRange(text string, r psi.Range, skip []psi.Range) uint64 {
	var h maphash.Hash
	h.SetSeed(hashSeed)
	add := func(s string) {
		for _, w := range strings.Fields(s) {
			h.WriteString(w)
			h.WriteByte(' ')
		}
	}
	at := r.Start
	for _, s := range skip {
		add(text[at:s.Start])
		at = s.End
	}
	add(text[at:r.End])
	return h.Sum64()
}

// id returns the ID of the declaration whose node starts at off, or 0.
func (t *declTable) id(off int) uint64 {
	if i, ok := slices.BinarySearch(t.offs, off); ok {
		return t.ids[i]
	}
	return 0
}

// Change is what changes of files mean to the references of others: the
// names whose meaning may have changed. The references of a file that
// writes none of them hold: Kotlin resolves only the names written in the
// file that uses them, by the types of others so written.
//
// A name's change spreads (Spread) to the declarations whose signatures
// write it, but only as far as it can: to one with an inferred type, whose
// type may be another now; and, if the name is a type's whose shape
// changed, its supertypes say, to any, whose value has other members now.
type Change struct {
	all    bool
	names  map[string]bool
	shapes map[string]bool // the names of types whose shape changed; in names too
	// private are the names of private declarations, by their file's path.
	private map[string]map[string]bool
}

// NewChange returns the change of no file.
func NewChange() *Change {
	return &Change{names: map[string]bool{}, shapes: map[string]bool{}, private: map[string]map[string]bool{}}
}

// destructured is the name that stands for a data class's components,
// which code takes without writing a name.
const destructured = "component1"

// Add adds the change of a file: old is nil for a new file, and new for
// one that is gone.
func (c *Change) Add(old, new *File) {
	if c.all || old == new {
		return
	}
	for _, f := range []*File{old, new} {
		if f != nil && strings.HasSuffix(f.Snapshot.Path(), ".java") {
			if old == nil || new == nil || old.Mapper.Text() != new.Mapper.Text() {
				c.all = true // kc reads it as text, with no tree to compare
			}
			return
		}
	}
	if old == nil || new == nil {
		for _, f := range []*File{old, new} {
			if f != nil {
				for _, s := range f.decls().sigs {
					c.add(f, s, true)
				}
			}
		}
		return
	}
	// The same words of a signature mean something else in another package
	// or with other imports.
	every := old.decls().pkg != new.decls().pkg
	imported := map[string]bool{}
	for _, x := range [][2]*File{{old, new}, {new, old}} {
		other := x[1].decls().imports
		for imp, name := range x[0].decls().imports {
			if _, same := other[imp]; !same {
				// An operator's or component's isn't written where it is used.
				every = every || name == "" || conventions[name] || strings.HasPrefix(name, "component")
				imported[name] = true
			}
		}
	}
	for _, x := range [][2]*File{{old, new}, {new, old}} {
		same, shapes := map[uint64]bool{}, map[[2]uint64]bool{}
		for _, s := range x[1].decls().sigs {
			same[s.id] = true
			shapes[[2]uint64{s.path, s.shape}] = true
		}
		for _, s := range x[0].decls().sigs {
			switch rebound := every || len(imported) > 0 && inWords(imported, x[0].signatures()[s.node]); {
			case rebound:
				c.add(x[0], s, true)
			case !same[s.id]:
				c.add(x[0], s, !shapes[[2]uint64{s.path, s.shape}])
			}
		}
	}
}

// signatures returns the signature of each declaration.
func (f *File) signatures() map[psi.NodeID][]string {
	t := f.decls()
	t.wordsOnce.Do(func() {
		t.words = make(map[psi.NodeID][]string, len(t.sigs))
		for _, s := range t.sigs {
			t.words[s.node] = f.signature(s)
		}
	})
	return t.words
}

// signature returns the words of a declaration's signature, sorted; of a
// type's, those of its shape.
func (f *File) signature(s declSig) []string {
	n := f.Snapshot.Node(s.node)
	r := n.Range()
	skip := slices.Clone(s.skip)
	for i, k := range skip {
		skip[i] = psi.Range{Start: k.Start - r.Start, End: k.End - r.Start}
	}
	ws := words(f.Mapper.Text()[r.Start:r.End], skip)
	if s.infers && destructures(n) {
		ws = append(ws, destructured)
		slices.Sort(ws)
	}
	return ws
}

// destructures reports whether code in n takes a value apart.
func destructures(n psi.NodeRef) bool {
	found := false
	psi.WalkNodes(n, func(c psi.NodeRef) bool {
		found = found || c.NumericKind() == psi.KindDESTRUCTURING_DECLARATION
		return !found && !c.IsLeaf()
	})
	return found
}

// add adds a declaration of f; shape tells that a type's shape changed,
// or that it is there no more or anew.
func (c *Change) add(f *File, s declSig, shape bool) {
	names := c.names
	if s.private {
		p := f.Snapshot.Path()
		if names = c.private[p]; names == nil {
			names = map[string]bool{}
			c.private[p] = names
		}
	}
	names[s.name] = true
	if s.kind == typeDecl && shape {
		c.shapes[s.name] = true
	} else if s.data {
		c.names[destructured] = true
	}
	if s.operator && !s.private {
		// Whoever uses it has a value of its type.
		if s.owner == "" {
			c.all = true
			return
		}
		c.names[s.owner], c.shapes[s.owner] = true, true
	}
}

// Spread adds the declarations of files, the current ones, that a changed
// name changes, and so on.
func (c *Change) Spread(files []*File) {
	added := map[*File]map[psi.NodeID]bool{}
	for more := true; more && !c.all; {
		more = false
		for _, f := range files {
			if f == nil || strings.HasSuffix(f.Snapshot.Path(), ".java") || !c.names[destructured] && !c.in(f, f.Names().Signature) {
				continue
			}
			for _, s := range f.decls().sigs {
				if added[f][s.node] {
					continue
				}
				if ws := f.signatures()[s.node]; !inWords(c.shapes, ws) && !(s.infers && c.in(f, ws)) {
					continue
				}
				if added[f] == nil {
					added[f] = map[psi.NodeID]bool{}
				}
				added[f][s.node], more = true, true
				c.add(f, s, true)
			}
		}
	}
}

// in reports whether one of words, which are sorted and f's, changed.
func (c *Change) in(f *File, words []string) bool {
	return inWords(c.names, words) || inWords(c.private[f.Snapshot.Path()], words)
}

// inWords reports whether one of words, which are sorted, is in names.
func inWords(names map[string]bool, words []string) bool {
	if len(names) < 32 {
		for n := range names {
			if _, ok := slices.BinarySearch(words, n); ok {
				return true
			}
		}
		return false
	}
	return slices.ContainsFunc(words, func(w string) bool { return names[w] })
}

// Affects reports whether the references of f, unchanged itself, may be
// others after the change.
func (c *Change) Affects(f *File) bool {
	return c.all || c.in(f, f.Names().Words) || c.names[destructured] && destructures(f.Snapshot.RootNode())
}

// None reports whether the change affects no other file.
func (c *Change) None() bool { return !c.all && len(c.names) == 0 }
