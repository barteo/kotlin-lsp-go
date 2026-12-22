package server

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/barteo/kotlin-compiler-go/analysis"
)

// ask runs a query command in the working directory.
func ask(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	var o, e bytes.Buffer
	code = Main("kcls", args, "test", strings.NewReader(""), &o, &e)
	return code, o.String(), e.String()
}

// TestQuery asks each command about a project of two modules, by name and
// by place.
func TestQuery(t *testing.T) { hereAndDaemon(t, testQuery) }

func testQuery(t *testing.T) {
	if _, err := analysis.FindStdlib(); err != nil {
		t.Skipf("no kotlin-stdlib.jar (set KOTLIN_HOME): %v", err)
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeFiles(t, root, map[string]string{
		"kcls.json": `{"modules": [
  {"name": "lib", "roots": ["lib"], "noJdk": true},
  {"name": "app", "roots": ["app"], "dependsOn": ["lib"], "noJdk": true}
]}`,
		"lib/Cart.kt": `package shop

interface Priced { fun total(): Int }

/** Holds items. */
class Cart(val items: List<Int>) : Priced {
    override fun total(): Int = 1
    fun total(tax: Int): Int = total() + tax
    companion object {
        fun empty() = Cart(emptyList())
    }
}

class Order { fun total() = 3 }

fun String?.shout() = this + "!"
`,
		"lib/Tag.java": "package shop;\npublic class Tag { }\n",
		"app/Main.kt": `package app

import shop.Cart

fun pay() = Cart.empty().total()
fun tip() = Cart.empty().total(2)
`,
		"app/sub/none.txt": "",
	})
	t.Setenv("KCLS_CACHE", t.TempDir())
	t.Chdir(root)

	const ambiguous = `kcls: total is ambiguous: qualify it, or give its place:
  lib/Cart.kt:7:18: method shop.Cart.total
  lib/Cart.kt:8:9: method shop.Cart.total
  lib/Cart.kt:14:19: method shop.Order.total
  lib/Cart.kt:3:24: method shop.Priced.total
`
	empty := "app/Main.kt:5:18: fun pay() = Cart.empty().total()\napp/Main.kt:6:18: fun tip() = Cart.empty().total(2)\n"
	for _, c := range []struct {
		args string
		code int
		out  string
		err  string
	}{
		{"symbols Cart.total", 0, "lib/Cart.kt:7:18: method shop.Cart.total\nlib/Cart.kt:8:9: method shop.Cart.total\n", ""},
		{"symbols Zebra9", 1, "", "kcls: no declaration like Zebra9\n"},
		{"refs total", 2, "", ambiguous},
		{"refs Order.total", 1, "", "kcls: no references to shop.Order.total in Kotlin files\n"},
		{"refs Nope.total", 2, "", "kcls: no declaration of Nope.total\n"},
		// Overloads have one name: each has its answer.
		{"refs Cart.total", 0, `# shop.Cart.total, declared at lib/Cart.kt:7:18
app/Main.kt:5:26: fun pay() = Cart.empty().total()
lib/Cart.kt:8:32: fun total(tax: Int): Int = total() + tax
# shop.Cart.total, declared at lib/Cart.kt:8:9
app/Main.kt:6:26: fun tip() = Cart.empty().total(2)
`, ""},
		// A companion's member is the class's too.
		{"refs Cart.empty", 0, empty, ""},
		{"refs shop.Cart.Companion.empty", 0, empty, ""},
		// Places: a column, a name on the line, what the line declares.
		{"refs lib/Cart.kt:10:13", 0, empty, ""},
		{"refs app/Main.kt:5:empty", 0, empty, ""},
		{"refs lib/Cart.kt:10", 0, empty, ""},
		{"refs lib/Cart.kt:10 -root .", 0, empty, ""},
		{"refs app/Main.kt:1", 2, "", "kcls: app/Main.kt:1 doesn't declare one name: add a column, or a name on the line\n"},
		{"refs app/Main.kt:5:emp", 2, "", "kcls: app/Main.kt:5 doesn't have the name emp\n"},
		{"refs app/Main.kt:70", 2, "", "kcls: app/Main.kt has no line 70\n"},
		{"def app/Main.kt:6:total", 0, "lib/Cart.kt:8:9: fun total(tax: Int): Int = total() + tax\n", ""},
		{"def String.shout", 0, "lib/Cart.kt:16:13: fun String?.shout() = this + \"!\"\n", ""},
		{"def Tag", 0, "lib/Tag.java:2:14: public class Tag { }\n", ""},
		{"refs Tag", 2, "", "kcls: shop.Tag is declared in lib/Tag.java, not in the project's Kotlin sources: ask at a use of it in them, as file:line:name\n"},
		{"impl Priced", 0, "lib/Cart.kt:6:7: class Cart(val items: List<Int>) : Priced {\n", ""},
		{"impl Priced.total", 0, "lib/Cart.kt:7:18: override fun total(): Int = 1\n", ""},
		{"callers Cart.empty", 0, "app/Main.kt:5:18: in app.pay: fun pay() = Cart.empty().total()\napp/Main.kt:6:18: in app.tip: fun tip() = Cart.empty().total(2)\n", ""},
		{"callers Cart", 2, "", "kcls: shop.Cart is not a function: ask for its refs\n"},
		{"callees tip", 0, "lib/Cart.kt:10:13: shop.Cart.Companion.empty\nlib/Cart.kt:8:9: shop.Cart.total\n", ""},
		{"check", 0, "", "kcls: files checked: 2, errors: 0, warnings: 0\n"},
		{"check lib/Tag.java", 2, "", "kcls: lib/Tag.java: not a Kotlin source\n"},
		{"check app/sub", 2, "", "kcls: no Kotlin sources to check\n"},
	} {
		code, out, errOut := ask(t, strings.Fields(c.args)...)
		if code != c.code || out != c.out || errOut != c.err {
			t.Errorf("kcls %s: exit %d, want %d\n--- stdout\n%s--- want\n%s--- stderr\n%s--- want\n%s", c.args, code, c.code, out, c.out, errOut, c.err)
		}
	}
	if code, out, _ := ask(t, "hover", "Cart"); code != 0 || !strings.Contains(out, "class Cart(val items: List<Int>) : Priced") || !strings.Contains(out, "Holds items.") {
		t.Errorf("hover Cart: exit %d\n%s", code, out)
	}
	for _, args := range [][]string{{"refs"}, {"refs", "a", "b"}, {"refs", "-nope", "a"}, {"refs", "-no-import", "-reimport", "a"}} {
		if code, out, errOut := ask(t, args...); code != 2 || out != "" || errOut == "" {
			t.Errorf("%v: exit %d, %q, %q", args, code, out, errOut)
		}
	}

	// The project is found from a directory in it, and paths are relative
	// to that directory.
	t.Chdir(filepath.Join(root, "app"))
	if code, out, errOut := ask(t, "refs", "Main.kt:5:empty"); code != 0 || !strings.HasPrefix(out, "Main.kt:5:18: ") {
		t.Errorf("from app: exit %d, %q, %q", code, out, errOut)
	}
	if _, out, _ := ask(t, "def", "Order"); !strings.HasPrefix(out, filepath.Join(root, "lib/Cart.kt")+":14:7: ") {
		t.Errorf("def from app: %q", out)
	}
}

// TestQueryCheck checks that the diagnostics of a file asked about are
// those it has when every file is checked, also where they depend on a
// file it doesn't name.
func TestQueryCheck(t *testing.T) { hereAndDaemon(t, testQueryCheck) }

func testQueryCheck(t *testing.T) {
	if _, err := analysis.FindStdlib(); err != nil {
		t.Skipf("no kotlin-stdlib.jar (set KOTLIN_HOME): %v", err)
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeFiles(t, root, map[string]string{
		"kcls.json": `{"modules": [{"name": "m", "roots": ["src"], "noJdk": true}]}`,
		"src/A.kt":  "package p\n\nsealed interface Shape\nclass A : Shape\n",
		"src/B.kt":  "package p\n\nclass Unnamed : Shape\n",
		"src/C.kt":  "package p\n\nclass C\n",
		"src/D.kt":  "package p\n\nval wrong: Int = \"\"\n",
		"src/Use.kt": `package p

fun f(s: Shape): Int = when (s) { is A -> 1 }
class C
fun g() { val unused = 1 }
fun h() { val z: String = 1; println(z) }
fun broken( {
`,
	})
	t.Setenv("KCLS_CACHE", t.TempDir())
	t.Chdir(root)
	code, whole, errOut := ask(t, "check")
	if code != 1 || !strings.Contains(whole, "src/D.kt:3:") {
		t.Fatalf("check: exit %d\n%s%s", code, whole, errOut)
	}
	var want string
	for l := range strings.Lines(whole) {
		if strings.HasPrefix(l, "src/Use.kt:") {
			want += l
		}
	}
	for _, code := range []string{"NO_ELSE_IN_WHEN", "REDECLARATION", "UNUSED_VARIABLE", "INITIALIZER_TYPE_MISMATCH"} {
		if !strings.Contains(want, code) {
			t.Errorf("no %s in\n%s", code, want)
		}
	}
	if code, got, _ := ask(t, "check", "src/Use.kt"); code != 1 || got != want {
		t.Errorf("check src/Use.kt: exit %d\n%s--- want\n%s", code, got, want)
	}
	code, got, errOut := ask(t, "check", "-nowarn", "src/Use.kt")
	if code != 1 || strings.Contains(got, "warning") || !strings.Contains(got, "error") || !regexp.MustCompile(`warnings: [1-9]`).MatchString(errOut) {
		t.Errorf("check -nowarn: exit %d\n%s%s", code, got, errOut)
	}
}

// TestQueryIncomplete checks that a query whose project can't be read, or
// only in part, fails rather than answer as if there was nothing.
func TestQueryIncomplete(t *testing.T) { hereAndDaemon(t, testQueryIncomplete) }

func testQueryIncomplete(t *testing.T) {
	if _, err := analysis.FindStdlib(); err != nil {
		t.Skipf("no kotlin-stdlib.jar (set KOTLIN_HOME): %v", err)
	}
	t.Setenv("KCLS_CACHE", t.TempDir())

	// A module whose JDK is missing.
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeFiles(t, root, map[string]string{
		"kcls.json": `{"modules": [{"name": "lib", "roots": ["lib"], "noJdk": true}, {"name": "app", "roots": ["app"], "dependsOn": ["lib"], "jdkHome": "none"}]}`,
		"lib/L.kt":  "fun lib() = 1\nval used = lib()\n",
		"app/A.kt":  "val a = lib()\n",
	})
	t.Chdir(root)
	if code, out, errOut := ask(t, "refs", "lib"); code != 2 || !strings.HasPrefix(out, "lib/L.kt:2:12: ") || !strings.Contains(errOut, "the answer is incomplete: module app couldn't be analyzed") {
		t.Errorf("refs with a broken module: exit %d, %q, %q", code, out, errOut)
	}
	if code, _, errOut := ask(t, "check", "app"); code != 2 || !strings.Contains(errOut, "analysis of app/A.kt") {
		t.Errorf("check of a broken module: exit %d, %q", code, errOut)
	}

	writeFiles(t, root, map[string]string{"kcls.json": "{"})
	if code, _, errOut := ask(t, "refs", "lib"); code != 2 || !strings.Contains(errOut, "kcls.json") {
		t.Errorf("broken kcls.json: exit %d, %q", code, errOut)
	}

	// A build that fails.
	root, _ = filepath.EvalSymlinks(t.TempDir())
	writeFiles(t, root, map[string]string{
		"settings.gradle.kts": "",
		"gradlew":             "#!/bin/sh\necho no such plugin >&2\nexit 1\n",
		"src/A.kt":            "fun one() = 1\nval two = one()\n",
	})
	if err := os.Chmod(filepath.Join(root, "gradlew"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(root, "src"))
	if code, out, errOut := ask(t, "refs", "one"); code != 2 || out != "" || !strings.Contains(errOut, "couldn't import the build") {
		t.Errorf("failed build: exit %d, %q, %q", code, out, errOut)
	}
	if code, out, errOut := ask(t, "refs", "-no-import", "one"); code != 0 || out != "A.kt:2:11: val two = one()\n" || !strings.Contains(errOut, "its libraries are unknown") {
		t.Errorf("-no-import: exit %d, %q, %q", code, out, errOut)
	}
}
