package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"github.com/barteo/kotlin-compiler-go/analysis"
	"github.com/barteo/kotlin-lsp-go/internal/engine"
	"github.com/barteo/kotlin-lsp-go/internal/features"
	"github.com/barteo/kotlin-lsp-go/internal/jsonrpc"
	"github.com/barteo/kotlin-lsp-go/internal/project"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// query is a command that answers one question about a project.
type query struct {
	name, args, help string
	// run prints the answer and reports whether there is one; for check,
	// whether there are no errors.
	run func(q *asker, ctx context.Context, args []string) (bool, error)
}

func queries() []query {
	return []query{
		{"symbols", "name", "where names like it are declared", (*asker).symbols},
		{"def", "target", "where it is declared", each((*asker).definition)},
		{"refs", "target", "the references to it in Kotlin files", each((*asker).references)},
		{"impl", "target", "a class's subclasses, a member's overrides", each((*asker).implementations)},
		{"callers", "target", "the calls of a function", each((*asker).callers)},
		{"callees", "target", "what a function calls", each((*asker).callees)},
		{"hover", "target", "its signature and documentation", each((*asker).hover)},
		{"check", "[file or directory...]", "errors and warnings, by default the whole project's", (*asker).check},
	}
}

func findQuery(name string) (query, bool) {
	for _, q := range queries() {
		if q.name == name {
			return q, true
		}
	}
	return query{}, false
}

func isQuery(name string) bool {
	_, ok := findQuery(name)
	return ok
}

func queryUsage(w io.Writer, name string) {
	for _, q := range queries() {
		fmt.Fprintf(w, "  %-38s %s\n", name+" "+q.name+" "+q.args, q.help)
	}
	fmt.Fprintf(w, `
A target is a name, qualified as far as it takes to tell it from others
(total, Cart.total, shop.Cart.total), or a place: file:line:column,
file:line:name for a name on that line, or file:line for what the line
declares. Answers are path:line:column: text, one per line.

With -daemon, or `+daemonEnv+`=1, a server that stays in memory answers, and
the next answers take less time. %[1]s daemon stop stops it.
`, name)
}

// Exit codes of a query, as grep's.
const (
	exitFound  = 0
	exitNone   = 1 // or, of check, errors
	exitFailed = 2
)

// Query runs the command cmd of the command name with args and returns
// the exit code: 0 with an answer, 1 without one, 2 if it failed. check
// exits with 1 if there are errors.
//
// It analyzes what the question needs in this process, or, with -daemon,
// asks the project's daemon (askDaemon), which keeps its analysis for the
// next question. If a Gradle or Maven build's model isn't cached, it
// first imports it, as the server does. What it can't look at, it says on
// stderr.
func Query(name, cmd string, args []string, version string, stdout, stderr io.Writer) int {
	def, _ := findQuery(cmd)
	flags := flag.NewFlagSet(name+" "+cmd, flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", "", "the project's `directory` (default: found from the working directory, or the target's file)")
	noImport := flags.Bool("no-import", false, "don't run Gradle or Maven if the project's model isn't cached")
	reimport := flags.Bool("reimport", false, "import the build again, as after a download failed")
	logFile := flags.String("log", "", "write logs to `file`; doesn't use the daemon")
	daemon, err := daemonDefault()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitFailed
	}
	flags.BoolVar(&daemon, "daemon", daemon, "ask a server that stays in memory for the next question, and start it if needed;\nthe default if "+daemonEnv+"=1")
	qu := question{Name: name, Cmd: cmd}
	if cmd == "check" {
		flags.BoolVar(&qu.NoWarn, "nowarn", false, "report errors only")
	}
	flags.Usage = func() {
		fmt.Fprintf(stderr, "usage: %s %s [flags] %s\n\n%s\n\n", name, cmd, def.args, def.help)
		flags.PrintDefaults()
		fmt.Fprintln(stderr)
		queryUsage(stderr, name)
	}
	// Flags may follow the arguments.
	var rest []string
	for left := args; ; {
		if err := flags.Parse(left); err != nil {
			if err == flag.ErrHelp {
				return exitFound
			}
			return exitFailed
		}
		if left = flags.Args(); len(left) == 0 {
			break
		}
		rest, left = append(rest, left[0]), left[1:]
	}
	if cmd != "check" && (len(rest) != 1 || rest[0] == "") {
		flags.Usage()
		return exitFailed
	}
	if *noImport && *reimport {
		fmt.Fprintf(stderr, "%s: -no-import and -reimport exclude each other\n", name)
		return exitFailed
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitFailed
	}

	qu.Args, qu.NoImport = rest, *noImport
	if qu.Cwd, err = os.Getwd(); err != nil {
		return fail(err)
	}
	// The engine doesn't follow links to the root, and compares paths.
	if qu.Cwd, err = filepath.EvalSymlinks(qu.Cwd); err != nil {
		return fail(err)
	}
	if qu.Root, err = qu.findRoot(*root); err != nil {
		return fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if daemon && *logFile == "" && !*reimport {
		if code, ok := askDaemon(ctx, qu, version, stdout, stderr); ok {
			return code
		}
	}

	opts := Options{Version: version, NoImport: *noImport, OneShot: true}
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fail(err)
		}
		defer f.Close()
		opts.Logf = log.New(f, "kcls: ", log.LstdFlags|log.Lmicroseconds).Printf
	}
	s, err := openHere(ctx, qu, *reimport, opts, stderr)
	if err != nil {
		return fail(err)
	}
	defer s.eng.Close()
	return qu.answer(ctx, s, stdout, stderr)
}

