//go:build linux || darwin

package server

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/barteo/kotlin-compiler-go/analysis"
)

// TestMain lets the test binary be the kcls that startDaemon runs.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "daemon" {
		os.Exit(Main("kcls", os.Args[1:], "test", os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// hereAndDaemon runs a test of commands that answer in their own process,
// and again with a daemon, whose answers have to be the same.
func hereAndDaemon(t *testing.T, test func(t *testing.T)) {
	t.Run("here", test)
	t.Run("daemon", func(t *testing.T) {
		useDaemon(t)
		test(t)
		if len(daemons(t)) == 0 {
			t.Error("no daemon answered")
		}
	})
}

// useDaemon makes the test's commands use daemons of its own, which are
// stopped at its end.
func useDaemon(t *testing.T) {
	t.Helper()
	// Not t.TempDir(), whose path may be too long for a socket's.
	dir, err := os.MkdirTemp("", "kd")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv(daemonEnv, "1")
	t.Cleanup(func() {
		for _, pid := range daemons(t) {
			syscall.Kill(pid, syscall.SIGTERM)
		}
		os.RemoveAll(dir)
	})
}

// daemons returns the process IDs of the daemons whose logs there are,
// running or not.
func daemons(t *testing.T) []int {
	t.Helper()
	logs, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "kcls", "*.log"))
	var pids []int
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		if m := regexp.MustCompile(`daemon (\d+) of `).FindSubmatch(b); m != nil {
			pid, _ := strconv.Atoi(string(m[1]))
			pids = append(pids, pid)
		}
	}
	return pids
}

// theDaemon returns the process ID of the only daemon.
func theDaemon(t *testing.T) int {
	t.Helper()
	pids := daemons(t)
	if len(pids) != 1 {
		t.Fatalf("%d daemons, want 1", len(pids))
	}
	return pids[0]
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
	}
	t.Fatalf("daemon %d still runs", pid)
}

// same asks the daemon and a new process, and returns the answer they
// have to agree on.
func same(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	code, out, errOut = ask(t, args...)
	wantCode, want, wantErr := ask(t, append(args, "-daemon=false")...)
	if code != wantCode || out != want || errOut != wantErr {
		t.Errorf("%v: the daemon answers %d\n%s%s--- a new process answers %d\n%s%s", args, code, out, errOut, wantCode, want, wantErr)
	}
	return code, out, errOut
}

func daemonProject(t *testing.T) (root string) {
	t.Helper()
	if _, err := analysis.FindStdlib(); err != nil {
		t.Skipf("no kotlin-stdlib.jar (set KOTLIN_HOME): %v", err)
	}
	root, _ = filepath.EvalSymlinks(t.TempDir())
	writeFiles(t, root, map[string]string{
		"kcls.json": `{"modules": [{"name": "m", "roots": ["src"], "noJdk": true}]}`,
		"src/A.kt":  "package p\n\nfun one() = 1\nsealed interface S\nclass S1 : S\n",
		"src/B.kt":  "package p\n\nval b = one()\nfun w(s: S): Int = when (s) { is S1 -> 1 }\n",
		"src/C.kt":  "package p\n\nclass C\n",
		"src/D.kt":  "package p\n\nclass D\n",
	})
	t.Setenv("KCLS_CACHE", t.TempDir())
	t.Chdir(root)
	useDaemon(t)
	return root
}

// TestDaemonFresh checks that the daemon answers right after a change as
// a new process does, and that it stays the same daemon.
func TestDaemonFresh(t *testing.T) {
	root := daemonProject(t)
	if code, out, _ := same(t, "refs", "one"); code != 0 || out != "src/B.kt:3:9: val b = one()\n" {
		t.Fatalf("refs one: %d, %q", code, out)
	}
	if code, _, errOut := same(t, "check"); code != 0 {
		t.Fatalf("check: %d, %s", code, errOut)
	}
	pid := theDaemon(t)
	all := func(step string) (refs, check string) {
		t.Helper()
		t.Log(step)
		_, refs, _ = same(t, "refs", "one")
		_, file, _ := same(t, "check", "src/B.kt")
		_, check, _ = same(t, "check")
		for l := range strings.Lines(file) {
			if !strings.Contains(check, l) {
				t.Errorf("%s: check src/B.kt has %q, check hasn't", step, l)
			}
		}
		return refs, check
	}

	writeFiles(t, root, map[string]string{"src/New.kt": "package p\n\nval n = one()\nclass S2 : S\n"})
	if refs, check := all("a new file"); !strings.Contains(refs, "src/New.kt:3:9") || !strings.Contains(check, "src/B.kt:4:20: error: ") {
		t.Errorf("after a new file:\n%s%s", refs, check)
	}
	writeFiles(t, root, map[string]string{"src/A.kt": "package p\n\n\nfun one() = \"1\"\nsealed interface S\nclass S1 : S\n", "src/B.kt": "package p\n\nval b: Int = one()\n"})
	if refs, check := all("edits"); !strings.Contains(refs, "src/B.kt:3:14") || !strings.Contains(check, "INITIALIZER_TYPE_MISMATCH") {
		t.Errorf("after edits:\n%s%s", refs, check)
	}
	if err := os.Remove(filepath.Join(root, "src/New.kt")); err != nil {
		t.Fatal(err)
	}
	if refs, _ := all("a deletion"); strings.Contains(refs, "New.kt") {
		t.Errorf("after a deletion:\n%s", refs)
	}

	// The project's model.
	writeFiles(t, root, map[string]string{
		"kcls.json":  `{"modules": [{"name": "m", "roots": ["src", "more"], "noJdk": true}]}`,
		"more/E.kt":  "package p\n\nval e = one()\n",
		"src/New.kt": "package p\n\nval n = one()\n",
	})
	if refs, _ := all("a new model"); !strings.Contains(refs, "more/E.kt:3:9") {
		t.Errorf("after the model changed:\n%s", refs)
	}
	writeFiles(t, root, map[string]string{"kcls.json": "{"})
	if code, _, errOut := same(t, "refs", "one"); code != 2 || !strings.Contains(errOut, "kcls.json") {
		t.Errorf("broken model: %d, %q", code, errOut)
	}

	// A class path whose jar isn't there yet.
	writeFiles(t, root, map[string]string{"kcls.json": `{"modules": [{"name": "m", "roots": ["src"], "noJdk": true, "stdlib": false, "classPath": ["lib.jar"]}]}`,
		"src/L.kt": "package p\n\nval l = listOf(1)\n"})
	if _, check := all("no jar"); !strings.Contains(check, "listOf") {
		t.Errorf("without the jar:\n%s", check)
	}
	stdlib, _ := analysis.FindStdlib()
	jar, err := os.ReadFile(stdlib)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "lib.jar"), jar, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, check := all("a jar"); strings.Contains(check, "listOf") {
		t.Errorf("with the jar:\n%s", check)
	}

	if now := theDaemon(t); now != pid {
		t.Errorf("daemon %d became %d", pid, now)
	}
}

