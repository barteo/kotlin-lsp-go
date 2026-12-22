package features

import (
	"slices"
	"strings"

	"github.com/barteo/kotlin-compiler-go/analysis"
	"github.com/barteo/kotlin-compiler-go/psi"
)

// qualifierClass returns the qualified name of the class or object that
// the reference n names where the compiler has no fact that says so, or
// "":
//
//   - before another name, as Outer in Outer.Inner(), Outer.Inner.X and
//     the type Outer.Inner: only what the whole names has a fact;
//   - before a companion object's member, as C in C.create(), whose fact is
//     the companion's;
//   - in code the compiler gave up on, as an argument of an unresolved
//     call: there it is looked up by the file's imports and packages.
func qualifierClass(a *Analysis, af *File, n psi.NodeRef) string {
	if n.NumericKind() != psi.KindREFERENCE_EXPRESSION {
		return ""
	}
	name := strings.Trim(n.Name(), "`")
	fact := func(n psi.NodeRef) (analysis.Fact, bool) {
		return a.Result.Fact(analysis.ElementID{Snapshot: af.Snapshot.ID(), Node: n.ID()})
	}
	// before returns fq less its last up parts, if that is a class n names.
	before := func(fq string, up int) string {
		for ; up > 0; up-- {
			fq = fq[:max(strings.LastIndexByte(fq, '.'), 0)]
		}
		if fq[strings.LastIndexByte(fq, '.')+1:] != name {
			return "" // an alias, or a member that isn't its class's
		}
		if _, ok := a.Class(fq); !ok && !capitalized(name) {
			return "" // a package
		}
		return fq
	}
	if t := n.Parent(); t.NumericKind() == psi.KindUSER_TYPE {
		up := 0
		for t.Parent().NumericKind() == psi.KindUSER_TYPE {
			t = t.Parent()
			up++
		}
		if fa, ok := fact(t); ok {
			if up == 0 || fa.Type == nil {
				return ""
			}
			return before(fa.Type.Name, up)
		}
		return scopeClass(a, af, n)
	}
	fa, _ := fact(n)
	switch {
	case fa.Classifier && fa.ImportableName != "":
		if fa.Symbol != 0 && strings.HasSuffix("."+fa.ImportableName, "."+name) {
			return "" // its symbol is the class
		}
		if fq := before(fa.ImportableName, 0); fq != "" {
			return fq
		}
		return before(fa.ImportableName, 1)
	case fa.Symbol != 0 || fa.Call != nil || fa.Type != nil || fa.Package != "" || fa.Unresolved || isCallee(n):
		return ""
	}
	up := 1
	for sel := selectorAfter(n); sel.Valid(); sel, up = selectorAfter(sel), up+1 {
		fa, _ := fact(sel)
		fq := fa.ImportableName
		if fa.Symbol != 0 && !fa.Classifier {
			sym, _ := a.Result.Symbol(fa.Symbol)
			if fq = sym.QualifiedName; sym.Kind == "constructor" {
				fq = fqOfBinary(sym.Owner)
			}
		}
		if fq != "" {
			if fq = before(fq, up); fq != "" {
				return fq
			}
			break
		}
	}
	return scopeClass(a, af, n)
}

// selectorAfter returns the name after the dot that follows the reference
// n, as B for A in A.B and in A.B(), or none.
func selectorAfter(n psi.NodeRef) psi.NodeRef {
	p := n.Parent()
	if p.NumericKind() == psi.KindDOT_QUALIFIED_EXPRESSION && p.FirstChild() != n {
		n, p = p, p.Parent()
	}
	if p.NumericKind() != psi.KindDOT_QUALIFIED_EXPRESSION || p.FirstChild() != n {
		return psi.NodeRef{}
	}
	var sel psi.NodeRef
	for c := n.NextSibling(); c.Valid(); c = c.NextSibling() {
		if !c.IsLeaf() {
			sel = c
		}
	}
	if sel.NumericKind() == psi.KindCALL_EXPRESSION {
		sel = sel.FirstChild()
	}
	if sel.NumericKind() != psi.KindREFERENCE_EXPRESSION {
		return psi.NodeRef{}
	}
	return sel
}

// scopeClass returns the qualified name of the class in the sources that
// the reference n would name by what is before it (A in A.B), or else by
// the classes around it, the file's imports and its package; "" if none.
func scopeClass(a *Analysis, af *File, n psi.NodeRef) string {
	name := strings.Trim(n.Name(), "`")
	if !capitalized(name) {
		return ""
	}
	class := func(outer string) string {
		fq := strings.TrimPrefix(outer+"."+name, ".")
		if cls, ok := a.Class(fq); ok && a.declared(cls.ID) {
			return fq
		}
		return ""
	}
	var left psi.NodeRef // what is before n's dot
	p := n.Parent()
	if k := p.NumericKind(); k == psi.KindDOT_QUALIFIED_EXPRESSION && p.FirstChild() != n || k == psi.KindUSER_TYPE && p.ChildKind(psi.KindUSER_TYPE).Valid() {
		left = p.FirstChild()
	}
	if left.Valid() {
		switch left.NumericKind() {
		case psi.KindUSER_TYPE:
			left = left.ChildKind(psi.KindREFERENCE_EXPRESSION)
		case psi.KindDOT_QUALIFIED_EXPRESSION:
			for c := left.FirstChild(); c.Valid(); c = c.NextSibling() {
				if !c.IsLeaf() {
					left = c
				}
			}
		}
		if left.NumericKind() != psi.KindREFERENCE_EXPRESSION {
			return ""
		}
		if outer := scopeClass(a, af, left); outer != "" {
			return class(outer)
		}
		return class(left.Parent().Text()) // a package before it, if anything
	}
	pkg := ""
	root := af.Snapshot.RootNode()
	if d := root.ChildKind(psi.KindPACKAGE_DIRECTIVE); d.Valid() {
		pkg = d.Path()
	}
	var around []string // the classes around n, from the inside
	for c := n.Parent(); c.Valid(); c = c.Parent() {
		if k := c.NumericKind(); k == psi.KindCLASS || k == psi.KindOBJECT_DECLARATION {
			around = append(around, strings.Trim(c.Name(), "`"))
		}
	}
	for i := range around {
		outer := pkg
		for _, c := range slices.Backward(around[i:]) {
			outer = strings.TrimPrefix(outer+"."+c, ".")
		}
		if fq := class(outer); fq != "" {
			return fq
		}
	}
	star := ""
	for c := range imports(root) {
		switch {
		case c.IsAllUnder():
			if star == "" {
				star = class(c.Path())
			}
		case c.Alias() == name:
			return "" // not written by its name
		case c.Alias() == "" && strings.HasSuffix("."+c.Path(), "."+name):
			return class(strings.TrimSuffix(c.Path()[:len(c.Path())-len(name)], "."))
		}
	}
	if fq := class(pkg); fq != "" {
		return fq
	}
	return star
}

// imports yields the import directives of a file.
func imports(root psi.NodeRef) func(func(psi.NodeRef) bool) {
	return func(yield func(psi.NodeRef) bool) {
		for c := root.ChildKind(psi.KindIMPORT_LIST).FirstChild(); c.Valid(); c = c.NextSibling() {
			if c.NumericKind() == psi.KindIMPORT_DIRECTIVE && !yield(c) {
				return
			}
		}
	}
}
