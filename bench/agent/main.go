// Command agent measures kcls as a coding agent uses it, against grep:
//
//	go run ./bench/agent [-kcls bin] [-root dir | -gen n] [-names a,b,...] [-v]
//
// It measures a module bench/gen writes, or any workspace. An agent has a
// name and asks where it is declared, who refers to it and what implements
// it. For each name the command times rg and grep over the workspace's
// Kotlin and Java files, and kcls's workspace/symbol, references,
// definition (from a reference) and implementation, over stdio as Claude
// Code's LSP tool asks them: it opens a file before the first question
// about it, leaves it open, and doesn't watch files.
//
// It measures a new server's first answer to each question, a session's
// first pass over the names, a second pass, whose answers the first
// warmed, and references right after an edit of the declaration's file:
// of a new function in it, and of the declaration itself. The names'
// declarations are found by parsing the workspace here, before the server
// starts, so finding them costs the server nothing. The import of a Gradle
// or Maven build isn't measured either: it is waited for and cached.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"hash/crc32"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/barteo/kotlin-lsp-go/bench/internal/model"
	"github.com/barteo/kotlin-lsp-go/internal/features"
	"github.com/barteo/kotlin-lsp-go/internal/jsonrpc"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

var (
	kclsBin = flag.String("kcls", "", "the kcls binary (default: built from this repository)")
	root    = flag.String("root", "", "the workspace to measure (default: a module bench/gen writes)")
	gen     = flag.Int("gen", 1000, "the number of files of the generated module")
	names   = flag.String("names", "", "the names to ask about, separated by commas; the first is the new server's (default: 32 the workspace declares, common to rare)")
	cold    = flag.Int("cold", 3, "new servers to start for each first question")
	logFile = flag.String("log", "", "write the session's server log to this file")
	verbose = flag.Bool("v", false, "print each name's times")
	snap    = flag.Bool("snap", true, "ask kcls to accept a position beside a name (snapToDeclaration)")
	edits   = flag.Int("edits", 3, "names to ask about after an edit")
	settle  = flag.Duration("settle", 0, "wait this long after the session starts before its first question, as an agent that reads the task first")
)

func main() {
	flag.Parse()
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "bench/agent:", err)
		os.Exit(2)
	}
}

// decl is where a name is declared: its first declaration in a Kotlin
// file.
type decl struct {
	uri protocol.DocumentURI
	pos protocol.Position
}

// nNames is how many names pick picks.
const nNames = 32

// sources parses the Kotlin files under dir, in the order of their paths.
func sources(dir string) []*features.File {
	var paths []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && p != dir && (d.Name() == "build" || strings.HasPrefix(d.Name(), ".")) {
			return fs.SkipDir
		}
		if strings.HasSuffix(p, ".kt") {
			paths = append(paths, p)
		}
		return nil
	})
	files := make([]*features.File, len(paths))
	var wg sync.WaitGroup
	sem := make(chan struct{}, runtime.NumCPU())
	for i, p := range paths {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			if b, err := os.ReadFile(p); err == nil {
				files[i] = features.NewFile(protocol.DocumentURI("file://"+p), p, string(b), protocol.UTF16)
			}
		})
	}
	wg.Wait()
	return slices.DeleteFunc(files, func(f *features.File) bool { return f == nil })
}

// declarations returns the first declaration of each name in files, and
// in how many files each is a word.
func declarations(files []*features.File) (decls map[string]decl, in map[string]int) {
	decls, in = map[string]decl{}, map[string]int{}
	for _, f := range files {
		for _, s := range features.WorkspaceSymbols(f) {
			name := s.Name[strings.LastIndexByte(s.Name, '.')+1:]
			if _, ok := decls[name]; !ok && s.Kind != protocol.SymbolConstructor && word.MatchString(name) {
				decls[name] = decl{f.URI, s.Location.Range.Start}
			}
		}
	}
	for _, f := range files {
		for _, w := range f.Names().Words {
			if _, ok := decls[w]; ok {
				in[w]++
			}
		}
	}
	return decls, in
}

var word = regexp.MustCompile(`^\w{4,}$`)

