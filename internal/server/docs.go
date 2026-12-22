package server

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/barteo/kotlin-lsp-go/internal/engine"
	"github.com/barteo/kotlin-lsp-go/internal/features"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// document is a file the server knows: one the client opened, whose text
// the client owns, or one read from disk for a request on a file the
// client never opened (as coding agents ask), which is read again when
// its modification time or size changes.
type document struct {
	uri     protocol.DocumentURI
	path    string
	open    bool
	version int32
	text    string

	modTime time.Time // of a document read from disk
	size    int64

	parsed  *features.File // of text, parsed on first use
	parsing sync.Mutex     // held while parsing, without docStore.mu
}

// docStore holds the documents.
type docStore struct {
	enc string // the negotiated position encoding

	mu   sync.Mutex
	docs map[protocol.DocumentURI]*document

	uris sync.Map // path → its pathURI: the engine asks for the same files again and again
}

// uriOf returns the key of the file at path, as canonicalURI does.
func (s *docStore) uriOf(path string) protocol.DocumentURI {
	if u, ok := s.uris.Load(path); ok {
		return u.(protocol.DocumentURI)
	}
	u := canonicalURI(pathURI(path))
	s.uris.Store(path, u)
	return u
}

func newDocStore(enc string) *docStore {
	return &docStore{enc: enc, docs: map[protocol.DocumentURI]*document{}}
}

// open records a document the client opened. A document read from disk
// with the same text keeps its parse, and so the analyses of it.
func (s *docStore) open(item protocol.TextDocumentItem) error {
	uri := canonicalURI(item.URI)
	path, err := uriPath(uri)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := &document{uri: item.URI, path: path, open: true, version: item.Version, text: item.Text}
	if old := s.docs[uri]; old != nil && !old.open && old.text == item.Text && old.uri == item.URI {
		d.parsed = old.parsed
	}
	s.docs[uri] = d
	return nil
}

// change applies a client's edits to an open document.
func (s *docStore) change(id protocol.VersionedTextDocumentIdentifier, changes []protocol.TextDocumentContentChangeEvent) error {
	uri := canonicalURI(id.URI)
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.docs[uri]
	if d == nil || !d.open {
		return fmt.Errorf("change of %s, which isn't open", uri)
	}
	text := d.text
	for _, c := range changes {
		if c.Range == nil {
			text = c.Text
			continue
		}
		start, end, err := protocol.NewMapper(text, s.enc).OffsetRange(*c.Range)
		if err != nil {
			return fmt.Errorf("change of %s: %w", uri, err)
		}
		text = text[:start] + c.Text + text[end:]
	}
	d.text, d.version, d.parsed = text, id.Version, nil
	return nil
}

