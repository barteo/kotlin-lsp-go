package engine

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/barteo/kotlin-compiler-go/analysis"
	"github.com/barteo/kotlin-compiler-go/psi"
	"github.com/barteo/kotlin-lsp-go/internal/features"
	"github.com/barteo/kotlin-lsp-go/internal/project"
)

// incremental is unset by KCLS_INCREMENTAL=0: each analysis checks all
// the module's files, as before sessions.
var incremental = os.Getenv("KCLS_INCREMENTAL") != "0"

// module is a module the engine analyzes.
type module struct {
	e    *Engine
	pm   *project.Module
	deps []*project.Module // the modules it depends on, transitively
	// cross reports that some of deps are another workspace folder's.
	cross bool

	cpOnce sync.Once
	cp     []string // classPath's

	libMu  sync.Mutex
	lib    *analysis.Library
	sess   *analysis.Session // the library's, which analyses update
	libErr error
	// libUsers counts the analyses using lib (module.library), which
	// release doesn't close it under: a completion's, which neither
	// running nor search holds.
	libUsers int
	srcJar   []string // sources jars and src.zip for its class path

	mu       sync.Mutex
	srcs     map[*project.Module][]string // a module's source files
	srcsAt   time.Time
	ownSrcs  []string // the module's own source files, listed alone
	ownAt    time.Time
	last     *features.Analysis
	lastKey  []*features.File
	lastGen  uint64 // the generation of the run that made last
	running  *run
	gen      uint64 // the last run's generation
	analyses int
	search   *searchRun // the last search analysis, finished or running
	searches int

	refsMu sync.Mutex
	refs   map[string]*features.Refs // its own files' references, by path
}

// run is an analysis of some files, which the requests for those files
// share.
type run struct {
	gen    uint64 // runs started later have higher generations
	key    []*features.File
	cancel context.CancelFunc
	done   chan struct{}
	res    *features.Analysis
	err    error
}

// searchRun is a search analysis (module.analyzeFor) of some files,
// which checks only check, the paths of the module's own files a search
// found its words in.
type searchRun struct {
	key    []*features.File
	check  map[string]bool
	cancel context.CancelFunc
	done   chan struct{}
	res    *features.Analysis
	err    error
}

// failed reports whether the search analysis ended with an error.
func (s *searchRun) failed() bool {
	select {
	case <-s.done:
		return s.err != nil
	default:
		return false
	}
}

func (e *Engine) newModule(r *root, pm *project.Module) *module {
	m := &module{e: e, pm: pm}
	if r != nil {
		seen := map[string]bool{pm.ID: true}
		var walk func(*project.Module)
		walk = func(x *project.Module) {
			for _, id := range x.DependsOn {
				if d := r.ws.ByID(id); d != nil && !seen[id] {
					seen[id] = true
					m.deps = append(m.deps, d)
					walk(d)
				}
			}
		}
		walk(pm)
		for _, e := range pm.ClassPath {
			if j := r.ws.SourceJars[e]; j != "" {
				m.srcJar = append(m.srcJar, j)
			}
		}
		// The modules of other workspace folders whose classes it uses,
		// as an included build's, and theirs.
		for _, o := range e.roots {
			if o == r {
				continue
			}
			for _, q := range o.ws.Modules {
				if seen[o.path+"\x00"+q.ID] || !builds(q, pm.ClassPath) {
					continue
				}
				seen[o.path+"\x00"+q.ID] = true
				m.deps = append(m.deps, q)
				m.cross = true
				for _, id := range q.DependsOn {
					if d := o.ws.ByID(id); d != nil && !seen[o.path+"\x00"+id] {
						seen[o.path+"\x00"+id] = true
						m.deps = append(m.deps, d)
					}
				}
			}
		}
	}
	return m
}

