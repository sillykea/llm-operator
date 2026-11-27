package api

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Map is a YAML mapping that keeps its keys in the order written, so the
// generated CRD reads like a hand-written one.
type Map []KV

// KV is one key and value of a Map.
type KV struct {
	Key   string
	Value any
}

// MarshalJSON writes the map as a JSON object in key order.
func (m Map) MarshalJSON() ([]byte, error) {
	var b strings.Builder
	b.WriteByte('{')
	for i, kv := range m {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(kv.Key)
		v, err := json.Marshal(kv.Value)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return []byte(b.String()), nil
}

// YAML renders a document made of Map, map[string]any, slices, strings,
// numbers and booleans. It covers what the CRD needs, not all of YAML.
func YAML(v any) string {
	var b strings.Builder
	writeYAML(&b, v, 0)
	return b.String()
}

func writeYAML(b *strings.Builder, v any, indent int) {
	pad := strings.Repeat("  ", indent)
	switch t := v.(type) {
	case Map:
		if len(t) == 0 {
			b.WriteString(pad + "{}\n")
			return
		}
		for _, kv := range t {
			writeEntry(b, pad, kv.Key, kv.Value, indent)
		}
	case map[string]any:
		if len(t) == 0 {
			b.WriteString(pad + "{}\n")
			return
		}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			writeEntry(b, pad, k, t[k], indent)
		}
	case []any:
		for _, item := range t {
			writeItem(b, pad, item, indent)
		}
	case []string:
		for _, item := range t {
			writeItem(b, pad, item, indent)
		}
	default:
		b.WriteString(pad + scalar(v) + "\n")
	}
}

func writeEntry(b *strings.Builder, pad, key string, v any, indent int) {
	k := scalar(key)
	if isEmptyCollection(v) {
		b.WriteString(pad + k + ": " + emptyCollection(v) + "\n")
		return
	}
	switch v.(type) {
	case Map, map[string]any:
		b.WriteString(pad + k + ":\n")
		writeYAML(b, v, indent+1)
	case []any, []string:
		b.WriteString(pad + k + ":\n")
		writeYAML(b, v, indent)
	default:
		b.WriteString(pad + k + ": " + scalar(v) + "\n")
	}
}

// writeItem writes "- " and the item, with a mapping's first key on the
// same line as the dash, the way people write YAML.
func writeItem(b *strings.Builder, pad string, v any, indent int) {
	switch v.(type) {
	case Map, map[string]any:
		if isEmptyCollection(v) {
			b.WriteString(pad + "- {}\n")
			return
		}
		var inner strings.Builder
		writeYAML(&inner, v, indent+1)
		s := inner.String()
		b.WriteString(pad + "- " + strings.TrimPrefix(s, pad+"  "))
	default:
		b.WriteString(pad + "- " + scalar(v) + "\n")
	}
}

func isEmptyCollection(v any) bool {
	switch t := v.(type) {
	case Map:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	case []string:
		return len(t) == 0
	}
	return false
}

func emptyCollection(v any) string {
	switch v.(type) {
	case []any, []string:
		return "[]"
	}
	return "{}"
}

var plain = regexp.MustCompile(`^[A-Za-z_/][A-Za-z0-9_./-]*$`)

func scalar(v any) string {
	switch t := v.(type) {
	case string:
		switch strings.ToLower(t) {
		case "true", "false", "yes", "no", "on", "off", "null", "~", "":
			return strconv.Quote(t)
		}
		if plain.MatchString(t) {
			return t
		}
		return strconv.Quote(t) // a JSON string is a valid YAML double-quoted scalar
	case bool:
		return strconv.FormatBool(t)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'g', -1, 64)
	case nil:
		return "null"
	}
	panic(fmt.Sprintf("yaml: unsupported type %T", v))
}