// pick picks names to ask about: from those in the most files to those in
// two, evenly on a logarithmic scale of their ranks. The first is one from
// the middle.
func pick(decls map[string]decl, in map[string]int) []string {
	var all []string
	for n := range decls {
		if in[n] > 1 {
			all = append(all, n)
		}
	}
	// Ties in no telling order, or they would be names that look alike.
	order := map[string]uint32{}
	for _, n := range all {
		order[n] = crc32.ChecksumIEEE([]byte(n))
	}
	slices.SortFunc(all, func(a, b string) int {
		return cmp.Or(in[b]-in[a], cmp.Compare(order[a], order[b]), strings.Compare(a, b))
	})
	if len(all) == 0 {
		return nil
	}
	var out []string
	for i := range nNames {
		at := int(math.Pow(float64(len(all)), float64(i)/(nNames-1))) - 1
		for ; at < len(all) && slices.Contains(out, all[at]); at++ {
		}
		if at < len(all) {
			out = append(out, all[at])
		}
	}
	if len(out) > 0 {
		out[0], out[len(out)/2] = out[len(out)/2], out[0]
	}
	return out
}

// server is a kcls process and the agent's side of its connection.
type server struct {
	cmd    *exec.Cmd
	conn   *jsonrpc.Conn
	opened map[protocol.DocumentURI]bool
	stop   context.CancelFunc
	start  time.Time

	version int32 // of the last change
}

func startServer(bin, dir, cache, log string) (*server, error) {
	s := &server{cmd: exec.Command(bin), opened: map[protocol.DocumentURI]bool{}, start: time.Now()}
	s.cmd.Env = append(os.Environ(), "KCLS_CACHE="+cache)
	if log != "" {
		f, err := os.Create(log)
		if err != nil {
			return nil, err
		}
		s.cmd.Stderr = f
	}
	stdin, _ := s.cmd.StdinPipe()
	stdout, _ := s.cmd.StdoutPipe()
	if err := s.cmd.Start(); err != nil {
		return nil, err
	}
	s.conn = jsonrpc.NewConn(stdout, stdin, func(context.Context, *jsonrpc.Conn, *jsonrpc.Request) (any, error) { return nil, nil }, nil)
	ctx, stop := context.WithCancel(context.Background())
	s.stop = stop
	go s.conn.Run(ctx)
	uri := protocol.DocumentURI("file://" + dir)
	var res json.RawMessage
	if _, err := s.call("initialize", map[string]any{
		"processId": os.Getpid(), "rootUri": uri, "capabilities": map[string]any{},
		"workspaceFolders":      []map[string]any{{"uri": uri, "name": filepath.Base(dir)}},
		"initializationOptions": map[string]any{"snapToDeclaration": *snap},
	}, &res); err != nil {
		return nil, err
	}
	return s, s.conn.Notify("initialized", map[string]any{})
}

func (s *server) close() {
	s.stop()
	s.cmd.Process.Kill()
	s.cmd.Wait()
}

func (s *server) call(method string, params, res any) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // Claude Code's requestTimeout
	defer cancel()
	t0 := time.Now()
	err := s.conn.Call(ctx, method, params, res)
	return time.Since(t0), err
}

func (s *server) open(uri protocol.DocumentURI) {
	if s.opened[uri] {
		return
	}
	s.opened[uri] = true
	b, err := os.ReadFile(strings.TrimPrefix(string(uri), "file://"))
	if err == nil {
		s.conn.Notify("textDocument/didOpen", protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: "kotlin", Version: 1, Text: string(b)}})
	}
}

// change replaces an open document's text.
func (s *server) change(uri protocol.DocumentURI, text string) {
	s.version++
	s.conn.Notify("textDocument/didChange", protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{URI: uri, Version: s.version + 1},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{{Text: text}},
	})
}

// The questions, in the order an agent asks them.
var questions = []string{"symbol", "references", "definition", "implementation"}

// ask asks one question about a name and returns how long the answer
// took, its number of results and its size. at is the position to ask at.
func (s *server) ask(q, name string, at decl) (d time.Duration, locs []protocol.Location, size int, err error) {
	var raw json.RawMessage
	if q == "symbol" {
		d, err = s.call("workspace/symbol", map[string]any{"query": name}, &raw)
		var syms []protocol.SymbolInformation
		json.Unmarshal(raw, &syms)
		for _, x := range syms {
			locs = append(locs, x.Location)
		}
		return d, locs, len(raw), err
	}
	s.open(at.uri)
	params := map[string]any{"textDocument": map[string]any{"uri": at.uri}, "position": at.pos}
	if q == "references" {
		params["context"] = map[string]any{"includeDeclaration": true}
	}
	d, err = s.call("textDocument/"+q, params, &raw)
	json.Unmarshal(raw, &locs)
	return d, locs, len(raw), err
}

// stat are the times of one question over the names.
type stat struct {
	times []time.Duration
}

func (s *stat) add(d time.Duration) { s.times = append(s.times, d) }

