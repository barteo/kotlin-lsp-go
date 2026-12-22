// Command claude compares Claude Code with and without the kcls plugin on
// questions about woocommerce-android:
//
//	go run ./bench/claude -root dir [-runs 3] [-model name] [-only 1,4]
//
// Each question asks for a list of files, so that an answer can be
// checked: its score is the F1 of the files it names, 1 if they are
// exactly the right ones. The prompts are the same in both arms and don't
// mention kcls. A run is a new Claude Code session in the workspace, which
// may read and search but not edit; user settings aren't loaded, so that
// an installed kcls plugin isn't in both arms. For each arm the command
// prints the medians of time, turns, tokens and cost, and how often the
// LSP tool and a text search were used.
//
// It uses the claude command as you are signed in to it, and so your
// usage: 48 sessions by default. Claude Code doesn't offer the LSP tool in
// its cloud sessions, so run this on your own machine. Before the first
// session it starts kcls once and waits for its import of the build, which
// it caches.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/barteo/kotlin-lsp-go/internal/jsonrpc"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

var (
	root  = flag.String("root", "", "a checkout of woocommerce-android")
	runs  = flag.Int("runs", 3, "sessions for each question and arm")
	model = flag.String("model", "", "the model to use (default: Claude Code's)")
	only  = flag.String("only", "", "ask only these questions, by number, separated by commas")
	out   = flag.String("out", "", "keep each session's transcript in this directory")
)

const instruction = " Answer from the code as it is now. Change nothing. End with a list of the file names only (like Foo.kt), one per line, after a line that says FILES:"

func main() {
	flag.Parse()
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "bench/claude:", err)
		os.Exit(1)
	}
}

// session is what one Claude Code session did.
type session struct {
	score      float64
	time       time.Duration
	turns      int
	tokens     int // read and written, those from the cache too
	cost       float64
	lsp, text  int // uses of the LSP tool and of a text search
	transcript []byte
}

func run() error {
	if *root == "" {
		return fmt.Errorf("-root is required")
	}
	dir, err := filepath.Abs(*root)
	if err != nil {
		return err
	}
	plugin, err := filepath.Abs("editors/claude-code")
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(plugin, ".lsp.json")); err != nil {
		return fmt.Errorf("run it in kotlin-lsp-go's root: %w", err)
	}
	for _, q := range questions {
		for _, f := range q.want {
			if !exists(dir, f) {
				return fmt.Errorf("%s has no %s: the answers are those of woocommerce-android %s", dir, f, commit)
			}
		}
	}
	tmp, err := os.MkdirTemp("", "bench-claude")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	bin := filepath.Join(tmp, "kcls")
	if out, err := exec.Command("go", "build", "-o", bin, "./cmd/kcls").CombinedOutput(); err != nil {
		return fmt.Errorf("building kcls: %v\n%s", err, out)
	}
	if err := importBuild(bin, dir); err != nil {
		return err
	}
	if *out != "" {
		if err := os.MkdirAll(*out, 0o755); err != nil {
			return err
		}
	}

	arms := []string{"without kcls", "with kcls"}
	all := map[string][]session{}
	fmt.Println("| question | arm | score | time | turns | tokens | cost | LSP | text searches |\n|---|---|---|---|---|---|---|---|---|")
	for i, q := range questions {
		if *only != "" && !slices.Contains(strings.Split(*only, ","), strconv.Itoa(i+1)) {
			continue
		}
		of := map[string][]session{}
		for r := range *runs {
			for _, arm := range arms { // in turns, as the service's speed varies
				s, err := ask(dir, tmp, plugin, arm == arms[1], q)
				if *out != "" && s != nil {
					name := fmt.Sprintf("%d-%s-%d.jsonl", i+1, strings.ReplaceAll(arm, " ", "-"), r+1)
					os.WriteFile(filepath.Join(*out, name), s.transcript, 0o644)
				}
				if err != nil {
					return fmt.Errorf("question %d, %s: %w", i+1, arm, err)
				}
				fmt.Fprintf(os.Stderr, "question %d, run %d, %s: score %.2f, %v, %d turns, LSP %d, text %d\n", i+1, r+1, arm, s.score, s.time.Round(time.Second), s.turns, s.lsp, s.text)
				of[arm] = append(of[arm], *s)
			}
		}
		for _, arm := range arms {
			row(strconv.Itoa(i+1), arm, of[arm])
			all[arm] = append(all[arm], of[arm]...)
		}
	}
	for _, arm := range arms {
		row("all", arm, all[arm])
	}
	fmt.Println()
	for i, q := range questions {
		fmt.Printf("%d. %s\n", i+1, q.ask)
	}
	return nil
}

// row prints the medians of sessions, and the mean of their scores.
func row(question, arm string, ss []session) {
	if len(ss) == 0 {
		return
	}
	mid := func(of func(session) float64) float64 {
		var xs []float64
		for _, s := range ss {
			xs = append(xs, of(s))
		}
		slices.Sort(xs)
		return (xs[(len(xs)-1)/2] + xs[len(xs)/2]) / 2
	}
	score := 0.0
	for _, s := range ss {
		score += s.score / float64(len(ss))
	}
	fmt.Printf("| %s | %s | %.2f | %.0f s | %.0f | %.0f | $%.2f | %.0f | %.0f |\n", question, arm, score,
		mid(func(s session) float64 { return s.time.Seconds() }),
		mid(func(s session) float64 { return float64(s.turns) }),
		mid(func(s session) float64 { return float64(s.tokens) }),
		mid(func(s session) float64 { return s.cost }),
		mid(func(s session) float64 { return float64(s.lsp) }),
		mid(func(s session) float64 { return float64(s.text) }))
}

