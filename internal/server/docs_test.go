package server

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/barteo/kotlin-lsp-go/internal/features"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// TestOpenCloseKeepsFile checks that opening and closing a document whose
// text is the file's keeps the parse read from disk, which analyses are
// keyed by, that concurrent reads of a file return one parse, and that
// Text gives a file's text without parsing it.
func TestOpenCloseKeepsFile(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	path := filepath.Join(dir, "A.kt")
	text := "package a\n\nfun f() = 1\n"
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newDocStore(protocol.UTF16)
	uri := pathURI(path)

	// Text reads the file without parsing it.
	tx, ok := s.Text(path)
	if !ok || tx.Text != text || tx.Open || tx.File != nil {
		t.Fatalf("Text before a parse: %+v, %v", tx, ok)
	}

	// Concurrent reads: one parse.
	var wg sync.WaitGroup
	got := make([]*features.File, 8)
	for i := range got {
		wg.Go(func() {
			f, err := s.File(path)
			if err != nil {
				t.Error(err)
			}
			got[i] = f
		})
	}
	wg.Wait()
	disk := got[0]
	for _, f := range got {
		if f != disk {
			t.Fatal("concurrent reads of an unchanged file: different parses")
		}
	}
	if tx, _ := s.Text(path); tx.File != disk {
		t.Error("Text lacks the parse")
	}

	// Opened with the same text: the same parse.
	if err := s.open(protocol.TextDocumentItem{URI: uri, LanguageID: "kotlin", Version: 1, Text: text}); err != nil {
		t.Fatal(err)
	}
	if f, _, _ := s.file(uri); f != disk {
		t.Error("open with the file's text: a new parse")
	}
	if tx, _ := s.Text(path); !tx.Open || tx.File != disk {
		t.Errorf("Text of the open document: open %v, same parse %v", tx.Open, tx.File == disk)
	}
	// Closed unchanged: still the same parse.
	s.close(uri)
	if s.isOpen(uri) {
		t.Fatal("open after close")
	}
	if f, _ := s.File(path); f != disk {
		t.Error("close with the file's text: a new parse")
	}

	// Edited and closed without saving: the file on disk, parsed again.
	s.open(protocol.TextDocumentItem{URI: uri, LanguageID: "kotlin", Version: 1, Text: text})
	s.change(protocol.VersionedTextDocumentIdentifier{URI: uri, Version: 2},
		[]protocol.TextDocumentContentChangeEvent{{Text: "package a\n\nfun g() = 2\n"}})
	edited, _, _ := s.file(uri)
	s.close(uri)
	f, err := s.File(path)
	if err != nil {
		t.Fatal(err)
	}
	if f == edited || f == disk || f.Mapper.Text() != text {
		t.Errorf("after closing an unsaved edit: edited parse %v, old parse %v, text %q", f == edited, f == disk, f.Mapper.Text())
	}

	// A file touched without a change keeps its parse; a changed one is
	// parsed again.
	later := time.Now().Add(time.Second)
	os.Chtimes(path, later, later)
	if g, _ := s.File(path); g != f {
		t.Error("touched file: a new parse")
	}
	os.WriteFile(path, []byte("package a\n\nfun h() = 3\n"), 0o644)
	os.Chtimes(path, later.Add(time.Second), later.Add(time.Second))
	if g, _ := s.File(path); g == f || g.Mapper.Text() != "package a\n\nfun h() = 3\n" {
		t.Error("changed file: the old parse")
	}
}
