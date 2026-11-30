package features

import (
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/barteo/kotlin-compiler-go/psi"
)

// Names are the names a file declares and the words it is written with,
// which tell what an analysis of other files needs of it: see Reach.
type Names struct {
	// Declares are the names of the file's top-level classes, objects,
	// properties, type aliases and functions, sorted; of a Java file,
	// the names of its classes, interfaces, enums and records.
	Declares []string
	// Operator reports that the file declares a top-level operator
	// function, which code uses without naming it: a += b, a[i], by lazy.
	Operator bool
	// Words are the identifier words of the file's text, sorted.
	Words []string
	// Signature are the words of the text outside the block bodies that
	// kc's check of other files leaves out (see skippedBody), sorted:
	// what the file's declarations' signatures and inferred types can
	// name. A Java file's are its Words.
	Signature []string
}

// Names returns the names the file declares and uses, computed once.
func (f *File) Names() *Names {
	f.namesOnce.Do(func() { f.names = names(f) })
	return f.names
}

func names(f *File) *Names {
	text := f.Snapshot.Source()
	n := &Names{Words: words(text, nil)}
	if filepath.Ext(f.Snapshot.Path()) == ".java" {
		n.Declares = javaDeclares(text)
		n.Signature = n.Words
		return n
	}
	root := f.Snapshot.RootNode()
	for c := root.FirstChild(); c.Valid(); c = c.NextSibling() {
		switch c.NumericKind() {
		case psi.KindCLASS, psi.KindOBJECT_DECLARATION, psi.KindPROPERTY, psi.KindTYPEALIAS:
		case psi.KindFUN:
			n.Operator = n.Operator || hasModifier(c, psi.KindOPERATOR_KEYWORD)
		default:
			continue
		}
		if name := c.Name(); name != "" {
			n.Declares = append(n.Declares, name)
		}
	}
	slices.Sort(n.Declares)
	n.Declares = slices.Compact(n.Declares)
	var skip []psi.Range
	psi.WalkNodes(root, func(c psi.NodeRef) bool {
		if c.IsLeaf() {
			return false
		}
		if skippedBody(c) {
			skip = append(skip, c.Range())
			return false
		}
		return true
	})
	if len(skip) == 0 {
		n.Signature = n.Words
	} else {
		n.Signature = words(text, skip)
	}
	return n
}

// words returns the identifier words of text, but those within skip
// (ordered, disjoint ranges), sorted and without duplicates. A name in
// backquotes is a word too, as Name returns it.
func words(text string, skip []psi.Range) []string {
	seen := map[string]bool{}
	var out []string
	add := func(w string) {
		if w != "" && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	for i := 0; i < len(text); {
		if len(skip) > 0 && i >= skip[0].Start {
			i = max(i, skip[0].End)
			skip = skip[1:]
			continue
		}
		end := len(text)
		if len(skip) > 0 {
			end = skip[0].Start
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		switch {
		case r == '`':
			if j := strings.IndexAny(text[i+1:end], "`\n"); j >= 0 && text[i+1+j] == '`' {
				add(text[i+1 : i+1+j])
			}
			i += size
		case identRune(r):
			j := i + size
			for j < end {
				r, size := utf8.DecodeRuneInString(text[j:])
				if !identRune(r) {
					break
				}
				j += size
			}
			if !unicode.IsDigit(r) {
				add(text[i:j])
			}
			i = j
		default:
			i += size
		}
	}
	slices.Sort(out)
	return out
}

// javaDeclares returns the words after class, interface, enum and record
// in Java text: the names of its classes, nested ones too, and some words
// of its comments and strings, which only add files to a Reach.
func javaDeclares(text string) []string {
	ws := strings.FieldsFunc(text, func(r rune) bool { return !identRune(r) && r != '@' })
	var out []string
	for i := 0; i+1 < len(ws); i++ {
		switch ws[i] {
		case "class", "interface", "@interface", "enum", "record":
			out = append(out, strings.TrimPrefix(ws[i+1], "@"))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// skippedBody reports whether n is a block body that kc's check of other
// files lowers empty (lower.SkippedBody, which is internal to kc): that
// of a function, property accessor, class initializer or secondary
// constructor, but for an inline function's or accessor's, which the
// checker inlines into its callers, and one that starts with a contract,
// which narrows its callers' types.
func skippedBody(n psi.NodeRef) bool {
	if n.NumericKind() != psi.KindBLOCK {
		return false
	}
	p := n.Parent()
	inline := func(n psi.NodeRef) bool { return hasModifier(n, psi.KindINLINE_KEYWORD) }
	switch p.NumericKind() {
	case psi.KindFUN:
		if inline(p) {
			return false
		}
	case psi.KindPROPERTY_ACCESSOR:
		if inline(p) || inline(p.Parent()) {
			return false
		}
	case psi.KindCLASS_INITIALIZER, psi.KindSECONDARY_CONSTRUCTOR:
	default:
		return false
	}
	for c := n.FirstChild(); c.Valid(); c = c.NextSibling() {
		if c.IsTrivia() || c.IsLeaf() {
			continue // the brace
		}
		switch c.NumericKind() {
		case psi.KindCALL_EXPRESSION:
			if callee := c.FirstChild(); callee.NumericKind() == psi.KindREFERENCE_EXPRESSION && callee.Text() == "contract" {
				return false
			}
		case psi.KindDOT_QUALIFIED_EXPRESSION:
			if strings.HasPrefix(c.Text(), "kotlin.contracts.contract") {
				return false
			}
		}
		break
	}
	return true
}

// Reach returns the files of files that an analysis checking those whose
// paths are in check needs: those, and the files that declare a name they
// use, and the files that declare a name those files' signatures use, and
// so on, and every file with a top-level operator function. The others
// can be left out of the analysis without changing the checked files'
// facts: Kotlin resolves only the names written in the file that uses
// them, and a declared file's signatures and inferred types name only
// the words outside the bodies its check skips. The files are returned
// in their order.
func Reach(files []*File, check map[string]bool) []*File {
	byName := map[string][]int{}
	for i, f := range files {
		for _, d := range f.Names().Declares {
			byName[d] = append(byName[d], i)
		}
	}
	seen := make([]bool, len(files))
	var queue []int
	for i, f := range files {
		if check[f.Snapshot.Path()] || f.Names().Operator {
			seen[i] = true
			queue = append(queue, i)
		}
	}
	for len(queue) > 0 {
		f := files[queue[0]]
		queue = queue[1:]
		ws := f.Names().Signature
		if check[f.Snapshot.Path()] {
			ws = f.Names().Words
		}
		for _, w := range ws {
			for _, j := range byName[w] {
				if !seen[j] {
					seen[j] = true
					queue = append(queue, j)
				}
			}
		}
	}
	out := make([]*File, 0, len(files))
	for i, f := range files {
		if seen[i] {
			out = append(out, f)
		}
	}
	return out
}
