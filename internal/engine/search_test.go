package engine

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/barteo/kotlin-lsp-go/internal/features"
)

// searchWorkspace writes a workspace of two modules: lib, and app, which
// depends on it. In app, only U.kt names greet, and of its other files
// only Make.kt is reachable from U.kt.
func searchWorkspace(t *testing.T) string {
	t.Helper()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	files := map[string]string{
		"kcls.json": `{"modules": [
  {"name": "lib", "roots": ["lib"], "noJdk": true},
  {"name": "app", "roots": ["app"], "dependsOn": ["lib"], "noJdk": true}
]}`,
		"lib/L.kt":      "package lib\n\nclass Greeter { fun greet() = 1 }\n",
		"lib/Other.kt":  "package lib\n\nclass Other\n",
		"app/U.kt":      "package app\n\nfun use() = make().greet()\n",
		"app/Make.kt":   "package app\n\nimport lib.Greeter\n\nfun make(): Greeter { return Hidden().g() }\n",
		"app/Hidden.kt": "package app\n\nimport lib.Greeter\n\nclass Hidden { fun g() = Greeter() }\n",
	}
	for _, n := range []string{"1", "2", "3"} {
		files["app/N"+n+".kt"] = "package app\n\nfun n" + n + "() = " + n + "\n"
	}
	write(t, root, files)
	return root
}

// searchAll returns the scopes of a search.
func searchAll(ctx context.Context, e *Engine, words []string, from string) ([]Scope, error) {
	var out []Scope
	err := e.Search(ctx, words, from, func(s Scope) error {
		out = append(out, s)
		return nil
	})
	return out, err
}

// scopeOf returns the scope of the module named.
func scopeOf(t *testing.T, scopes []Scope, module string) Scope {
	t.Helper()
	for _, s := range scopes {
		if s.Analysis.Module == module {
			return s
		}
	}
	t.Fatalf("no scope of %s", module)
	return Scope{}
}

func fileNames(fs []*features.File) []string {
	var out []string
	for _, f := range fs {
		out = append(out, filepath.Base(f.Snapshot.Path()))
	}
	slices.Sort(out)
	return out
}

// TestSearchReach checks that a search analysis checks only the files a
// search found the words in, declares the files they reach, leaves out
// the others, and resolves the checked files as the module's analysis
// does.
func TestSearchReach(t *testing.T) {
	needStdlib(t)
	root := searchWorkspace(t)
	e := newEngine(t, root)
	ctx := context.Background()
	scopes, err := searchAll(ctx, e, []string{"greet"}, filepath.Join(root, "lib/L.kt"))
	if err != nil {
		t.Fatal(err)
	}
	app := scopeOf(t, scopes, "app")
	if got := fileNames(app.Files); !slices.Equal(got, []string{"U.kt"}) {
		t.Fatalf("app files %v", got)
	}
	a := app.Analysis
	for p, want := range map[string]bool{"app/U.kt": true, "app/Make.kt": true, "lib/L.kt": true,
		"app/Hidden.kt": false, "app/N1.kt": false, "lib/Other.kt": false} {
		if got := a.File(filepath.Join(root, p)) != nil; got != want {
			t.Errorf("search analysis has %s: %v, want %v", p, got, want)
		}
	}
	uf := app.Files[0]
	if d := features.Diagnostics(a, uf); len(d) != 0 {
		t.Errorf("U.kt diagnostics: %+v", d)
	}
	links := features.Definition(ctx, a, uf, pos(t, uf, "greet()"))
	if len(links) != 1 || !strings.HasSuffix(string(links[0].TargetURI), "lib/L.kt") {
		t.Errorf("definition of greet in the search analysis: %+v", links)
	}
	// greet's key, from lib's analysis: its call in U.kt is an
	// occurrence in the search analysis.
	lib, err := e.Analyze(ctx, filepath.Join(root, "lib/L.kt"))
	if err != nil {
		t.Fatal(err)
	}
	lf := lib.File(filepath.Join(root, "lib/L.kt"))
	k, ok := features.KeyAt(lib, lf, pos(t, lf, "greet"))
	if !ok {
		t.Fatal("no key at greet")
	}
	if occ := features.Occurrences(a, uf, k); len(occ) != 1 {
		t.Errorf("occurrences of greet in U.kt: %+v", occ)
	}
	full, err := e.Analyze(ctx, filepath.Join(root, "app/U.kt"))
	if err != nil {
		t.Fatal(err)
	}
	if fl := features.Definition(ctx, full, full.File(uf.Snapshot.Path()), pos(t, uf, "greet()")); len(fl) != 1 || fl[0].TargetURI != links[0].TargetURI || fl[0].TargetRange != links[0].TargetRange {
		t.Errorf("definition of greet in the module's analysis: %+v, in the search analysis %+v", fl, links)
	}
}

