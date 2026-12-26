package hubcore

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
)

// Adding a SessionMeta field fails this test until it is placed on
// shownMetaFields or notShownMetaFields, so the fingerprint cannot silently
// miss a field a row shows.
func TestShownMetaFieldsCoverSessionMeta(t *testing.T) {
	covered := map[string]bool{}
	for _, path := range shownMetaFields {
		covered[path] = true
	}
	for _, path := range notShownMetaFields {
		if covered[path] {
			t.Errorf("%s is on both the shown and not-shown lists", path)
		}
		covered[path] = true
	}
	var walk func(prefix string, typ reflect.Type)
	walk = func(prefix string, typ reflect.Type) {
		for f := range typ.Fields() {
			path := prefix + f.Name
			if covered[path] {
				continue
			}
			// A struct field is covered by listing its leaves instead.
			if f.Type.Kind() == reflect.Struct && f.Type != reflect.TypeFor[time.Time]() && hasListedLeaf(path) {
				walk(path+".", f.Type)
				continue
			}
			t.Errorf("SessionMeta field %s is on neither shownMetaFields nor notShownMetaFields: decide whether a navigation row shows it", path)
		}
	}
	walk("", reflect.TypeFor[schema.SessionMeta]())

	// The lists name real fields, so a removed field cannot leave a stale entry.
	for _, path := range append(slices.Clone(shownMetaFields), notShownMetaFields...) {
		if _, ok := metaFieldIndex(path); !ok {
			t.Errorf("listed field %s does not exist on SessionMeta", path)
		}
	}
}

func hasListedLeaf(prefix string) bool {
	for _, path := range append(slices.Clone(shownMetaFields), notShownMetaFields...) {
		if strings.HasPrefix(path, prefix+".") {
			return true
		}
	}
	return false
}

// fillNonZero sets v, and everything reachable from it, to non-zero values.
// Slices get two equal elements so walkers can change later elements too.
func fillNonZero(v reflect.Value) {
	fillNonZeroWithShape(v, 2, 1)
}

// fillNonZeroWithShape sets v, and everything reachable from it, to non-zero
// values with every slice given sliceLen equal elements and every map given
// mapLen entries (0 or 1).
func fillNonZeroWithShape(v reflect.Value, sliceLen, mapLen int) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(7)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(7)
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			v.Set(reflect.ValueOf(time.Unix(1_700_000_000, 0)))
			return
		}
		for _, field := range v.Fields() {
			if field.CanSet() {
				fillNonZeroWithShape(field, sliceLen, mapLen)
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), sliceLen, sliceLen))
		for index := range sliceLen {
			fillNonZeroWithShape(v.Index(index), sliceLen, mapLen)
		}
	case reflect.Map:
		key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fillNonZeroWithShape(key, sliceLen, mapLen)
		fillNonZeroWithShape(value, sliceLen, mapLen)
		v.Set(reflect.MakeMap(v.Type()))
		for range mapLen {
			v.SetMapIndex(key, value)
		}
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillNonZeroWithShape(v.Elem(), sliceLen, mapLen)
	}
}
