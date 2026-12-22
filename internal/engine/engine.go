// Package engine analyzes the modules of kcls's workspaces: it keeps
// each module's class path open, analyzes the module's current files on
// request, shares one analysis between the requests that want the same
// files, and cancels an analysis that an edit made out of date.
//
// A module is analyzed with the sources of the modules it depends on, so
// that their declarations resolve to their sources whether or not the
// build has compiled them; only the module's own files' diagnostics are
// its own.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/barteo/kotlin-compiler-go/analysis"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/barteo/kotlin-lsp-go/internal/features"
	"github.com/barteo/kotlin-lsp-go/internal/project"
)

// Files gives the engine the text of files: the client's for a file it
// opened, else the file on disk.
type Files interface {
	File(path string) (*features.File, error)
}

// Options configure an engine.
type Options struct {
	Files Files
	// Logf logs what the engine does; nil discards it.
	Logf func(format string, args ...any)
	// CacheDir holds Gradle models and extracted library sources; empty
	// for project.CacheDir().
	CacheDir string
	// NoImport never runs Gradle: a Gradle workspace without a cached
	// model is a folder.
	NoImport bool
	// Progress, if set, reports long work, as a Gradle import; the
	// function it returns ends the report.
	Progress func(title string) (done func(message string))
	// OnModel is called when a workspace's model changes, as after an
	// import, with the import's error if it failed.
	OnModel func(root string, err error)
	// OneShot does nothing in the background for later requests, for a
	// process that answers one: no kept analysis is brought up to date or
	// completed.
	OneShot bool
	// Jobs is how many goroutines an analysis uses; 0 means GOMAXPROCS.
	Jobs int
	// SourcesTTL is how long a module's list of source files is trusted
	// without a file event; 0 means 2 seconds. Agents create files
	// without telling the server.
	SourcesTTL time.Duration
	// KeepSearched is how many modules without an open document keep
	// the analysis a search made of them, for the next search; 0 means
	// 2, a negative number none. The others' analyses are released.
	KeepSearched int
}

// Engine analyzes the modules of workspaces.
type Engine struct {
	opts    Options
	logf    func(string, ...any)
	ctx     context.Context // cancelled by Close
	stop    context.CancelFunc
	libs    *librarySources
	symbols *symbolIndex

	mu      sync.Mutex
	roots   []*root
	singles map[string]*module // single-file modules, by path

	searchMu     sync.Mutex
	searched     []*module          // modules searches analyzed, most recent first
	freeTimer    *time.Timer        // returns released analyses' memory; nil if never
	refreshTimer *time.Timer        // refreshes the kept analyses; nil if never
	refreshStop  context.CancelFunc // stops the refresh under way, if any
	keptMu       sync.Mutex         // held while analyzing kept modules

	viewMu sync.Mutex
	view   *view // the last view of the files (look)

	busy     atomic.Int64 // requests waiting for an answer (foreground)
	lastBusy atomic.Int64 // when the last one ended, in Unix nanoseconds

	warmMu  sync.Mutex // held while warming
	warming bool       // Warm was called; guarded by mu
}

// root is a workspace folder.
type root struct {
	path        string
	ws          *project.Workspace
	provisional bool          // a folder model while the first import runs
	importing   chan struct{} // closed when the running import ends; nil if none
	importErr   error         // the last import's
	cancel      context.CancelFunc
	modules     map[string]*module
}

// New returns an engine with no workspaces.
func New(opts Options) *Engine {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.CacheDir == "" {
		opts.CacheDir = project.CacheDir()
	}
	if opts.Jobs <= 0 {
		opts.Jobs = runtime.GOMAXPROCS(0)
	}
	if opts.SourcesTTL == 0 {
		opts.SourcesTTL = 2 * time.Second
	}
	if opts.KeepSearched == 0 {
		opts.KeepSearched = 2
	}
	ctx, stop := context.WithCancel(context.Background())
	e := &Engine{opts: opts, logf: opts.Logf, ctx: ctx, stop: stop, singles: map[string]*module{}, symbols: newSymbolIndex()}
	e.libs = newLibrarySources(filepath.Join(opts.CacheDir, "sources"), opts.Logf)
	return e
}

