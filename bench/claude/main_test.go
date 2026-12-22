package main

import (
	"strings"
	"testing"
	"time"
)

func TestRead(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"system","subtype":"init","tools":["LSP"]}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Looking."},{"type":"tool_use","name":"LSP","input":{"operation":"workspaceSymbol","query":"A"}}]}}`,
		`{"type":"user","message":{"content":"grep"}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"cd x && rg -n A"}},{"type":"tool_use","name":"Bash","input":{"command":"ls storage"}},{"type":"tool_use","name":"Grep","input":{"pattern":"A"}}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"duration_ms":1500,"num_turns":3,"total_cost_usd":0.25,"usage":{"input_tokens":1,"cache_creation_input_tokens":20,"cache_read_input_tokens":300,"output_tokens":4000},"result":"Not Z.kt.\nFILES:\n- a/b/A.kt\n- C.kt"}`,
	}, "\n")
	var s session
	if err := s.read([]byte(transcript), []string{"A.kt", "B.kt"}); err != nil {
		t.Fatal(err)
	}
	if s.lsp != 1 || s.text != 2 || s.turns != 3 || s.tokens != 4321 || s.cost != 0.25 || s.time != 1500*time.Millisecond || s.score != 0.5 {
		t.Errorf("%+v", s)
	}
	if err := new(session).read([]byte(`{"type":"assistant"}`), nil); err == nil {
		t.Error("a transcript without a result is no error")
	}
}

func TestModelLine(t *testing.T) {
	for line, want := range map[string]bool{
		"kcls: 2026/01/02 engine: /w: gradle model, 35 modules":    true,
		"kcls: 2026/01/02 engine: /w: kcls.json model, 35 modules": true,
		"kcls: 2026/01/02 engine: imported /w in 3m: 35 modules":   true,
		"kcls: 2026/01/02 engine: /w: folder model, 1 modules":     false,
	} {
		if modelLine.MatchString(line) != want {
			t.Errorf("%s: %v", line, !want)
		}
	}
}