// builds reports whether a class path has the classes of a module that
// isn't a test module: its output directory, or a jar its build writes
// (Gradle's build/libs, Maven's target).
func builds(q *project.Module, classPath []string) bool {
	id := strings.ToLower(q.ID[strings.LastIndexByte(q.ID, ':')+1:])
	if strings.Contains(id, "test") {
		return false
	}
	for _, e := range classPath {
		switch {
		case q.Output != "" && within(e, q.Output):
			return true
		case q.Dir != "" && strings.HasSuffix(e, ".jar") &&
			(filepath.Dir(e) == filepath.Join(q.Dir, "build", "libs") || filepath.Dir(e) == filepath.Join(q.Dir, "target")):
			return true
		}
	}
	return false
}

func (m *module) close() {
	m.mu.Lock()
	if m.running != nil {
		m.running.cancel()
	}
	if m.search != nil {
		m.search.cancel()
	}
	m.last, m.lastKey, m.search = nil, nil, nil
	m.mu.Unlock()
	m.libMu.Lock()
	defer m.libMu.Unlock()
	if m.sess != nil {
		m.sess.Close()
		m.sess = nil
	}
	if m.lib != nil {
		m.lib.Close()
		m.lib = nil
	}
	m.libErr = errors.New("module closed")
}

// release forgets the module's last analysis and what its session's
// next update would start from, unless an analysis is running: the next
// analysis checks every file again. It forgets its search analysis, but
// one running. When no analysis runs, not even a search analysis or a
// completion, it also closes the module's session and class path, which
// the next analysis opens again (module.library): kc keeps the jars a
// closed class path listed for a while (analysis.FileRetention), so that
// costs little. It reports whether it freed memory.
func (m *module) release() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	freed := false
	if s := m.search; s != nil && isDone(s.done) {
		m.search, freed = nil, true
	}
	if m.running != nil {
		return freed
	}
	if m.last != nil {
		m.last, m.lastKey, freed = nil, nil, true
	}
	m.libMu.Lock()
	defer m.libMu.Unlock()
	switch {
	case m.lib == nil:
	case m.search == nil && m.libUsers == 0:
		m.sess.Close()
		m.lib.Close()
		m.lib, m.sess, freed = nil, nil, true
	case freed:
		// A search analysis or a completion uses the class path: only
		// what the session's next update would start from goes.
		m.sess.Close()
		m.sess = m.lib.Session()
	}
	return freed
}

// hasLibrary reports whether the module's class path is open.
func (m *module) hasLibrary() bool {
	m.libMu.Lock()
	defer m.libMu.Unlock()
	return m.lib != nil
}

// libraryFailed reports whether the module's class path couldn't be
// opened.
func (m *module) libraryFailed() bool {
	m.libMu.Lock()
	defer m.libMu.Unlock()
	return m.libErr != nil
}

// isDone reports whether done is closed.
func isDone(done chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// hasLast reports whether the module keeps an analysis.
func (m *module) hasLast() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last != nil
}

// hasAnalysis reports whether the module keeps an analysis of some kind.
func (m *module) hasAnalysis() bool { return m.hasLast() || m.hasSearch() }

// hasSearch reports whether the module keeps a search analysis.
func (m *module) hasSearch() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.search != nil
}

func (m *module) invalidateSources() {
	m.mu.Lock()
	m.srcs, m.ownSrcs = nil, nil
	m.mu.Unlock()
}

// config returns the analysis configuration of the module: its class
// path less the outputs of the modules whose sources it is analyzed with.
func (m *module) config() analysis.Config {
	pm := m.pm
	cfg := analysis.Config{
		JDKHome: pm.JDKHome, ModuleName: pm.ModuleName, NoJDK: pm.NoJDK, Jobs: m.e.opts.Jobs,
		ExplicitAPIMode: pm.ExplicitAPI, OptIns: pm.OptIns, JVMTarget: pm.JVMTarget,
	}
	if !cfg.NoJDK && cfg.JDKHome == "" {
		cfg.JDKHome = project.FindJDK()
	}
	for _, p := range pm.Plugins {
		switch p {
		case "serialization":
			cfg.Serialization = true
		case "parcelize":
			cfg.Parcelize = true
		case "compose":
			cfg.Compose = true
		}
	}
	for _, e := range m.classPath() {
		if !exists(e) {
			continue
		}
		cfg.ClassPath = append(cfg.ClassPath, e)
		if slices.Contains(pm.FriendPaths, e) {
			cfg.FriendPaths = append(cfg.FriendPaths, e)
		}
	}
	return cfg
}