func (s *stat) String() string {
	if len(s.times) == 0 {
		return "—"
	}
	return ms(pct(s.times, 50)) + " / " + ms(pct(s.times, 95))
}

func run() error {
	tmp, err := os.MkdirTemp("", "bench-agent")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	bin := *kclsBin
	if bin == "" {
		bin = filepath.Join(tmp, "kcls")
		if out, err := exec.Command("go", "build", "-o", bin, "./cmd/kcls").CombinedOutput(); err != nil {
			return fmt.Errorf("building kcls: %v\n%s", err, out)
		}
	}
	dir := *root
	if dir == "" {
		dir = filepath.Join(tmp, "generated")
		if out, err := exec.Command("go", "run", "github.com/barteo/kotlin-compiler-go/bench/gen", "-n", strconv.Itoa(*gen), "-o", dir).CombinedOutput(); err != nil {
			return fmt.Errorf("generating sources: %v\n%s", err, out)
		}
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	cache := filepath.Join(tmp, "cache")
	if err := model.Wait(bin, dir, cache); err != nil {
		return err
	}
	files := sources(dir)
	nFiles := len(files)
	decls, in := declarations(files)
	files = nil // they take memory the server needs
	var want []string
	if *names != "" {
		want = strings.Split(*names, ",")
	} else if want = pick(decls, in); len(want) == 0 {
		return fmt.Errorf("no names to ask about in %s", dir)
	}
	runtime.GC()
	first := want[0]
	if _, ok := decls[first]; !ok {
		return fmt.Errorf("%s isn't declared in a Kotlin file of %s", first, dir)
	}

	// The searches of the text.
	hits := map[string]int{}
	text := map[string]*stat{}
	tools := map[string][]string{
		"grep": {"grep", "-rnw", "--include=*.kt", "--include=*.java"},
		"rg":   {"rg", "-nw", "-g", "*.kt", "-g", "*.java"},
	}
	for tool, args := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			continue
		}
		text[tool] = &stat{}
		for _, n := range want {
			var ds []time.Duration
			for range 3 {
				c := exec.Command(args[0], append(slices.Clone(args[1:]), n, ".")...)
				c.Dir = dir
				t0 := time.Now()
				out, _ := c.Output()
				ds = append(ds, time.Since(t0))
				hits[n] = bytes.Count(out, []byte("\n"))
			}
			text[tool].add(pct(ds, 50))
		}
	}

	// A new server's first answer, from its process's start.
	firsts := map[string]*stat{}
	for _, q := range questions[:2] {
		firsts[q] = &stat{}
		for range *cold {
			s, err := startServer(bin, dir, cache, "")
			if err != nil {
				return err
			}
			_, _, _, err = s.ask(q, first, decls[first])
			firsts[q].add(time.Since(s.start))
			s.close()
			if err != nil {
				return fmt.Errorf("first %s: %w", q, err)
			}
		}
	}

	// A session: every question about every name, twice.
	s, err := startServer(bin, dir, cache, *logFile)
	if err != nil {
		return err
	}
	defer s.close()
	time.Sleep(*settle)
	uses := map[string]decl{} // a reference outside the declaration's file
	refs, syms := map[string]int{}, map[string]int{}
	bytesOf := map[string]*[]int{}
	pass := make([]map[string]*stat, 2)
	peak := 0
	for i := range pass {
		pass[i] = map[string]*stat{}
		for _, q := range questions {
			pass[i][q] = &stat{}
		}
		for _, n := range want {
			line := fmt.Sprintf("pass %d %-24s", i+1, n)
			for _, q := range questions {
				at, ok := decls[n]
				if q == "definition" {
					at, ok = uses[n]
				}
				if !ok && q != "symbol" {
					continue
				}
				d, locs, size, err := s.ask(q, n, at)
				if err != nil {
					fmt.Fprintf(os.Stderr, "%s of %s: %v\n", q, n, err)
				}
				pass[i][q].add(d)
				if bytesOf[q] == nil {
					bytesOf[q] = &[]int{}
				}
				*bytesOf[q] = append(*bytesOf[q], size)
				line += fmt.Sprintf(" %s %s (%d)", q, ms(d), len(locs))
				switch q {
				case "symbol":
					syms[n] = len(locs)
				case "references":
					refs[n] = len(locs)
					for _, l := range locs {
						if l.URI != at.uri && !onImport(l) {
							uses[n] = decl{uri: l.URI, pos: l.Range.Start}
							break
						}
					}
				}
			}
			peak = max(peak, rssMB(s.cmd.Process.Pid))
			if *verbose {
				fmt.Fprintf(os.Stderr, "%s grep hits %d\n", line, hits[n])
			}
		}
	}

	// References after an edit, which the client sends, not the disk.
	asked := peak // before the edits
	kinds := []string{"a new function in its file", "the declaration"}
	edited := map[string]*stat{}
	for i, kind := range kinds {
		edited[kind] = &stat{}
		n := 0
		for _, name := range want {
			at, ok := decls[name]
			if !ok || n == *edits {
				continue
			}
			b, err := os.ReadFile(strings.TrimPrefix(string(at.uri), "file://"))
			text, line := string(b), topLevel(string(b), name)
			if err != nil || line == "" {
				continue
			}
			n++
			pos := at
			changed := text + "\nprivate fun benchAgent() = 1\n"
			if i == 1 {
				changed = strings.Replace(text, line, "\npublic "+line[1:], 1)
				pos.pos.Character += uint32(len("public "))
			}
			s.open(at.uri)
			time.Sleep(4 * time.Second) // the agent thinks
			s.change(at.uri, changed)
			d, locs, _, err := s.ask("references", name, pos)
			if err != nil {
				fmt.Fprintf(os.Stderr, "references of %s after an edit: %v\n", name, err)
			}
			edited[kind].add(d)
			if *verbose {
				fmt.Fprintf(os.Stderr, "after an edit of %s: references of %s %s (%d)\n", kind, name, ms(d), len(locs))
			}
			s.change(at.uri, text)
			peak = max(peak, rssMB(s.cmd.Process.Pid))
		}
	}

	fmt.Printf("kcls against text search on %s: %d Kotlin files, %d names; %s/%s, %d CPUs. Times are p50 / p95.\n\n", filepath.Base(dir), nFiles, len(want), runtime.GOOS, runtime.GOARCH, runtime.NumCPU())
	fmt.Println("| question | new server's first answer | first pass | second pass |")
	fmt.Println("|---|---|---|---|")
	for _, tool := range []string{"rg", "grep"} {
		if st := text[tool]; st != nil {
			fmt.Printf("| `%s` for the word | %s | %s | %s |\n", tool, st, st, st)
		}
	}
	for _, q := range questions {
		f := "—"
		if st := firsts[q]; st != nil {
			f = st.String()
		}
		fmt.Printf("| kcls %s | %s | %s | %s |\n", q, f, pass[0][q], pass[1][q])
	}
	fmt.Println("\n| kcls references right after an edit of | p50 / p95 |\n|---|---|")
	for _, kind := range kinds {
		fmt.Printf("| %s | %s |\n", kind, edited[kind])
	}
	fmt.Printf("\nPeak resident memory %d MB, %d MB with the edits. Median answer: symbol %d bytes, references %d bytes.\n", asked, peak, median(*bytesOf["symbol"]), median(*bytesOf["references"]))
	fmt.Println("\n| name | text hits | kcls references | kcls symbols |\n|---|---|---|---|")
	for _, n := range want {
		r := "—"
		if _, ok := decls[n]; ok {
			r = strconv.Itoa(refs[n])
		}
		fmt.Printf("| %s | %d | %s | %d |\n", n, hits[n], r, syms[n])
	}
	return nil
}