// TestDaemonImport checks that a command runs the build itself, for the
// daemon to use the model.
func TestDaemonImport(t *testing.T) {
	root := daemonProject(t)
	os.Remove(filepath.Join(root, "kcls.json"))
	writeFiles(t, root, map[string]string{
		"settings.gradle.kts": "",
		"gradlew":             "#!/bin/sh\necho \"$SAY\" >&2\nexit 1\n",
	})
	if err := os.Chmod(filepath.Join(root, "gradlew"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The build sees each command's environment, not the daemon's.
	for _, say := range []string{"first", "second"} {
		t.Setenv("SAY", say)
		if code, _, errOut := ask(t, "refs", "one"); code != 2 || !strings.Contains(errOut, "importing the build") || !strings.Contains(errOut, say) {
			t.Errorf("failed import: %d, %q", code, errOut)
		}
	}
	if code, out, _ := same(t, "refs", "-no-import", "one"); code != 0 || out != "src/B.kt:3:9: val b = one()\n" {
		t.Errorf("-no-import: %d, %q", code, out)
	}
}

// TestDaemonLife checks how daemons start, make room and stop.
func TestDaemonLife(t *testing.T) {
	root := daemonProject(t)
	const want = "src/B.kt:3:9: val b = one()\n"
	refs := func(what string) {
		t.Helper()
		if code, out, errOut := ask(t, "refs", "one"); code != 0 || out != want || errOut != "" {
			t.Errorf("%s: %d, %q, %q", what, code, out, errOut)
		}
	}
	if code, _, _ := ask(t, "daemon", "stop"); code != 1 {
		t.Errorf("stop without a daemon: %d", code)
	}

	// Commands that start at once share one.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { refs("one of many") })
	}
	wg.Wait()
	first := theDaemon(t)

	// One that was killed is started again.
	syscall.Kill(first, syscall.SIGKILL)
	waitGone(t, first)
	refs("after a kill")
	second := theDaemon(t)
	if second == first {
		t.Error("the log has the killed daemon")
	}

	// Another version replaces it.
	var o, e bytes.Buffer
	if code := Main("kcls", []string{"refs", "one"}, "test2", nil, &o, &e); code != 0 || o.String() != want || e.Len() > 0 {
		t.Errorf("another version: %d, %q, %q", code, o.String(), e.String())
	}
	waitGone(t, second)
	third := theDaemon(t)

	if code, out, errOut := ask(t, "daemon", "stop"); code != 0 || out != "stopped the daemon of "+root+"\n" {
		t.Errorf("stop: %d, %q, %q", code, out, errOut)
	}
	waitGone(t, third)

	// It exits by itself.
	done := make(chan int, 1)
	go func() { done <- Main("kcls", []string{"daemon", "run", "-idle", "50ms"}, "test", nil, &o, &e) }()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("idle daemon: %d, %s", code, e.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("an idle daemon doesn't exit")
	}

	// Without a directory of its own, the command answers itself.
	dir := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "kcls")
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := ask(t, "refs", "one"); code != 0 || out != want || !strings.Contains(errOut, "answering without the daemon: "+dir+" isn't") {
		t.Errorf("open directory: %d, %q, %q", code, out, errOut)
	}
	t.Setenv(daemonEnv, "maybe")
	if code, _, errOut := ask(t, "refs", "one"); code != 2 || !strings.Contains(errOut, "KCLS_DAEMON=maybe") {
		t.Errorf("bad %s: %d, %q", daemonEnv, code, errOut)
	}
}

// TestRecorder checks that an answer keeps the order of what is printed.
func TestRecorder(t *testing.T) {
	var r recorder
	out, errOut := recorderStream{&r, false}, recorderStream{&r, true}
	fmt.Fprint(out, "a")
	fmt.Fprint(out, "b")
	fmt.Fprint(errOut, "c")
	fmt.Fprint(out, "d")
	want := []chunk{{false, []byte("ab")}, {true, []byte("c")}, {false, []byte("d")}}
	if !reflect.DeepEqual(r.chunks, want) {
		t.Errorf("%v, want %v", r.chunks, want)
	}
}