// classPath returns the module's class path less the outputs of the
// modules whose sources it is analyzed with, whether or not the entries
// exist.
func (m *module) classPath() []string {
	m.cpOnce.Do(func() { m.cp = m.findClassPath() })
	return m.cp
}

func (m *module) findClassPath() []string {
	var builds, generated []string
	for _, d := range m.deps {
		if d.Output == "" {
			continue
		}
		builds = append(builds, d.Output)
		dir := buildDir(d.Output)
		if dir == "" {
			continue
		}
		builds = append(builds, dir)
		// The classes a dependency's build generates and compiles against,
		// in its build directory, as an Android library's R, aren't in its
		// sources: they are on its class path only.
		for _, e := range d.ClassPath {
			if within(e, dir) && !within(e, d.Output) && !slices.Contains(generated, e) {
				generated = append(generated, e)
			}
		}
	}
	var cp []string
	for _, e := range m.pm.ClassPath {
		if !slices.ContainsFunc(builds, func(b string) bool { return within(e, b) }) {
			cp = append(cp, e)
		}
	}
	for _, e := range generated {
		if !slices.Contains(cp, e) {
			cp = append(cp, e)
		}
	}
	return cp
}

// buildDir returns the build directory an output is in, as
// lib/build for lib/build/tmp/kotlin-classes/debug, or "".
func buildDir(output string) string {
	sep := string(filepath.Separator)
	if i := strings.Index(output, sep+"build"+sep); i >= 0 {
		return output[:i+len(sep+"build")]
	}
	return ""
}

// library opens the module's class path, unless it is open, and the
// session its analyses update. The caller calls done when it no longer
// uses them: release doesn't close them before.
func (m *module) library() (lib *analysis.Library, sess *analysis.Session, done func(), err error) {
	m.libMu.Lock()
	defer m.libMu.Unlock()
	if m.lib == nil && m.libErr == nil {
		m.libErr = m.openLibrary()
	}
	if m.libErr != nil {
		return nil, nil, nil, m.libErr
	}
	m.libUsers++
	var once sync.Once
	return m.lib, m.sess, func() {
		once.Do(func() {
			m.libMu.Lock()
			m.libUsers--
			m.libMu.Unlock()
		})
	}, nil
}

// openLibrary opens the module's class path and its session. The caller
// holds m.libMu.
func (m *module) openLibrary() error {
	cfg := m.config()
	start := time.Now()
	lib, err := analysis.OpenLibrary(cfg)
	if err != nil && cfg.JVMTarget != "" {
		m.e.logf("engine: %s: %v; analyzing with the default JVM target", m.pm.ID, err)
		cfg.JVMTarget = ""
		lib, err = analysis.OpenLibrary(cfg)
	}
	if err != nil {
		return err
	}
	m.e.logf("engine: %s: opened %d class path entries in %v", m.pm.ID, len(cfg.ClassPath), time.Since(start).Round(time.Millisecond))
	m.lib, m.sess = lib, lib.Session()
	return nil
}

// sources returns the source files of the module and of those it depends
// on, listing the directories again when the list is older than the TTL.
func (m *module) sources() map[*project.Module][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.srcs != nil && time.Since(m.srcsAt) < m.e.opts.SourcesTTL {
		return m.srcs
	}
	srcs := map[*project.Module][]string{m.pm: m.pm.Sources()}
	for _, d := range m.deps {
		srcs[d] = d.Sources()
	}
	m.srcs, m.srcsAt = srcs, time.Now()
	return srcs
}