// Close cancels the engine's work and releases its class paths.
func (e *Engine) Close() {
	e.stop()
	e.searchMu.Lock()
	if e.freeTimer != nil {
		e.freeTimer.Stop()
	}
	if e.refreshTimer != nil {
		e.refreshTimer.Stop()
	}
	if e.refreshStop != nil {
		e.refreshStop()
	}
	e.searchMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.roots {
		if r.cancel != nil {
			r.cancel()
		}
		closeModules(r.modules)
	}
	closeModules(e.singles)
	e.roots, e.singles = nil, map[string]*module{}
}

func closeModules(ms map[string]*module) {
	for _, m := range ms {
		m.close()
	}
}

// AddRoot adds the workspace folder at path. Its model is what is known
// without running a build; a Gradle build whose model isn't cached, or
// whose build files changed, is imported in the background.
func (e *Engine) AddRoot(path string) {
	ws, stale, err := project.Load(path, e.opts.CacheDir)
	if err != nil {
		e.logf("engine: %s: %v; analyzing it as a folder", path, err)
		ws, stale = project.Folder(path), false
		if e.opts.OnModel != nil {
			go e.opts.OnModel(path, err)
		}
	}
	r := &root{path: path, ws: ws, modules: map[string]*module{}}
	e.logf("engine: %s: %s model, %d modules", path, ws.Source, len(ws.Modules))
	e.mu.Lock()
	e.roots = append(e.roots, r)
	e.relink(r, true)
	warming := e.warming
	e.mu.Unlock()
	if warming {
		go e.warm()
	}
	if stale && !e.opts.NoImport {
		e.mu.Lock()
		r.provisional = ws.Source == "folder"
		e.mu.Unlock()
		e.startImport(r)
	}
}

// relink forgets the modules of the workspace folders other than r that
// its model's change may change: those that use another folder's modules,
// and, if all is set, every one, as they may now use r's. The caller
// holds e.mu.
func (e *Engine) relink(r *root, all bool) {
	for _, o := range e.roots {
		if o == r {
			continue
		}
		for id, m := range o.modules {
			if all && o.ws.Source != "folder" || m.cross {
				m.close()
				delete(o.modules, id)
			}
		}
	}
}

// RemoveRoot drops the workspace folder at path.
func (e *Engine) RemoveRoot(path string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.roots = slices.DeleteFunc(e.roots, func(r *root) bool {
		if r.path != path {
			return false
		}
		if r.cancel != nil {
			r.cancel()
		}
		closeModules(r.modules)
		return true
	})
	e.relink(nil, false)
}

// Roots returns the workspace folders' paths.
func (e *Engine) Roots() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, r := range e.roots {
		out = append(out, r.path)
	}
	return out
}

// Workspace returns the model of the workspace folder at path, or nil.
func (e *Engine) Workspace(path string) *project.Workspace {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.roots {
		if r.path == path {
			return r.ws
		}
	}
	return nil
}

// startImport imports r's Gradle build in the background, cancelling an
// import already running. The caller must not hold e.mu.
func (e *Engine) startImport(r *root) {
	e.mu.Lock()
	if r.cancel != nil {
		r.cancel()
	}
	ctx, cancel := context.WithTimeout(e.ctx, 30*time.Minute)
	done := make(chan struct{})
	r.cancel, r.importing = cancel, done
	e.mu.Unlock()
	go func() {
		defer cancel()
		end := func(string) {}
		if e.opts.Progress != nil {
			build := "Gradle"
			if project.Detect(r.path) == "maven" {
				build = "Maven"
			}
			end = e.opts.Progress("Importing the " + build + " build of " + filepath.Base(r.path))
		}
		start := time.Now()
		ws, err := project.Import(ctx, r.path, project.GradleOptions{Logf: e.logf, CacheDir: e.opts.CacheDir})
		e.mu.Lock()
		superseded := r.importing != done
		if !superseded {
			r.importing, r.cancel, r.importErr = nil, nil, err
			if err == nil {
				closeModules(r.modules)
				r.ws, r.modules = ws, map[string]*module{}
				e.relink(r, true)
			}
			r.provisional = false
		}
		warming := e.warming && !superseded && err == nil
		e.mu.Unlock()
		close(done)
		if warming {
			go e.warm()
		}
		if superseded || errors.Is(err, context.Canceled) && e.ctx.Err() != nil {
			end("")
			return
		}
		if err != nil {
			e.logf("engine: import of %s: %v", r.path, err)
			end("failed")
		} else {
			e.logf("engine: imported %s in %v: %d modules", r.path, time.Since(start).Round(time.Millisecond), len(ws.Modules))
			end(fmt.Sprintf("%d modules", len(ws.Modules)))
		}
		if e.opts.OnModel != nil {
			e.opts.OnModel(r.path, err)
		}
	}()
}