// question is what a command asks: its flags and arguments, and where.
// It goes to the daemon as it is.
type question struct {
	Name     string // the program's, for messages
	Cmd      string
	Args     []string
	Cwd      string // the working directory, which paths are relative to, without links
	Root     string // the project's directory, without links
	NoImport bool
	NoWarn   bool
}

// answer prints the server's answer and returns the exit code.
func (qu question) answer(ctx context.Context, s *Server, stdout, stderr io.Writer) int {
	q := &asker{s: s, stdout: stdout, stderr: stderr, name: qu.Name, cwd: qu.Cwd, noWarn: qu.NoWarn, skipped: map[string]bool{}}
	def, ok := findQuery(qu.Cmd)
	if !ok {
		fmt.Fprintf(stderr, "%s: no command %s\n", qu.Name, qu.Cmd)
		return exitFailed
	}
	q.notes(qu.Root)
	ok, err := def.run(q, engine.WithSkipped(ctx, q.skip), qu.Args)
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "%s: %v\n", qu.Name, err)
		return exitFailed
	case len(q.skipped) > 0:
		return exitFailed // incomplete; skip said so
	case ok:
		return exitFound
	}
	return exitNone
}

// asker asks a server, for one question.
type asker struct {
	s              *Server
	name           string
	cwd            string
	stdout, stderr io.Writer
	noWarn         bool

	mu      sync.Mutex
	skipped map[string]bool // modules a search left out
}

func (q *asker) skip(module string, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.skipped[module] {
		q.skipped[module] = true
		fmt.Fprintf(q.stderr, "%s: the answer is incomplete: module %s couldn't be analyzed: %v\n", q.name, module, err)
	}
}

// findRoot returns the directory of the project at root, or, if root is
// empty, of the one that has the file the arguments name, or the working
// directory.
func (qu question) findRoot(root string) (string, error) {
	if root == "" {
		from := qu.Cwd
		if len(qu.Args) > 0 {
			path := qu.Args[0]
			if m := placeRE.FindStringSubmatch(path); m != nil {
				path = m[1]
			}
			if p, err := realPath(qu.Cwd, path); err == nil {
				from = p
			}
		}
		return project.FindRoot(from), nil
	}
	root, err := realPath(qu.Cwd, root)
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(root); err != nil {
		return "", err
	} else if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory", root)
	}
	return root, nil
}