// topLevel returns the start of the line that declares name in text, with
// the line break before it, if it is a class or function at top level
// without modifiers; else "".
func topLevel(text, name string) string {
	return regexp.MustCompile(`\n(class|fun) ` + regexp.QuoteMeta(name) + `\b`).FindString(text)
}

// onImport reports whether a location is on an import directive.
func onImport(l protocol.Location) bool {
	b, _ := os.ReadFile(strings.TrimPrefix(string(l.URI), "file://"))
	lines := strings.Split(string(b), "\n")
	return l.Range.Start.Line < uint32(len(lines)) && strings.HasPrefix(lines[l.Range.Start.Line], "import ")
}

func median(xs []int) int {
	if len(xs) == 0 {
		return 0
	}
	slices.Sort(xs)
	return xs[len(xs)/2]
}

// rssMB returns a process's resident memory in MB, from ps.
func rssMB(pid int) int {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	kb, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return kb / 1024
}

// pct returns the pth percentile of ds.
func pct(ds []time.Duration, p int) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[min(max((len(s)*p+99)/100-1, 0), len(s)-1)]
}

func ms(d time.Duration) string {
	if d >= time.Second {
		return fmt.Sprintf("%.2f s", d.Seconds())
	}
	return fmt.Sprintf("%d ms", d.Milliseconds())
}