// Reimport reads every workspace's model again: its kcls.json, or its
// Gradle or Maven build, which is imported in the background.
func (e *Engine) Reimport() {
	e.mu.Lock()
	roots := slices.Clone(e.roots)
	e.mu.Unlock()
	for _, r := range roots {
		e.reimport(r)
	}
}

func (e *Engine) reimport(r *root) {
	switch project.Detect(r.path) {
	case "gradle", "maven":
		if !e.opts.NoImport {
			e.startImport(r)
			return
		}
	}
	ws, _, err := project.Load(r.path, e.opts.CacheDir)
	if err != nil {
		ws = project.Folder(r.path)
	}
	e.mu.Lock()
	closeModules(r.modules)
	r.ws, r.modules, r.provisional = ws, map[string]*module{}, false
	e.relink(r, true)
	e.mu.Unlock()
	if e.opts.OnModel != nil {
		e.opts.OnModel(r.path, err)
	}
}

// ClearCaches forgets every analysis, class path, model and extracted
// library source, and imports the workspaces again.
func (e *Engine) ClearCaches() {
	e.mu.Lock()
	roots := slices.Clone(e.roots)
	for _, r := range roots {
		closeModules(r.modules)
		r.modules = map[string]*module{}
		project.ClearCache(e.opts.CacheDir, r.path)
	}
	closeModules(e.singles)
	e.singles = map[string]*module{}
	e.mu.Unlock()
	e.libs.clear()
	e.symbols.clear()
	e.Reimport()
}

// Changed tells the engine that the file at path changed on disk:
// created, changed or deleted. A build file's change reimports its
// workspace; a source's creation or deletion refreshes its module's list
// of files.
func (e *Engine) Changed(path string, created, deleted bool) {
	if project.IsBuildFile(path) {
		e.mu.Lock()
		var r *root
		for _, x := range e.roots {
			if within(path, x.path) {
				r = x
			}
		}
		e.mu.Unlock()
		if r != nil {
			e.logf("engine: %s changed: reimporting %s", path, r.path)
			e.reimport(r)
		}
		return
	}
	if !project.IsSource(path) {
		return
	}
	e.refreshLater()
	if created || deleted {
		e.Relist()
	}
}

// Busy reports whether a workspace's model is being imported.
func (e *Engine) Busy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.roots {
		if r.importing != nil {
			return true
		}
	}
	return false
}

