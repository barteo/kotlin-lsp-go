package features

import (
	"strings"
	"testing"

	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

func TestSnapToDeclaration(t *testing.T) {
	f := NewFile("file:///a.kt", "/a.kt", `package p

@Deprecated("") internal data class Order(val id: Int) {
    override fun total(tax: Int): Int = this.id
    val a = 1; val b = 2

    // about total
    private val lazily by lazy { val inner = 1; inner }
    fun last(
        first: Int) = first
}
`, protocol.UTF16)
	lines := strings.Split(f.Mapper.Text(), "\n")
	for _, c := range []struct {
		line   uint32
		at     string // what the column is of
		column int    // the column, if at is empty
		want   string // the name it snaps to, or "" for no change
	}{
		{line: 2, at: "class", want: "Order"},
		{line: 2, at: "internal", want: "Order"},
		{line: 2, at: "Order"},
		{line: 2, at: "id"},
		{line: 2, at: "Deprecated"},
		{line: 3, column: 0, want: "total"},
		{line: 3, at: "override", want: "total"},
		{line: 3, at: "tax"},
		{line: 3, at: "this"},
		{line: 3, column: 500}, // the line's end: this.id
		{line: 6, column: 500},
		{line: 4, column: 0}, // two of them
		{line: 5, column: 0},
		{line: 6, column: 8},
		{line: 8, at: "fun", want: "last"},
		{line: 9, column: 0},
		{line: 99, column: 0},
	} {
		pos := protocol.Position{Line: c.line, Character: uint32(c.column)}
		if c.at != "" {
			pos.Character = uint32(strings.Index(lines[c.line], c.at))
		}
		want := pos
		if c.want != "" {
			want.Character = uint32(strings.Index(lines[c.line], c.want))
		}
		if got := SnapToDeclaration(f, pos); got != want {
			t.Errorf("%v (%s): %v, want %v", pos, c.at, got, want)
		}
	}
}
