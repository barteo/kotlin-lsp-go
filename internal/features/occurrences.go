package features

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/barteo/kotlin-compiler-go/analysis"
	"github.com/barteo/kotlin-compiler-go/psi"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// Key identifies a declaration in every analysis that sees it: a source
// declaration by its file and the offset of its node, which the analyses
// of all modules share, as they analyze the same snapshots; a library
// declaration by its kind, qualified name and parameters.
type Key struct {
	// Path and Offset locate a source declaration; Lib names a library
	// one: "function:kotlin.io.println(kotlin.Any)".
	Path   string
	Offset int
	Lib    string
	// Kind is the symbol's kind: class, function, constructor, property,
	// local or parameter.
	Kind string
	// Name is the simple name its references are written with.
	Name string
	// FQ is a class's or a top-level declaration's qualified name; Class
	// a class's JVM binary name, or a member's class's.
	FQ, Class string
	// QName is the symbol's qualified name, to find a library's
	// declaration with.
	QName string `json:",omitempty"`
	// Owner is the offset of the function, class or constructor whose
	// parameter a parameter is, for named arguments; -1 if none.
	Owner int
	// Params is a function's number of parameters, or -1.
	Params int
}

// Valid reports whether k names a declaration.
func (k Key) Valid() bool { return k.Path != "" || k.Lib != "" }

// Local reports whether only its own file can refer to the declaration:
// a local, or a parameter that no named argument can name from another
// file, as a lambda's, whose owner is unknown.
func (k Key) Local() bool {
	return k.Kind == "local" || k.Kind == "parameter" && k.Path != "" && k.Owner < 0 || strings.HasPrefix(k.Lib, "local#")
}

// Source reports whether the declaration is in the sources.
func (k Key) Source() bool { return k.Path != "" }

// keyOf returns the key of a symbol, with the call through which it is
// referred to, if any.
func keyOf(a *Analysis, sym analysis.Symbol, call *analysis.Call) Key {
	k := Key{Kind: sym.Kind, QName: sym.QualifiedName, Owner: -1, Params: -1}
	switch sym.Kind {
	case "class":
		k.Name = sym.Name[strings.LastIndexAny(sym.Name, "/$")+1:]
		k.FQ, k.Class = sym.QualifiedName, sym.Name
	case "constructor":
		k.Class = sym.Owner
		k.Name = sym.Owner[strings.LastIndexAny(sym.Owner, "/$")+1:]
	default:
		k.Name = sym.Name
		k.Class = sym.Owner
		if sym.Owner == "" {
			k.FQ = sym.QualifiedName
		}
	}
	if call != nil {
		k.Params = len(call.Parameters)
	}
	if f, n, ok := symbolDecl(a, sym); ok {
		k.Path, k.Offset = f.Snapshot.Path(), n.Range().Start
		switch n.NumericKind() {
		case psi.KindFUN:
			k.Params = len(n.Parameters())
		case psi.KindVALUE_PARAMETER:
			if o := parameterOwner(n); o.Valid() {
				k.Owner = o.Range().Start
			}
		case psi.KindENUM_ENTRY:
			k.FQ = sym.QualifiedName // an entry can be imported by name
		}
		return k
	}
	if sym.QualifiedName == "" && sym.Kind != "class" {
		// A local without a declaration node, as an implicit it or one in
		// a statement with errors: its symbol's ID, which only this
		// analysis knows.
		k.Lib = fmt.Sprintf("local#%d", sym.ID)
		return k
	}
	name := sym.QualifiedName
	if sym.Kind == "class" {
		name = sym.Name
	}
	k.Lib = sym.Kind + ":" + name
	if call != nil && (sym.Kind == "function" || sym.Kind == "constructor") {
		k.Lib += "(" + erasedParams(call) + ")"
	}
	return k
}

