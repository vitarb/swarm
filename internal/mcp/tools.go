package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/vitarb/swarm/internal/client"
)

// kind is a parameter's logical JSON type.
type kind string

const (
	kString    kind = "string"
	kInt       kind = "integer"
	kNumber    kind = "number"
	kBool      kind = "boolean"
	kStrings   kind = "strings"   // array of strings
	kObjects   kind = "objects"   // array of typed objects
	kLabels    kind = "labels"    // object of string values
	kObjectMap kind = "objectmap" // object mapping string keys to typed objects
)

func (k kind) schemaType() string {
	switch k {
	case kStrings, kObjects:
		return "array"
	case kLabels, kObjectMap:
		return "object"
	default:
		return string(k)
	}
}

type param struct {
	name         string
	kind         kind
	desc         string
	enum         []string
	itemParams   []param
	itemRequired []string
}

// tool is one MCP tool. Its params are the whole contract: they are the
// published schema and they validate every call, so the two cannot drift.
type tool struct {
	name     string
	desc     string
	params   []param
	required []string
	readOnly bool
	run      func(ctx context.Context, c *call) (output, error)
}

// call is what a tool's run gets: arguments already checked against its
// params, and a way to report progress on long calls.
type call struct {
	args     json.RawMessage
	progress func(msg string)
}