// close forgets an open document; the file on disk is read for later
// requests. If the file has the document's text, its parse is kept, and
// so the analyses of it.
func (s *docStore) close(uri protocol.DocumentURI) {
	key := canonicalURI(uri)
	s.mu.Lock()
	d := s.docs[key]
	s.mu.Unlock()
	if d == nil || !d.open {
		return
	}
	var disk *document
	if fi, err := os.Stat(d.path); err == nil {
		if b, err := os.ReadFile(d.path); err == nil && string(b) == d.text {
			s.mu.Lock()
			disk = &document{uri: d.uri, path: d.path, text: d.text, modTime: fi.ModTime(), size: fi.Size(), parsed: d.parsed}
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.docs[key] != d {
		return // opened again meanwhile
	}
	if disk != nil {
		s.docs[key] = disk
	} else {
		delete(s.docs, key)
	}
}

// invalidate drops a document read from disk, after the file changed.
func (s *docStore) invalidate(uri protocol.DocumentURI) {
	uri = canonicalURI(uri)
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.docs[uri]; d != nil && !d.open {
		delete(s.docs, uri)
	}
}

// isOpen reports whether the client opened the document.
func (s *docStore) isOpen(uri protocol.DocumentURI) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.docs[canonicalURI(uri)]
	return d != nil && d.open
}

// file returns the parsed document and its version (0 for one read from
// disk). A document the client hasn't opened is read from disk, again if
// the file changed since it was last read.
func (s *docStore) file(uri protocol.DocumentURI) (*features.File, int32, error) {
	return s.keyed(uri, canonicalURI(uri))
}

// keyed is file for a URI whose canonical form is key.
func (s *docStore) keyed(uri, key protocol.DocumentURI) (*features.File, int32, error) {
	s.mu.Lock()
	d := s.docs[key]
	s.mu.Unlock()
	if d == nil || !d.open {
		var err error
		if d, err = s.load(uri, key, d); err != nil {
			return nil, 0, err
		}
	}
	f, v := s.parse(d)
	return f, v, nil
}

// parse returns the parse of d's text and its version. Documents are
// parsed at the same time; one is parsed once.
func (s *docStore) parse(d *document) (*features.File, int32) {
	s.mu.Lock()
	f, v := d.parsed, d.version
	s.mu.Unlock()
	if f != nil {
		return f, v
	}
	d.parsing.Lock()
	defer d.parsing.Unlock()
	s.mu.Lock()
	f, v = d.parsed, d.version
	text := d.text
	s.mu.Unlock()
	if f != nil {
		return f, v
	}
	f = features.NewFile(d.uri, d.path, text, s.enc)
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.version == v && d.text == text {
		d.parsed = f // else edited meanwhile
	}
	return f, v
}

// File returns the parsed file at path, for the engine: the client's
// text if it opened the file, else the file on disk.
func (s *docStore) File(path string) (*features.File, error) {
	key := s.uriOf(path)
	f, _, err := s.keyed(key, key)
	return f, err
}

// Text returns the text of the file at path, for the engine's searches:
// the client's if it opened the file, else the file on disk, which is
// kept but not parsed; with its parse if there is one.
func (s *docStore) Text(path string) (engine.Text, bool) {
	key := s.uriOf(path)
	s.mu.Lock()
	d := s.docs[key]
	s.mu.Unlock()
	if d == nil || !d.open {
		var err error
		if d, err = s.load(key, key, d); err != nil {
			return engine.Text{}, false
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return engine.Text{Text: d.text, Open: d.open, File: d.parsed}, true
}

// OpenText returns the text of the document at path if the client
// opened it, for the engine's searches.
func (s *docStore) OpenText(path string) (string, bool) {
	key := s.uriOf(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.docs[key]; d != nil && d.open {
		return d.text, true
	}
	return "", false
}

// openDocs returns the URIs of the documents the client opened.
func (s *docStore) openDocs() []protocol.DocumentURI {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []protocol.DocumentURI
	for _, d := range s.docs {
		if d.open {
			out = append(out, d.uri)
		}
	}
	return out
}

// load reads the file of uri from disk, unless old is up to date; key
// is uri's canonical form. A file read again with the same text keeps
// its parse, and concurrent reads of an unchanged file return one
// document.
func (s *docStore) load(uri, key protocol.DocumentURI, old *document) (*document, error) {
	var path string
	if old != nil {
		path = old.path
	} else {
		var err error
		if path, err = uriPath(key); err != nil {
			return nil, err
		}
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if old != nil && fi.ModTime().Equal(old.modTime) && fi.Size() == old.size {
		return old, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	d := &document{uri: uri, path: path, text: string(b), modTime: fi.ModTime(), size: fi.Size()}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.docs[key]
	switch {
	case cur != nil && cur.open:
		// Opened meanwhile: the client's text wins.
		return cur, nil
	case cur != nil && cur != old && cur.modTime.Equal(d.modTime) && cur.size == d.size:
		// Read meanwhile.
		return cur, nil
	}
	if old != nil && old.text == d.text && old.uri == d.uri {
		d.parsed = old.parsed
	}
	s.docs[key] = d
	return d, nil
}

// isKotlin reports whether a path is a Kotlin source or script.
func isKotlin(path string) bool {
	return strings.HasSuffix(path, ".kt") || strings.HasSuffix(path, ".kts")
}
