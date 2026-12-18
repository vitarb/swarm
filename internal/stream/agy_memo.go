package stream

import (
	"encoding/json"
	"slices"
	"strconv"
)

// idKey identifies a step or call id: a string or an integer, kept distinct
// so that 1 and "1" are different ids. Other values cannot be tracked.
func idKey(id any) (string, bool) {
	switch v := id.(type) {
	case string:
		return "s:" + v, true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return "i:" + strconv.FormatInt(n, 10), true
		}
	}
	return "", false
}

// firstID returns the first id field that is present.
func firstID(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

// targetMemo remembers the path of each open tool call so its error can
// name it. When full it forgets the oldest call.
type targetMemo struct {
	limit int
	order []string
	paths map[string]string
}

func newTargetMemo(limit int) *targetMemo {
	return &targetMemo{limit: limit, paths: map[string]string{}}
}

func (m *targetMemo) remember(family string, id, args any) {
	key, ok := idKey(id)
	target := toolTarget(args)
	if !ok || target == "" {
		return
	}
	if len(m.paths) >= m.limit {
		delete(m.paths, m.order[0])
		m.order = m.order[1:]
	}
	key = family + "\x00" + key
	if _, exists := m.paths[key]; !exists {
		m.order = append(m.order, key)
	}
	m.paths[key] = target
}

func (m *targetMemo) take(family string, id any) string {
	key, ok := idKey(id)
	if !ok {
		return ""
	}
	key = family + "\x00" + key
	target, exists := m.paths[key]
	if exists {
		delete(m.paths, key)
		m.order = slices.DeleteFunc(m.order, func(k string) bool { return k == key })
	}
	return target
}
