package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/barteo/kotlin-lsp-go/internal/features"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// refsWorkspace writes a workspace whose modules use lib's declarations,
// and returns its root and an engine on it.
func refsWorkspace(t *testing.T) (string, *Engine) {
	t.Helper()
	needStdlib(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	write(t, root, map[string]string{
		"kcls.json": `{"modules": [
  {"name": "lib", "roots": ["lib"], "noJdk": true},
  {"name": "mid", "roots": ["mid"], "dependsOn": ["lib"], "noJdk": true},
  {"name": "app", "roots": ["app"], "dependsOn": ["mid", "lib"], "noJdk": true}
]}`,
		"lib/A.kt": "package lib\n\nclass A(val n: Int) {\n    fun one(): Int { return n }\n    fun two() = B(n)\n}\n\nfun value(): Int = 1\n",
		"lib/B.kt": "package lib\n\nclass B(val n: Int) {\n    fun show() = \"\"\n}\n\nclass C { fun show() = 1 }\n",
		"mid/M.kt": "package mid\n\nimport lib.A\n\nfun make() = A(1).two()\nfun other() = lib.value()\n",
		"app/U.kt": "package app\n\nimport mid.make\n\nval shown = make().show()\n",
		"app/V.kt": "package app\n\nfun v() = lib.A(2).one() + mid.other()\n",
		"app/W.kt": "package app\n\nfun w() = 3\n",
	})
	return root, newEngine(t, root)
}

// references returns the places of every name's references, asked as a
// client does: at the name in the file.
func references(t *testing.T, e *Engine, root, file, name string) []string {
	t.Helper()
	ctx := OneLook(context.Background())
	r, src, err := e.FileRefs(ctx, filepath.Join(root, file))
	if err != nil {
		t.Fatal(err)
	}
	k, ok := r.KeyAt(src, pos(t, r.File, name))
	if !ok {
		t.Fatalf("no key at %s in %s", name, file)
	}
	locs, err := features.ReferencesTo(ctx, e, src, r, k, true)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range locs {
		rel, _ := filepath.Rel(root, strings.TrimPrefix(string(l.URI), "file://"))
		out = append(out, fmt.Sprintf("%s:%d:%d", rel, l.Range.Start.Line+1, l.Range.Start.Character+1))
	}
	slices.Sort(out)
	return out
}

// held returns the files whose references the engine has.
func held(e *Engine) []string {
	var out []string
	for _, m := range e.allModules() {
		m.refsMu.Lock()
		for p := range m.refs {
			out = append(out, filepath.Base(p))
		}
		m.refsMu.Unlock()
	}
	slices.Sort(out)
	return out
}

// analysesOf returns how many analyses of all kinds the engine started.
func analysesOf(t *testing.T, e *Engine, root string) int {
	t.Helper()
	n := 0
	for _, f := range []string{"lib/A.kt", "mid/M.kt", "app/U.kt"} {
		st, err := e.Stats(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		n += st.Analyses + st.Searches
	}
	return n
}

// TestWarm checks that warming makes every file's references and keeps no
// analysis, so that searches need none, and that after an edit only the
// references it can change are made again.
func TestWarm(t *testing.T) {
	root, e := refsWorkspace(t)
	all := []string{"A.kt", "B.kt", "M.kt", "U.kt", "V.kt", "W.kt"}
	e.Warm()
	waitFor(t, "the references of every file", func() bool { return slices.Equal(held(e), all) })
	waitFor(t, "the release of the analyses", func() bool {
		return !slices.ContainsFunc(e.allModules(), (*module).hasAnalysis)
	})
	before := analysesOf(t, e, root)
	if got, want := references(t, e, root, "lib/B.kt", "show() = \"\""), []string{"app/U.kt:5:20", "lib/B.kt:4:9"}; !slices.Equal(got, want) {
		t.Errorf("references of B.show: %v, want %v", got, want)
	}
	if got, want := references(t, e, root, "app/U.kt", "make()"), []string{"app/U.kt:3:12", "app/U.kt:5:13", "mid/M.kt:5:5"}; !slices.Equal(got, want) {
		t.Errorf("references of make: %v, want %v", got, want)
	}
	if n := analysesOf(t, e, root); n != before {
		t.Errorf("searches after warming started %d analyses", n-before)
	}

	edit := func(file, old, new string) {
		t.Helper()
		p := filepath.Join(root, file)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), old) {
			t.Fatalf("no %q in %s", old, file)
		}
		time.Sleep(10 * time.Millisecond) // another modification time
		write(t, root, map[string]string{file: strings.Replace(string(b), old, new, 1)})
	}
	// An edit, the files whose references hold after it, and a check that
	// what is asked then is what a new engine answers.
	for _, c := range []struct {
		what, file, old, new string
		held                 []string
	}{
		{"a body, which moves what is after it", "lib/A.kt", "return n }", "val m = n\n        return m }",
			[]string{"B.kt", "M.kt", "U.kt", "V.kt", "W.kt"}},
		{"a new function no one names", "lib/A.kt", "fun value()", "fun fresh() = 0\n\nfun value()",
			[]string{"B.kt", "M.kt", "U.kt", "V.kt", "W.kt"}},
		{"an import", "lib/A.kt", "package lib\n", "package lib\n\nimport kotlin.collections.List\n",
			[]string{"B.kt", "M.kt", "U.kt", "V.kt", "W.kt"}},
		{"a new function some name", "lib/B.kt", "class C", "fun v() = 1\n\nclass C",
			[]string{"A.kt", "M.kt", "U.kt", "W.kt"}},
		// make's inferred type changes with two's, and so what show is.
		{"an inferred type", "lib/A.kt", "= B(n)", "= C()",
			[]string{"B.kt", "V.kt", "W.kt"}},
		{"an operator", "lib/B.kt", "class C", "operator fun B.plus(o: B) = o\n\nclass C", nil},
	} {
		wait := func() { // everything made, as after a pause
			e.fillRefs(context.Background())
			if got := held(e); !slices.Equal(got, all) {
				t.Fatalf("%s: references of %v", c.what, got)
			}
		}
		wait()
		edit(c.file, c.old, c.new)
		if _, err := e.look(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := held(e); !slices.Equal(got, c.held) {
			t.Errorf("%s: references held of %v, want %v", c.what, got, c.held)
		}
		fresh := newEngine(t, root)
		for _, q := range [][2]string{{"lib/A.kt", "one"}, {"lib/A.kt", "two"}, {"lib/A.kt", "value"}, {"lib/B.kt", "show() = \"\""}, {"lib/B.kt", "show() = 1"}, {"mid/M.kt", "make"}, {"mid/M.kt", "other"}} {
			if got, want := references(t, e, root, q[0], q[1]), references(t, fresh, root, q[0], q[1]); !slices.Equal(got, want) {
				t.Errorf("%s: references of %s: %v, a new engine says %v", c.what, q[1], got, want)
			}
		}
	}
}

// TestStaleRefs checks that no reference is kept that an edit elsewhere
// changed, where the file that has it doesn't write what changed. In each
// workspace, use.kt has a call whose overload depends on a type it doesn't
// name; the edit of decl.kt changes that type.
func TestStaleRefs(t *testing.T) {
	needStdlib(t)
	const common = "package p\n\nclass One\nclass Two\nfun pick(x: One) = 1\nfun pick(x: Two) = 2\nfun One.ext() = 1\nfun Two.ext() = 2\n"
	for _, c := range []struct {
		what, decl, old, new string
		mid, use             string
	}{
		{"a return type", "fun mk(): One = TODO()", "One", "Two", "fun via() = mk()", "val r = pick(via())"},
		{"a supertype", "open class A { val v = One() }\nopen class Z { val v = Two() }\nclass S : A()", "S : A", "S : Z", "fun via(): S = TODO()", "val r = pick(via().v)"},
		{"a supertype's supertype", "open class A\nopen class Z\nopen class S : A()\nfun A.e2() = One()\nfun Z.e2() = Two()", "S : A", "S : Z", "class T : S()\nfun via(): T = TODO()", "val r = pick(via().e2())"},
		{"a type alias", "typealias X = One", "One", "Two", "fun via(): X = TODO()", "val r = pick(via())"},
		{"a constructor behind an alias", "class A(x: One) { constructor(x: Two, y: Int = 1) : this(TODO()) }", "x: One", "x: Two", "typealias X = A", "val r = X(Two())"},
		{"a data class's component", "data class D(val a: One, val b: Int)", "One", "Two", "fun via(): D = TODO()", "fun r() {\n    val (x, y) = via()\n    pick(x)\n}"},
		{"a component's inferred type", "data class D(val a: One, val b: Int)", "One", "Two", "fun d(): D = TODO()\nfun via() = d().let { (x, y) -> x }", "val r = pick(via())"},
		{"a component's alias", "typealias X = One", "One", "Two", "data class D(val a: X)\nfun via(): D = TODO()", "fun r() {\n    val (x) = via()\n    pick(x)\n}"},
		{"a member operator", "class A { operator fun plus(o: Int) = One() }", "One()", "Two()", "fun via(): A = TODO()", "val r = pick(via() + 1)"},
		{"an extension operator", "class A\noperator fun A.get(o: Int) = One()", "One()", "Two()", "fun via(): A = TODO()", "val r = pick(via()[1])"},
		{"an iterator", "class A { operator fun iterator() = listOf(One()).iterator() }", "One()", "Two()", "fun via(): A = TODO()", "fun r() { for (x in via()) pick(x) }"},
		{"a delegate", "class A { operator fun getValue(o: Any?, p: Any?) = One() }", "One()", "Two()", "val via by A()", "val r = pick(via)"},
		{"a function interface", "fun interface F { fun f(x: One) }", "One", "Two", "fun via(f: F) {}", "val r = via { pick(it) }"},
		{"a lambda's receiver", "typealias L = One.() -> Unit", "One", "Two", "fun via(f: L) {}", "val r = via { ext() }"},
		{"a type parameter's bound", "open class A { val v = One() }\nopen class Z { val v = Two() }\nclass G<T : A> { val g: T = TODO() }", "T : A", "T : Z", "fun via(): G<*> = TODO()", "val r = pick(via().g.v)"},
		{"a generic constructor", "class G<T>(x: T, y: Any) { val g: T = TODO() }", "x: T, y: Any", "x: Any, y: T", "fun via() = G(One(), Two())", "val r = pick(via().g)"},
		{"an imported type", "import q.Q\nfun mk(): Q = TODO()", "q.Q", "s.Q", "fun via() = mk()", "val r = pick(via().v)"},
		{"an imported operator", "import q.plus\nfun mk() = One() + 1", "q.plus", "s.plus", "fun via() = mk()", "val r = pick(via())"},
		{"a companion", "open class A { val v = One() }\nopen class Z { val v = Two() }\nclass S { companion object : A() }", "object : A", "object : Z", "fun via() = S", "val r = pick(via().v)"},
		{"a new member before an extension", "class A\nfun A.m() = One()", "class A", "class A { fun m() = Two() }", "fun via(): A = TODO()", "val r = pick(via().m())"},
		{"a contract", "import kotlin.contracts.*\nfun chk(x: Any): Boolean {\n    contract { returns(true) implies (x is One) }\n    return true\n}", "x is One", "x is Two", "", "fun r(x: Any) { if (chk(x)) pick(x) }"},
	} {
		t.Run(c.what, func(t *testing.T) {
			t.Parallel()
			root, _ := filepath.EvalSymlinks(t.TempDir())
			files := map[string]string{
				"kcls.json": `{"modules": [
  {"name": "lib", "roots": ["lib"], "noJdk": true},
  {"name": "app", "roots": ["app"], "dependsOn": ["lib"], "noJdk": true}
]}`,
				"lib/common.kt": common,
				"lib/q.kt":      "package q\n\nclass Q { val v = p.One() }\noperator fun p.One.plus(o: Int) = p.One()\n",
				"lib/s.kt":      "package s\n\nclass Q { val v = p.Two() }\noperator fun p.One.plus(o: Int) = p.Two()\n",
				"lib/decl.kt":   "package p\n\n" + c.decl + "\n",
				"lib/mid.kt":    "package p\n\n" + c.mid + "\n",
				"app/use.kt":    "package p\n\n" + c.use + "\n",
			}
			write(t, root, files)
			e := newEngine(t, root)
			e.fillRefs(context.Background())
			before := targets(t, e, root, "app/use.kt")
			time.Sleep(10 * time.Millisecond) // another modification time
			write(t, root, map[string]string{"lib/decl.kt": strings.Replace(files["lib/decl.kt"], c.old, c.new, 1)})
			for _, f := range []string{"app/use.kt", "lib/mid.kt"} {
				got, want := targets(t, e, root, f), targets(t, newEngine(t, root), root, f)
				if !slices.Equal(got, want) {
					t.Errorf("%s:\n%s\na new engine says\n%s", f, strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
				if f == "app/use.kt" && slices.Equal(want, before) {
					t.Errorf("the edit changes nothing in %s:\n%s", f, strings.Join(want, "\n"))
				}
			}
		})
	}
}

// targets returns what each word of a file refers to: the places of its
// references.
func targets(t *testing.T, e *Engine, root, file string) []string {
	t.Helper()
	ctx := OneLook(context.Background())
	r, src, err := e.FileRefs(ctx, filepath.Join(root, file))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i, line := range strings.Split(r.File.Mapper.Text(), "\n") {
		for j := range line {
			if j > 0 && isWord(line[j-1]) || !isWord(line[j]) {
				continue
			}
			k, ok := r.KeyAt(src, protocol.Position{Line: uint32(i), Character: uint32(j)})
			if !ok {
				continue
			}
			locs, err := features.ReferencesTo(ctx, e, src, r, k, true)
			if err != nil {
				t.Fatal(err)
			}
			var at []string
			for _, l := range locs {
				at = append(at, fmt.Sprintf("%s:%d:%d", filepath.Base(string(l.URI)), l.Range.Start.Line+1, l.Range.Start.Character+1))
			}
			slices.Sort(at)
			out = append(out, fmt.Sprintf("%d:%d %v", i+1, j+1, at))
		}
	}
	return out
}

func isWord(c byte) bool { return c == '_' || c >= '0' && c <= '9' || c|0x20 >= 'a' && c|0x20 <= 'z' }

// TestAnalyzeFile checks that the first question about a file is answered
// without its module's whole analysis, and as that would.
func TestAnalyzeFile(t *testing.T) {
	root, e := refsWorkspace(t)
	ctx := context.Background()
	path := filepath.Join(root, "app/U.kt")
	a, err := e.AnalyzeFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := e.Stats(path); st.Analyses != 0 || st.Searches != 1 {
		t.Errorf("stats %+v, want one search analysis", st)
	}
	whole, err := e.Analyze(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"make()", "show()", "shown"} {
		var got [2]string
		for i, a := range []*features.Analysis{a, whole} {
			f := a.File(path)
			h := features.Hover(ctx, a, f, pos(t, f, name))
			b, _ := json.Marshal([]any{h, features.Definition(ctx, a, f, pos(t, f, name))})
			got[i] = string(b)
		}
		if got[0] != got[1] {
			t.Errorf("%s: %s, whole %s", name, got[0], got[1])
		}
	}
	if again, err := e.AnalyzeFile(ctx, path); err != nil || again != whole {
		t.Errorf("AnalyzeFile with a current analysis: another one, %v", err)
	}
}

// parses counts the files a diskFiles parsed.
type parses struct {
	diskFiles
	asked map[string]bool
}

func (p *parses) File(path string) (*features.File, error) {
	p.mu.Lock()
	if p.asked == nil {
		p.asked = map[string]bool{}
	}
	p.asked[filepath.Base(path)] = true
	p.mu.Unlock()
	return p.diskFiles.File(path)
}

func (p *parses) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for f := range p.asked {
		out = append(out, f)
	}
	p.asked = nil
	slices.Sort(out)
	return out
}

// TestWorkspaceSymbols checks what a query finds, that it finds the same
// before the sources are parsed, and which files it parses then.
func TestWorkspaceSymbols(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	write(t, root, map[string]string{
		"kcls.json":     `{"modules": [{"name": "m", "roots": ["src"], "noJdk": true}]}`,
		"src/Order.kt":  "package p\n\nclass Order\nclass OrderList\nclass BigOrder\nval order = Order()\n",
		"src/Build.kt":  "package p\n\nclass StringMaker\nfun String.orderly() = 1\n",
		"src/Buffer.kt": "package p\n\nclass Smooth { companion object { fun fill() = 1 } }\n",
		"src/Pay.java":  "package p.j;\n\npublic class Pay { enum Order { A } }\n",
		"src/None.kt":   "package p\n\nclass None\n",
	})
	ctx := context.Background()
	names := func(e *Engine, query string) []string {
		t.Helper()
		syms, err := e.WorkspaceSymbols(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range syms {
			out = append(out, s.ContainerName+"."+s.Name)
		}
		return out
	}
	for _, c := range []struct {
		query  string
		want   []string
		parsed []string // before the sources are; nil for all
	}{
		// An exact name with its case: no other case, nothing looser.
		{"Order", []string{"p.Order", "p.j.Pay.Order", "p.OrderList"}, []string{"Order.kt", "Pay.java"}},
		{"order", []string{"p.order", "p.Order", "p.j.Pay.Order", "p.String.orderly", "p.OrderList"}, []string{"Build.kt", "Order.kt", "Pay.java"}},
		{"orderl", []string{"p.String.orderly", "p.OrderList"}, []string{"Build.kt", "Order.kt"}},
		{"Pay", []string{"p.j.Pay"}, []string{"Pay.java"}},
		{"gorder", []string{"p.BigOrder"}, nil},
		{"StrMak", []string{"p.StringMaker"}, nil},
		{"zzz", nil, nil},
		// With what declares it: a package or its end, a class, a
		// receiver, a companion object's class.
		{"p.Order", []string{"p.Order", "p.OrderList"}, []string{"Order.kt", "Pay.java"}},
		{"Pay.Order", []string{"p.j.Pay.Order"}, []string{"Order.kt", "Pay.java"}},
		{"j.Pay", []string{"p.j.Pay"}, []string{"Pay.java"}},
		{"String.orderly", []string{"p.String.orderly"}, []string{"Build.kt"}},
		{"Smooth.fill", []string{"p.Smooth.Companion.fill"}, []string{"Buffer.kt"}},
		{"ooth.fill", nil, nil},
	} {
		files := &parses{}
		e := New(Options{Files: files, CacheDir: t.TempDir(), NoImport: true, Logf: t.Logf, SourcesTTL: time.Hour})
		defer e.Close()
		e.AddRoot(root)
		got := names(e, c.query)
		parsed := files.take()
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.query, got, c.want)
		}
		if c.parsed != nil && !slices.Equal(parsed, c.parsed) || c.parsed == nil && len(parsed) != 5 {
			t.Errorf("%s: parsed %v, want %v", c.query, parsed, c.parsed)
		}
		if _, err := e.look(ctx); err != nil {
			t.Fatal(err)
		}
		if after := names(e, c.query); !slices.Equal(after, got) {
			t.Errorf("%s: %v once parsed, %v before", c.query, after, got)
		}
	}

	// Two letters may be initials, though Smooth starts with them.
	if got := names(newEngine(t, root), "SM"); len(got) < 2 || !slices.Equal(got[:2], []string{"p.Smooth", "p.StringMaker"}) {
		t.Errorf("SM: %v", got)
	}

	// A changed file is seen, before and after the sources are parsed.
	e := newEngine(t, root)
	for i, name := range []string{"Fresh", "Fresher", "Freshest"} {
		time.Sleep(10 * time.Millisecond)
		write(t, root, map[string]string{"src/None.kt": "package p\n\nclass " + name + "\n"})
		if got := names(e, name); !slices.Equal(got, []string{"p." + name}) {
			t.Errorf("%s: %v", name, got)
		}
		if i == 0 {
			if _, err := e.look(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	syms, _ := e.WorkspaceSymbols(ctx, "Pay")
	if len(syms) != 1 || syms[0].Kind != protocol.SymbolClass || syms[0].Location.Range.Start != (protocol.Position{Line: 2, Character: 13}) {
		t.Errorf("Pay: %+v", syms)
	}
}
