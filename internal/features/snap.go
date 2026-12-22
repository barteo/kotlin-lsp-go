package features

import (
	"github.com/barteo/kotlin-compiler-go/psi"
	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// SnapToDeclaration returns pos if it is on a name, this or super, and
// else the position of the name declared on its line, parameters aside,
// if there is exactly one.
func SnapToDeclaration(f *File, pos protocol.Position) protocol.Position {
	off, err := f.Mapper.Offset(pos)
	if err != nil {
		return pos
	}
	if leaf := identifierAt(f.Snapshot, off); leaf.Valid() {
		switch leaf.NumericKind() {
		case psi.KindIDENTIFIER, psi.KindTHIS_KEYWORD, psi.KindSUPER_KEYWORD:
			return pos
		}
	}
	if p, ok := DeclarationOn(f, pos.Line); ok {
		return p
	}
	return pos
}

// DeclarationOn returns the position of the name declared on a line of f,
// parameters aside, if there is exactly one.
func DeclarationOn(f *File, line uint32) (protocol.Position, bool) {
	var on []protocol.Position
	psi.WalkNodes(f.Snapshot.RootNode(), func(n psi.NodeRef) bool {
		if n.IsLeaf() {
			return false
		}
		r := f.Range(n)
		if r.End.Line < line || r.Start.Line > line {
			return false
		}
		if k := n.NumericKind(); (isDeclaration(n) || k == psi.KindENUM_ENTRY) && k != psi.KindVALUE_PARAMETER && k != psi.KindTYPE_PARAMETER {
			if id := n.NameIdentifier(); id.Valid() {
				if p := f.Range(id).Start; p.Line == line {
					on = append(on, p)
				}
			}
		}
		return true
	})
	if len(on) != 1 {
		return protocol.Position{}, false
	}
	return on[0], true
}