// ownSources returns the module's own source files, listing only its
// own directories when the list is older than the TTL.
func (m *module) ownSources() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.srcs != nil && time.Since(m.srcsAt) < m.e.opts.SourcesTTL {
		return m.srcs[m.pm]
	}
	if m.ownSrcs == nil || time.Since(m.ownAt) >= m.e.opts.SourcesTTL {
		m.ownSrcs, m.ownAt = m.pm.Sources(), time.Now()
	}
	return m.ownSrcs
}

// firstSource returns the path of the module's first own Kotlin file, or
// "" if it has none.
func (m *module) firstSource() string {
	for _, p := range m.ownSources() {
		if strings.HasSuffix(p, ".kt") {
			return p
		}
	}
	return ""
}

// files returns the current files to analyze: the module's own Kotlin
// files, path among them, and its Java files and those of its
// dependencies. own are the paths of the module's own Kotlin files.
func (m *module) files(path string) (files []*features.File, own []string, err error) {
	srcs := m.sources()
	mine := srcs[m.pm]
	if !slices.Contains(mine, path) {
		mine = append([]string{path}, mine...)
	}
	paths := slices.Clone(mine)
	for _, d := range m.deps {
		paths = append(paths, srcs[d]...)
	}
	got := make([]*features.File, len(paths))
	errs := make([]error, len(paths))
	each(len(paths), func(i int) { got[i], errs[i] = m.e.opts.Files.File(paths[i]) })
	for i, p := range paths {
		if errs[i] != nil {
			if p == path {
				return nil, nil, errs[i]
			}
			continue // deleted meanwhile
		}
		files = append(files, got[i])
		if i < len(mine) && strings.HasSuffix(p, ".kt") {
			own = append(own, p)
		}
	}
	return files, own, nil
}

