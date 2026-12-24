package model

import (
	"cmp"
	"math"
	"reflect"
	"slices"

	"github.com/lorexoff/stormo/internal/config"
)

// Clean is for what came from another machine. In what v points to, every text
// becomes one line of at most limit bytes, every list and map keeps at most items
// of them, and a number that is negative or not finite becomes zero. It goes by
// reflection, so that a field added later is not forgotten. What the caller
// shares stays as it is. Doing it again changes nothing.
func Clean(v any, limit, items int) { clean(reflect.ValueOf(v).Elem(), limit, items) }

func clean(v reflect.Value, limit, items int) {
	switch v.Kind() {
	case reflect.String:
		v.SetString(OneLine(v.String(), limit))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(max(0, v.Int()))
	case reflect.Float32, reflect.Float64:
		if f := v.Float(); !(f >= 0) || math.IsInf(f, 1) {
			v.SetFloat(0)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Field(i); f.CanSet() { // a time has nothing to clean
				clean(f, limit, items)
			}
		}
	case reflect.Pointer:
		if !v.IsNil() {
			p := reflect.New(v.Type().Elem())
			p.Elem().Set(v.Elem())
			clean(p.Elem(), limit, items)
			v.Set(p)
		}
	case reflect.Slice:
		if !v.IsNil() {
			n := min(v.Len(), items)
			s := reflect.MakeSlice(v.Type(), n, n)
			reflect.Copy(s, v)
			for i := range n {
				clean(s.Index(i), limit, items)
			}
			v.Set(s)
		}
	case reflect.Map:
		if !v.IsNil() {
			m := reflect.MakeMap(v.Type())
			// In order, so that what is left out does not change from a time to the next.
			for _, k := range slices.SortedFunc(slices.Values(v.MapKeys()), func(a, b reflect.Value) int {
				return cmp.Compare(a.String(), b.String())
			}) {
				if m.Len() == items {
					break
				}
				key, value := reflect.New(k.Type()).Elem(), reflect.New(v.Type().Elem()).Elem()
				key.Set(k)
				value.Set(v.MapIndex(k))
				clean(key, limit, items)
				clean(value, limit, items)
				m.SetMapIndex(key, value)
			}
			v.Set(m)
		}
	}
}

// What a node can say about itself: far more than an honest one does.
const (
	maxNodeText  = 200 // bytes
	maxNodeItems = 256 // of each list and map
	maxOS        = 8   // every reason why a job waits can name them all
)

// MaxOnly is how many names a list of whose jobs a node takes can have.
const MaxOnly = 100

// InvalidList takes the place of a list of names that cannot be one. No access is
// covered by it, so the node gets no jobs: to cut the list, or to leave it out,
// could open the computer.
const InvalidList = "(invalid list)"

// Bound cleans and limits what a node says about itself. The list of whose jobs it
// takes is never cut: it is taken as it is, or it is InvalidList.
func (i *NodeInfo) Bound() {
	only := i.Limits.Only
	i.Limits.Only = nil
	Clean(i, maxNodeText, maxNodeItems)
	i.OS = i.OS[:min(len(i.OS), maxOS)]
	if len(only) > MaxOnly || slices.ContainsFunc(only, func(name string) bool { return !config.ValidName(name) }) {
		only = []string{InvalidList}
	}
	i.Limits.Only = only
}
