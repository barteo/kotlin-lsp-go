package engine

import (
	"archive/zip"
	"context"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/barteo/kotlin-lsp-go/internal/features"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// symbolLimit bounds the symbols a workspace query returns, and
// librarySymbolLimit those of them from libraries, which each need a
// sources jar's file extracted to locate.
const (
	symbolLimit        = 200
	librarySymbolLimit = 50
)

// symbolIndex caches the declarations of the workspace's files and the
// class names of its libraries.
type symbolIndex struct {
	mu    sync.Mutex
	files map[string]fileSymbols // by path
	jars  map[string]*jarClasses // by jar path
}

type fileSymbols struct {
	f    *features.File // the parse the symbols are of
	syms []protocol.SymbolInformation
}

// jarClasses are the top-level classes of a jar of classes, or of a
// JDK's src.zip, by binary name.
type jarClasses struct {
	mod     time.Time
	size    int64
	once    sync.Once
	classes []string
}

func newSymbolIndex() *symbolIndex {
	return &symbolIndex{files: map[string]fileSymbols{}, jars: map[string]*jarClasses{}}
}

// WorkspaceSymbols returns the declarations in the workspace's Kotlin
// files, the types in its Java files, and the classes of its libraries
// that have sources, whose names match query, best first. If the query is
// a whole name or starts one (enough), it leaves out the looser matches.
// It looks in libraries only if no name is the query, and if one is and
// the query has an upper-case letter, it leaves out the names that differ
// in case: whoever writes that knows the name.
//
// A query with a dot, as Cart.total or shop.Cart.total, finds the
// declarations its last name matches in the class or package, or on the
// extensions' receiver, that the rest names (symbolQuery.in).
//
// Until the sources are parsed (Warm), it searches their text for the
// query, as grep does, and parses only the files that have it, which
// finds the same if that is enough.
func (e *Engine) WorkspaceSymbols(ctx context.Context, query string) ([]protocol.SymbolInformation, error) {
	defer e.foreground()()
	mods := e.allModules()
	q := newSymbolQuery(query)
	query = q.name
	cased := strings.ToLower(query) != query
	e.viewMu.Lock()
	parsed := e.view != nil
	e.viewMu.Unlock()
	var ms []features.Match
	found := false
	if !parsed && query != "" {
		paths := e.sourcePaths(mods)
		with := func(contains func(text, query string) bool) []*features.File {
			files := make([]*features.File, len(paths))
			each(len(paths), func(i int) {
				if ctx.Err() != nil {
					return
				}
				if t, ok := e.text(paths[i]); ok && contains(t.Text, query) {
					files[i], _ = e.opts.Files.File(paths[i])
				}
			})
			return files
		}
		if cased {
			ms = e.matches(with(strings.Contains), q, features.PrefixScore)
			found = exact(ms)
		}
		if !found {
			ms = e.matches(with(containsFold), q, features.PrefixScore)
			found = enough(ms, query)
		}
	}
	if !found {
		v, err := e.look(ctx)
		if err != nil {
			return nil, err
		}
		files := slices.Collect(maps.Values(v.files))
		if ms = e.matches(files, q, features.PrefixScore); !enough(ms, query) {
			ms = e.matches(files, q, features.MatchScore)
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	switch {
	case exact(ms) && cased:
		ms = slices.DeleteFunc(ms, func(m features.Match) bool { return !strings.HasPrefix(simpleName(m.Symbol), query) })
	case !exact(ms) && len(query) >= 2:
		score := features.MatchScore
		if enough(ms, query) {
			score = features.PrefixScore
		}
		ms = append(ms, e.librarySymbols(ctx, mods, q, score)...)
	}
	return features.BestMatches(ms, symbolLimit), nil
}

// symbolQuery is a workspace query: a name, and what it is declared in,
// if the query says.
type symbolQuery struct {
	name  string
	owner string // "" for any
}

func newSymbolQuery(query string) symbolQuery {
	i := strings.LastIndexByte(query, '.')
	return symbolQuery{name: query[i+1:], owner: query[:max(i, 0)]}
}

// in reports whether a symbol called name, with an extension's receiver,
// in container is one of the query's owner: the owner is the container's
// qualified name or its end (Cart, shop.Cart), or that of the class whose
// companion object is the container, or the receiver's class.
func (q symbolQuery) in(container, name string) bool {
	if q.owner == "" {
		return true
	}
	ends := func(s string) bool { return s == q.owner || strings.HasSuffix(s, "."+q.owner) }
	if ends(container) || ends(strings.TrimSuffix(container, ".Companion")) {
		return true
	}
	i := strings.LastIndexByte(name, '.')
	if i < 0 {
		return false
	}
	receiver, _, _ := strings.Cut(strings.TrimSuffix(name[:i], "?"), "<")
	return ends(receiver)
}

// matches returns the declarations in files whose names score.
func (e *Engine) matches(files []*features.File, query symbolQuery, score func(query, name string) (int, bool)) []features.Match {
	found := make([][]features.Match, len(files))
	each(len(files), func(i int) {
		if files[i] == nil {
			return
		}
		for _, s := range e.fileSymbols(files[i]) {
			if s.Kind == protocol.SymbolConstructor {
				continue
			}
			if n, ok := score(query.name, simpleName(s)); ok && query.in(s.ContainerName, s.Name) {
				found[i] = append(found[i], features.Match{Symbol: s, Score: n})
			}
		}
	})
	return slices.Concat(found...)
}

// enough reports whether ms, the names that start with query, leave no
// need for looser matches: one is the query, or it is too long to be the
// initials of another name.
func enough(ms []features.Match, query string) bool {
	return exact(ms) || len(ms) > 0 && len(query) >= 4
}

// simpleName returns a symbol's name less an extension's receiver.
func simpleName(s protocol.SymbolInformation) string {
	return s.Name[strings.LastIndexByte(s.Name, '.')+1:]
}

// exact reports whether a match's name is the query.
func exact(ms []features.Match) bool {
	return slices.ContainsFunc(ms, func(m features.Match) bool { return m.Score == features.ExactScore })
}

// containsFold reports whether s contains sub, ignoring the case of ASCII
// letters.
func containsFold(s, sub string) bool {
	if sub == "" {
		return true
	}
	first := strings.ToLower(sub[:1]) + strings.ToUpper(sub[:1])
	if sub[0] >= utf8.RuneSelf {
		return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
	}
	for i := 0; ; i++ {
		j := strings.IndexAny(s[i:], first)
		if j < 0 || i+j+len(sub) > len(s) {
			return false
		}
		if i += j; strings.EqualFold(s[i:i+len(sub)], sub) {
			return true
		}
	}
}

// sourcePaths returns the paths of the modules' own sources.
func (e *Engine) sourcePaths(mods []*module) []string {
	srcs := make([][]string, len(mods))
	each(len(mods), func(i int) { srcs[i] = mods[i].ownSources() })
	seen := map[string]bool{}
	var out []string
	for _, p := range slices.Concat(srcs...) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// allModules returns the modules of every workspace folder.
func (e *Engine) allModules() []*module {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []*module
	for _, r := range e.roots {
		for _, pm := range r.ws.Modules {
			m := r.modules[pm.ID]
			if m == nil {
				m = e.newModule(r, pm)
				r.modules[pm.ID] = m
			}
			out = append(out, m)
		}
	}
	return out
}

// fileSymbols returns the declarations of f, made again only when the
// file changed.
func (e *Engine) fileSymbols(f *features.File) []protocol.SymbolInformation {
	path := f.Snapshot.Path()
	ix := e.symbols
	ix.mu.Lock()
	c, ok := ix.files[path]
	ix.mu.Unlock()
	if ok && c.f == f {
		return c.syms
	}
	syms := features.WorkspaceSymbols(f)
	ix.mu.Lock()
	ix.files[path] = fileSymbols{f, syms}
	ix.mu.Unlock()
	return syms
}

// librarySymbols returns the classes of the modules' libraries whose
// simple names score, located in their sources, but for those that only
// have the query's letters somewhere: most queries are in some of the
// thousands of names that way.
func (e *Engine) librarySymbols(ctx context.Context, mods []*module, query symbolQuery, score func(query, name string) (int, bool)) []features.Match {
	type cand struct {
		bin   string
		score int
		m     *module
	}
	var cands []cand
	seen := map[string]bool{}
	for _, m := range mods {
		jars := slices.Clone(m.pm.ClassPath)
		for _, j := range m.sourceJars() {
			if strings.HasSuffix(j, "src.zip") {
				jars = append(jars, j)
			}
		}
		for _, jar := range jars {
			if !strings.HasSuffix(jar, ".jar") && !strings.HasSuffix(jar, ".zip") {
				continue
			}
			for _, bin := range e.symbols.classes(jar) {
				if seen[bin] {
					continue
				}
				i := strings.LastIndexByte(bin, '/')
				if n, ok := score(query.name, bin[i+1:]); ok && n >= 200 && query.in(strings.ReplaceAll(bin[:max(i, 0)], "/", "."), "") {
					seen[bin] = true
					cands = append(cands, cand{bin, n - 50, m}) // sources first
				}
			}
		}
	}
	slices.SortStableFunc(cands, func(a, b cand) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return strings.Compare(a.bin, b.bin)
	})
	var out []features.Match
	for _, c := range cands {
		if len(out) == librarySymbolLimit || ctx.Err() != nil {
			break
		}
		libs := e.libs.forJars(c.m.sourceJars(), e.opts.Files)
		t, ok := libs.Find(ctx, features.LibraryDecl{Kind: "class", Class: c.bin, Parameters: -1})
		if !ok {
			continue
		}
		r := t.File.Mapper.Range(t.Start, t.End)
		if t.Node.Valid() {
			if id := t.Node.NameIdentifier(); id.Valid() {
				r = t.File.Range(id)
			}
		}
		i := strings.LastIndexByte(c.bin, '/')
		out = append(out, features.Match{Score: c.score, Symbol: protocol.SymbolInformation{
			Name: c.bin[i+1:], Kind: protocol.SymbolClass, ContainerName: strings.ReplaceAll(c.bin[:max(i, 0)], "/", "."),
			Location: protocol.Location{URI: t.File.URI, Range: r},
		}})
	}
	return out
}

// classes returns the binary names of a jar's top-level classes, but
// for Kotlin's file facades, or those of a src.zip's Java files.
func (ix *symbolIndex) classes(jar string) []string {
	fi, err := os.Stat(jar)
	if err != nil {
		return nil
	}
	ix.mu.Lock()
	c := ix.jars[jar]
	if c == nil || !c.mod.Equal(fi.ModTime()) || c.size != fi.Size() {
		c = &jarClasses{mod: fi.ModTime(), size: fi.Size()}
		ix.jars[jar] = c
	}
	ix.mu.Unlock()
	c.once.Do(func() { c.classes = listClasses(jar) })
	return c.classes
}

func listClasses(jar string) []string {
	z, err := zip.OpenReader(jar)
	if err != nil {
		return nil
	}
	defer z.Close()
	var out []string
	for _, f := range z.File {
		name := f.Name
		var bin string
		switch {
		case strings.HasSuffix(name, ".class"):
			bin = strings.TrimSuffix(name, ".class")
			if strings.HasPrefix(bin, "META-INF/") || strings.HasSuffix(bin, "Kt") {
				continue
			}
		case strings.HasSuffix(name, ".java") && strings.HasSuffix(jar, "src.zip"):
			bin = strings.TrimSuffix(name, ".java")
			if i := strings.IndexByte(bin, '/'); i > 0 && strings.Contains(bin[:i], ".") {
				bin = bin[i+1:] // java.base/java/lang/String
			}
		default:
			continue
		}
		base := bin[strings.LastIndexByte(bin, '/')+1:]
		if strings.ContainsRune(base, '$') || base == "module-info" || base == "package-info" {
			continue
		}
		out = append(out, bin)
	}
	return out
}

// clear drops the cached symbols.
func (ix *symbolIndex) clear() {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.files = map[string]fileSymbols{}
	ix.jars = map[string]*jarClasses{}
}

// LibraryClasses returns the binary names of the top-level classes of the
// libraries of the module of the file at path, and of its JDK's src.zip,
// whose simple names match.
func (e *Engine) LibraryClasses(ctx context.Context, path string, match func(simple string) bool) []string {
	m, err := e.module(ctx, path)
	if err != nil {
		return nil
	}
	jars := slices.Clone(m.pm.ClassPath)
	for _, j := range m.sourceJars() {
		if strings.HasSuffix(j, "src.zip") {
			jars = append(jars, j)
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, jar := range jars {
		if !strings.HasSuffix(jar, ".jar") && !strings.HasSuffix(jar, ".zip") {
			continue
		}
		for _, bin := range e.symbols.classes(jar) {
			if !seen[bin] && match(bin[strings.LastIndexByte(bin, '/')+1:]) {
				seen[bin] = true
				out = append(out, bin)
			}
		}
	}
	return out
}