// output is a tool's result: data is shown as compact JSON (and as
// structuredContent); otherwise text is shown as is.
type output struct {
	text string
	data any
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content           []content       `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

func errorResult(msg string) toolResult {
	return toolResult{Content: []content{{"text", msg}}, IsError: true}
}

// run validates the arguments, runs the tool and shapes its result. Every
// failure becomes a tool error the model can read and act on.
func (s *server) run(ctx context.Context, t *tool, args json.RawMessage, progress func(string)) (res toolResult) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("tool panicked", "tool", t.name, "panic", r)
			res = errorResult(fmt.Sprintf("internal error in %s: %v", t.name, r))
		}
	}()
	args, err := t.bind(args)
	if err != nil {
		return errorResult(err.Error())
	}
	out, err := t.run(ctx, &call{args: args, progress: progress})
	if err != nil {
		var choice *client.WorkerSelectionError
		if errors.As(err, &choice) {
			b, _ := compact(choice)
			res = errorResult(string(b))
			if s.structured() {
				res.StructuredContent = b
			}
			return res
		}
		return errorResult(err.Error())
	}
	if out.data == nil {
		return toolResult{Content: []content{{"text", out.text}}}
	}
	b, err := compact(out.data)
	if err != nil {
		return errorResult(fmt.Sprintf("internal error in %s: %v", t.name, err))
	}
	if string(b) == "null" {
		return errorResult(t.name + ": swarm returned nothing")
	}
	res = toolResult{Content: []content{{"text", string(b)}}}
	if b[0] == '{' && s.structured() {
		res.StructuredContent = b
	}
	return res
}

// bind checks raw arguments against the params and returns them normalized
// (nulls dropped, integers written as integers). Errors name the argument path,
// so a model that invents or mistypes one learns which at once.
func (t *tool) bind(raw json.RawMessage) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	return bindObject(raw, t.params, t.required, "", t.name)
}

func bindObject(raw json.RawMessage, params []param, required []string, prefix, owner string) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	var args map[string]json.RawMessage
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &args) != nil {
		if prefix == "" {
			return nil, errors.New("arguments must be a JSON object")
		}
		return nil, fmt.Errorf("argument %q must be an object, got %s", prefix, jsonType(raw))
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		argPath := k
		if prefix != "" {
			argPath = prefix + "." + k
		}
		p := findParam(params, k)
		if p == nil {
			return nil, fmt.Errorf("unknown argument %q: %s takes %s", argPath, owner, paramNames(params))
		}
		if string(bytes.TrimSpace(args[k])) == "null" {
			delete(args, k) // a null optional argument means "not given"
			continue
		}
		v, err := p.check(argPath, args[k])
		if err != nil {
			return nil, err
		}
		args[k] = v
	}
	for _, r := range required {
		argPath := r
		if prefix != "" {
			argPath = prefix + "." + r
		}
		v, ok := args[r]
		if !ok {
			return nil, fmt.Errorf("missing required argument %q", argPath)
		}
		if string(v) == `""` {
			return nil, fmt.Errorf("argument %q must not be empty", argPath)
		}
	}
	return json.Marshal(args)
}

func findParam(params []param, name string) *param {
	for i := range params {
		if params[i].name == name {
			return &params[i]
		}
	}
	return nil
}

func paramNames(params []param) string {
	names := make([]string, len(params))
	for i, p := range params {
		names[i] = p.name
	}
	return strings.Join(names, ", ")
}

func (p *param) check(path string, v json.RawMessage) (json.RawMessage, error) {
	bad := func(want string) error {
		return fmt.Errorf("argument %q must be %s, got %s", path, want, jsonType(v))
	}
	switch p.kind {
	case kString:
		var s string
		if json.Unmarshal(v, &s) != nil {
			return nil, bad("a string")
		}
		if len(p.enum) > 0 && !slices.Contains(p.enum, s) {
			return nil, fmt.Errorf("argument %q must be one of %s, got %q", path, strings.Join(p.enum, ", "), s)
		}
	case kInt:
		var f float64
		if json.Unmarshal(v, &f) != nil || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
			return nil, bad("an integer")
		}
		return json.RawMessage(strconv.FormatInt(int64(f), 10)), nil
	case kNumber:
		var f float64
		if json.Unmarshal(v, &f) != nil {
			return nil, bad("a number")
		}
	case kBool:
		var b bool
		if json.Unmarshal(v, &b) != nil {
			return nil, bad("true or false")
		}
	case kStrings:
		var l []string
		if json.Unmarshal(v, &l) != nil {
			return nil, bad("an array of strings")
		}
	case kObjects:
		var rawItems []json.RawMessage
		if json.Unmarshal(v, &rawItems) != nil {
			return nil, bad("an array of objects")
		}
		out := make([]json.RawMessage, len(rawItems))
		for i, item := range rawItems {
			itemPath := fmt.Sprintf("%s[%d]", path, i)
			norm, err := bindObject(item, p.itemParams, p.itemRequired, itemPath, itemPath)
			if err != nil {
				return nil, err
			}
			out[i] = norm
		}
		return json.Marshal(out)
	case kLabels:
		var m map[string]string
		if json.Unmarshal(v, &m) != nil {
			return nil, bad("an object of string values")
		}
	case kObjectMap:
		var rawMap map[string]json.RawMessage
		if json.Unmarshal(v, &rawMap) != nil || rawMap == nil {
			return nil, bad("an object mapping names to typed objects")
		}
		out := make(map[string]json.RawMessage, len(rawMap))
		for k, val := range rawMap {
			itemPath := path + "." + k
			norm, err := bindObject(val, p.itemParams, p.itemRequired, itemPath, itemPath)
			if err != nil {
				return nil, err
			}
			out[k] = norm
		}
		return json.Marshal(out)
	}
	return v, nil
}

func jsonType(v json.RawMessage) string {
	v = bytes.TrimSpace(v)
	if len(v) == 0 {
		return "nothing"
	}
	switch v[0] {
	case '"':
		return "a string"
	case '{':
		return "an object"
	case '[':
		return "an array"
	case 't', 'f':
		return "a boolean"
	case 'n':
		return "null"
	}
	return "the number " + string(v)
}

// toolDef is a tool as tools/list shows it.
type toolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations *annotations    `json:"annotations,omitempty"`
}

// annotations: readOnlyHint lets a client run the call without asking and
// alongside others.
type annotations struct {
	ReadOnly bool `json:"readOnlyHint"`
}

type propSchema struct {
	Type                 string          `json:"type"`
	Description          string          `json:"description,omitempty"`
	Enum                 []string        `json:"enum,omitempty"`
	Items                json.RawMessage `json:"items,omitempty"`
	AdditionalProperties json.RawMessage `json:"additionalProperties,omitempty"`
}

func (t *tool) def() toolDef {
	d := toolDef{Name: t.name, Description: t.desc, InputSchema: t.schema()}
	if t.readOnly {
		d.Annotations = &annotations{ReadOnly: true}
	}
	return d
}

// schema writes the input schema by hand so properties keep their declared
// order: a model reads task before cpu.
func (t *tool) schema() json.RawMessage {
	return objectSchema(t.params, t.required)
}

func objectSchema(params []param, required []string) json.RawMessage {
	var b bytes.Buffer
	b.WriteString(`{"type":"object","properties":{`)
	for i, p := range params {
		if i > 0 {
			b.WriteByte(',')
		}
		ps := propSchema{Type: p.kind.schemaType(), Description: p.desc, Enum: p.enum}
		switch p.kind {
		case kStrings:
			ps.Items = json.RawMessage(`{"type":"string"}`)
		case kObjects:
			ps.Items = objectSchema(p.itemParams, p.itemRequired)
		case kLabels:
			ps.AdditionalProperties = json.RawMessage(`{"type":"string"}`)
		case kObjectMap:
			ps.AdditionalProperties = objectSchema(p.itemParams, p.itemRequired)
		}
		name, _ := compact(p.name)
		prop, _ := compact(ps)
		b.Write(name)
		b.WriteByte(':')
		b.Write(prop)
	}
	b.WriteByte('}')
	if len(required) > 0 {
		req, _ := compact(required)
		b.WriteString(`,"required":`)
		b.Write(req)
	}
	b.WriteString(`,"additionalProperties":false}`)
	return b.Bytes()
}
