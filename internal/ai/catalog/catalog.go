// Package catalog holds what the AI model is told about the desktop app's tools, one
// embedded file per version. A published file never changes: a change is a new version,
// because desktop builds keep using the one they were written for.
package catalog

import (
	"embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

//go:embed v*.json
var files embed.FS

// Catalog is one version.
type Catalog struct {
	Version      uint32
	SystemPrompt string
	Tools        []Tool
	// What the model reads for an error code of the desktop. A code without an entry becomes "failed".
	ErrorCodes map[string]string
}

// Tool is something the desktop app can run.
type Tool struct {
	Name        string
	Description string
	// Where it can be done instead, for a desktop that cannot offer it. May name pages ("{finance}").
	Unavailable string
	// It changes data: at most one such call per step.
	Writes bool
	// Sent to the model as it is in the file.
	Parameters json.RawMessage

	parameters, result *schema
}

// All is every version this server build still serves.
var All = mustLoad()

func mustLoad() map[uint32]*Catalog {
	entries, err := files.ReadDir(".")
	if err != nil {
		panic(err)
	}
	all := map[uint32]*Catalog{}
	for _, entry := range entries {
		data, err := files.ReadFile(entry.Name())
		if err != nil {
			panic(err)
		}
		c, err := parse(data)
		if err != nil || entry.Name() != fmt.Sprintf("v%d.json", c.Version) {
			panic(fmt.Sprintf("tool catalogue %s: %v", entry.Name(), err))
		}
		all[c.Version] = c
	}
	return all
}

func parse(data []byte) (*Catalog, error) {
	var file struct {
		Version      uint32
		SystemPrompt string
		Tools        []struct {
			Name, Description, Unavailable string
			Writes                         bool
			Parameters, Result             json.RawMessage
		}
		ErrorCodes map[string]string
	}
	if err := decodeStrict(data, &file); err != nil {
		return nil, err
	}
	c := &Catalog{Version: file.Version, SystemPrompt: file.SystemPrompt, ErrorCodes: file.ErrorCodes}
	for _, t := range file.Tools {
		tool := Tool{Name: t.Name, Description: t.Description, Unavailable: t.Unavailable, Writes: t.Writes, Parameters: compact(t.Parameters)}
		var err error
		if tool.parameters, err = parseSchema(t.Parameters); err != nil {
			return nil, fmt.Errorf("%s: %w", t.Name, err)
		}
		if tool.result, err = parseSchema(t.Result); err != nil {
			return nil, fmt.Errorf("%s result: %w", t.Name, err)
		}
		c.Tools = append(c.Tools, tool)
	}
	return c, nil
}

// Find returns the tool with this name, or nil.
func (c *Catalog) Find(name string) *Tool {
	if i := slices.IndexFunc(c.Tools, func(t Tool) bool { return t.Name == name }); i >= 0 {
		return &c.Tools[i]
	}
	return nil
}

// ErrorText is what the model reads for a code of the desktop. The code itself is never passed on.
func (c *Catalog) ErrorText(code string) string {
	if text, ok := c.ErrorCodes[code]; ok {
		return text
	}
	return c.ErrorCodes["failed"]
}

// Arguments checks the arguments a model wrote for the tool and returns them rewritten:
// only what was checked goes on.
func (t *Tool) Arguments(text string) (string, bool) {
	return check(t.parameters, text, "")
}

// Result checks the result of the tool as the desktop sent it and returns it rewritten.
// today is the desktop's date, "YYYY-MM-DD"; a date far from it is refused, so that a
// birth date cannot pass for an appointment.
func (t *Tool) Result(text, today string) (string, bool) {
	return check(t.result, text, today)
}

func check(s *schema, text, today string) (string, bool) {
	var value any
	if err := decodeStrict([]byte(text), &value); err != nil || !s.accepts(value, today) {
		return "", false
	}
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", false
	}
	return strings.TrimSuffix(out.String(), "\n"), true
}
