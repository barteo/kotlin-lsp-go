package features

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/barteo/kotlin-compiler-go/analysis"
	"github.com/barteo/kotlin-compiler-go/psi"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// Searcher finds the files of the workspace that may refer to a
// declaration, and their analyses.
type Searcher interface {
	// Search calls visit, for each module that can see the declarations
	// of the file at from (every module if from is empty), with its
	// analysis and its own files that contain one of words. It calls
	// visit one scope at a time, in no set order, and may release a
	// module's analysis once visit returns: visit keeps of it only what
	// it needs. Search stops at the first error visit returns, and
	// returns it.
	Search(ctx context.Context, words []string, from string, visit func(Scope) error) error
	// Refs calls visit with the references of each file Search would
	// find, among src's current files. It needs an analysis only of the
	// files whose references it doesn't have.
	Refs(ctx context.Context, words []string, from string, visit func(src Sources, refs *Refs) error) error
}

// Scope is a module's analysis and some of its own files.
type Scope struct {
	Analysis *Analysis
	Files    []*File
}

// find returns the occurrences of k in the workspace: in its own file
// alone for a declaration only that file can refer to, whose references
// are own, else in the files of the modules that can see it. own may be
// nil if k isn't such a declaration.
func find(ctx context.Context, s Searcher, src Sources, own *Refs, k Key) ([]Occurrence, error) {
	if fileLocal(src, k) {
		if own == nil {
			return nil, nil
		}
		return own.Occurrences(NewQuery(src, k)), nil
	}
	seen := map[[2]any]bool{}
	var out []Occurrence
	var q Query
	var at Sources // the files q is of
	err := s.Refs(ctx, []string{k.Name}, k.Path, func(src Sources, r *Refs) error {
		if at != src {
			q, at = NewQuery(src, k), src
		}
		for _, o := range r.Occurrences(q) {
			id := [2]any{r.File.Snapshot.Path(), o.Node.Range().Start}
			if !seen[id] {
				seen[id] = true
				out = append(out, o)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortOccurrences(out)
	return out, nil
}

// declNode returns the node that declares the source declaration k in
// src's files, if src has its file.
func declNode(src Sources, k Key) psi.NodeRef {
	if !k.Source() {
		return psi.NodeRef{}
	}
	f := src.File(k.Path)
	if f == nil {
		return psi.NodeRef{}
	}
	return declAt(f, k.Offset)
}

// fileLocal reports whether only its own file can refer to the
// declaration k: a local or a parameter, a private declaration, one in a
// private class, or one declared in a function's or an initializer's
// code, as a local class's members and an anonymous object's.
func fileLocal(src Sources, k Key) bool {
	if k.Local() {
		return true
	}
	n := declNode(src, k)
	if !n.Valid() {
		return false
	}
	if k.Kind == "parameter" {
		// Its named arguments can be wherever its owner can be called.
		if n = parameterOwner(n); !n.Valid() {
			return true
		}
		if ctor := n.ChildKind(psi.KindPRIMARY_CONSTRUCTOR); n.NumericKind() == psi.KindCLASS &&
			ctor.Valid() && hasModifier(ctor, psi.KindPRIVATE_KEYWORD) {
			return true
		}
	}
	for p, self := n, true; p.Valid(); p, self = p.Parent(), false {
		switch p.NumericKind() {
		case psi.KindPRIMARY_CONSTRUCTOR:
			// A private constructor's properties are its class's.
			if self && hasModifier(p, psi.KindPRIVATE_KEYWORD) {
				return true
			}
		case psi.KindCLASS, psi.KindOBJECT_DECLARATION, psi.KindFUN, psi.KindPROPERTY, psi.KindTYPEALIAS,
			psi.KindSECONDARY_CONSTRUCTOR, psi.KindVALUE_PARAMETER:
			if hasModifier(p, psi.KindPRIVATE_KEYWORD) {
				return true
			}
		}
		if self {
			continue
		}
		switch p.NumericKind() {
		case psi.KindFUN, psi.KindPROPERTY, psi.KindPROPERTY_ACCESSOR, psi.KindSECONDARY_CONSTRUCTOR,
			psi.KindCLASS_INITIALIZER, psi.KindLAMBDA_EXPRESSION, psi.KindOBJECT_LITERAL:
			return true
		}
	}
	return false
}

// ownerOf returns the class, object or enum entry whose member the
// declaration n is, as a property of its primary constructor.
func ownerOf(n psi.NodeRef) psi.NodeRef {
	p := n.Parent()
	if n.NumericKind() == psi.KindVALUE_PARAMETER {
		if ctor := p.Parent(); ctor.NumericKind() == psi.KindPRIMARY_CONSTRUCTOR {
			return ctor.Parent()
		}
		return psi.NodeRef{}
	}
	if p.NumericKind() != psi.KindCLASS_BODY {
		return psi.NodeRef{}
	}
	return p.Parent()
}

// extendable reports whether a class declaration can have subclasses:
// an interface, or an open, abstract, sealed or enum class.
func extendable(cls psi.NodeRef) bool {
	if cls.NumericKind() != psi.KindCLASS {
		return false // an object, a companion object or an enum entry
	}
	return cls.ChildKind(psi.KindINTERFACE_KEYWORD).Valid() || hasModifier(cls, psi.KindOPEN_KEYWORD) ||
		hasModifier(cls, psi.KindABSTRACT_KEYWORD) || hasModifier(cls, psi.KindSEALED_KEYWORD) ||
		hasModifier(cls, psi.KindENUM_KEYWORD)
}

// overridable reports whether another declaration may override the
// member k: one that is open, abstract or an override that isn't final,
// or an interface's, and not private nor an object's or a final class's.
// A member that isn't in src's files, as a library's, may be.
func overridable(src Sources, k Key) bool {
	n := declNode(src, k)
	if !n.Valid() {
		return true
	}
	owner := ownerOf(n)
	if !owner.Valid() {
		return false // not a member
	}
	if hasModifier(n, psi.KindPRIVATE_KEYWORD) || hasModifier(n, psi.KindFINAL_KEYWORD) || !extendable(owner) {
		return false
	}
	return owner.ChildKind(psi.KindINTERFACE_KEYWORD).Valid() || hasModifier(n, psi.KindOPEN_KEYWORD) ||
		hasModifier(n, psi.KindABSTRACT_KEYWORD) || hasModifier(n, psi.KindOVERRIDE_KEYWORD)
}

func sortOccurrences(os []Occurrence) {
	slices.SortFunc(os, func(a, b Occurrence) int {
		return cmp.Or(strings.Compare(a.File.Snapshot.Path(), b.File.Snapshot.Path()), a.Node.Range().Start-b.Node.Range().Start)
	})
}

// References returns the locations of the references to the declaration
// at pos, and of the declaration itself if includeDecl is set.
func References(ctx context.Context, s Searcher, a *Analysis, f *File, pos protocol.Position, includeDecl bool) ([]protocol.Location, error) {
	k, ok := KeyAt(a, f, pos)
	if !ok || !k.Valid() {
		return nil, nil
	}
	return ReferencesTo(ctx, s, a, ownRefs(a, f, k), k, includeDecl)
}

// ownRefs returns the references of the file that declares k, or of f, if
// only that file can refer to k.
func ownRefs(a *Analysis, f *File, k Key) *Refs {
	if a == nil || !fileLocal(a, k) {
		return nil
	}
	if df := a.File(k.Path); k.Source() && df != nil {
		f = df
	} else if f != nil {
		f = a.File(f.Snapshot.Path())
	}
	if f == nil {
		return nil
	}
	return NewRefs(a, f)
}

// ReferencesTo returns the locations of the references to the declaration
// k of src's files; own are the references of k's file, for a declaration
// only it can refer to.
func ReferencesTo(ctx context.Context, s Searcher, src Sources, own *Refs, k Key, includeDecl bool) ([]protocol.Location, error) {
	// A member's references include those of the members that override
	// it: a call of an override may be a call of it.
	keys := []Key{k}
	if k.Class != "" && (k.Kind == "function" || k.Kind == "property") && overridable(src, k) {
		decls, err := overriders(ctx, s, k)
		if err != nil {
			return nil, err
		}
		keys = appendDeclKeys(keys, decls)
	}
	var occs []Occurrence
	seen := map[[2]any]bool{}
	for _, kk := range keys {
		os, err := find(ctx, s, src, own, kk)
		if err != nil {
			return nil, err
		}
		for _, o := range os {
			if o.Kind == OccurrenceDeclaration && kk != k {
				continue // an override is an implementation, not a reference
			}
			id := [2]any{o.File.Snapshot.Path(), o.Node.Range().Start}
			if !seen[id] {
				seen[id] = true
				occs = append(occs, o)
			}
		}
	}
	sortOccurrences(occs)
	out := []protocol.Location{}
	for _, o := range occs {
		if o.Kind == OccurrenceDeclaration && !includeDecl {
			continue
		}
		out = append(out, protocol.Location{URI: o.File.URI, Range: o.Range()})
	}
	return out, nil
}

// ---- rename ----

// ErrRename is the error of a rename that can't be done.
var ErrRename = errors.New("can't rename")

var identifier = regexp.MustCompile(`^[\p{L}_][\p{L}\p{N}_]*$`)

// hardKeywords can't be names unless quoted in backticks.
var hardKeywords = map[string]bool{
	"as": true, "break": true, "class": true, "continue": true, "do": true, "else": true, "false": true,
	"for": true, "fun": true, "if": true, "in": true, "interface": true, "is": true, "null": true,
	"object": true, "package": true, "return": true, "super": true, "this": true, "throw": true,
	"true": true, "try": true, "typealias": true, "typeof": true, "val": true, "var": true,
	"when": true, "while": true,
}

// PrepareRename returns the range of the name at pos and the name, if
// the declaration it refers to is in the sources and can be renamed.
func PrepareRename(a *Analysis, f *File, pos protocol.Position) (*protocol.PrepareRenameResult, error) {
	t, ok := targetAt(a, f, pos)
	if !ok {
		return nil, nil
	}
	k := t.key(a)
	if !k.Source() {
		return nil, errors.New("can't rename a library's declaration")
	}
	name := t.origin
	if !name.IsLeaf() {
		name = identifierAt(t.f.Snapshot, name.Range().Start)
	}
	return &protocol.PrepareRenameResult{Range: t.f.Range(name), Placeholder: strings.Trim(name.Text(), "`")}, nil
}

// Rename returns the edits that rename the declaration at pos, its
// references, the declarations it overrides and those that override it.
func Rename(ctx context.Context, s Searcher, a *Analysis, f *File, pos protocol.Position, newName string) (*protocol.WorkspaceEdit, error) {
	text := strings.Trim(newName, "`")
	if !identifier.MatchString(text) {
		return nil, errors.New("not a Kotlin name: " + newName)
	}
	if hardKeywords[text] || strings.HasPrefix(newName, "`") {
		text = "`" + text + "`"
	}
	k, ok := KeyAt(a, f, pos)
	if !ok || !k.Valid() {
		return nil, errors.New("no declaration here to rename")
	}
	if !k.Source() {
		return nil, errors.New("can't rename a library's declaration")
	}
	if k.Kind == "constructor" {
		// A constructor is renamed with its class.
		if ck := classKey(a, fqOfBinary(k.Class)); ck.Source() {
			k = ck
		}
	}
	keys, err := related(ctx, s, a, k)
	if err != nil {
		return nil, err
	}
	edit := &protocol.WorkspaceEdit{Changes: map[protocol.DocumentURI][]protocol.TextEdit{}}
	seen := map[[2]any]bool{}
	for _, kk := range keys {
		occs, err := find(ctx, s, a, ownRefs(a, f, kk), kk)
		if err != nil {
			return nil, err
		}
		for _, o := range occs {
			id := [2]any{o.File.Snapshot.Path(), o.Node.Range().Start}
			if seen[id] {
				continue
			}
			seen[id] = true
			edit.Changes[o.File.URI] = append(edit.Changes[o.File.URI], protocol.TextEdit{Range: o.Range(), NewText: text})
		}
	}
	return edit, nil
}

func fqOfBinary(bin string) string {
	return strings.NewReplacer("/", ".", "$", ".").Replace(bin)
}

// related returns k and, for a member, the members it overrides and those
// that override it, in the sources.
func related(ctx context.Context, s Searcher, a *Analysis, k Key) ([]Key, error) {
	keys := []Key{k}
	if k.Class == "" || k.Kind != "function" && k.Kind != "property" {
		return keys, nil
	}
	// Up: the members of the supertypes in the sources with its name.
	if cls, ok := a.Class(fqOfBinary(k.Class)); ok {
		for _, sup := range cls.Supertypes {
			if sk, ok := memberKey(a, sup, k); ok {
				keys = append(keys, sk)
			}
		}
	}
	// Down: their overrides.
	for _, kk := range slices.Clone(keys) {
		if !overridable(a, kk) {
			continue
		}
		decls, err := overriders(ctx, s, kk)
		if err != nil {
			return nil, err
		}
		keys = appendDeclKeys(keys, decls)
	}
	return keys, nil
}

// appendDeclKeys appends the keys of declarations that keys lacks.
func appendDeclKeys(keys []Key, decls []decl) []Key {
	for _, d := range decls {
		if dk, ok := d.r.declKey(d.src, d.n); ok && !slices.Contains(keys, dk) {
			keys = append(keys, dk)
		}
	}
	return keys
}

// memberKey returns the key of the member like k of the class fq in the
// sources.
func memberKey(a *Analysis, fq string, k Key) (Key, bool) {
	cls, ok := a.Class(fq)
	if !ok || cls.Declaration == nil {
		return Key{}, false
	}
	df, dn, ok := a.Node(*cls.Declaration)
	if !ok {
		return Key{}, false
	}
	m := member(dn, k)
	if !m.Valid() {
		return Key{}, false
	}
	fa, ok := a.Result.Fact(analysis.ElementID{Snapshot: df.Snapshot.ID(), Node: m.ID()})
	if !ok || fa.Symbol == 0 {
		return Key{}, false
	}
	sym, _ := a.Result.Symbol(fa.Symbol)
	return keyOf(a, sym, nil), true
}

// member returns the member of the class cls with k's name and kind, and
// for a function the same number of parameters.
func member(cls psi.NodeRef, k Key) psi.NodeRef {
	for c := cls.ChildKind(psi.KindCLASS_BODY).FirstChild(); c.Valid(); c = c.NextSibling() {
		if c.Name() != k.Name {
			continue
		}
		switch c.NumericKind() {
		case psi.KindFUN:
			if k.Kind == "function" && (k.Params < 0 || len(c.Parameters()) == k.Params) {
				return c
			}
		case psi.KindPROPERTY:
			if k.Kind == "property" {
				return c
			}
		}
	}
	if k.Kind == "property" {
		for _, p := range cls.ChildKind(psi.KindPRIMARY_CONSTRUCTOR).Parameters() {
			if p.Name() == k.Name && (p.ChildKind(psi.KindVAL_KEYWORD).Valid() || p.ChildKind(psi.KindVAR_KEYWORD).Valid()) {
				return p
			}
		}
	}
	return psi.NodeRef{}
}

// ---- implementations ----

// decl is a declaration in one of src's files, whose references are r.
type decl struct {
	src Sources
	r   *Refs
	n   psi.NodeRef
}

func (d decl) location() protocol.Location {
	sel := d.n
	if id := d.n.NameIdentifier(); id.Valid() {
		sel = id
	}
	return protocol.Location{URI: d.r.File.URI, Range: d.r.File.Range(sel)}
}

// Implementations returns the classes that extend or implement the class
// at pos, directly or not, or the members that override the member at
// pos.
func Implementations(ctx context.Context, s Searcher, a *Analysis, f *File, pos protocol.Position) ([]protocol.Location, error) {
	k, ok := KeyAt(a, f, pos)
	if !ok {
		return nil, nil
	}
	return ImplementationsOf(ctx, s, a, k)
}

// ImplementationsOf returns the implementations, as Implementations does,
// of the declaration k of src's files.
func ImplementationsOf(ctx context.Context, s Searcher, src Sources, k Key) ([]protocol.Location, error) {
	var decls []decl
	var err error
	switch {
	case k.Kind == "class":
		if n := declNode(src, k); !n.Valid() || extendable(n) {
			decls, err = subclasses(ctx, s, k, false)
		}
	case k.Class != "" && (k.Kind == "function" || k.Kind == "property") && overridable(src, k):
		decls, err = overriders(ctx, s, k)
	}
	if err != nil {
		return nil, err
	}
	out := []protocol.Location{}
	for _, d := range decls {
		out = append(out, d.location())
	}
	return out, nil
}

// subclasses returns the classes in the sources whose supertypes include
// the class k: its direct subclasses if direct is set, else all.
func subclasses(ctx context.Context, s Searcher, k Key, direct bool) ([]decl, error) {
	if k.FQ == "" {
		return nil, nil
	}
	names := []string{k.Name}
	searched := map[string]bool{}
	seen := map[[2]any]bool{}
	var out []decl
	for len(names) > 0 {
		for _, n := range names {
			searched[n] = true
		}
		var next []string
		err := s.Refs(ctx, names, k.Path, func(src Sources, r *Refs) error {
			for _, c := range r.classes {
				id := [2]any{r.File.Snapshot.Path(), c.node}
				if seen[id] || !slices.Contains(c.supertypes, k.FQ) || c.fq == k.FQ {
					continue
				}
				if direct && !slices.Contains(c.direct, k.FQ) {
					continue
				}
				seen[id] = true
				d := decl{src, r, r.File.Snapshot.Node(c.node)}
				out = append(out, d)
				if name := d.n.Name(); name != "" && !searched[name] && !direct && !slices.Contains(next, name) {
					next = append(next, name)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		names = next
	}
	slices.SortFunc(out, func(a, b decl) int {
		return cmp.Or(strings.Compare(a.r.File.Snapshot.Path(), b.r.File.Snapshot.Path()), a.n.Range().Start-b.n.Range().Start)
	})
	return out, nil
}

// directSupertypes returns the qualified names of the types the class n
// of f, a file a checked, lists as its supertypes.
func directSupertypes(a *Analysis, f *File, n psi.NodeRef) []string {
	var out []string
	list := n.ChildKind(psi.KindSUPER_TYPE_LIST)
	psi.WalkNodes(list, func(n psi.NodeRef) bool {
		if n.NumericKind() != psi.KindUSER_TYPE {
			return true
		}
		if fa, ok := a.Result.Fact(analysis.ElementID{Snapshot: f.Snapshot.ID(), Node: n.ID()}); ok && fa.Type != nil {
			out = append(out, fa.Type.Name)
		}
		return false
	})
	return out
}

// overriders returns the members of the subclasses of k's class that
// override the member k.
func overriders(ctx context.Context, s Searcher, k Key) ([]decl, error) {
	owner := fqOfBinary(k.Class)
	ck := Key{Kind: "class", Name: owner[strings.LastIndexByte(owner, '.')+1:], FQ: owner, Path: k.Path}
	classes, err := subclasses(ctx, s, ck, false)
	if err != nil {
		return nil, err
	}
	var out []decl
	for _, c := range classes {
		if m := member(c.n, k); m.Valid() && hasModifier(m, psi.KindOVERRIDE_KEYWORD) {
			out = append(out, decl{c.src, c.r, m})
		}
	}
	return out, nil
}

// ---- hierarchies ----

// declAt returns the declaration whose node starts at off in f.
func declAt(f *File, off int) psi.NodeRef {
	for n := f.Snapshot.NodeAt(off); n.Valid(); n = n.Parent() {
		if n.Range().Start != off {
			if n.Range().Start < off {
				break
			}
			continue
		}
		if isDeclaration(n) || n.NumericKind() == psi.KindENUM_ENTRY {
			return n
		}
	}
	return psi.NodeRef{}
}

// item returns the hierarchy item of a declaration in the sources.
func item(f *File, n psi.NodeRef, k Key) (protocol.HierarchyItem, bool) {
	inClass := n.Parent().NumericKind() == psi.KindCLASS_BODY
	var sym protocol.DocumentSymbol
	var ok bool
	if n.NumericKind() == psi.KindVALUE_PARAMETER {
		sym, ok = f.property(n)
	} else {
		sym, ok = f.symbol(n, inClass)
	}
	if !ok {
		return protocol.HierarchyItem{}, false
	}
	if k.Kind == "constructor" && n.NumericKind() == psi.KindCLASS {
		sym.Kind = protocol.SymbolConstructor
	}
	data, _ := json.Marshal(k)
	return protocol.HierarchyItem{
		Name: sym.Name, Kind: sym.Kind, Tags: sym.Tags, Detail: containerOf(n), URI: f.URI,
		Range: sym.Range, SelectionRange: sym.SelectionRange, Data: data,
	}, true
}

// containerOf names a declaration's class, or its file's package.
func containerOf(n psi.NodeRef) string {
	var names []string
	for p := n.Parent(); p.Valid(); p = p.Parent() {
		switch p.NumericKind() {
		case psi.KindCLASS, psi.KindOBJECT_DECLARATION:
			if p.Name() != "" {
				names = append([]string{p.Name()}, names...)
			}
		case psi.KindFUN:
			names = append([]string{p.Name() + "()"}, names...)
		}
	}
	if pkg := n.ContainingFile().RootNode().ChildKind(psi.KindPACKAGE_DIRECTIVE); pkg.Valid() {
		if p := pkg.Path(); p != "" {
			names = append([]string{p}, names...)
		}
	}
	return strings.Join(names, ".")
}

// keyItem returns the item of the declaration k: in the sources, or in a
// library's sources.
func keyItem(ctx context.Context, a *Analysis, k Key) (protocol.HierarchyItem, bool) {
	if k.Source() {
		f := a.File(k.Path)
		if f == nil {
			return protocol.HierarchyItem{}, false
		}
		n := declAt(f, k.Offset)
		if !n.Valid() {
			return protocol.HierarchyItem{}, false
		}
		return item(f, n, k)
	}
	if a.Libraries == nil || strings.HasPrefix(k.Lib, "local#") {
		return protocol.HierarchyItem{}, false
	}
	d := LibraryDecl{Kind: k.Kind, QualifiedName: k.QName, Owner: k.Class, Parameters: k.Params}
	if k.Kind == "class" {
		d = LibraryDecl{Kind: "class", Class: k.Class, Parameters: -1}
	}
	lt, ok := a.Libraries.Find(ctx, d)
	if !ok {
		return protocol.HierarchyItem{}, false
	}
	data, _ := json.Marshal(k)
	if lt.Node.Valid() {
		it, ok := item(lt.File, lt.Node, k)
		it.Data = data
		return it, ok
	}
	r := lt.File.Mapper.Range(lt.Start, lt.End)
	kind := protocol.SymbolMethod
	if k.Kind == "class" {
		kind = protocol.SymbolClass
	}
	return protocol.HierarchyItem{Name: k.Name, Kind: kind, URI: lt.File.URI, Range: r, SelectionRange: r, Data: data}, true
}

// ItemKey returns the key an item's data holds.
func ItemKey(it protocol.HierarchyItem) (Key, bool) {
	var k Key
	if len(it.Data) == 0 || json.Unmarshal(it.Data, &k) != nil || !k.Valid() {
		return Key{}, false
	}
	return k, true
}

// PrepareTypeHierarchy returns the item of the class at pos.
func PrepareTypeHierarchy(ctx context.Context, a *Analysis, f *File, pos protocol.Position) []protocol.HierarchyItem {
	k, ok := KeyAt(a, f, pos)
	if !ok {
		return nil
	}
	if k.Kind == "constructor" {
		k = classKey(a, fqOfBinary(k.Class))
	}
	if k.Kind != "class" {
		return nil
	}
	if it, ok := keyItem(ctx, a, k); ok {
		return []protocol.HierarchyItem{it}
	}
	return nil
}

// Supertypes returns the items of the types the class k lists as its
// supertypes; a is the analysis of its file.
func Supertypes(ctx context.Context, a *Analysis, k Key) []protocol.HierarchyItem {
	if !k.Source() || a == nil {
		return nil
	}
	f := a.File(k.Path)
	if f == nil {
		return nil
	}
	n := declAt(f, k.Offset)
	if !n.Valid() {
		return nil
	}
	out := []protocol.HierarchyItem{}
	for _, fq := range directSupertypes(a, f, n) {
		if it, ok := keyItem(ctx, a, classKey(a, fq)); ok {
			out = append(out, it)
		}
	}
	return out
}

// Subtypes returns the items of the classes in the sources that list the
// class k as a supertype.
func Subtypes(ctx context.Context, s Searcher, k Key) ([]protocol.HierarchyItem, error) {
	decls, err := subclasses(ctx, s, k, true)
	if err != nil {
		return nil, err
	}
	out := []protocol.HierarchyItem{}
	for _, d := range decls {
		if it, ok := declItem(d); ok {
			out = append(out, it)
		}
	}
	return out, nil
}

// declItem returns the item of a declaration, with its key.
func declItem(d decl) (protocol.HierarchyItem, bool) {
	k, ok := d.r.declKey(d.src, d.n)
	if !ok {
		return protocol.HierarchyItem{}, false
	}
	return item(d.r.File, d.n, k)
}

// PrepareCallHierarchy returns the item of the function or constructor at
// pos.
func PrepareCallHierarchy(ctx context.Context, a *Analysis, f *File, pos protocol.Position) []protocol.HierarchyItem {
	k, ok := KeyAt(a, f, pos)
	if !ok || k.Kind != "function" && k.Kind != "constructor" {
		return nil
	}
	if it, ok := keyItem(ctx, a, k); ok {
		return []protocol.HierarchyItem{it}
	}
	return nil
}

// IncomingCalls returns the declarations that call the function k, with
// the ranges of the calls in each.
func IncomingCalls(ctx context.Context, s Searcher, a *Analysis, k Key) ([]protocol.CallHierarchyIncomingCall, error) {
	occs, err := find(ctx, s, a, ownRefs(a, nil, k), k)
	if err != nil {
		return nil, err
	}
	out := []protocol.CallHierarchyIncomingCall{}
	index := map[[2]any]int{}
	for _, o := range occs {
		if o.Kind != OccurrenceRead {
			continue
		}
		caller := enclosingCallable(o.Node)
		if !caller.Valid() {
			continue
		}
		id := [2]any{o.File.Snapshot.Path(), caller.Range().Start}
		i, ok := index[id]
		if !ok {
			it, ok := callerItem(o, caller)
			if !ok {
				continue
			}
			i = len(out)
			index[id] = i
			out = append(out, protocol.CallHierarchyIncomingCall{From: it})
		}
		out[i].FromRanges = append(out[i].FromRanges, o.Range())
	}
	return out, nil
}

// callerItem returns the item of the declaration that holds an
// occurrence, with its key from the analysis the occurrence is in.
func callerItem(o Occurrence, caller psi.NodeRef) (protocol.HierarchyItem, bool) {
	k := Key{Path: o.File.Snapshot.Path(), Offset: caller.Range().Start, Kind: "function", Name: caller.Name(), Owner: -1, Params: -1}
	switch caller.NumericKind() {
	case psi.KindCLASS, psi.KindOBJECT_DECLARATION:
		k.Kind = "class"
	case psi.KindPROPERTY:
		k.Kind = "property"
	case psi.KindSECONDARY_CONSTRUCTOR:
		k.Kind = "constructor"
	}
	return item(o.File, caller, k)
}

// enclosingCallable returns the function, constructor, property or class
// whose code holds n.
func enclosingCallable(n psi.NodeRef) psi.NodeRef {
	for p := n.Parent(); p.Valid(); p = p.Parent() {
		switch p.NumericKind() {
		case psi.KindFUN, psi.KindSECONDARY_CONSTRUCTOR, psi.KindCLASS, psi.KindOBJECT_DECLARATION:
			return p
		case psi.KindPROPERTY:
			if k := p.Parent().NumericKind(); k == psi.KindFILE || k == psi.KindCLASS_BODY {
				return p
			}
		}
	}
	return psi.NodeRef{}
}

// OutgoingCalls returns the functions and constructors the function k
// calls, with the ranges of the calls; a is the analysis of its file.
func OutgoingCalls(ctx context.Context, a *Analysis, k Key) []protocol.CallHierarchyOutgoingCall {
	if !k.Source() || a == nil {
		return nil
	}
	f := a.File(k.Path)
	if f == nil {
		return nil
	}
	fn := declAt(f, k.Offset)
	if !fn.Valid() {
		return nil
	}
	out := []protocol.CallHierarchyOutgoingCall{}
	index := map[string]int{}
	keys := map[uint32]Key{}
	psi.WalkNodes(fn, func(n psi.NodeRef) bool {
		if n.NumericKind() == psi.KindKDOC {
			return false
		}
		at := n // where the call is written
		switch n.NumericKind() {
		case psi.KindREFERENCE_EXPRESSION:
		case psi.KindARRAY_ACCESS_EXPRESSION:
			at = n.ChildKind(psi.KindINDICES)
		case psi.KindBINARY_EXPRESSION, psi.KindPREFIX_EXPRESSION, psi.KindPOSTFIX_EXPRESSION:
			at = n.ChildKind(psi.KindOPERATION_REFERENCE)
		default:
			return true
		}
		if !at.Valid() {
			at = n
		}
		fa, ok := a.Result.Fact(analysis.ElementID{Snapshot: f.Snapshot.ID(), Node: n.ID()})
		if !ok || fa.Call == nil {
			return true
		}
		var tk Key
		switch {
		case fa.Symbol != 0:
			var seen bool
			if tk, seen = keys[fa.Symbol]; !seen {
				sym, _ := a.Result.Symbol(fa.Symbol)
				tk = keyOf(a, sym, fa.Call)
				keys[fa.Symbol] = tk
			}
		case fa.Call.Declaration != nil:
			// An operator in the sources.
			tk = callKey(fa.Call)
			if df, dn, ok := a.Node(*fa.Call.Declaration); ok {
				if dfa, ok := a.Result.Fact(analysis.ElementID{Snapshot: df.Snapshot.ID(), Node: dn.ID()}); ok && dfa.Symbol != 0 {
					sym, _ := a.Result.Symbol(dfa.Symbol)
					tk = keyOf(a, sym, fa.Call)
				}
			}
		default:
			tk = callKey(fa.Call)
		}
		if tk.Kind != "function" && tk.Kind != "constructor" {
			return true
		}
		id := tk.Lib
		if tk.Source() {
			id = fmt.Sprintf("%s#%d", tk.Path, tk.Offset)
		}
		i, ok := index[id]
		if !ok {
			it, ok := keyItem(ctx, a, tk)
			if !ok {
				return true
			}
			i = len(out)
			index[id] = i
			out = append(out, protocol.CallHierarchyOutgoingCall{To: it})
		}
		out[i].FromRanges = append(out[i].FromRanges, f.Range(at))
		return true
	})
	return out
}
