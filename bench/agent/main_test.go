package main

import (
	"fmt"
	"slices"
	"testing"
)

func TestPick(t *testing.T) {
	if got := pick(map[string]decl{"once": {}}, map[string]int{"once": 1}); got != nil {
		t.Errorf("names in one file only: %v", got)
	}
	decls, in := map[string]decl{}, map[string]int{}
	for i := range 1000 {
		n := fmt.Sprintf("name%d", i)
		decls[n], in[n] = decl{}, 2+i
	}
	got := pick(decls, in)
	if len(got) != nNames || !slices.Contains(got, "name999") || !slices.Contains(got, "name0") {
		t.Errorf("%v: want %d names with the most and the least common", got, nNames)
	}
	if slices.Sort(got); len(slices.Compact(got)) != nNames {
		t.Errorf("%v has a name twice", got)
	}
	if few := pick(map[string]decl{"a": {}, "b": {}}, map[string]int{"a": 2, "b": 3}); len(few) != 2 {
		t.Errorf("of two names: %v", few)
	}
}

func TestTopLevel(t *testing.T) {
	text := "package p\nclass AB\nclass A(val f: Int) {\n    fun f() = 1\n}\nfun g() = 2\n"
	for name, want := range map[string]string{"A": "\nclass A", "g": "\nfun g", "f": "", "C": ""} {
		if got := topLevel(text, name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}
