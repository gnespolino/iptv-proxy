package upstream

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// flexString unmarshals a JSON string, number, boolean, null, or unexpected
// container into a Go string without failing on Xtream provider quirks.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	if b[0] == '{' || b[0] == '[' {
		*f = ""
		return nil
	}
	*f = flexString(b)
	return nil
}

// flexInt unmarshals a JSON integer, float, numeric string, boolean, or null
// into a Go int, defaulting to 0 on empty or non-numeric strings.
type flexInt int

func (f *flexInt) UnmarshalJSON(data []byte) error {
	var v flexInt64
	if err := v.UnmarshalJSON(data); err != nil {
		return err
	}
	*f = flexInt(v)
	return nil
}

// flexInt64 unmarshals a JSON integer, float, numeric string, boolean, or null
// into a Go int64, defaulting to 0 on empty or non-numeric strings.
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = 0
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" || strings.EqualFold(s, "null") {
			*f = 0
			return nil
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			*f = flexInt64(n)
			return nil
		}
		if fl, err := strconv.ParseFloat(s, 64); err == nil {
			*f = flexInt64(fl)
			return nil
		}
		*f = 0
		return nil
	}
	if bytes.Equal(b, []byte("true")) {
		*f = 1
		return nil
	}
	if bytes.Equal(b, []byte("false")) {
		*f = 0
		return nil
	}
	if b[0] == '{' || b[0] == '[' {
		*f = 0
		return nil
	}
	if n, err := strconv.ParseInt(string(b), 10, 64); err == nil {
		*f = flexInt64(n)
		return nil
	}
	if fl, err := strconv.ParseFloat(string(b), 64); err == nil {
		*f = flexInt64(fl)
		return nil
	}
	*f = 0
	return nil
}

// flexBool unmarshals JSON booleans, numbers (0/1), and strings ("0"/"1"/"true"/"false").
type flexBool bool

func (f *flexBool) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = false
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "1", "true", "yes":
			*f = true
		default:
			*f = false
		}
		return nil
	}
	if bytes.Equal(b, []byte("true")) {
		*f = true
		return nil
	}
	if bytes.Equal(b, []byte("false")) {
		*f = false
		return nil
	}
	if n, err := strconv.ParseInt(string(b), 10, 64); err == nil {
		*f = n != 0
		return nil
	}
	*f = false
	return nil
}

func parseEpoch(v flexInt64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return time.Unix(int64(v), 0).UTC()
}
