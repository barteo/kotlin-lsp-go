package model

import "testing"

func TestReady(t *testing.T) {
	for line, want := range map[string]bool{
		"kcls: 2026/01/02 engine: /w: gradle model, 35 modules":  true,
		"kcls: 2026/01/02 engine: imported /w in 3m: 35 modules": true,
		"kcls: 2026/01/02 engine: /w: folder model, 1 modules":   false,
	} {
		if ready.MatchString(line) != want {
			t.Errorf("%s: %v", line, !want)
		}
	}
}
