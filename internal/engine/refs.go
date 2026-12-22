package engine

import (
	"context"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/barteo/kotlin-lsp-go/internal/features"
)

// A search for references needs no analysis of a file whose references
// (features.Refs) the engine has from an earlier one: they are small, so
// it keeps those of every file it analyzed, where it keeps the analyses
// of a few modules. They are in memory only.

// view is the workspace's Kotlin and Java sources at one moment, parsed.
// The next view is the same one if no file changed.
type view struct {
	mods  []*module
	srcs  [][]string // each module's own sources
	files map[string]*features.File
}

// File returns the file at path, or nil.
func (v *view) File(path string) *features.File { return v.files[path] }

// look returns the view of the files now, or as they were at the first
// look for the same request (OneLook). It lists the directories and
// checks the files on all processors, and parses those that changed.
func (e *Engine) look(ctx context.Context) (*view, error) {
	o, _ := ctx.Value(lookKey{}).(*oneLook)
	if o == nil {
		return e.lookNow(ctx, func() {})
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.v == nil {
		var err error
		if o.v, err = e.lookNow(ctx, func() {}); err != nil {
			return nil, err
		}
	}
	return o.v, nil
}

type (
	lookKey struct{}
	oneLook struct {
		mu sync.Mutex
		v  *view
	}
)

// OneLook returns a context for a request, which checks the files once.
func OneLook(ctx context.Context) context.Context {
	return context.WithValue(ctx, lookKey{}, &oneLook{})
}

// lookNow is look; it calls pause before each file.
func (e *Engine) lookNow(ctx context.Context, pause func()) (*view, error) {
	mods := e.allModules()
	srcs := make([][]string, len(mods))
	each(len(mods), func(i int) { srcs[i] = mods[i].ownSources() })
	index := map[string]int{}
	var paths []string
	for _, ps := range srcs {
		for _, p := range ps {
			if _, ok := index[p]; !ok {
				index[p] = len(paths)
				paths = append(paths, p)
			}
		}
	}
	got := make([]*features.File, len(paths))
	each(len(paths), func(i int) {
		if ctx.Err() != nil {
			return
		}
		pause()
		if f, err := e.opts.Files.File(paths[i]); err == nil {
			f.Names()
			got[i] = f
		}
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	v := &view{mods: mods, srcs: srcs, files: make(map[string]*features.File, len(paths))}
	for i, f := range got {
		if f != nil {
			v.files[paths[i]] = f
		}
	}
	e.viewMu.Lock()
	defer e.viewMu.Unlock()
	if old := e.view; old != nil && slices.Equal(old.mods, v.mods) && maps.Equal(old.files, v.files) &&
		slices.EqualFunc(old.srcs, v.srcs, slices.Equal) {
		return old, nil
	}
	if e.view != nil {
		e.dropRefs(e.view, v)
	}
	e.view = v
	return v, nil
}

// each calls fn(0) to fn(n-1) on all processors.
func each(n int, fn func(i int)) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), n) {
		wg.Go(func() {
			for i := int(next.Add(1) - 1); i < n; i = int(next.Add(1) - 1) {
				fn(i)
			}
		})
	}
	wg.Wait()
}

// change returns what the difference between two views of the sources m
// sees means to the references of its own files; nil if they are the same.
func (m *module) change(old, new *view) *features.Change {
	var c *features.Change
	seen := map[string]bool{}
	var files []*features.File // that m sees now
	for _, v := range []*view{old, new} {
		for i, x := range v.mods {
			if x != m && !slices.Contains(m.deps, x.pm) {
				continue
			}
			for _, p := range v.srcs[i] {
				if seen[p] {
					continue
				}
				seen[p] = true
				was, is := old.files[p], new.files[p]
				if is != nil {
					files = append(files, is)
				}
				if was != is {
					if c == nil {
						c = features.NewChange()
					}
					c.Add(was, is)
				}
			}
		}
	}
	if c != nil && !c.None() {
		c.Spread(files)
	}
	return c
}

// dropRefs forgets the references that don't hold in new: those of the
// files that changed, and of those the changes affect.
func (e *Engine) dropRefs(old, new *view) {
	each(len(new.mods), func(i int) {
		m := new.mods[i]
		m.refsMu.Lock()
		defer m.refsMu.Unlock()
		if len(m.refs) == 0 {
			return
		}
		c := m.change(old, new)
		if c == nil {
			return
		}
		for p, r := range m.refs {
			if new.files[p] != r.File || c.Affects(r.File) {
				delete(m.refs, p)
			}
		}
	})
}