// callKey returns the key of a call's callee that has no symbol, as a
// built-in member's.
func callKey(c *analysis.Call) Key {
	name := c.Name
	i := strings.LastIndexByte(name, '.')
	if i < 0 {
		return Key{}
	}
	k := Key{Kind: "function", Name: name[i+1:], QName: name, Owner: -1, Params: len(c.Parameters)}
	if seg := name[strings.LastIndexByte(name[:i], '.')+1 : i]; seg != "" && unicode.IsUpper(rune(seg[0])) {
		k.Class = binaryName(name[:i]) // a member's: pkg.C.m
	}
	if k.Name == "<init>" {
		k.Kind, k.Class = "constructor", binaryName(name[:i])
		k.Name = name[strings.LastIndexByte(name[:i], '.')+1 : i]
	}
	k.Lib = k.Kind + ":" + name + "(" + erasedParams(c) + ")"
	return k
}

// classKey returns the key of the class whose qualified name is fq.
func classKey(a *Analysis, fq string) Key {
	if cls, ok := a.Class(fq); ok {
		return keyOf(a, cls, nil)
	}
	bin := binaryName(fq)
	return Key{Kind: "class", Name: fq[strings.LastIndexByte(fq, '.')+1:], FQ: fq, Class: bin, Lib: "class:" + bin, Owner: -1, Params: -1}
}

func erasedParams(c *analysis.Call) string {
	var ps []string
	for _, p := range c.Parameters {
		ps = append(ps, p.Name)
	}
	return strings.Join(ps, ",")
}

// parameterOwner returns the function, class (for its primary
// constructor) or secondary constructor a parameter belongs to.
func parameterOwner(p psi.NodeRef) psi.NodeRef {
	list := p.Parent()
	if list.NumericKind() != psi.KindVALUE_PARAMETER_LIST {
		return psi.NodeRef{}
	}
	o := list.Parent()
	if o.NumericKind() == psi.KindPRIMARY_CONSTRUCTOR {
		o = o.Parent()
	}
	switch o.NumericKind() {
	case psi.KindFUN, psi.KindCLASS, psi.KindSECONDARY_CONSTRUCTOR:
		return o
	}
	return psi.NodeRef{}
}

// KeyAt returns the key of the declaration that the position refers to
// or declares.
func KeyAt(a *Analysis, f *File, pos protocol.Position) (Key, bool) {
	t, ok := targetAt(a, f, pos)
	if !ok {
		return Key{}, false
	}
	return t.key(a), true
}

func (t target) key(a *Analysis) Key {
	switch {
	case t.sym.Kind != "":
		return keyOf(a, t.sym, t.fact.Call)
	case t.fact.Call != nil:
		return callKey(t.fact.Call)
	case t.class != "":
		return classKey(a, t.class)
	case t.fact.Type != nil && !t.fact.Type.Parameter && t.fact.Type.Name != "":
		return classKey(a, t.fact.Type.Name)
	}
	return Key{}
}

// The kinds of occurrences.
const (
	OccurrenceRead = iota
	OccurrenceWrite
	OccurrenceDeclaration
	OccurrenceImport
	OccurrenceNamedArgument
)

// Occurrence is where a file declares or refers to a declaration.
type Occurrence struct {
	File *File
	// Node is the name: an identifier, a reference, or a named argument's
	// name.
	Node psi.NodeRef
	Kind int
}

// Range returns the occurrence's range.
func (o Occurrence) Range() protocol.Range { return o.File.Range(o.Node) }

// Occurrences returns the occurrences of the declaration k in f, one of
// a's files, in order: its declaration, references, a class's
// constructor calls, type references and uses as a qualifier, a
// parameter's named arguments, and imports.
func Occurrences(a *Analysis, f *File, k Key) []Occurrence {
	af := a.File(f.Snapshot.Path())
	if af == nil || !k.Valid() {
		return nil
	}
	return NewRefs(a, af).Occurrences(NewQuery(a, k))
}

