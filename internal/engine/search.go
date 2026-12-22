package engine

import (
	"context"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/barteo/kotlin-lsp-go/internal/features"
)

// Texts is implemented by a Files that knows the text of the documents
// the client opened, which a search reads in place of the files on disk.
type Texts interface {
	OpenText(path string) (string, bool)
}

// SearchTexts is implemented by a Files that gives a file's text without
// parsing it, which searches read, with its parse if it has one.
type SearchTexts interface {
	// Text returns the text of the file at path: the client's if it
	// opened the file, else the file on disk.
	Text(path string) (Text, bool)
}

// Text is a file's text, for a search.
type Text struct {
	Text string
	Open bool           // the client's
	File *features.File // the parse of Text, if the Files has one
}

// has reports whether the text has one of words, not as part of a longer
// identifier.
func (t Text) has(words []string) bool {
	if t.File == nil {
		return containsWord(t.Text, words)
	}
	ws := t.File.Names().Words
	for _, w := range words {
		if _, ok := slices.BinarySearch(ws, w); ok {
			return true
		}
	}
	return false
}

// Scope is a module's analysis and those of its own files a search
// found the words in.
type Scope = features.Scope

// Search calls visit, for each module that can refer to the declarations
// in the file at from, with the module's own Kotlin files that contain
// one of words as a whole word and an analysis of the module that has
// their facts (module.analyzeFor): from's module and the modules that
// depend on it. An empty from searches every module. It calls visit one
// scope at a time, as each module's analysis is ready, in no set order;
// it stops at the first error visit returns, and returns it.
//
// Of the modules analyzed, it keeps the analyses of the KeepSearched
// first and of those with an open document (keepSearched); it releases
// those of the others as soon as visit returns, with their class paths
// (module.release), so that a search across the workspace doesn't hold
// every module's analysis and class path at once.
func (e *Engine) Search(ctx context.Context, words []string, from string, visit func(Scope) error) error {
	e.refreshLater()
	mods, err := e.searchModules(ctx, from)
	if err != nil {
		return err
	}
	type cand struct {
		m     *module
		paths []string
		open  bool // the client opened one of its files
	}
	var cands []cand
	for _, m := range mods {
		c := cand{m: m}
		for _, p := range m.ownSources() {
			if !strings.HasSuffix(p, ".kt") {
				continue
			}
			t, ok := e.text(p)
			c.open = c.open || t.Open
			if ok && t.has(words) {
				c.paths = append(c.paths, p)
			}
		}
		if len(c.paths) > 0 {
			cands = append(cands, c)
		}
	}
	// The modules to keep, known before any is analyzed: the first
	// KeepSearched of those without an open document.
	var searched []*module
	for _, c := range cands {
		if !c.open {
			searched = append(searched, c.m)
		}
	}
	keep := searched[:min(max(e.opts.KeepSearched, 0), len(searched))]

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
			var s *Scope
			if ctx.Err() == nil {
				a, err := c.m.analyzeFor(ctx, c.paths)
				if err != nil {
					if ctx.Err() == nil {
						e.skipped(ctx, c.m, err)
					}
				} else {
					s = &Scope{Analysis: a}
					for _, p := range c.paths {
						if f := a.File(p); f != nil {
							s.Files = append(s.Files, f)
						}
					}
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if s != nil && visitErr == nil && ctx.Err() == nil {
				if err := visit(*s); err != nil {
					visitErr = err
					cancel()
				}
			}
			// The caller has taken what it needs of the analysis: that of
			// a module that isn't kept is released at once, before the
			// next visit.
			if !slices.Contains(keep, c.m) && !e.hasOpen(c.m) && c.m.release() {
				released = true
			}
		})
	}
	wg.Wait()
	e.keepSearched(searched, released)
	e.completeSearched()
	if visitErr != nil {
		return visitErr
	}
	return ctx.Err()
}

// searchModules returns from's module and the modules that depend on it,
// or every module.
func (e *Engine) searchModules(ctx context.Context, from string) ([]*module, error) {
	var fm *module
	if from != "" {
		var err error
		if fm, err = e.module(ctx, from); err != nil {
			return nil, err
		}
	}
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
			if fm == nil || m == fm || slices.Contains(m.deps, fm.pm) {
				out = append(out, m)
			}
		}
	}
	if fm != nil && !slices.Contains(out, fm) {
		out = append(out, fm) // a single file
	}
	return out, nil
}

// keepSearched releases the analyses and class paths of the modules
// searches analyzed (module.release), but those of the KeepSearched most
// recent and of the modules with an open document, so that a search
// across the workspace doesn't keep it all in memory. ms are the modules
// a search just analyzed; released reports whether the search already
// released some, whose memory is returned to the system with that of the
// others (freeLater).
func (e *Engine) keepSearched(ms []*module, released bool) {
	keep := max(e.opts.KeepSearched, 0)
	e.searchMu.Lock()
	for _, m := range ms {
		e.searched = slices.DeleteFunc(e.searched, func(x *module) bool { return x == m })
	}
	e.searched = append(slices.Clone(ms), e.searched...)
	var drop []*module
	if len(e.searched) > keep {
		drop = slices.Clone(e.searched[keep:])
		e.searched = slices.Clip(e.searched[:keep])
	}
	e.searchMu.Unlock()
	for _, m := range drop {
		if !e.hasOpen(m) && m.release() {
			released = true
		}
	}
	if released {
		e.freeLater()
	}
}

