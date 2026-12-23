package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"
)

// schema is the part of JSON Schema that the catalogue uses. Anything else in a file is an error.
type schema struct {
	Type        types              `json:"type"`
	Description string             `json:"description"`
	Properties  map[string]*schema `json:"properties"`
	Required    []string           `json:"required"`
	// Must be false on every object.
	AdditionalProperties *bool    `json:"additionalProperties"`
	Items                *schema  `json:"items"`
	MinItems             int      `json:"minItems"`
	MaxItems             *int     `json:"maxItems"`
	Enum                 []string `json:"enum"`
	Pattern              string   `json:"pattern"`
	MinLength            int      `json:"minLength"`
	MaxLength            *int     `json:"maxLength"`
	Minimum              *int64   `json:"minimum"`
	Maximum              *int64   `json:"maximum"`
	// "handle" (a letter and a digit after the prefix) or "date" (real, near today): the
	// rules that a pattern cannot say. Results only.
	Format string `json:"format"`

	pattern *regexp.Regexp
}

// types is "string" or ["string", "null"].
type types []string

func (t *types) UnmarshalJSON(data []byte) error {
	var one string
	if json.Unmarshal(data, &one) == nil {
		*t = types{one}
		return nil
	}
	return json.Unmarshal(data, (*[]string)(t))
}

func parseSchema(data []byte) (*schema, error) {
	s := new(schema)
	if err := decodeStrict(data, s); err != nil {
		return nil, err
	}
	if !slices.Equal(s.Type, types{"object"}) {
		return nil, errors.New("not an object")
	}
	return s, s.prepare("")
}

// prepare compiles the patterns and refuses a schema that would let anything through unchecked.
func (s *schema) prepare(path string) error {
	fail := func(problem string) error { return fmt.Errorf("%s: %s", path, problem) }
	if len(s.Type) == 0 {
		return fail("no type")
	}
	for _, name := range s.Type {
		switch name {
		case "null", "boolean":
		case "object":
			if s.AdditionalProperties == nil || *s.AdditionalProperties {
				return fail("additionalProperties must be false")
			}
			for _, name := range s.Required {
				if s.Properties[name] == nil {
					return fail("required but not defined: " + name)
				}
			}
			for name, property := range s.Properties {
				if err := property.prepare(path + "/" + name); err != nil {
					return err
				}
			}
		case "array":
			if s.Items == nil || s.MaxItems == nil {
				return fail("an array needs items and maxItems")
			}
			if err := s.Items.prepare(path + "/items"); err != nil {
				return err
			}
		case "string":
			if len(s.Enum) == 0 && s.Pattern == "" {
				return fail("a string needs an enum or a pattern")
			}
			if s.Pattern != "" {
				var err error
				if s.pattern, err = regexp.Compile(s.Pattern); err != nil {
					return fail("invalid pattern")
				}
			}
			if s.Format != "" && s.Format != "handle" && s.Format != "date" {
				return fail("unknown format")
			}
		case "integer":
			if s.Minimum == nil || s.Maximum == nil {
				return fail("an integer needs a minimum and a maximum")
			}
		default:
			return fail("unknown type " + name)
		}
	}
	return nil
}

// accepts reports whether value, decoded by decodeStrict, matches the schema exactly.
func (s *schema) accepts(value any, today string) bool {
	has := func(name string) bool { return slices.Contains(s.Type, name) }
	switch value := value.(type) {
	case nil:
		return has("null")
	case bool:
		return has("boolean")
	case json.Number:
		n, err := strconv.ParseInt(value.String(), 10, 64)
		return err == nil && has("integer") && *s.Minimum <= n && n <= *s.Maximum
	case string:
		length := utf8.RuneCountInString(value)
		return has("string") && length >= s.MinLength && (s.MaxLength == nil || length <= *s.MaxLength) &&
			(len(s.Enum) == 0 || slices.Contains(s.Enum, value)) &&
			(s.pattern == nil || s.pattern.MatchString(value)) &&
			(s.Format != "handle" || mixed(value)) && (s.Format != "date" || near(value, today))
	case []any:
		if !has("array") || len(value) < s.MinItems || len(value) > *s.MaxItems {
			return false
		}
		return !slices.ContainsFunc(value, func(item any) bool { return !s.Items.accepts(item, today) })
	case map[string]any:
		if !has("object") {
			return false
		}
		for _, name := range s.Required {
			if _, ok := value[name]; !ok {
				return false
			}
		}
		for name, item := range value {
			if property := s.Properties[name]; property == nil || !property.accepts(item, today) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// mixed reports whether a handle has a letter and a digit after its prefix, so that
// neither a phone number nor a name can pass for one.
func mixed(handle string) bool {
	_, body, _ := bytes.Cut([]byte(handle), []byte("_"))
	return bytes.ContainsAny(body, "0123456789") && bytes.ContainsAny(body, "abcdefghijklmnopqrstuvwxyz")
}

// near reports whether date is a real day from 1 year before to 2 years after today.
func near(date, today string) bool {
	day, err := time.Parse(time.DateOnly, date)
	now, todayErr := time.Parse(time.DateOnly, today)
	return err == nil && todayErr == nil && !day.Before(now.AddDate(-1, 0, 0)) && !day.After(now.AddDate(2, 0, 0))
}

// decodeStrict reads exactly one JSON value. Numbers stay as written.
func decodeStrict(data []byte, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("more than one JSON value")
	}
	return nil
}

func compact(data json.RawMessage) json.RawMessage {
	var out bytes.Buffer
	if err := json.Compact(&out, data); err != nil {
		return data // refused by parseSchema
	}
	return out.Bytes()
}