// openProject starts a server of the project at root.
func openProject(ctx context.Context, root string, opts Options) (*Server, error) {
	if project.Detect(root) == project.ConfigFile {
		if _, err := project.LoadConfig(root); err != nil {
			return nil, err
		}
	}
	s := newServer(ctx, strings.NewReader(""), io.Discard, opts)
	uri := pathURI(root)
	snap := json.RawMessage(`{"snapToDeclaration": true}`)
	s.initialize(&protocol.InitializeParams{RootURI: &uri, InitializationOptions: snap})
	return s, nil
}

// openHere starts a server for one question in this process, and imports
// the project's build if it has to.
func openHere(ctx context.Context, qu question, reimport bool, opts Options, stderr io.Writer) (*Server, error) {
	s, err := openProject(ctx, qu.Root, opts)
	if err != nil {
		return nil, err
	}
	if reimport && !s.eng.Busy() {
		s.eng.Reimport()
	}
	if s.eng.Busy() {
		fmt.Fprintf(stderr, "%s: importing the build of %s, once until its build files change\n", qu.Name, qu.Root)
	}
	if err := s.eng.Imported(ctx); err != nil {
		s.eng.Close()
		msg, _, _ := strings.Cut(err.Error(), "\n\n* Try:") // Gradle's advice about its own flags
		return nil, fmt.Errorf("couldn't import the build of %s (-no-import does without it): %s", qu.Root, msg)
	}
	return s, nil
}

// notes says on stderr what the server doesn't know of the project at
// root.
func (q *asker) notes(root string) {
	if q.s.eng.Workspace(root).Source == "folder" {
		if project.Detect(root) != "folder" {
			fmt.Fprintf(q.stderr, "%s: the build of %s isn't imported, so its libraries are unknown\n", q.name, root)
		}
		if _, err := analysis.FindStdlib(); err != nil {
			fmt.Fprintf(q.stderr, "%s: no Kotlin standard library, so its names are unknown: set KOTLIN_HOME\n", q.name)
		}
	}
}

// path returns the absolute path of a file that exists, without links.
func (q *asker) path(p string) (string, error) { return realPath(q.cwd, p) }

// realPath returns the absolute path of the file at p, relative to cwd,
// without links. The file exists.
func realPath(cwd, p string) (string, error) {
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	return filepath.EvalSymlinks(p)
}

// show returns path as answers write it: relative to the working
// directory, if it is in there.
func (q *asker) show(path string) string {
	if rel, err := filepath.Rel(q.cwd, path); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return path
}

// ask sends the server a request, as a client does.
func (q *asker) ask(ctx context.Context, method string, params, result any) error {
	b, err := json.Marshal(params)
	if err != nil {
		return err
	}
	res, err := q.s.handle(ctx, q.s.conn, &jsonrpc.Request{ID: jsonrpc.IntID(1), Method: method, Params: b})
	if err != nil {
		var e *jsonrpc.Error
		if errors.As(err, &e) {
			return errors.New(e.Message)
		}
		return err
	}
	if b, err = json.Marshal(res); err != nil {
		return err
	}
	return json.Unmarshal(b, result)
}

// ---- targets ----

// target is a declaration or a use of one that a question is about.
type target struct {
	name   string // qualified, or the place given
	file   *features.File
	pos    protocol.Position
	symbol bool // found by its name: pos is its declaration
}

func (t target) at() protocol.TextDocumentPositionParams {
	return protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: t.file.URI}, Position: t.pos}
}

// placeRE matches file:line, file:line:column and file:line:name.
var placeRE = regexp.MustCompile(`^(.+?):([0-9]+)(?::([^:]*))?$`)