// TestSearchAnalysis checks when a search analyzes a module whole and
// when it makes a search analysis, which later searches reuse, and that
// a kept module's search analysis is completed in the background.
func TestSearchAnalysis(t *testing.T) {
	needStdlib(t)
	root := searchWorkspace(t)
	// app has an open document: searches neither keep nor release its
	// analyses, nor complete them.
	fs := &openFiles{open: map[string]bool{filepath.Join(root, "app/N1.kt"): true}}
	e := New(Options{Files: fs, CacheDir: t.TempDir(), NoImport: true, Logf: t.Logf, SourcesTTL: time.Hour})
	t.Cleanup(e.Close)
	e.AddRoot(root)
	ctx := context.Background()
	appPath := filepath.Join(root, "app/U.kt")
	stats := func(path string) Stats {
		t.Helper()
		st, err := e.Stats(path)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	search := func(word, from string) Scope {
		t.Helper()
		scopes, err := searchAll(ctx, e, []string{word}, filepath.Join(root, from))
		if err != nil {
			t.Fatal(err)
		}
		return scopeOf(t, scopes, "app")
	}
	want := func(step string, analyses, searches int) {
		t.Helper()
		if st := stats(appPath); st.Analyses != analyses || st.Searches != searches {
			t.Errorf("%s: app's analyses %d, searches %d; want %d, %d", step, st.Analyses, st.Searches, analyses, searches)
		}
	}

	s1 := search("greet", "lib/L.kt")
	want("first search", 0, 1)
	if s2 := search("greet", "lib/L.kt"); s2.Analysis != s1.Analysis {
		t.Error("the same search: another analysis")
	}
	want("the same search", 0, 1)

	// Make.kt isn't checked: a search analysis that checks it and U.kt,
	// which the next search for greet reuses.
	s3 := search("make", "app/Make.kt")
	if got := fileNames(s3.Files); !slices.Equal(got, []string{"Make.kt", "U.kt"}) {
		t.Errorf("files with make: %v", got)
	}
	want("search for make", 0, 2)
	if s4 := search("greet", "lib/L.kt"); s4.Analysis != s3.Analysis {
		t.Error("a search of checked files: another analysis")
	}
	want("search for greet again", 0, 2)

	// A word in more than half of the files: the module's analysis,
	// which later searches use.
	s5 := search("app", "app/U.kt")
	want("search in every file", 1, 2)
	if s6 := search("greet", "lib/L.kt"); s6.Analysis != s5.Analysis {
		t.Error("search after the module's analysis: not that analysis")
	}
	want("search after the module's analysis", 1, 2)

	// lib was kept, and its search analysis, which checked L.kt of its
	// two files, is completed in the background.
	libPath := filepath.Join(root, "lib/L.kt")
	if st := stats(libPath); st.Searches == 0 {
		t.Errorf("lib's stats: %+v; want a search analysis", st)
	}
	m, err := e.module(ctx, libPath)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "lib's completion", func() bool { return m.hasLast() && !m.hasSearch() })
}

