package appwiregen

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unicode"
)

// WireField is one field encoding/json reads and writes for a struct, after
// embedded structs are flattened and name conflicts resolved.
type WireField struct {
	Name string
	// Opts is the tag's comma-separated options after the name.
	Opts string
	// tagged marks a field named by its json tag, which outranks untagged
	// fields at equal depth; only the walker's ranking reads it.
	tagged bool
	// viaPointer marks a field reached through an embedded pointer; only the
	// walker's refusal reads it.
	viaPointer bool
	Index      []int
	Field      reflect.StructField
	// Owner is the struct that declares the field, where its doc comment is.
	Owner reflect.Type
}

// WireFields returns t's JSON-visible fields in encoding/json's order, applying
// its rules exactly: anonymous untagged struct fields are flattened breadth
// first (exported fields of an unexported embedded struct included), a name
// declared at a shallower depth hides deeper ones, and at equal depth a
// tagged field beats untagged ones while two equally ranked fields cancel
// each other out. A field that survives conflict resolution but is reached
// through an embedded pointer struct is refused: encoding/json drops every
// such field while the pointer is nil, which no generated client models, so
// both emitters fail generation on it here rather than invent per-emitter
// rules. A pointer-path field that loses conflict resolution is dropped like
// any other loser; the refusal spares shapes the wire resolves to another
// field. Embedding the same type
// twice at one depth is refused the same way: encoding/json annihilates
// every field that reaches through it, a rule this walker does not model.
func WireFields(t reflect.Type) []WireField {
	type level struct {
		typ        reflect.Type
		index      []int
		viaPointer bool
	}
	var fields []WireField
	next := []level{{typ: t}}
	visited := map[reflect.Type]bool{}
	for len(next) > 0 {
		current := next
		next = nil
		queued := map[reflect.Type]bool{}
		for _, l := range current {
			if visited[l.typ] {
				continue
			}
			visited[l.typ] = true
			for i := range l.typ.NumField() {
				sf := l.typ.Field(i)
				if sf.Anonymous {
					embedType := sf.Type
					if embedType.Kind() == reflect.Pointer {
						embedType = embedType.Elem()
					}
					if !sf.IsExported() && embedType.Kind() != reflect.Struct {
						continue
					}
				} else if !sf.IsExported() {
					continue
				}
				tag := sf.Tag.Get("json")
				if tag == "-" {
					continue
				}
				name, opts, _ := strings.Cut(tag, ",")
				if !isValidTag(name) {
					name = ""
				}
				index := append(slices.Clone(l.index), i)
				ft := sf.Type
				if ft.Name() == "" && ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if name != "" || !sf.Anonymous || ft.Kind() != reflect.Struct {
					tagged := name != ""
					if name == "" {
						name = sf.Name
					}
					fields = append(fields, WireField{Name: name, Opts: opts, tagged: tagged, viaPointer: l.viaPointer, Index: index, Field: sf, Owner: l.typ})
					continue
				}
				if queued[ft] {
					panic(fmt.Sprintf("appwiregen: %s embeds %s twice at one depth; encoding/json's annihilation rule for that is not modeled", TypeIdentity(t), ft))
				}
				queued[ft] = true
				next = append(next, level{typ: ft, index: index, viaPointer: l.viaPointer || sf.Type.Kind() == reflect.Pointer})
			}
		}
	}

	slices.SortStableFunc(fields, func(a, b WireField) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if c := cmp.Compare(len(a.Index), len(b.Index)); c != 0 {
			return c
		}
		if a.tagged != b.tagged {
			if a.tagged {
				return -1
			}
			return 1
		}
		return slices.Compare(a.Index, b.Index)
	})
	var dominant []WireField
	for i := 0; i < len(fields); {
		j := i + 1
		for j < len(fields) && fields[j].Name == fields[i].Name {
			j++
		}
		group := fields[i:j]
		if len(group) == 1 || len(group[0].Index) != len(group[1].Index) || group[0].tagged != group[1].tagged {
			dominant = append(dominant, group[0])
		}
		i = j
	}
	for _, f := range dominant {
		if f.viaPointer {
			panic(fmt.Sprintf("appwiregen: %s reaches field %q through an embedded pointer; encoding/json drops every such field while the pointer is nil, which no generated client models", TypeIdentity(t), f.Name))
		}
	}
	slices.SortFunc(dominant, func(a, b WireField) int { return slices.Compare(a.Index, b.Index) })
	return dominant
}

// HasTagOption reports whether opts, a JSON tag's comma-separated options,
// names option exactly.
func HasTagOption(opts, option string) bool {
	return slices.Contains(strings.Split(opts, ","), option)
}

// isValidTag is encoding/json's rule for a usable tag name.
func isValidTag(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", c):
		case !unicode.IsLetter(c) && !unicode.IsDigit(c):
			return false
		}
	}
	return true
}

// TypeIdentity renders t package-qualified, for collision diagnostics.
func TypeIdentity(t reflect.Type) string {
	if t == nil {
		return "<nil>"
	}
	if pkg := t.PkgPath(); pkg != "" {
		return pkg + "." + t.Name()
	}
	return t.String()
}