// each returns the run of a question about a target: about each of the
// declarations with the qualified name it gives, as overloads have.
func each(fn func(*asker, context.Context, target) (bool, error)) func(*asker, context.Context, []string) (bool, error) {
	return func(q *asker, ctx context.Context, args []string) (bool, error) {
		ts, err := q.targets(ctx, args[0])
		if err != nil {
			return false, err
		}
		found := false
		for _, t := range ts {
			if len(ts) > 1 {
				fmt.Fprintf(q.stdout, "# %s, declared at %s\n", t.name, q.place(t.file.URI, t.pos))
			}
			ok, err := fn(q, ctx, t)
			if err != nil {
				return false, err
			}
			found = found || ok
		}
		return found, nil
	}
}

func (q *asker) targets(ctx context.Context, arg string) ([]target, error) {
	if m := placeRE.FindStringSubmatch(arg); m != nil {
		t, err := q.placed(m[1], m[2], m[3])
		if err != nil {
			return nil, err
		}
		t.name = arg
		return []target{t}, nil
	}
	syms, err := q.s.eng.WorkspaceSymbols(ctx, arg)
	if err != nil {
		return nil, err
	}
	name := arg[strings.LastIndexByte(arg, '.')+1:]
	exact := slices.DeleteFunc(slices.Clone(syms), func(s protocol.SymbolInformation) bool {
		return s.Name[strings.LastIndexByte(s.Name, '.')+1:] != name
	})
	var names []string
	for _, s := range exact {
		if n := qualified(s.ContainerName, s.Name); !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	switch {
	case len(syms) == 0:
		return nil, fmt.Errorf("no declaration of %s", arg)
	case len(exact) == 0:
		return nil, fmt.Errorf("no declaration of %s; similar names:\n%s", arg, q.list(syms))
	case len(names) > 1:
		return nil, fmt.Errorf("%s is ambiguous: qualify it, or give its place:\n%s", arg, q.list(exact))
	}
	var ts []target
	for _, s := range exact {
		f, err := q.s.file(s.Location.URI)
		if err != nil {
			return nil, err
		}
		ts = append(ts, target{name: names[0], file: f, pos: s.Location.Range.Start, symbol: true})
	}
	return ts, nil
}

// placed returns the target at a line of a file, and there at a column,
// at a name, or, if at is empty, at the name the line declares.
func (q *asker) placed(file, line, at string) (target, error) {
	path, err := q.path(file)
	if err != nil {
		return target{}, err
	}
	f, err := q.s.file(pathURI(path))
	if err != nil {
		return target{}, err
	}
	text := f.Mapper.Text()
	n, err := strconv.Atoi(line)
	if err != nil || n < 1 || n > strings.Count(text, "\n")+1 {
		return target{}, fmt.Errorf("%s has no line %s", file, line)
	}
	start := f.Mapper.LineStart(n - 1)
	rest, _, _ := strings.Cut(text[start:], "\n")
	t := target{file: f, pos: protocol.Position{Line: uint32(n - 1)}}
	if at == "" {
		if p, ok := features.DeclarationOn(f, t.pos.Line); ok {
			t.pos = p
			return t, nil
		}
		return target{}, fmt.Errorf("%s:%s doesn't declare one name: add a column, or a name on the line", file, line)
	}
	if col, err := strconv.Atoi(at); err == nil {
		if col < 1 {
			return target{}, fmt.Errorf("%s: columns start at 1", file)
		}
		t.pos.Character = uint32(col - 1)
		return t, nil
	}
	loc := regexp.MustCompile(`(?:^|[^\pL\pN_])(` + regexp.QuoteMeta(at) + `)(?:$|[^\pL\pN_])`).FindStringSubmatchIndex(rest)
	if loc == nil {
		return target{}, fmt.Errorf("%s:%s doesn't have the name %s", file, line, at)
	}
	t.pos = f.Mapper.Position(start + loc[2])
	return t, nil
}

// kotlin returns an error for a target the questions that analyze its
// file can't be about: kc checks Kotlin sources only.
func (q *asker) kotlin(t target) error {
	path := t.file.Snapshot.Path()
	if strings.HasSuffix(path, ".kt") && !q.s.eng.IsLibrarySource(path) {
		return nil
	}
	if t.symbol {
		return fmt.Errorf("%s is declared in %s, not in the project's Kotlin sources: ask at a use of it in them, as file:line:name", t.name, q.show(path))
	}
	return fmt.Errorf("%s is not one of the project's Kotlin sources", q.show(path))
}

// none says that a question has no answer, on stderr.
func (q *asker) none(format string, args ...any) (bool, error) {
	fmt.Fprintf(q.stderr, q.name+": "+format+"\n", args...)
	return false, nil
}

// ---- the questions ----

func (q *asker) symbols(ctx context.Context, args []string) (bool, error) {
	syms, err := q.s.eng.WorkspaceSymbols(ctx, args[0])
	if err != nil {
		return false, err
	}
	if len(syms) == 0 {
		return q.none("no declaration like %s", args[0])
	}
	for _, s := range syms {
		fmt.Fprintln(q.stdout, q.symbol(s))
	}
	return true, nil
}

func (q *asker) definition(ctx context.Context, t target) (bool, error) {
	if t.symbol {
		q.locations([]protocol.Location{{URI: t.file.URI, Range: protocol.Range{Start: t.pos}}})
		return true, nil
	}
	if err := q.analyzed(ctx, t); err != nil {
		return false, err
	}
	var locs []protocol.Location
	if err := q.ask(ctx, "textDocument/definition", t.at(), &locs); err != nil {
		return false, err
	}
	if len(locs) == 0 {
		return q.none("no declaration found for %s: no name is there, or its library has no sources", t.name)
	}
	q.locations(locs)
	return true, nil
}

func (q *asker) references(ctx context.Context, t target) (bool, error) {
	if err := q.analyzed(ctx, t); err != nil {
		return false, err
	}
	var locs []protocol.Location
	if err := q.ask(ctx, "textDocument/references", protocol.ReferenceParams{TextDocumentPositionParams: t.at()}, &locs); err != nil {
		return false, err
	}
	if len(locs) == 0 {
		return q.none("no references to %s in Kotlin files", t.name)
	}
	q.locations(locs)
	return true, nil
}

func (q *asker) implementations(ctx context.Context, t target) (bool, error) {
	if err := q.analyzed(ctx, t); err != nil {
		return false, err
	}
	var locs []protocol.Location
	if err := q.ask(ctx, "textDocument/implementation", t.at(), &locs); err != nil {
		return false, err
	}
	if len(locs) == 0 {
		return q.none("no implementations of %s in Kotlin files", t.name)
	}
	q.locations(locs)
	return true, nil
}

func (q *asker) hover(ctx context.Context, t target) (bool, error) {
	if err := q.analyzed(ctx, t); err != nil {
		return false, err
	}
	var h *protocol.Hover
	if err := q.ask(ctx, "textDocument/hover", t.at(), &h); err != nil {
		return false, err
	}
	if h == nil || h.Contents.Value == "" {
		return q.none("nothing known about %s", t.name)
	}
	fmt.Fprintln(q.stdout, strings.TrimRight(h.Contents.Value, "\n"))
	return true, nil
}

// function returns the call hierarchy item of a target.
func (q *asker) function(ctx context.Context, t target) (protocol.HierarchyItem, error) {
	if err := q.analyzed(ctx, t); err != nil {
		return protocol.HierarchyItem{}, err
	}
	var items []protocol.HierarchyItem
	if err := q.ask(ctx, "textDocument/prepareCallHierarchy", t.at(), &items); err != nil {
		return protocol.HierarchyItem{}, err
	}
	if len(items) == 0 {
		return protocol.HierarchyItem{}, fmt.Errorf("%s is not a function: ask for its refs", t.name)
	}
	return items[0], nil
}

func (q *asker) callers(ctx context.Context, t target) (bool, error) {
	it, err := q.function(ctx, t)
	if err != nil {
		return false, err
	}
	var calls []protocol.CallHierarchyIncomingCall
	if err := q.ask(ctx, "callHierarchy/incomingCalls", protocol.HierarchyItemParams{Item: it}, &calls); err != nil {
		return false, err
	}
	if len(calls) == 0 {
		return q.none("no calls of %s in Kotlin files", t.name)
	}
	for _, c := range calls {
		for _, r := range c.FromRanges {
			fmt.Fprintf(q.stdout, "%s: in %s: %s\n", q.place(c.From.URI, r.Start), qualified(c.From.Detail, c.From.Name), q.line(c.From.URI, r.Start.Line))
		}
	}
	return true, nil
}

func (q *asker) callees(ctx context.Context, t target) (bool, error) {
	it, err := q.function(ctx, t)
	if err != nil {
		return false, err
	}
	var calls []protocol.CallHierarchyOutgoingCall
	if err := q.ask(ctx, "callHierarchy/outgoingCalls", protocol.HierarchyItemParams{Item: it}, &calls); err != nil {
		return false, err
	}
	if len(calls) == 0 {
		return q.none("%s calls nothing whose declaration is found", t.name)
	}
	seen := map[string]bool{}
	for _, c := range calls {
		// Overloads found at one place in a library's sources are one line.
		s := q.place(c.To.URI, c.To.SelectionRange.Start) + ": " + qualified(c.To.Detail, c.To.Name)
		if !seen[s] {
			seen[s] = true
			fmt.Fprintln(q.stdout, s)
		}
	}
	return true, nil
}

// analyzed returns an error if a target's file can't be analyzed. The
// server answers some requests on such a file with nothing.
func (q *asker) analyzed(ctx context.Context, t target) error {
	if err := q.kotlin(t); err != nil {
		return err
	}
	if _, err := q.s.factsOf(ctx, t.file); err != nil {
		return fmt.Errorf("analysis of %s: %w", q.show(t.file.Snapshot.Path()), err)
	}
	return nil
}

func (q *asker) check(ctx context.Context, args []string) (bool, error) {
	mods := q.s.eng.Sources()
	if len(args) > 0 {
		var err error
		if mods, err = q.only(mods, args); err != nil {
			return false, err
		}
	}
	files, nErr, nWarn := 0, 0, 0
	seen := map[string]bool{}
	for _, paths := range mods {
		paths = slices.DeleteFunc(slices.Clone(paths), func(p string) bool { return !strings.HasSuffix(p, ".kt") || seen[p] })
		if len(paths) == 0 {
			continue
		}
		a, err := q.s.eng.Check(ctx, paths)
		if err != nil {
			return false, fmt.Errorf("analysis of %s: %w", q.show(paths[0]), err)
		}
		for _, p := range paths {
			seen[p] = true
			f := a.File(p)
			if f == nil {
				return false, fmt.Errorf("%s wasn't analyzed: did it change meanwhile?", q.show(p))
			}
			diags := q.s.diagnosticsOf(a, f)
			files++
			slices.SortStableFunc(diags, func(a, b protocol.Diagnostic) int { return byPosition(a.Range.Start, b.Range.Start) })
			for _, d := range diags {
				kind := "info"
				switch d.Severity {
				case protocol.SeverityError:
					kind = "error"
					nErr++
				case protocol.SeverityWarning:
					kind = "warning"
					nWarn++
				case protocol.SeverityHint:
					continue
				}
				if q.noWarn && kind == "warning" {
					continue
				}
				code := ""
				if d.Code != "" {
					code = " [" + d.Code + "]"
				}
				fmt.Fprintf(q.stdout, "%s: %s: %s%s\n", q.place(f.URI, d.Range.Start), kind, d.Message, code)
			}
		}
	}
	if files == 0 {
		return false, errors.New("no Kotlin sources to check")
	}
	fmt.Fprintf(q.stderr, "%s: files checked: %d, errors: %d, warnings: %d\n", q.name, files, nErr, nWarn)
	return nErr == 0, nil
}

// only returns the modules' sources that args name or that are in the
// directories args name, and the files args name that are in no module.
func (q *asker) only(mods [][]string, args []string) ([][]string, error) {
	want := map[string]bool{}
	var dirs, alone []string
	for _, a := range args {
		p, err := q.path(a)
		if err != nil {
			return nil, err
		}
		fi, err := os.Stat(p)
		switch {
		case err != nil:
			return nil, err
		case fi.IsDir():
			dirs = append(dirs, p)
		case !strings.HasSuffix(p, ".kt"):
			return nil, fmt.Errorf("%s: not a Kotlin source", a)
		default:
			want[p] = true
			if !slices.ContainsFunc(mods, func(ps []string) bool { return slices.Contains(ps, p) }) {
				alone = append(alone, p)
			}
		}
	}
	var out [][]string
	for _, ps := range mods {
		out = append(out, slices.DeleteFunc(slices.Clone(ps), func(p string) bool {
			return !want[p] && !slices.ContainsFunc(dirs, func(d string) bool {
				rel, err := filepath.Rel(d, p)
				return err == nil && filepath.IsLocal(rel)
			})
		}))
	}
	for _, p := range alone {
		out = append(out, []string{p})
	}
	return out, nil
}

// ---- printing ----

// place returns path:line:column, both from 1, of a position.
func (q *asker) place(uri protocol.DocumentURI, pos protocol.Position) string {
	path, err := uriPath(uri)
	if err != nil {
		path = string(uri)
	}
	return fmt.Sprintf("%s:%d:%d", q.show(path), pos.Line+1, pos.Character+1)
}

// lineLimit bounds the characters of a source line an answer shows.
const lineLimit = 200

// line returns the text of a line, from 0, of a file.
func (q *asker) line(uri protocol.DocumentURI, line uint32) string {
	f, err := q.s.file(uri)
	if err != nil {
		return ""
	}
	s, _, _ := strings.Cut(f.Mapper.Text()[f.Mapper.LineStart(int(line)):], "\n")
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > lineLimit {
		s = string([]rune(s)[:lineLimit]) + "…"
	}
	return s
}

func byPosition(a, b protocol.Position) int {
	return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Character, b.Character))
}

