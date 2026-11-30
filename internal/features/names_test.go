package features

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

func parse(path, text string) *File {
	return NewFile(protocol.DocumentURI("file://"+path), path, text, protocol.UTF16)
}

func TestNames(t *testing.T) {
	f := parse("/w/A.kt", `package a

import b.Imported

class Klass(val p: Param) : Base() {
    fun member(): Ret { return bodyWord() }
    init { initWord() }
    constructor() : this(Param()) { ctorWord() }
}
object Obj
typealias Alias = Target
val prop: PropType get() { return getterWord() }
val inferred = initializerWord()
fun plain(x: ArgType): ResultType { bodyOnly(); return x }
fun expr() = exprWord()
inline fun inl() { inlineWord() }
fun contracted(x: Any?) { contract { returns() }; contractWord() }
private operator fun Klass.plus(o: Klass) = o
fun `+"`+ quoted`"+`() = 1
// commentWord "stringWord"
`)
	n := f.Names()
	if want := []string{"+ quoted", "Alias", "Klass", "Obj", "contracted", "expr", "inferred", "inl", "plain", "plus", "prop"}; !slices.Equal(n.Declares, want) {
		t.Errorf("Declares %v, want %v", n.Declares, want)
	}
	if !n.Operator {
		t.Error("Operator unset")
	}
	if !slices.IsSorted(n.Words) || !slices.IsSorted(n.Signature) {
		t.Error("words not sorted")
	}
	has := func(ws []string, w string) bool { _, ok := slices.BinarySearch(ws, w); return ok }
	for _, w := range []string{"Imported", "bodyWord", "initWord", "ctorWord", "getterWord", "bodyOnly", "commentWord", "stringWord", "+ quoted", "quoted"} {
		if !has(n.Words, w) {
			t.Errorf("Words lack %q", w)
		}
	}
	// The signatures name these; the skipped bodies the others.
	for _, w := range []string{"Imported", "Param", "Base", "Ret", "Target", "PropType", "initializerWord", "ArgType", "ResultType",
		"exprWord", "inlineWord", "contractWord", "commentWord", "stringWord"} {
		if !has(n.Signature, w) {
			t.Errorf("Signature lacks %q", w)
		}
	}
	for _, w := range []string{"bodyWord", "initWord", "ctorWord", "getterWord", "bodyOnly"} {
		if has(n.Signature, w) {
			t.Errorf("Signature has %q, of a skipped body", w)
		}
	}
	if f.Names() != n {
		t.Error("Names computed again")
	}

	plain := parse("/w/B.kt", "package a\n\nfun f(): Int = 1\n")
	if n := plain.Names(); n.Operator || !slices.Equal(n.Signature, n.Words) {
		t.Errorf("file without bodies: operator %v, signature %v, words %v", n.Operator, n.Signature, n.Words)
	}

	java := parse("/w/J.java", "package a;\n\npublic class Outer { static class Inner {} interface Shape {} }\nenum Color { RED }\n")
	if n := java.Names(); !slices.Equal(n.Declares, []string{"Color", "Inner", "Outer", "Shape"}) || n.Operator {
		t.Errorf("Java declares %v, operator %v", n.Declares, n.Operator)
	}
}

func TestReach(t *testing.T) {
	src := map[string]string{
		"Use.kt":      "package a\n\nfun use() = make().greet()\n",
		"Make.kt":     "package a\n\nfun make(): Greeter { return Hidden().toGreeter() }\n",
		"Greeter.kt":  "package a\n\nclass Greeter : Base() { fun greet() = 1 }\n",
		"Base.kt":     "package a\n\nopen class Base\n",
		"Hidden.kt":   "package a\n\nclass Hidden { fun toGreeter() = Greeter() }\n",
		"Ops.kt":      "package a\n\noperator fun Base.plus(o: Base) = OpsType()\n",
		"OpsType.kt":  "package a\n\nclass OpsType\n",
		"Other.kt":    "package a\n\nclass Unrelated { fun greet() = 2 }\n",
		"Util.java":   "package a;\n\npublic class Util { Base base; }\n",
		"Comment.kt":  "package a\n\n// make\nclass Commented\n",
		"Unnamed.kt":  "package a\n\nfun unnamed(): Unrelated { return Unrelated() }\n",
		"Checked2.kt": "package a\n\nfun checked2() { Util() }\n",
	}
	var files []*File
	for _, name := range []string{"Base.kt", "Checked2.kt", "Comment.kt", "Greeter.kt", "Hidden.kt", "Make.kt", "Ops.kt", "OpsType.kt", "Other.kt", "Unnamed.kt", "Use.kt", "Util.java"} {
		files = append(files, parse(filepath.Join("/w", name), src[name]))
	}
	names := func(fs []*File) []string {
		var out []string
		for _, f := range fs {
			out = append(out, filepath.Base(f.Snapshot.Path()))
		}
		return out
	}
	// Make.kt is reached by name; its block body, which names Hidden, is
	// skipped. Greeter.kt's signature names Base. Ops.kt has an operator,
	// and its signature names OpsType.
	got := names(Reach(files, map[string]bool{"/w/Use.kt": true}))
	if want := []string{"Base.kt", "Greeter.kt", "Make.kt", "Ops.kt", "OpsType.kt", "Use.kt"}; !slices.Equal(got, want) {
		t.Errorf("Reach from Use.kt: %v, want %v", got, want)
	}
	// A checked file's bodies count; a Java file is reached by its class.
	got = names(Reach(files, map[string]bool{"/w/Make.kt": true, "/w/Checked2.kt": true}))
	if want := []string{"Base.kt", "Checked2.kt", "Greeter.kt", "Hidden.kt", "Make.kt", "Ops.kt", "OpsType.kt", "Util.java"}; !slices.Equal(got, want) {
		t.Errorf("Reach from Make.kt and Checked2.kt: %v, want %v", got, want)
	}
}
