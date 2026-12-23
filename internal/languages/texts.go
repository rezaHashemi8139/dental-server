package languages

import (
	"encoding/json"
	"fmt"
)

// Texts returns one top-level section of a shipped language, for the few files that the server
// itself writes for people. A text's key is its path in the section, e.g. "fields.owner".
func Texts(code, section string) (map[string]string, error) {
	content, err := files.ReadFile("files/" + code + ".json")
	if err != nil {
		return nil, err
	}
	var file map[string]any
	if err := json.Unmarshal(content, &file); err != nil {
		return nil, fmt.Errorf("language file %s: %w", code, err)
	}
	tree, ok := file[section].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("language file %s has no section %q", code, section)
	}
	texts := map[string]string{}
	var walk func(prefix string, node map[string]any)
	walk = func(prefix string, node map[string]any) {
		for key, value := range node {
			switch v := value.(type) {
			case map[string]any:
				walk(prefix+key+".", v)
			case string:
				texts[prefix+key] = v
			}
		}
	}
	walk("", tree)
	return texts, nil
}
