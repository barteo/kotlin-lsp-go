package features

import (
	"slices"
	"strings"
	"testing"

	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

func TestJavaTypes(t *testing.T) {
	text := `// class Commented
package com . example;

import a.enumeration;

/* interface Neither { */
@Deprecated("class Quoted {")
public final class Outer<T extends Object> extends Base {
    static final Class<?> C = Outer.class;
    char brace = '{', quote = '\'';
    String text = """
        class InText { " """;
    enum Color { RED { void f() {} }, GREEN }
    void run() {
        Object record = null;
        record = Outer.class;
        class Local {}
    }
    @interface Note {}
    interface Übung { record Point(int x, int y) {} }
}
class Second {}
`
	var got []string
	for _, x := range javaTypes(text) {
		if !strings.HasPrefix(text[x.start:], x.name) {
			t.Errorf("%s isn't at %d", x.name, x.start)
		}
		kind := map[protocol.SymbolKind]string{protocol.SymbolClass: "class", protocol.SymbolInterface: "interface", protocol.SymbolEnum: "enum"}[x.kind]
		got = append(got, kind+" "+x.container+"."+x.name)
	}
	want := []string{
		"class com.example.Outer", "enum com.example.Outer.Color", "class com.example.Outer.Local",
		"interface com.example.Outer.Note", "interface com.example.Outer.Übung", "class com.example.Outer.Übung.Point",
		"class com.example.Second",
	}
	if !slices.Equal(got, want) {
		t.Errorf("types\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