// has returns the references of f, one of m's files, if the engine has
// them.
func (m *module) has(f *features.File) *features.Refs {
	m.refsMu.Lock()
	defer m.refsMu.Unlock()
	if r := m.refs[f.Snapshot.Path()]; r != nil && r.File == f {
		return r
	}
	return nil
}

// refsOf returns the references of the files at paths, m's own Kotlin
// files, analyzing those it doesn't have. The files are v's, unless they
// changed since: then the references are those of the later ones.
func (m *module) refsOf(ctx context.Context, v *view, paths []string) ([]*features.Refs, error) {
	var out []*features.Refs
	var missing []string
	for _, p := range paths {
		f := v.files[p]
		if f == nil {
			continue
		}
		if r := m.has(f); r != nil {
			out = append(out, r)
		} else {
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	a, err := m.analyzeFor(ctx, missing)
	if err != nil {
		return nil, err
	}
	out = append(out, m.keepRefs(v, a, missing)...)
	if len(missing) > 1 {
		m.dropSearch(a) // the references are what later searches need of it
	}
	return out, nil
}

// dropSearch forgets the search analysis a.
func (m *module) dropSearch(a *features.Analysis) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.search; s != nil && isDone(s.done) && s.res == a {
		m.search = nil
		m.e.freeLater()
	}
}

// keepRefs makes the references of the files at paths, which a checked,
// and keeps those that hold in the current view. a is an analysis of v's
// files, or of later ones, whose references aren't kept.
func (m *module) keepRefs(v *view, a *features.Analysis, paths []string) []*features.Refs {
	made := make([]*features.Refs, len(paths))
	each(len(paths), func(i int) {
		if f := a.File(paths[i]); f != nil {
			made[i] = features.NewRefs(a, f)
		}
	})
	made = slices.DeleteFunc(made, func(r *features.Refs) bool { return r == nil })
	for _, f := range a.Files() {
		if v.files[f.Snapshot.Path()] != f {
			return made
		}
	}
	m.e.viewMu.Lock()
	defer m.e.viewMu.Unlock()
	holds := func(*features.Refs) bool { return true }
	if cur := m.e.view; cur != v {
		c := m.change(v, cur)
		holds = func(r *features.Refs) bool {
			return cur.files[r.File.Snapshot.Path()] == r.File && (c == nil || !c.Affects(r.File))
		}
	}
	m.refsMu.Lock()
	defer m.refsMu.Unlock()
	if m.refs == nil {
		m.refs = map[string]*features.Refs{}
	}
	for _, r := range made {
		if holds(r) {
			m.refs[r.File.Snapshot.Path()] = r
		}
	}
	return made
}

// Refs calls visit with the references of each Kotlin file that contains
// one of words as a whole word, of the modules Search searches, one file
// at a time, in no set order. It analyzes a module only for the files
// whose references it doesn't have, and then releases it as Search does.
func (e *Engine) Refs(ctx context.Context, words []string, from string, visit func(src features.Sources, refs *features.Refs) error) error {
	defer e.foreground()()
	mods, err := e.searchModules(ctx, from)
	if err != nil {
		return err
	}
	v, err := e.look(ctx)
	if err != nil {
		return err
	}
	type cand struct {
		m     *module
		paths []string
	}
	var cands []cand
	for i, m := range v.mods {
		if !slices.Contains(mods, m) {
			continue
		}
		c := cand{m: m}
		for _, p := range v.srcs[i] {
			if f := v.files[p]; f != nil && strings.HasSuffix(p, ".kt") && (Text{File: f}).has(words) {
				c.paths = append(c.paths, p)
			}
		}
		if len(c.paths) > 0 {
			cands = append(cands, c)
		}
	}
	for _, m := range mods {
		if !slices.Contains(v.mods, m) { // a single file
			f, err := e.opts.Files.File(from)
			if err != nil {
				return err
			}
			if a, err := m.analyze(ctx, from); err != nil {
				return err
			} else if a.File(from) == f {
				if err := visit(a, features.NewRefs(a, f)); err != nil {
					return err
				}
			}
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex // serializes visit; guards visitErr and released
		visitErr error
		released bool
	)
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, c := range cands {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			rs, err := c.m.refsOf(ctx, v, c.paths)
			if err != nil {
				if ctx.Err() == nil {
					e.logf("engine: search in %s: %v", c.m.pm.ID, err)
				}
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if c.m.hasAnalysis() && !e.kept(c.m) && !e.hasOpen(c.m) && c.m.release() {
				released = true
			}
			for _, r := range rs {
				if visitErr != nil || ctx.Err() != nil {
					return
				}
				if err := visit(v, r); err != nil {
					visitErr = err
					cancel()
				}
			}
		})
	}
	wg.Wait()
	if released {
		e.freeLater()
	}
	if visitErr != nil {
		return visitErr
	}
	return ctx.Err()
}

// FileRefs returns the references of the Kotlin file at path and the
// files they are of, analyzing only that file if it has to; nil for a
// file in no module.
func (e *Engine) FileRefs(ctx context.Context, path string) (*features.Refs, features.Sources, error) {
	defer e.foreground()()
	if !strings.HasSuffix(path, ".kt") || e.IsLibrarySource(path) {
		return nil, nil, nil
	}
	m, err := e.module(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	v, err := e.look(ctx)
	if err != nil {
		return nil, nil, err
	}
	if v.files[path] == nil || !slices.Contains(v.mods, m) {
		return nil, nil, nil
	}
	rs, err := m.refsOf(ctx, v, []string{path})
	if err != nil || len(rs) == 0 {
		return nil, nil, err
	}
	return rs[0], v, nil
}

// AnalyzeFile returns an analysis that has the facts of the file at path:
// its module's analysis if that is current, else one that checks only the
// files asked about. It has no warnings: Analyze's has.
func (e *Engine) AnalyzeFile(ctx context.Context, path string) (*features.Analysis, error) {
	defer e.foreground()()
	if err := e.analyzable(path); err != nil {
		return nil, err
	}
	m, err := e.module(ctx, path)
	if err != nil {
		return nil, err
	}
	return m.analyzeFor(ctx, []string{path})
}

// foreground marks a request that waits for an answer until the function
// it returns is called: background analyses start after it (idle).
func (e *Engine) foreground() (done func()) {
	e.refreshLater()
	e.busy.Add(1)
	return func() {
		e.busy.Add(-1)
		e.lastBusy.Store(time.Now().UnixNano())
	}
}

// quiet is how long after the last request background work starts.
const quiet = 100 * time.Millisecond

// idle waits until no request has waited for an answer for a while, at
// most for limit.
func (e *Engine) idle(ctx context.Context, limit time.Duration) {
	end := time.Now().Add(limit)
	for time.Now().Before(end) {
		if e.busy.Load() == 0 && time.Since(time.Unix(0, e.lastBusy.Load())) >= quiet {
			return
		}
		select {
		case <-time.After(quiet / 4):
		case <-ctx.Done():
			return
		}
	}
}

// fillRefs makes the references the engine doesn't have of every module's
// files, a module at a time, between requests, so that a search finds
// them.
func (e *Engine) fillRefs(ctx context.Context) {
	start, n := time.Now(), 0
	mods := e.allModules()
	// First those with the most dependencies, which a search starting
	// anywhere else would have to analyze.
	slices.SortStableFunc(mods, func(a, b *module) int { return len(b.deps) - len(a.deps) })
	for _, m := range mods {
		e.idle(ctx, time.Minute)
		n += e.fillModule(ctx, m)
		if ctx.Err() != nil {
			return
		}
		if !e.kept(m) && !e.hasOpen(m) && m.release() {
			e.freeLater()
		}
	}
	if n > 0 {
		e.logf("engine: made the references of %d files in %v", n, time.Since(start).Round(time.Millisecond))
	}
}

// fillModule makes the references m doesn't have of its own files, and
// returns how many.
func (e *Engine) fillModule(ctx context.Context, m *module) int {
	v, err := e.look(ctx)
	if err != nil {
		return 0
	}
	var missing []string
	for _, p := range m.ownSources() {
		if f := v.files[p]; f != nil && strings.HasSuffix(p, ".kt") && m.has(f) == nil {
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return 0
	}
	if _, err := m.refsOf(ctx, v, missing); err != nil {
		if ctx.Err() == nil {
			e.logf("engine: references of %s: %v", m.pm.ID, err)
		}
		return 0
	}
	return len(missing)
}