// argumentCallee returns the declaration, in the sources, of the callee
// of the call whose named argument's name is ref.
func argumentCallee(a *Analysis, af *File, ref psi.NodeRef) (*File, psi.NodeRef, bool) {
	call := ref.Parent()
	for call.Valid() && call.NumericKind() != psi.KindCALL_EXPRESSION && call.NumericKind() != psi.KindSUPER_TYPE_CALL_ENTRY &&
		call.NumericKind() != psi.KindCONSTRUCTOR_DELEGATION_CALL && call.NumericKind() != psi.KindANNOTATION_ENTRY {
		call = call.Parent()
	}
	if !call.Valid() {
		return nil, psi.NodeRef{}, false
	}
	fa, ok := a.Result.Fact(analysis.ElementID{Snapshot: af.Snapshot.ID(), Node: call.ID()})
	if !ok || fa.Call == nil || fa.Call.Declaration == nil {
		return nil, psi.NodeRef{}, false
	}
	return a.Node(*fa.Call.Declaration)
}

// namedParameter returns the parameter, and its file, that the named
// argument ref names, if its callee is in the sources.
func namedParameter(a *Analysis, af *File, ref psi.NodeRef) (psi.NodeRef, *File, bool) {
	df, dn, ok := argumentCallee(a, af, ref)
	if !ok {
		return psi.NodeRef{}, nil, false
	}
	if dn.NumericKind() == psi.KindCLASS {
		if dn = dn.ChildKind(psi.KindPRIMARY_CONSTRUCTOR); !dn.Valid() {
			return psi.NodeRef{}, nil, false
		}
	}
	name := strings.Trim(ref.Name(), "`")
	for _, p := range dn.Parameters() {
		if id := p.NameIdentifier(); id.Valid() && strings.Trim(id.Text(), "`") == name {
			return p, df, true
		}
	}
	return psi.NodeRef{}, nil, false
}

// symbolDecl returns the declaration of sym in the sources, if it is
// there: its Declaration, or an enum entry's, which the compiler doesn't
// give.
func symbolDecl(a *Analysis, sym analysis.Symbol) (*File, psi.NodeRef, bool) {
	if sym.Declaration != nil {
		return a.Node(*sym.Declaration)
	}
	if sym.Kind == "property" && sym.Owner != "" {
		return enumEntry(a, sym.Owner, sym.Name)
	}
	return nil, psi.NodeRef{}, false
}

// enumEntry returns the declaration of the entry name of the enum class
// whose JVM binary name is owner, if the class is in the sources.
func enumEntry(a *Analysis, owner, name string) (*File, psi.NodeRef, bool) {
	cls, ok := a.Class(fqOfBinary(owner))
	if !ok || cls.Declaration == nil {
		return nil, psi.NodeRef{}, false
	}
	f, n, ok := a.Node(*cls.Declaration)
	if !ok {
		return nil, psi.NodeRef{}, false
	}
	for e := n.ChildKind(psi.KindCLASS_BODY).FirstChild(); e.Valid(); e = e.NextSibling() {
		if e.NumericKind() == psi.KindENUM_ENTRY && e.Name() == name {
			return f, e, true
		}
	}
	return nil, psi.NodeRef{}, false
}

// enumEntrySymbol returns the symbol of the enum entry e, which the
// compiler gives no fact: a property of its class, as its uses refer to.
func enumEntrySymbol(a *Analysis, af *File, e psi.NodeRef) (analysis.Symbol, bool) {
	cls := e.Parent().Parent()
	fa, ok := a.Result.Fact(analysis.ElementID{Snapshot: af.Snapshot.ID(), Node: cls.ID()})
	if !ok || fa.Symbol == 0 {
		return analysis.Symbol{}, false
	}
	cs, ok := a.Result.Symbol(fa.Symbol)
	if !ok || cs.Kind != "class" {
		return analysis.Symbol{}, false
	}
	return analysis.Symbol{Kind: "property", Name: e.Name(), QualifiedName: cs.QualifiedName + "." + e.Name(), Owner: cs.Name, Type: cs.Type}, true
}