// Imported waits until no workspace's model is being imported, and
// returns the errors of the last imports.
func (e *Engine) Imported(ctx context.Context) error {
	for {
		e.mu.Lock()
		var wait chan struct{}
		var errs []error
		for _, r := range e.roots {
			if r.importing != nil {
				wait = r.importing
			}
			errs = append(errs, r.importErr)
		}
		e.mu.Unlock()
		if wait == nil {
			return errors.Join(errs...)
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Sources returns each module's own source files.
func (e *Engine) Sources() [][]string {
	var out [][]string
	for _, m := range e.allModules() {
		out = append(out, m.ownSources())
	}
	return out
}

type skippedKey struct{}

// WithSkipped returns a context for a request that calls fn when a search
// leaves out a module, because its analysis failed: the search's result
// lacks what is there. fn may be called by several goroutines at a time.
func WithSkipped(ctx context.Context, fn func(module string, err error)) context.Context {
	return context.WithValue(ctx, skippedKey{}, fn)
}

// skipped reports that the search of ctx leaves out m.
func (e *Engine) skipped(ctx context.Context, m *module, err error) {
	e.logf("engine: search in %s: %v", m.pm.ID, err)
	if fn, ok := ctx.Value(skippedKey{}).(func(string, error)); ok {
		fn(m.pm.ID, err)
	}
}

// Relist makes the engine list the modules' source files again for the
// next request, however old its lists are: a file created just before is
// in them.
func (e *Engine) Relist() {
	for _, m := range e.usedModules() {
		m.invalidateSources()
	}
}

// usedModules returns the modules a request has used, single files' too.
func (e *Engine) usedModules() []*module {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []*module
	for _, r := range e.roots {
		out = slices.AppendSeq(out, maps.Values(r.modules))
	}
	return slices.AppendSeq(out, maps.Values(e.singles))
}

// Broken reports whether the class path of a module couldn't be opened,
// which the engine doesn't try again.
func (e *Engine) Broken() bool {
	return slices.ContainsFunc(e.usedModules(), (*module).libraryFailed)
}

// ClassPathKey returns a hash of the names, sizes and modification times
// of the files on the modules' class paths, which changes when a build
// writes one of them. An open class path doesn't notice that.
func (e *Engine) ClassPathKey() string {
	h := sha256.New()
	add := func(path string, fi os.FileInfo) {
		fmt.Fprintf(h, "%s\x00%d\x00%d\x00", path, fi.Size(), fi.ModTime().UnixNano())
	}
	seen := map[string]bool{}
	for _, m := range e.allModules() {
		for _, p := range m.classPath() {
			if seen[p] {
				continue
			}
			seen[p] = true
			fi, err := os.Stat(p)
			switch {
			case err != nil:
			case !fi.IsDir():
				add(p, fi)
			default:
				add(p, fi)
				filepath.WalkDir(p, func(f string, d fs.DirEntry, err error) error {
					if err == nil && !d.IsDir() {
						if fi, err := d.Info(); err == nil {
							add(f, fi)
						}
					}
					return nil
				})
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// IsLibrarySource reports whether path is a library source the engine
// extracted from a sources jar, which is not analyzed.
func (e *Engine) IsLibrarySource(path string) bool {
	return within(path, e.libs.dir)
}

// Analyze returns the analysis of the module of the file at path, of
// its current files. A request while the workspace's first import runs
// waits for it.
func (e *Engine) Analyze(ctx context.Context, path string) (*features.Analysis, error) {
	if err := e.analyzable(path); err != nil {
		return nil, err
	}
	e.refreshLater()
	m, err := e.module(ctx, path)
	if err != nil {
		return nil, err
	}
	return m.analyze(ctx, path)
}

// Check returns an analysis with the diagnostics of the files at paths,
// Kotlin files of one module, for which it checks no other file unless
// they are most of the module's.
//
// A OneShot engine doesn't keep it. Another keeps the module as a search
// does (keepSearched), whose analysis is then completed in the
// background: the next check updates that, which checks only what the
// changes since affect.
func (e *Engine) Check(ctx context.Context, paths []string) (*features.Analysis, error) {
	defer e.foreground()()
	m, err := e.module(ctx, paths[0])
	if err != nil {
		return nil, err
	}
	files, own, err := m.files(paths[0])
	if err != nil {
		return nil, err
	}
	var check map[string]bool // nil for all
	if 2*len(paths) <= len(own) {
		check = map[string]bool{}
		for _, p := range paths {
			check[p] = true
		}
	}
	if e.opts.OneShot {
		a, err := m.run(ctx, files, own, nil, check, true)
		m.release()
		return a, err
	}
	defer func() {
		e.keepSearched([]*module{m}, false)
		e.refreshLater()
	}()
	if check == nil || m.hasLast() {
		return m.analyze(ctx, paths[0])
	}
	return m.run(ctx, files, own, nil, check, true)
}

// analyzable returns an error if the file at path isn't analyzed.
func (e *Engine) analyzable(path string) error {
	if !strings.HasSuffix(path, ".kt") {
		return fmt.Errorf("%s: not a Kotlin source", filepath.Base(path))
	}
	if e.IsLibrarySource(path) {
		return errors.New("library sources are not analyzed")
	}
	return nil
}

// Idle waits, at most for limit, until no request has waited for an
// answer for a moment: what the client didn't ask for starts then.
func (e *Engine) Idle(ctx context.Context, limit time.Duration) { e.idle(ctx, limit) }

// Edited tells the engine that the client changed a document: the kept
// analyses are brought up to date after a pause (refreshLater).
func (e *Engine) Edited() {
	e.refreshLater()
}

// Warm reads and parses every Kotlin and Java source of the workspaces in
// the background, with what Reach needs of each, then makes the references
// of every file (fillRefs), so that the first search usually needs no
// analysis; again when a workspace is added or imported. It needs no file
// events: each request checks the files it reads (look).
func (e *Engine) Warm() {
	e.mu.Lock()
	e.warming = true
	e.mu.Unlock()
	go e.warm()
}

func (e *Engine) warm() {
	e.warmMu.Lock()
	defer e.warmMu.Unlock()
	for {
		// A workspace's first import makes its modules.
		e.mu.Lock()
		var wait chan struct{}
		for _, r := range e.roots {
			if r.provisional && r.importing != nil {
				wait = r.importing
			}
		}
		e.mu.Unlock()
		if wait == nil {
			break
		}
		select {
		case <-wait:
		case <-e.ctx.Done():
			return
		}
	}
	start := time.Now()
	v, err := e.lookNow(e.ctx, func() {
		// A request under way parses the files it needs itself.
		for e.busy.Load() > 0 && e.ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
	})
	if err != nil {
		return
	}
	e.logf("engine: read %d sources in %v", len(v.files), time.Since(start).Round(time.Millisecond))
	e.fillRefs(e.ctx)
}

// module returns the module of the file at path, waiting for its
// workspace's first import.
func (e *Engine) module(ctx context.Context, path string) (*module, error) {
	for {
		e.mu.Lock()
		var r *root
		for _, x := range e.roots {
			if within(path, x.path) && (r == nil || len(x.path) > len(r.path)) {
				r = x
			}
		}
		if r != nil && r.provisional && r.importing != nil {
			wait := r.importing
			e.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		defer e.mu.Unlock()
		if r != nil {
			if pm := r.ws.Module(path); pm != nil {
				m := r.modules[pm.ID]
				if m == nil {
					m = e.newModule(r, pm)
					r.modules[pm.ID] = m
				}
				return m, nil
			}
		}
		m := e.singles[path]
		if m == nil {
			m = e.newModule(nil, project.SingleFile(path))
			e.singles[path] = m
		}
		return m, nil
	}
}

// RunModule returns the module of the file at path, the modules whose
// sources it uses, and the workspace the file is in, nil for none.
func (e *Engine) RunModule(ctx context.Context, path string) (*project.Workspace, *project.Module, []*project.Module, error) {
	m, err := e.module(ctx, path)
	if err != nil {
		return nil, nil, nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var ws *project.Workspace
	best := ""
	for _, r := range e.roots {
		if within(path, r.path) && len(r.path) > len(best) {
			ws, best = r.ws, r.path
		}
	}
	return ws, m.pm, m.deps, nil
}

// UnsupportedSourceSet returns the multiplatform source set of the file
// at path when the file is in a workspace with a model, Gradle's, Maven's
// or kcls.json's, but in none of its modules because no JVM compilation
// compiles it, as jsMain: kcls analyzes it on its own.
func (e *Engine) UnsupportedSourceSet(path string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.roots {
		if within(path, r.path) && r.ws.Source != "folder" && r.ws.Module(path) == nil {
			return project.NonJVMSourceSet(path)
		}
	}
	return ""
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// exists reports whether there is a file at path.
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Complete analyzes the module of the file f stands for, with f in its
// place, and asks the analysis what the code could name at c's
// placeholder, which f has: see analysis.Complete. The analysis isn't
// kept.
func (e *Engine) Complete(ctx context.Context, f *features.File, c *analysis.Complete) (*features.Analysis, error) {
	path := f.Snapshot.Path()
	m, err := e.module(ctx, path)
	if err != nil {
		return nil, err
	}
	files, own, err := m.files(path)
	if err != nil {
		return nil, err
	}
	files = slices.Clone(files)
	for i, g := range files {
		if g.Snapshot.Path() == path {
			files[i] = f
		}
	}
	return m.run(ctx, files, own, c, nil, false)
}
