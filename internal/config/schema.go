package config

import (
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"
)

// The schema is derived once from Config's toml tags, so the typed structs are
// the single description of every key. It drives layer validation, merging,
// origins, populating the structs and rendering.

type kind int

const (
	kTable kind = iota
	kString
	kBool
	kInt
	kFloat
	kStrings // array of strings, replaced whole by a higher layer
	kInts    // array of integers, replaced whole by a higher layer
	kLabels  // table of strings, replaced whole by a higher layer
)

// entry is one key of the schema: a table or a leaf value.
type entry struct {
	name     string
	kind     kind
	optional bool     // leaf without a built-in default (check resources)
	named    bool     // table whose keys are user-chosen names, each holding fields ([checks.<name>])
	fields   []*entry // table members in declaration order
}

var schema = tableOf("", reflect.TypeFor[Config]())

// machineSections may be set only in the defaults and the machine file.
var machineSections = []string{"client", "server", "node"}

func tableOf(name string, t reflect.Type) *entry {
	e := &entry{name: name, kind: kTable}
	addFields(e, t)
	return e
}

func addFields(e *entry, t reflect.Type) {
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous {
			addFields(e, f.Type) // members of an embedded struct sit in this table
			continue
		}
		name := f.Tag.Get("toml")
		if name == "" || !f.IsExported() {
			continue
		}
		e.fields = append(e.fields, entryOf(name, f.Type))
	}
}

func entryOf(name string, t reflect.Type) *entry {
	optional := t.Kind() == reflect.Pointer
	if optional {
		t = t.Elem()
	}
	var k kind
	switch t.Kind() {
	case reflect.String:
		k = kString
	case reflect.Bool:
		k = kBool
	case reflect.Int:
		k = kInt
	case reflect.Float64:
		k = kFloat
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Int {
			k = kInts
		} else {
			k = kStrings
		}
	case reflect.Struct:
		return tableOf(name, t)
	case reflect.Map:
		if t.Elem().Kind() == reflect.String {
			k = kLabels
		} else {
			e := tableOf(name, t.Elem())
			e.named = true
			return e
		}
	default:
		panic("config: unsupported field type " + t.String())
	}
	return &entry{name: name, kind: k, optional: optional}
}

// child returns the member called name, or nil if the schema has none.
func (e *entry) child(name string) *entry {
	if e.named {
		return &entry{name: name, kind: kTable, fields: e.fields}
	}
	for _, f := range e.fields {
		if f.name == name {
			return f
		}
	}
	return nil
}

// normalize checks a decoded TOML value against a leaf kind and converts it to
// the one Go type each kind is stored as.
func normalize(k kind, v any) (any, error) {
	switch k {
	case kString:
		if _, ok := v.(string); ok {
			return v, nil
		}
	case kBool:
		if _, ok := v.(bool); ok {
			return v, nil
		}
	case kInt:
		if _, ok := v.(int64); ok {
			return v, nil
		}
	case kFloat:
		switch n := v.(type) {
		case float64:
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return nil, fmt.Errorf("expected a finite number, got %v", n)
			}
			return n, nil
		case int64: // cpu = 2 means 2.0
			return float64(n), nil
		}
	case kStrings:
		if a, ok := v.([]any); ok {
			out := make([]string, 0, len(a))
			for _, x := range a {
				s, ok := x.(string)
				if !ok {
					return nil, fmt.Errorf("expected an array of strings, got an element of type %s", typeName(x))
				}
				out = append(out, s)
			}
			return out, nil
		}
	case kInts:
		if a, ok := v.([]any); ok {
			out := make([]int, 0, len(a))
			for _, x := range a {
				n, ok := x.(int64)
				if !ok {
					return nil, fmt.Errorf("expected an array of integers, got an element of type %s", typeName(x))
				}
				out = append(out, int(n))
			}
			return out, nil
		}
	case kLabels:
		if m, ok := v.(map[string]any); ok {
			out := make(map[string]string, len(m))
			for key, x := range m {
				s, ok := x.(string)
				if !ok {
					return nil, fmt.Errorf("expected a table of strings, but %q is %s", key, typeName(x))
				}
				out[key] = s
			}
			return out, nil
		}
	}
	return nil, fmt.Errorf("expected %s, got %s", kindName[k], typeName(v))
}

var kindName = map[kind]string{
	kTable: "a table", kString: "a string", kBool: "a boolean", kInt: "an integer",
	kFloat: "a number", kStrings: "an array of strings", kInts: "an array of integers", kLabels: "a table of strings",
}

func typeName(v any) string {
	switch v.(type) {
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case int64:
		return "an integer"
	case float64:
		return "a float"
	case []any, []map[string]any:
		return "an array"
	case map[string]any:
		return "a table"
	case time.Time:
		return "a datetime"
	}
	return fmt.Sprintf("%T", v)
}

// joinKey writes a key path in TOML dotted form, quoting parts that are not
// bare keys (a check may be named "a.b").
func joinKey(path []string) string {
	parts := make([]string, len(path))
	for i, p := range path {
		parts[i] = tomlKey(p)
	}
	return strings.Join(parts, ".")
}

func tomlKey(s string) string {
	bare := s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
	}) < 0
	if bare {
		return s
	}
	return tomlString(s)
}

// populate copies every effective value into the typed fields.
func (c *Config) populate() {
	root := reflect.ValueOf(c).Elem()
	for _, l := range c.leaves {
		assign(root, l.path, l.value)
	}
}

// assign stores val at path below v, a struct or a map of structs.
func assign(v reflect.Value, path []string, val any) {
	if len(path) == 0 {
		rv := reflect.ValueOf(val)
		if v.Kind() == reflect.Pointer {
			p := reflect.New(v.Type().Elem())
			p.Elem().Set(rv.Convert(v.Type().Elem()))
			v.Set(p)
			return
		}
		v.Set(rv.Convert(v.Type()))
		return
	}
	switch v.Kind() {
	case reflect.Struct:
		assign(fieldByTag(v, path[0]), path[1:], val)
	case reflect.Map: // map values are not addressable: copy out, set, store back
		if v.IsNil() {
			v.Set(reflect.MakeMap(v.Type()))
		}
		key := reflect.ValueOf(path[0])
		elem := reflect.New(v.Type().Elem()).Elem()
		if old := v.MapIndex(key); old.IsValid() {
			elem.Set(old)
		}
		assign(elem, path[1:], val)
		v.SetMapIndex(key, elem)
	}
}

func fieldByTag(v reflect.Value, name string) reflect.Value {
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous {
			if fv := fieldByTag(v.Field(i), name); fv.IsValid() {
				return fv
			}
		} else if f.Tag.Get("toml") == name {
			return v.Field(i)
		}
	}
	return reflect.Value{}
}

// requireCommands enforces the one required key: a check table, even an
// empty one, declares a check, and every check needs a command.
func (c *Config) requireCommands() error {
	for _, name := range slices.Sorted(maps.Keys(c.checks)) {
		if c.Checks[name].Command == "" {
			key := joinKey([]string{"checks", name})
			return fmt.Errorf("%s: [%s] has no command", c.checks[name].where(), key)
		}
	}
	return nil
}