// locations prints locations with their lines, by file and position.
func (q *asker) locations(locs []protocol.Location) {
	slices.SortFunc(locs, func(a, b protocol.Location) int {
		return cmp.Or(strings.Compare(string(a.URI), string(b.URI)), byPosition(a.Range.Start, b.Range.Start))
	})
	for _, l := range slices.Compact(locs) {
		fmt.Fprintf(q.stdout, "%s: %s\n", q.place(l.URI, l.Range.Start), q.line(l.URI, l.Range.Start.Line))
	}
}

// symbol returns the line for a declaration.
func (q *asker) symbol(s protocol.SymbolInformation) string {
	return fmt.Sprintf("%s: %s %s", q.place(s.Location.URI, s.Location.Range.Start), kindNames[s.Kind], qualified(s.ContainerName, s.Name))
}

// listLimit bounds the declarations an error lists.
const listLimit = 20

func (q *asker) list(syms []protocol.SymbolInformation) string {
	var b strings.Builder
	for i, s := range syms {
		if i == listLimit {
			fmt.Fprintf(&b, "  and more: %s symbols lists them\n", q.name)
			break
		}
		fmt.Fprintf(&b, "  %s\n", q.symbol(s))
	}
	return strings.TrimRight(b.String(), "\n")
}

func qualified(container, name string) string {
	if container == "" {
		return name
	}
	return container + "." + name
}

// kindNames names the kinds features.WorkspaceSymbols gives.
var kindNames = map[protocol.SymbolKind]string{
	protocol.SymbolClass: "class", protocol.SymbolInterface: "interface", protocol.SymbolEnum: "enum",
	protocol.SymbolObject: "object", protocol.SymbolFunction: "function", protocol.SymbolMethod: "method",
	protocol.SymbolProperty: "property", protocol.SymbolConstant: "constant", protocol.SymbolEnumMember: "entry",
	protocol.SymbolConstructor: "constructor",
}