// freeDelay is how long after a search released analyses their memory is
// returned to the system: the request that made them still uses them.
const freeDelay = 5 * time.Second

// freeLater returns the memory of released analyses to the system after
// freeDelay, once for releases that come close together. The runtime
// would return it only bit by bit, over minutes.
func (e *Engine) freeLater() {
	e.searchMu.Lock()
	defer e.searchMu.Unlock()
	if e.freeTimer != nil {
		e.freeTimer.Reset(freeDelay)
		return
	}
	e.freeTimer = time.AfterFunc(freeDelay, func() {
		if e.ctx.Err() == nil {
			debug.FreeOSMemory()
		}
	})
}

// kept reports whether searches keep the module's analyses.
func (e *Engine) kept(m *module) bool {
	e.searchMu.Lock()
	defer e.searchMu.Unlock()
	return slices.Contains(e.searched, m)
}

// completeSearched analyzes whole, in the background, the kept modules
// whose search analysis checked only some of their files, so that a
// search for another name needs no analysis.
func (e *Engine) completeSearched() {
	if e.opts.OneShot {
		return
	}
	go e.analyzeKept(e.ctx, (*module).hasSearch)
}

// refreshDelay is how long after the last source change or request the
// kept modules' analyses are brought up to date.
const refreshDelay = 2 * time.Second

// refreshLater brings the kept modules' analyses up to date
// (refreshSearched) refreshDelay after the last call, which a source
// change or a request makes; it stops a refresh under way, which would
// compete with the request. A search after an edit then usually finds a
// current analysis.
func (e *Engine) refreshLater() {
	if e.opts.OneShot {
		return
	}
	e.searchMu.Lock()
	defer e.searchMu.Unlock()
	if e.refreshStop != nil {
		e.refreshStop()
		e.refreshStop = nil
	}
	if e.refreshTimer != nil {
		e.refreshTimer.Reset(refreshDelay)
		return
	}
	e.refreshTimer = time.AfterFunc(refreshDelay, e.refreshSearched)
}

// refreshSearched brings the analyses of the kept modules up to date, one
// at a time, and then the references of every module's files (fillRefs),
// until the next request.
func (e *Engine) refreshSearched() {
	e.searchMu.Lock()
	if e.ctx.Err() != nil {
		e.searchMu.Unlock()
		return
	}
	ctx, stop := context.WithCancel(e.ctx)
	e.refreshStop = stop
	e.searchMu.Unlock()
	defer stop()
	e.analyzeKept(ctx, nil)
	e.fillRefs(ctx)
}

// analyzeKept analyzes the kept modules for which want is true, all if
// it is nil, one at a time, most recently searched first: a module whose
// analysis is current isn't analyzed again.
func (e *Engine) analyzeKept(ctx context.Context, want func(*module) bool) {
	e.keptMu.Lock()
	defer e.keptMu.Unlock()
	e.searchMu.Lock()
	ms := slices.Clone(e.searched)
	e.searchMu.Unlock()
	for _, m := range ms {
		if ctx.Err() != nil {
			return
		}
		if !e.kept(m) || want != nil && !want(m) {
			continue
		}
		p := m.firstSource()
		if p == "" {
			continue
		}
		e.idle(ctx, time.Minute)
		if _, err := m.analyze(ctx, p); err != nil && ctx.Err() == nil {
			e.logf("engine: analysis of kept %s: %v", m.pm.ID, err)
		}
	}
}

// hasOpen reports whether the client opened one of the module's own
// files.
func (e *Engine) hasOpen(m *module) bool {
	t, ok := e.opts.Files.(Texts)
	if !ok {
		return false
	}
	for _, p := range m.ownSources() {
		if _, ok := t.OpenText(p); ok {
			return true
		}
	}
	return false
}

// text returns the text of the file at path: the text of the document
// if the client opened it, else the file on disk.
func (e *Engine) text(path string) (Text, bool) {
	if t, ok := e.opts.Files.(SearchTexts); ok {
		return t.Text(path)
	}
	if t, ok := e.opts.Files.(Texts); ok {
		if s, ok := t.OpenText(path); ok {
			return Text{Text: s, Open: true}, true
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Text{}, false
	}
	return Text{Text: string(b)}, true
}

// containsWord reports whether text has one of words, not as part of a
// longer identifier.
func containsWord(text string, words []string) bool {
	for _, w := range words {
		if w == "" {
			continue
		}
		for off := 0; ; {
			i := strings.Index(text[off:], w)
			if i < 0 {
				break
			}
			start, end := off+i, off+i+len(w)
			before, _ := utf8.DecodeLastRuneInString(text[:start])
			after, _ := utf8.DecodeRuneInString(text[end:])
			if !identRune(before) && !identRune(after) {
				return true
			}
			off = end
		}
	}
	return false
}

func identRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}