// ask runs a session.
func ask(dir, path, plugin string, kcls bool, q question) (*session, error) {
	args := []string{"-p", q.ask + instruction, "--output-format", "stream-json", "--verbose", "--no-session-persistence",
		"--setting-sources", "project", "--strict-mcp-config",
		"--allowedTools", "Read,Grep,Glob,LSP,Bash(rg *),Bash(grep *),Bash(find *),Bash(ls *),Bash(cat *),Bash(head *),Bash(sed -n *),Bash(wc *),Bash(sort *),Bash(git grep *)",
		"--disallowedTools", "Edit,Write,NotebookEdit,WebFetch,WebSearch"}
	if *model != "" {
		args = append(args, "--model", *model)
	}
	if kcls {
		args = append(args, "--plugin-dir", plugin)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "claude", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+path+string(filepath.ListSeparator)+os.Getenv("PATH"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	s := &session{transcript: b}
	if err != nil {
		return s, fmt.Errorf("claude: %v\n%s", err, stderr.Bytes())
	}
	return s, s.read(b, q.want)
}

var (
	// modelLine is what kcls logs when it has the build's model; the
	// folder's is one to use during the import.
	modelLine = regexp.MustCompile(`engine: (imported .*|.*: (gradle|maven|kcls\.json) model, )`)

	searches = regexp.MustCompile(`\b(rg|grep|ag|ack)\b`)
	fileName = regexp.MustCompile(`\b\w+\.(kt|java)\b`)
)

// read takes a session's numbers from its transcript, in stream-json.
func (s *session) read(transcript []byte, want []string) error {
	done := false
	for _, line := range bytes.Split(transcript, []byte("\n")) {
		var e struct {
			Type    string
			Message struct{ Content json.RawMessage }
			Result  string
			IsError bool    `json:"is_error"`
			Ms      int64   `json:"duration_ms"`
			Turns   int     `json:"num_turns"`
			Cost    float64 `json:"total_cost_usd"`
			Usage   struct {
				In      int `json:"input_tokens"`
				Created int `json:"cache_creation_input_tokens"`
				Read    int `json:"cache_read_input_tokens"`
				Out     int `json:"output_tokens"`
			}
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		switch e.Type {
		case "assistant":
			var parts []struct {
				Type, Name string
				Input      struct{ Command string }
			}
			json.Unmarshal(e.Message.Content, &parts)
			for _, p := range parts {
				switch {
				case p.Type != "tool_use":
				case p.Name == "LSP":
					s.lsp++
				case p.Name == "Grep" || p.Name == "Bash" && searches.MatchString(p.Input.Command):
					s.text++
				}
			}
		case "result":
			if e.IsError {
				return fmt.Errorf("the session failed: %s", e.Result)
			}
			done = true
			s.time, s.turns, s.cost = time.Duration(e.Ms)*time.Millisecond, e.Turns, e.Cost
			s.tokens = e.Usage.In + e.Usage.Created + e.Usage.Read + e.Usage.Out
			s.score = score(e.Result, want)
		}
	}
	if !done {
		return fmt.Errorf("no result in the transcript")
	}
	return nil
}

// score returns the F1 of the files an answer lists after FILES:.
func score(answer string, want []string) float64 {
	if i := strings.LastIndex(answer, "FILES:"); i >= 0 {
		answer = answer[i:]
	}
	got := map[string]bool{}
	for _, f := range fileName.FindAllString(answer, -1) {
		got[f] = true
	}
	right := 0
	for _, f := range want {
		if got[f] {
			right++
		}
	}
	return 2 * float64(right) / float64(len(got)+len(want))
}

// exists reports whether a file of that name is under dir.
func exists(dir, name string) bool {
	found := false
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case found:
			return filepath.SkipAll
		case d.IsDir() && p != dir && (strings.HasPrefix(d.Name(), ".") || d.Name() == "build"):
			return filepath.SkipDir
		}
		found = d.Name() == name
		return nil
	})
	return found
}

// importBuild starts kcls on dir and waits until it has the build's model,
// which it imports the first time and caches. A session is too short for
// that.
func importBuild(bin, dir string) error {
	fmt.Fprintln(os.Stderr, "waiting for kcls to import the build; the first time runs Gradle")
	cmd := exec.Command(bin)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		return err
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Minute)
	defer stop()
	conn := jsonrpc.NewConn(stdout, stdin, func(context.Context, *jsonrpc.Conn, *jsonrpc.Request) (any, error) { return nil, nil }, nil)
	go conn.Run(ctx)
	uri := protocol.DocumentURI("file://" + dir)
	var res json.RawMessage
	if err := conn.Call(ctx, "initialize", map[string]any{"rootUri": uri, "capabilities": map[string]any{}}, &res); err != nil {
		return err
	}
	if err := conn.Notify("initialized", map[string]any{}); err != nil {
		return err
	}
	model := make(chan error, 1)
	go func() {
		for sc := bufio.NewScanner(stderr); sc.Scan(); {
			switch l := sc.Text(); {
			case strings.Contains(l, "engine: import of "):
				model <- fmt.Errorf("%s", l)
			case modelLine.MatchString(l):
				fmt.Fprintln(os.Stderr, l)
				model <- nil
			default:
				continue
			}
			io.Copy(io.Discard, stderr)
			return
		}
		model <- fmt.Errorf("kcls ended before it had the model")
	}()
	select {
	case err := <-model:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
