package features

import (
	"strings"
	"unicode/utf8"

	"github.com/barteo/kotlin-lsp-go/internal/protocol"
)

// javaType is a class, interface, enum, record or annotation that Java
// text declares.
type javaType struct {
	name      string
	start     int // the name's offset
	kind      protocol.SymbolKind
	container string // the package and the classes around it
}

// javaTypes returns the types text declares, nested and local ones too.
// kc reads Java itself and gives no tree of it, so this reads the tokens:
// a type is a name after class, interface, enum or record.
func javaTypes(text string) []javaType {
	var out []javaType
	pkg := ""
	var open []string // the type each open brace starts, or ""
	pending := ""     // the type whose body the next brace starts
	kw, dot := "", false
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch {
		case strings.HasPrefix(text[i:], "//"):
			i += lineEnd(text[i:])
			continue
		case strings.HasPrefix(text[i:], "/*"):
			i += after(text[i:], "*/", 2)
			continue
		case strings.HasPrefix(text[i:], `"""`):
			i += after(text[i:], `"""`, 3)
		case r == '"' || r == '\'':
			j := i + 1
			for j < len(text) && text[j] != byte(r) && text[j] != '\n' {
				if text[j] == '\\' {
					j++
				}
				j++
			}
			i = min(j+1, len(text))
		case identRune(r):
			j := i
			for j < len(text) {
				r, size := utf8.DecodeRuneInString(text[j:])
				if !identRune(r) {
					break
				}
				j += size
			}
			word := text[i:j]
			next := strings.TrimLeft(text[j:], " \t\r\n")
			switch {
			case kw == "package":
				pkg = strings.Join(strings.Fields(text[i:i+max(strings.IndexByte(text[i:], ';'), 0)]), "")
			case kw == "record" && !strings.HasPrefix(next, "(") && !strings.HasPrefix(next, "<"):
				// A variable named so: record is no reserved word.
			case kw != "":
				t := javaType{name: word, start: i, kind: javaKinds[kw], container: pkg}
				for _, o := range open {
					if o != "" {
						t.container = strings.TrimPrefix(t.container+"."+o, ".")
					}
				}
				out = append(out, t)
				pending = word
			}
			kw = ""
			if _, ok := javaKinds[word]; !dot && (ok || word == "package") {
				kw = word
			}
			i, dot = j, false
			continue
		case r == '{':
			open, pending = append(open, pending), ""
			i++
		case r == '}':
			open = open[:max(len(open)-1, 0)]
			i++
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			i++
			continue
		default:
			i += size
		}
		kw, dot = "", r == '.' // Foo.class
	}
	return out
}

var javaKinds = map[string]protocol.SymbolKind{
	"class": protocol.SymbolClass, "record": protocol.SymbolClass,
	"interface": protocol.SymbolInterface, "enum": protocol.SymbolEnum,
}

func lineEnd(s string) int {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return i
	}
	return len(s)
}

// after returns the offset after the first end in s at from or later, or
// s's length.
func after(s, end string, from int) int {
	if i := strings.Index(s[from:], end); i >= 0 {
		return from + i + len(end)
	}
	return len(s)
}
