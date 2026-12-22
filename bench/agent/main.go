// Command agent measures kcls as a coding agent uses it, against grep:
//
//	go run ./bench/agent -root dir [-kcls bin] [-names a,b,...] [-v]
//
// An agent has a name and asks where it is declared, who refers to it and
// what implements it. For each name the command times rg and grep over the
// workspace's Kotlin and Java files, and kcls's workspace/symbol,
// references, definition (from a reference) and implementation, over
// stdio as Claude Code's LSP tool asks them: it opens a file before the
// first question about it, leaves it open, and doesn't watch files.
//
// It measures a new server's first answer to each question, a session's
// first pass over the names, a second pass, whose answers the first
// warmed, and references right after an edit of the declaration's file:
// of a new function in it, and of the declaration itself. The names' declarations are found by parsing the workspace here,
// before the server starts, so finding them costs the server nothing.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/barteo/kotlin-lsp-go/internal/features"
	"github.com/barteo/kotlin-lsp-go/internal/jsonrpc"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

var (
	kclsBin = flag.String("kcls", "", "the kcls binary (default: built from this repository)")
	root    = flag.String("root", "", "the workspace to measure")
	names   = flag.String("names", wooNames, "the names to ask about, separated by commas; the first is the new server's")
	cold    = flag.Int("cold", 3, "new servers to start for each first question")
	logFile = flag.String("log", "", "write the session's server log to this file")
	verbose = flag.Bool("v", false, "print each name's times")
	snap    = flag.Bool("snap", true, "ask kcls to accept a position beside a name (snapToDeclaration)")
	edits   = flag.Int("edits", 3, "names to ask about after an edit")
	settle  = flag.Duration("settle", 0, "wait this long after the session starts before its first question, as an agent that reads the task first")
)

// wooNames are names of woocommerce-android: rare and common classes, an
// interface, members, top-level functions and Java classes.
const wooNames = "OrderDetailRepository,OrderDetailViewModel,SelectedSite,WCOrderStore,MultiLiveEvent,ResourceProvider," +
	"BaseUnitTest,ScopedViewModel,OrderDetailFragment,ProductDetailViewModel,CustomAmountCard,fetchOrderById,triggerEvent," +
	"AnalyticsTracker,CurrencyFormatter,SiteModel,AccountAction,WooError,WooResult,getOrderById,NetworkStatus," +
	"formatCurrency,WCProductModel,ProductType,CouponRepository,CardReaderManager,AppPrefsWrapper,WooPosHomeViewModel," +
	"PaymentsFlowTracker,OrderStatusTag,DateUtils,fetchProducts"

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

// declarations finds the first declaration of each name in the
// workspace's Kotlin files.
func declarations(dir string, want []string) map[string]decl {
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
	out := map[string]decl{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil || !slices.ContainsFunc(want, func(n string) bool { return bytes.Contains(b, []byte(n)) }) {
			continue
		}
		f := features.NewFile(protocol.DocumentURI("file://"+p), p, string(b), protocol.UTF16)
		for _, s := range features.WorkspaceSymbols(f) {
			name := s.Name[strings.LastIndexByte(s.Name, '.')+1:]
			if _, ok := out[name]; !ok && slices.Contains(want, name) {
				out[name] = decl{f.URI, s.Location.Range.Start}
			}
		}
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
	if *root == "" {
		return fmt.Errorf("-root is required")
	}
	dir, err := filepath.Abs(*root)
	if err != nil {
		return err
	}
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
	cache := filepath.Join(tmp, "cache")
	want := strings.Split(*names, ",")
	decls := declarations(dir, want)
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
							uses[n] = decl{l.URI, l.Range.Start}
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
			text := string(b)
			if err != nil || !strings.Contains(text, "\nclass "+name) {
				continue
			}
			n++
			pos := at
			changed := text + "\nprivate fun benchAgent() = 1\n"
			if i == 1 {
				changed = strings.Replace(text, "\nclass "+name, "\npublic class "+name, 1)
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

	fmt.Printf("kcls against text search on %s: %d names; %s/%s, %d CPUs. Times are p50 / p95.\n\n", filepath.Base(dir), len(want), runtime.GOOS, runtime.GOARCH, runtime.NumCPU())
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