// analyze returns the analysis of the module's current files.
func (m *module) analyze(ctx context.Context, path string) (*features.Analysis, error) {
	for {
		files, own, err := m.files(path)
		if err != nil {
			return nil, err
		}
		m.mu.Lock()
		if m.last != nil && slices.Equal(m.lastKey, files) {
			a := m.last
			m.mu.Unlock()
			return a, nil
		}
		r := m.running
		stale := r != nil && !slices.Equal(r.key, files)
		first := stale && m.last == nil
		switch {
		case first:
			// The module's first analysis, which checks every file, is
			// let finish: the next one starts from it.
		case stale:
			r.cancel() // out of date
			r = m.start(files, own)
		case r == nil:
			r = m.start(files, own)
		}
		m.mu.Unlock()
		select {
		case <-r.done:
			if first || r.err != nil && errors.Is(r.err, context.Canceled) && ctx.Err() == nil && m.e.ctx.Err() == nil {
				continue // superseded by newer files
			}
			return r.res, r.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// analyzeFor returns an analysis of the module's current files that has
// the facts of the files at paths, its own Kotlin files that a search
// found its words in. It is the module's analysis if the module has a
// current one, or one running, or if paths are more than half of its
// files; else it is a search analysis, which checks only those files and
// declares the others they can reach (features.Reach), with warnings
// off. A search analysis is kept, for a later search whose files it
// checked; the next one also checks this one's files. If the module's
// analysis is running, a search analysis of a few files runs beside it,
// and whichever is done first is returned; one of more waits for it, as
// both together would take longer, and twice the memory.
func (m *module) analyzeFor(ctx context.Context, paths []string) (*features.Analysis, error) {
	for {
		files, own, err := m.files(paths[0])
		if err != nil {
			return nil, err
		}
		m.mu.Lock()
		whole := m.last != nil && slices.Equal(m.lastKey, files)
		running := m.running
		if running != nil && !slices.Equal(running.key, files) {
			running = nil
		}
		s := m.search
		if !whole && (s == nil || !slices.Equal(s.key, files) || !covers(s.check, paths) || s.failed()) {
			check := map[string]bool{}
			if s != nil && slices.Equal(s.key, files) && !s.failed() {
				maps.Copy(check, s.check)
			}
			for _, p := range paths {
				check[p] = true
			}
			if whole = 2*len(check) > len(own) || running != nil && len(check) > besideWhole; !whole {
				if s != nil {
					s.cancel() // out of date, or checks too little
				}
				s = m.startSearch(files, own, check)
			}
		}
		m.mu.Unlock()
		if whole {
			return m.analyze(ctx, paths[0])
		}
		var other chan struct{}
		if running != nil {
			other = running.done
		}
		select {
		case <-other:
			continue // the module's analysis is current now, if it didn't fail
		case <-s.done:
			if s.err != nil && errors.Is(s.err, context.Canceled) && ctx.Err() == nil && m.e.ctx.Err() == nil {
				continue // superseded
			}
			return s.res, s.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// besideWhole is how many files a search analysis checks at most while the
// module's analysis runs.
const besideWhole = 50

// covers reports whether check has every one of paths.
func covers(check map[string]bool, paths []string) bool {
	for _, p := range paths {
		if !check[p] {
			return false
		}
	}
	return true
}

// startSearch starts a search analysis of files that checks check. The
// caller holds m.mu.
func (m *module) startSearch(files []*features.File, own []string, check map[string]bool) *searchRun {
	ctx, cancel := context.WithCancel(m.e.ctx)
	s := &searchRun{key: files, check: check, cancel: cancel, done: make(chan struct{})}
	m.search = s
	m.searches++
	go func() {
		defer cancel()
		res, err := m.run(ctx, files, own, nil, check, false)
		s.res, s.err = res, err
		if err != nil {
			m.mu.Lock()
			if m.search == s {
				m.search = nil
			}
			m.mu.Unlock()
		}
		close(s.done)
	}()
	return s
}

// start starts analyzing files. The caller holds m.mu.
func (m *module) start(files []*features.File, own []string) *run {
	ctx, cancel := context.WithCancel(m.e.ctx)
	m.gen++
	r := &run{gen: m.gen, key: files, cancel: cancel, done: make(chan struct{})}
	m.running = r
	m.analyses++
	go func() {
		defer cancel()
		res, err := m.run(ctx, files, own, nil, nil, true)
		m.mu.Lock()
		if m.running == r {
			m.running = nil
		}
		if err == nil && r.gen > m.lastGen {
			// A run that finishes after a later one doesn't replace it.
			m.last, m.lastKey, m.lastGen = res, files, r.gen
			if s := m.search; s != nil && isDone(s.done) && slices.Equal(s.key, files) {
				m.search = nil // the module's analysis has its facts
			}
		}
		m.mu.Unlock()
		r.res, r.err = res, err
		close(r.done)
	}()
	return r
}

// run analyzes files; complete, if it isn't nil, asks for a completion.
// A search analysis, with check, checks only the Kotlin files whose paths
// are in check: it declares those of the others that they can reach, and
// leaves out the rest. With warn too, for the diagnostics of the checked
// files, it leaves out none: that a when lacks a branch for a sealed
// class's subclass depends on a file that the checked one doesn't name.
func (m *module) run(ctx context.Context, files []*features.File, own []string, complete *analysis.Complete, check map[string]bool, warn bool) (*features.Analysis, error) {
	lib, sess, done, err := m.library()
	if err != nil {
		return nil, err
	}
	defer done()
	search := check != nil
	total := 0
	if search {
		for _, f := range files {
			if strings.HasSuffix(f.Snapshot.Path(), ".kt") {
				total++
			}
		}
		if !warn {
			files = features.Reach(files, check)
		}
	}
	var opts = analysis.Options{Warnings: warn, ExtraWarnings: warn || !search, Complete: complete}
	var kt []*features.File
	for _, f := range files {
		switch filepath.Ext(f.Snapshot.Path()) {
		case ".kt":
			kt = append(kt, f)
		case ".java":
			opts.Java = append(opts.Java, analysis.JavaSource{Path: f.Snapshot.Path(), Text: f.Mapper.Text()})
		}
	}
	snaps := make([]*psi.Snapshot, 0, len(kt))
	for _, f := range kt {
		snaps = append(snaps, f.Snapshot)
	}
	if incremental || search {
		// The modules it depends on are checked by their own analyses:
		// this one only declares their sources. A search analysis
		// declares all but check.
		mine := check
		if !search {
			mine = make(map[string]bool, len(own))
			for _, p := range own {
				mine[p] = true
			}
		}
		for _, f := range kt {
			if p := f.Snapshot.Path(); !mine[p] {
				if opts.Declared == nil {
					opts.Declared = map[string]bool{}
				}
				opts.Declared[p] = true
			}
		}
	}
	start := time.Now()
	var res *analysis.Result
	how := ""
	if incremental && complete == nil && !search {
		before := sess.Stats().Incremental
		res, err = sess.Update(ctx, snaps, opts)
		if sess.Stats().Incremental > before {
			how = " (incremental)"
		}
	} else {
		res, err = lib.Analyze(ctx, snaps, opts)
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			m.e.logf("engine: %s: %v", m.pm.ID, err)
		}
		return nil, err
	}
	switch {
	case search:
		m.e.logf("engine: %s: search analysis checked %d files, declared %d of %d in %v",
			m.pm.ID, len(kt)-len(opts.Declared), len(opts.Declared), total-(len(kt)-len(opts.Declared)), time.Since(start).Round(time.Millisecond))
	case complete == nil:
		m.e.logf("engine: %s: analyzed %d files%s in %v", m.pm.ID, len(kt), how, time.Since(start).Round(time.Millisecond))
	default:
		m.e.logf("engine: %s: completion in %v", m.pm.ID, time.Since(start).Round(time.Millisecond))
	}
	var libs features.Libraries
	if jars := m.sourceJars(); len(jars) > 0 {
		libs = m.e.libs.forJars(jars, m.e.opts.Files)
	}
	return features.NewAnalysis(res, m.pm.ID, kt, own, libs), nil
}

// sourceJars returns the sources of the module's libraries: the sources
// jars the build found and the JDK's src.zip.
func (m *module) sourceJars() []string {
	jars := slices.Clone(m.srcJar)
	if !m.pm.NoJDK {
		jdk := m.pm.JDKHome
		if jdk == "" {
			jdk = project.FindJDK()
		}
		if jdk != "" {
			for _, p := range []string{filepath.Join(jdk, "lib", "src.zip"), filepath.Join(jdk, "src.zip")} {
				if exists(p) {
					jars = append(jars, p)
					break
				}
			}
		}
	}
	// The standard library's sources jar sits next to it in a Maven or
	// Gradle layout, or in kc's own distribution.
	for _, e := range m.pm.ClassPath {
		base := filepath.Base(e)
		if !strings.HasPrefix(base, "kotlin-stdlib") || !strings.HasSuffix(base, ".jar") || strings.HasSuffix(base, "-sources.jar") {
			continue
		}
		for _, cand := range siblingSources(e) {
			if exists(cand) && !slices.Contains(jars, cand) {
				jars = append(jars, cand)
			}
		}
	}
	return jars
}

// siblingSources returns where a jar's sources jar may be: next to it,
// or, in Gradle's cache, in a sibling hash directory.
func siblingSources(jar string) []string {
	name := strings.TrimSuffix(filepath.Base(jar), ".jar") + "-sources.jar"
	out := []string{filepath.Join(filepath.Dir(jar), name)}
	if matches, err := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(jar)), "*", name)); err == nil {
		out = append(out, matches...)
	}
	return out
}

// Stats are counters for tests and logs.
type Stats struct {
	// Analyses are the analyses started, but completions and search
	// analyses; Incremental the updates of the module's session that
	// checked only some files; Searches the search analyses started.
	Analyses, Incremental, Searches int
}

// Stats returns the counters of the module of path.
func (e *Engine) Stats(path string) (Stats, error) {
	m, err := e.module(context.Background(), path)
	if err != nil {
		return Stats{}, err
	}
	m.libMu.Lock()
	sess := m.sess
	m.libMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	st := Stats{Analyses: m.analyses, Searches: m.searches}
	if sess != nil {
		st.Incremental = int(sess.Stats().Incremental)
	}
	return st, nil
}
