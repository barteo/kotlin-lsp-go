package server

import (
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/barteo/kotlin-compiler-go/analysis"
	"github.com/barteo/kotlin-lsp-go/internal/project"
)

// A daemon answers the commands' questions (Query) about one project in a
// process of its own, which keeps the project's analysis in memory for
// the next one. A command with -daemon starts it if none runs, and falls
// back to answering in its own process whenever the daemon can't, so the
// daemon only ever changes how long an answer takes.
//
// It answers as a new process would. Before each question it lists the
// sources again and reads those that changed, and it opens the project
// anew if its model or class path changed (daemon.acquire). It never runs
// a build: a question that needs an import is declined, and the command
// imports, in the user's environment and terminal.
//
// A command and the daemon talk over a Unix socket in a directory only
// the user can enter (runtimeDir): one request, then two replies, that
// the daemon has the question and the answer.

// daemonEnv is the environment variable that makes -daemon the default.
const daemonEnv = "KCLS_DAEMON"

// daemonIdle is how long a daemon waits for the next question before it
// exits.
const daemonIdle = 30 * time.Minute

// daemonStart is how long a command waits for a daemon to start.
const daemonStart = 5 * time.Second

func daemonDefault() (bool, error) {
	v := os.Getenv(daemonEnv)
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s=%s: want 1 or 0", daemonEnv, v)
	}
	return b, nil
}

// daemonRequest is what a command sends.
type daemonRequest struct {
	// Identity says which daemon the command wants (daemonIdentity);
	// another one makes room for it.
	Identity string
	Question question
	// Stop asks the daemon to exit, instead of a question.
	Stop bool
}

// daemonReply is what the daemon answers. The first says Accepted, Stopped
// or neither, if the daemon has another identity and exits; the second,
// to a question, has the answer or Declined.
type daemonReply struct {
	Accepted bool
	Stopped  bool

	Declined string // why the command has to answer itself
	Code     int
	Output   []chunk
}

// chunk is something a command prints. The output's chunks are in order,
// so that stdout and stderr interleave as they do without the daemon.
type chunk struct {
	Stderr bool
	Text   []byte
}

// recorder collects the chunks of an answer.
type recorder struct {
	mu     sync.Mutex
	chunks []chunk
}

type recorderStream struct {
	r      *recorder
	stderr bool
}

func (w recorderStream) Write(p []byte) (int, error) {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	if n := len(w.r.chunks); n > 0 && w.r.chunks[n-1].Stderr == w.stderr {
		w.r.chunks[n-1].Text = append(w.r.chunks[n-1].Text, p...)
	} else {
		w.r.chunks = append(w.r.chunks, chunk{w.stderr, append([]byte(nil), p...)})
	}
	return len(p), nil
}

// daemonFiles are the files of the daemon of the project at a root.
type daemonFiles struct {
	socket string
	lock   string // held while the daemon listens
	log    string
}

func daemonFilesOf(root string) (daemonFiles, error) {
	dir, err := runtimeDir()
	if err != nil {
		return daemonFiles{}, err
	}
	h := sha256.Sum256([]byte(root))
	base := filepath.Join(dir, hex.EncodeToString(h[:8]))
	return daemonFiles{socket: base + ".sock", lock: base + ".lock", log: base + ".log"}, nil
}

// daemonIdentity returns a hash of what an answer depends on besides the
// project: this binary, and the caches, standard library and JDK that the
// environment names.
func daemonIdentity(exe, version string) string {
	h := sha256.New()
	file := func(path string) {
		fmt.Fprintf(h, "%s\x00", path)
		if fi, err := os.Stat(path); err == nil {
			fmt.Fprintf(h, "%d\x00%d\x00", fi.Size(), fi.ModTime().UnixNano())
		}
	}
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00", version, absolute(project.CacheDir()), project.FindJDK())
	file(exe)
	stdlib, _ := analysis.FindStdlib()
	file(stdlib)
	return hex.EncodeToString(h.Sum(nil))
}

func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// ---- the command's side ----

