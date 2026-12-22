// Package model waits for kcls to import a workspace's build, so that a
// benchmark doesn't measure that.
package model

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/barteo/kotlin-lsp-go/internal/jsonrpc"
	"github.com/barteo/kotlin-lsp-go/internal/project"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// ready is what kcls logs when it has the build's model; the folder's is
// one to use during the import.
var ready = regexp.MustCompile(`engine: (imported .*|.*: (gradle|maven) model, )`)

// Wait starts the kcls bin on the workspace dir and waits until it has the
// model of its Gradle or Maven build, which it imports the first time and
// caches: in cache, or where it usually does if that is "". A workspace
// without a build needs no import, and it returns at once.
func Wait(bin, dir, cache string) error {
	if k := project.Detect(dir); k != "gradle" && k != "maven" {
		return nil
	}
	fmt.Fprintln(os.Stderr, "waiting for kcls to import the build; the first time runs Gradle or Maven")
	cmd := exec.Command(bin)
	if cache != "" {
		cmd.Env = append(os.Environ(), "KCLS_CACHE="+cache)
	}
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
			case ready.MatchString(l):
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