// TestSearchReleasesAsItGoes checks that a search over more modules than
// KeepSearched releases the analysis of a module it doesn't keep as soon
// as its scope is visited, before the next visit and so before Search
// returns, with its class path, that the scopes are still whole, and that
// a visit's error stops the search.
func TestSearchReleasesAsItGoes(t *testing.T) {
	needStdlib(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	names := []string{"a", "b", "c", "d", "e", "f"}
	mods := `  {"name": "lib", "roots": ["lib"], "noJdk": true}`
	files := map[string]string{"lib/L.kt": "package lib\n\nclass Greeter { fun greet() = 1 }\n"}
	for _, n := range names {
		mods += `,
  {"name": "` + n + `", "roots": ["` + n + `"], "dependsOn": ["lib"], "noJdk": true}`
		files[n+"/U.kt"] = "package " + n + "\n\nimport lib.Greeter\n\nfun use() = Greeter().greet()\n"
		files[n+"/V.kt"] = "package " + n + "\n\nfun other() = 2\n"
	}
	files["kcls.json"] = `{"modules": [
` + mods + `
]}`
	write(t, root, files)
	e := New(Options{Files: &diskFiles{}, CacheDir: t.TempDir(), NoImport: true, Logf: t.Logf, SourcesTTL: time.Hour, KeepSearched: 1})
	t.Cleanup(e.Close)
	e.AddRoot(root)
	ctx := context.Background()
	mod := func(path string) *module {
		t.Helper()
		m, err := e.module(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	lib := mod(filepath.Join(root, "lib/L.kt"))

	var visited []Scope
	checked := 0
	err := e.Search(ctx, []string{"Greeter"}, filepath.Join(root, "lib/L.kt"), func(s Scope) error {
		// Each module visited before, but the kept one, has released its
		// analyses.
		for _, v := range visited {
			m := mod(v.Files[0].Snapshot.Path())
			if m == lib {
				continue
			}
			checked++
			if m.hasLast() || m.hasSearch() {
				t.Errorf("visiting %s: %s still holds its analysis", s.Analysis.Module, v.Analysis.Module)
			}
			if m.hasLibrary() {
				t.Errorf("visiting %s: %s still holds its class path", s.Analysis.Module, v.Analysis.Module)
			}
		}
		visited = append(visited, s)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("no module checked for release")
	}
	var found []string
	for _, s := range visited {
		for _, f := range s.Files {
			if d := features.Diagnostics(s.Analysis, f); len(d) != 0 {
				t.Errorf("%s: %+v", f.Snapshot.Path(), d)
			}
			found = append(found, filepath.Base(filepath.Dir(f.Snapshot.Path())))
		}
	}
	slices.Sort(found)
	if want := append([]string{"a", "b", "c", "d", "e", "f"}, "lib"); !slices.Equal(found, want) {
		t.Errorf("found in %v, want %v", found, want)
	}
	if !e.kept(lib) || !lib.hasSearch() && !lib.hasLast() {
		t.Error("lib, the first module searched, isn't kept")
	}
	for _, n := range names {
		if m := mod(filepath.Join(root, n, "U.kt")); m.hasLast() || m.hasSearch() || e.kept(m) || m.hasLibrary() {
			t.Errorf("after the search, %s keeps its analysis or its class path", n)
		}
	}
	if !lib.hasLibrary() {
		t.Error("lib, kept, closed its class path")
	}

	// A released module opens its class path again for its next
	// analysis, and a search again finds the same.
	a, err := e.Analyze(ctx, filepath.Join(root, "a/U.kt"))
	if err != nil {
		t.Fatal(err)
	}
	if f := a.File(filepath.Join(root, "a/U.kt")); f == nil {
		t.Error("a's analysis has no U.kt")
	} else if d := features.Diagnostics(a, f); len(d) != 0 {
		t.Errorf("a/U.kt after a reopen: %+v", d)
	}
	if !mod(filepath.Join(root, "a/U.kt")).hasLibrary() {
		t.Error("a's analysis didn't open its class path")
	}
	scopes, err := searchAll(ctx, e, []string{"Greeter"}, filepath.Join(root, "lib/L.kt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(scopes) != len(visited) {
		t.Errorf("second search: %d scopes, want %d", len(scopes), len(visited))
	}
	for _, s := range scopes {
		for _, f := range s.Files {
			if d := features.Diagnostics(s.Analysis, f); len(d) != 0 {
				t.Errorf("second search: %s: %+v", f.Snapshot.Path(), d)
			}
		}
	}

	// A visit's error stops the search and is returned.
	stop := errors.New("stop")
	calls := 0
	err = e.Search(ctx, []string{"Greeter"}, filepath.Join(root, "lib/L.kt"), func(Scope) error {
		calls++
		return stop
	})
	if err != stop || calls != 1 {
		t.Errorf("search with a failing visit: %v after %d visits", err, calls)
	}
}

// TestReleaseInUse checks that release keeps a module's class path while
// an analysis uses it, as a completion's, which neither the module's
// running analysis nor its search analysis is, and closes it after.
func TestReleaseInUse(t *testing.T) {
	needStdlib(t)
	root := searchWorkspace(t)
	e := New(Options{Files: &diskFiles{}, CacheDir: t.TempDir(), NoImport: true, Logf: t.Logf, SourcesTTL: time.Hour})
	t.Cleanup(e.Close)
	e.AddRoot(root)
	ctx := context.Background()
	path := filepath.Join(root, "lib/L.kt")
	if _, err := e.Analyze(ctx, path); err != nil {
		t.Fatal(err)
	}
	m, err := e.module(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	lib, _, done, err := m.library()
	if err != nil {
		t.Fatal(err)
	}
	if !m.release() {
		t.Error("release of an analyzed module freed nothing")
	}
	if m.hasLast() || !m.hasLibrary() {
		t.Fatalf("release with the class path in use: last %v, class path %v", m.hasLast(), m.hasLibrary())
	}
	again, _, done2, err := m.library()
	if err != nil {
		t.Fatal(err)
	}
	if again != lib {
		t.Error("the class path in use was opened again")
	}
	done2()
	done()
	done() // a second call changes nothing
	if !m.release() || m.hasLibrary() {
		t.Error("release once the class path is unused didn't close it")
	}
	if m.release() {
		t.Error("a second release freed something")
	}
	// The next analysis opens it again.
	if _, err := e.Analyze(ctx, path); err != nil {
		t.Fatal(err)
	}
	if !m.hasLibrary() {
		t.Error("the analysis after a release didn't open the class path")
	}
}

// waitFor waits up to a minute for cond.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestPrepareSearches checks that warming prepares the module with the
// most dependencies, and that a refresh brings its analysis up to date
// after a change in a module it depends on.
func TestPrepareSearches(t *testing.T) {
	needStdlib(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	write(t, root, map[string]string{
		"kcls.json": `{"modules": [
  {"name": "lib", "roots": ["lib"], "noJdk": true},
  {"name": "mid", "roots": ["mid"], "dependsOn": ["lib"], "noJdk": true},
  {"name": "app", "roots": ["app"], "dependsOn": ["mid", "lib"], "noJdk": true},
  {"name": "other", "roots": ["other"], "dependsOn": ["lib"], "noJdk": true}
]}`,
		"lib/L.kt":   "package lib\n\nfun value(): Int = 1\n",
		"mid/M.kt":   "package mid\n\nfun twice() = lib.value() * 2\n",
		"app/A.kt":   "package app\n\nval x: Int = lib.value()\nval z = mid.twice()\n",
		"other/O.kt": "package other\n\nval y = lib.value()\n",
	})
	e := New(Options{Files: &diskFiles{}, CacheDir: t.TempDir(), NoImport: true, Logf: t.Logf, SourcesTTL: time.Hour, KeepSearched: 1})
	t.Cleanup(e.Close)
	e.AddRoot(root)
	ctx := context.Background()
	mod := func(name string) *module {
		t.Helper()
		m, err := e.module(ctx, filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	app := mod("app/A.kt")
	e.Warm()
	waitFor(t, "app's preparation", app.hasLast)
	if !e.kept(app) {
		t.Error("app isn't kept")
	}
	for _, name := range []string{"lib/L.kt", "mid/M.kt", "other/O.kt"} {
		if m := mod(name); m.hasLast() || e.kept(m) {
			t.Errorf("%s's module prepared too", name)
		}
	}
	appPath := filepath.Join(root, "app/A.kt")
	before, _ := e.Stats(appPath)

	// A change in lib: a refresh analyzes app again, and a request then
	// finds its analysis current.
	time.Sleep(10 * time.Millisecond)
	write(t, root, map[string]string{"lib/L.kt": "package lib\n\nfun value(): String = \"\"\n"})
	e.Changed(filepath.Join(root, "lib/L.kt"), false, false)
	e.refreshSearched()
	mid, _ := e.Stats(appPath)
	if mid.Analyses != before.Analyses+1 {
		t.Errorf("app's analyses %d → %d after a refresh", before.Analyses, mid.Analyses)
	}
	a, err := e.Analyze(ctx, appPath)
	if err != nil {
		t.Fatal(err)
	}
	if after, _ := e.Stats(appPath); after.Analyses != mid.Analyses {
		t.Errorf("app analyzed again after the refresh: %d → %d", mid.Analyses, after.Analyses)
	}
	if d := features.Diagnostics(a, a.File(appPath)); len(d) == 0 {
		t.Error("A.kt: no error after value's type changed")
	}
}