// askDaemon has the project's daemon answer a question, and prints the
// answer. It returns false if this process has to answer.
func askDaemon(ctx context.Context, qu question, version string, stdout, stderr io.Writer) (code int, ok bool) {
	r, err := callDaemon(ctx, qu, version)
	switch {
	case ctx.Err() != nil:
		fmt.Fprintf(stderr, "%s: %v\n", qu.Name, ctx.Err())
		return exitFailed, true
	case err != nil:
		fmt.Fprintf(stderr, "%s: answering without the daemon: %v\n", qu.Name, err)
		return 0, false
	case r.Declined != "":
		return 0, false // an import, which says so itself
	}
	for _, c := range r.Output {
		w := stdout
		if c.Stderr {
			w = stderr
		}
		w.Write(c.Text)
	}
	return r.Code, true
}

// callDaemon sends a question to the project's daemon, which it starts if
// none runs, or if the one that does has another identity.
func callDaemon(ctx context.Context, qu question, version string) (*daemonReply, error) {
	files, err := daemonFilesOf(qu.Root)
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	req := daemonRequest{Identity: daemonIdentity(exe, version), Question: qu}
	for try := 1; ; try++ {
		conn, err := net.Dial("unix", files.socket)
		if err != nil {
			if conn, err = startDaemon(ctx, files, exe, qu.Root, req.Identity); err != nil {
				return nil, err
			}
		}
		r, accepted, err := exchange(ctx, conn, req)
		if accepted {
			if err != nil {
				return nil, fmt.Errorf("it failed (see %s): %w", files.log, err)
			}
			return r, nil
		}
		// It was exiting, or makes room for ours.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if try == 2 {
			return nil, errors.New("it exits (does a command with another kcls or environment use it?)")
		}
	}
}

// exchange sends a request on conn and returns the last reply. accepted
// reports whether the daemon took the question on, or stopped.
func exchange(ctx context.Context, conn net.Conn, req daemonRequest) (r *daemonReply, accepted bool, err error) {
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if err := gob.NewEncoder(conn).Encode(req); err != nil {
		return nil, false, err
	}
	dec := gob.NewDecoder(conn)
	var first, last daemonReply
	if err := dec.Decode(&first); err != nil {
		return nil, false, err
	}
	if first.Stopped || !first.Accepted {
		return &first, first.Stopped, nil
	}
	if err := dec.Decode(&last); err != nil {
		return nil, true, err
	}
	return &last, true, nil
}

