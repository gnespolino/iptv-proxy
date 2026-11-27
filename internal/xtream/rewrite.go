package xtream

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

// obj is a decoded upstream JSON object whose values we keep verbatim unless rewritten.
type obj map[string]json.RawMessage

func decodeObj(raw json.RawMessage) obj {
	o := obj{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &o)
	}
	return o
}

func (o obj) set(k string, v any) {
	b, err := json.Marshal(v)
	if err == nil {
		o[k] = b
	}
}

func (o obj) get(k string) any {
	var v any
	if raw, ok := o[k]; ok {
		_ = json.Unmarshal(raw, &v)
	}
	return v
}

func idStr(id int64) string { return strconv.FormatInt(id, 10) }

// scrub blanks string values that would reveal the provider credentials (e.g. direct_source URLs),
// recursively in nested objects and arrays.
func scrub(raw json.RawMessage, l catalog.List) json.RawMessage {
	if l.Username == "" && l.Password == "" {
		return raw
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	if !scrubValue(&v, l) {
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return b
}

func leaks(s string, l catalog.List) bool {
	return (l.Password != "" && strings.Contains(s, l.Password)) ||
		(l.Username != "" && strings.Contains(s, "/"+l.Username+"/")) ||
		(l.Username != "" && strings.Contains(s, "username="+l.Username))
}

func scrubValue(v *any, l catalog.List) bool {
	changed := false
	switch x := (*v).(type) {
	case string:
		if leaks(x, l) {
			*v = ""
			return true
		}
	case map[string]any:
		for k, e := range x {
			if scrubValue(&e, l) {
				x[k] = e
				changed = true
			}
		}
	case []any:
		for i := range x {
			if scrubValue(&x[i], l) {
				changed = true
			}
		}
	}
	return changed
}

func displayName(name, custom string) string {
	if custom != "" {
		return custom
	}
	return name
}