// startDaemon starts a daemon and returns a connection to it, or to one
// that another command started meanwhile.
func startDaemon(ctx context.Context, files daemonFiles, exe, root, identity string) (net.Conn, error) {
	// What it can't log itself, as a panic, goes to its log too.
	out, err := os.OpenFile(files.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer out.Close()
	cmd := exec.Command(exe, "daemon", "run", "-root", root, "-identity", identity)
	cmd.Dir = filepath.Dir(files.socket) // not one the user may want to remove
	cmd.Env = daemonEnviron()
	cmd.Stdout, cmd.Stderr = out, out
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	timeout := time.After(daemonStart)
	for {
		if conn, err := net.Dial("unix", files.socket); err == nil {
			return conn, nil
		}
		select {
		case err := <-exited:
			if err != nil {
				return nil, fmt.Errorf("it didn't start: %s", lastLine(files.log, err))
			}
			exited = nil // another one runs, or is about to
		case <-time.After(5 * time.Millisecond):
		case <-timeout:
			return nil, fmt.Errorf("it didn't start in %v (see %s)", daemonStart, files.log)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// daemonEnviron returns the environment of a daemon, which has another
// working directory: the paths in it that kcls reads are absolute.
func daemonEnviron() []string {
	env := os.Environ()
	for _, k := range []string{"KCLS_CACHE", "KOTLIN_HOME", "JAVA_HOME"} {
		if v := os.Getenv(k); v != "" && !filepath.IsAbs(v) {
			env = append(env, k+"="+absolute(v))
		}
	}
	return env
}

func lastLine(path string, err error) string {
	b, _ := os.ReadFile(path)
	s := strings.TrimSpace(string(b))
	if s == "" {
		return err.Error()
	}
	return s[strings.LastIndexByte(s, '\n')+1:]
}

// ---- kcls daemon ----

// Daemon runs the command name daemon with args and returns the exit
// code. "stop" stops a project's daemon; "run" is the daemon, as
// startDaemon starts it.
func Daemon(name string, args []string, version string, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintf(stderr, "usage: %s daemon stop [-root directory]\n\nStops the server that answers commands with -daemon about the project.\nIt starts with the first such command, and stops by itself after %v\nwithout one.\n", name, daemonIdle)
		return exitFailed
	}
	if len(args) == 0 || args[0] != "stop" && args[0] != "run" {
		return usage()
	}
	flags := flag.NewFlagSet(name+" daemon "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", "", "the project's `directory` (default: found from the working directory)")
	var identity string
	idle := daemonIdle
	if args[0] == "run" {
		flags.StringVar(&identity, "identity", "", "the daemon's identity")
		flags.DurationVar(&idle, "idle", idle, "exit after this long without a question")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if err == flag.ErrHelp {
			return exitFound
		}
		return exitFailed
	}
	if flags.NArg() > 0 {
		return usage()
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitFailed
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fail(err)
	}
	if cwd, err = filepath.EvalSymlinks(cwd); err != nil {
		return fail(err)
	}
	dir, err := question{Cwd: cwd}.findRoot(*root)
	if err != nil {
		return fail(err)
	}
	files, err := daemonFilesOf(dir)
	if err != nil {
		return fail(err)
	}
	if args[0] == "run" {
		if err := runDaemon(files, dir, identity, version, idle, stderr); err != nil {
			return fail(err)
		}
		return 0
	}
	conn, err := net.Dial("unix", files.socket)
	if err != nil {
		fmt.Fprintf(stderr, "%s: no daemon of %s is running\n", name, dir)
		return exitNone
	}
	if _, stopped, err := exchange(context.Background(), conn, daemonRequest{Stop: true}); err != nil {
		return fail(err)
	} else if !stopped {
		return fail(errors.New("the daemon didn't stop"))
	}
	fmt.Fprintf(stdout, "stopped the daemon of %s\n", dir)
	return exitFound
}

// daemon is a running daemon.
type daemon struct {
	root     string
	identity string
	version  string
	idle     time.Duration
	logf     func(string, ...any)
	ctx      context.Context // cancelled by a signal
	ln       net.Listener
	unlock   func()

	close sync.Once
	conns sync.WaitGroup

	mu     sync.Mutex
	active int         // connections
	timer  *time.Timer // runs while there are none

	openMu sync.Mutex
	cur    *openedProject // nil for none
}

// openedProject is a server of the project as it was when it was opened,
// but for its sources. openMu guards it.
type openedProject struct {
	s                *Server
	model, classPath string // the keys of what it was opened with
	stale            bool   // the build's model isn't current
	users            int    // the questions being answered, and one while it is the daemon's current
	warm             sync.Once
}

// runDaemon serves the project at root until it is told to stop or no
// command asks anything for idle. If the project has a daemon, it returns
// at once.
func runDaemon(files daemonFiles, root, identity, version string, idle time.Duration, stderr io.Writer) error {
	unlock, err := lockFile(files.lock)
	for end := time.Now().Add(time.Second); err == nil && unlock == nil; unlock, err = lockFile(files.lock) {
		// Another one runs, or starts, or exits, which gives up the lock
		// soon. Waiting for one that runs would take its place later, when
		// it may have made room for a daemon of another identity.
		if conn, err := net.Dial("unix", files.socket); err == nil {
			conn.Close()
			return nil
		}
		if time.Now().After(end) {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err != nil {
		return err
	}
	defer unlock()
	os.Truncate(files.log, 0) // the last daemon's
	os.Remove(files.socket)   // left by one that was killed
	ln, err := net.Listen("unix", files.socket)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := log.New(stderr, "kcls: ", log.LstdFlags|log.Lmicroseconds)
	d := &daemon{root: root, identity: identity, version: version, idle: idle, logf: logger.Printf, ctx: ctx, ln: ln, unlock: unlock}
	d.logf("daemon %d of %s", os.Getpid(), root)
	d.serve()
	d.logf("daemon exits")
	return nil
}

func (d *daemon) serve() {
	defer context.AfterFunc(d.ctx, d.shutdown)()
	d.timer = time.AfterFunc(d.idle, d.expire)
	for {
		conn, err := d.ln.Accept()
		if err != nil {
			break // shut down
		}
		d.mu.Lock()
		d.active++
		d.timer.Stop()
		d.mu.Unlock()
		d.conns.Go(func() {
			d.handle(conn)
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.active--; d.active == 0 {
				d.timer.Reset(d.idle)
			}
		})
	}
	d.shutdown()
	d.conns.Wait()
	d.openMu.Lock()
	defer d.openMu.Unlock()
	d.forget()
}

// expire exits a daemon that nobody asks.
func (d *daemon) expire() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active == 0 {
		d.logf("no question for %v", d.idle)
		d.shutdown()
	}
}

// shutdown makes room for another daemon at once. The questions being
// answered still are.
func (d *daemon) shutdown() {
	d.close.Do(func() {
		d.ln.Close() // removes the socket, which is ours while we have the lock
		d.unlock()
	})
}

func (d *daemon) handle(conn net.Conn) {
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var req daemonRequest
	if err := gob.NewDecoder(conn).Decode(&req); err != nil {
		if err != io.EOF { // else one that looked whether we run
			d.logf("request: %v", err)
		}
		return
	}
	conn.SetReadDeadline(time.Time{})
	enc := gob.NewEncoder(conn)
	switch {
	case req.Stop:
		d.logf("told to stop")
		d.shutdown()
		enc.Encode(daemonReply{Stopped: true})
		return
	case req.Identity != d.identity:
		d.logf("a command wants another daemon")
		d.shutdown()
		enc.Encode(daemonReply{})
		return
	}
	if err := enc.Encode(daemonReply{Accepted: true}); err != nil {
		return
	}
	// The command sends nothing more: a read ends when it is gone.
	ctx, cancel := context.WithCancel(d.ctx)
	defer cancel()
	go func() {
		conn.Read(make([]byte, 1))
		cancel()
	}()
	start := time.Now()
	r := d.answer(ctx, req.Question)
	d.logf("%s %q: %v", req.Question.Cmd, req.Question.Args, time.Since(start).Round(time.Microsecond))
	if ctx.Err() != nil {
		return // the answer may be cut short
	}
	if err := enc.Encode(r); err != nil {
		d.logf("reply: %v", err)
	}
}

// answer answers a question as Query does without a daemon.
func (d *daemon) answer(ctx context.Context, qu question) daemonReply {
	if qu.Root != d.root {
		return daemonReply{Declined: "another project"}
	}
	var out recorder
	stdout, stderr := recorderStream{&out, false}, recorderStream{&out, true}
	p, err := d.acquire()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", qu.Name, err)
		return daemonReply{Code: exitFailed, Output: out.chunks}
	}
	defer d.release(p)
	if p.stale && !qu.NoImport {
		return daemonReply{Declined: "the build has to be imported"}
	}
	code := qu.answer(ctx, p.s, stdout, stderr)
	// Whoever asks once asks again: get ready, but not before the first
	// answer, which it would compete with.
	p.warm.Do(p.s.eng.Warm)
	out.mu.Lock()
	defer out.mu.Unlock()
	return daemonReply{Code: code, Output: out.chunks}
}

// acquire returns the project, opened anew if it isn't what it was, for a
// question. The caller releases it.
func (d *daemon) acquire() (*openedProject, error) {
	d.openMu.Lock()
	defer d.openMu.Unlock()
	model := project.ModelKey(d.root, "")
	if p := d.cur; p != nil {
		if p.model == model && !p.s.eng.Broken() && p.classPath == p.s.eng.ClassPathKey() {
			p.s.eng.Relist()
			p.users++
			return p, nil
		}
		d.logf("the project's model or class path changed")
		d.forget()
	}
	// The keys are made before what they are of is read: a change
	// meanwhile makes the next question open the project again.
	_, stale, err := project.Load(d.root, "")
	if err != nil {
		return nil, err
	}
	s, err := openProject(d.ctx, d.root, Options{Version: d.version, NoImport: true, Logf: d.logf})
	if err != nil {
		return nil, err
	}
	d.cur = &openedProject{s: s, model: model, classPath: s.eng.ClassPathKey(), stale: stale, users: 2}
	return d.cur, nil
}

// release ends a use of p, and closes it after the last.
func (d *daemon) release(p *openedProject) {
	d.openMu.Lock()
	defer d.openMu.Unlock()
	d.leave(p)
}

// forget makes the daemon open the project anew for the next question.
// The caller holds d.openMu.
func (d *daemon) forget() {
	if p := d.cur; p != nil {
		d.cur = nil
		d.leave(p)
	}
}

func (d *daemon) leave(p *openedProject) {
	if p.users--; p.users == 0 {
		p.s.eng.Close()
	}
}
