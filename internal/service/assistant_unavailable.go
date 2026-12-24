package service

import (
	"errors"
	"fmt"
	"strings"

	"dental-server/internal/languages"
)

// setUnavailable notes the tools that the desktop cannot offer here, whatever the user's role is: on a
// phone, or with a currency the app cannot record payments in. A name that is unknown, or offered too, is an error.
func (o *offer) setUnavailable(names []string) error {
	for _, name := range names {
		tool := o.catalog.Find(name)
		if tool == nil || o.find(name) != nil {
			return errors.New("not a tool that is unavailable")
		}
		o.unavailable = append(o.unavailable, tool)
	}
	return nil
}

// unavailableRule is told apart from what the role does not allow, or the model sends the user to the owner
// of the clinic for something no role can do here.
func (o *offer) unavailableRule() string {
	if len(o.unavailable) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nThese actions are not possible here, whatever the user's role is:")
	for _, t := range o.unavailable {
		b.WriteString("\n- " + t.Name)
		if t.Unavailable != "" {
			b.WriteString(": " + t.Unavailable)
		}
	}
	b.WriteString("\nIf the user asks for one of them, say in one short sentence, in the user's words, that it is not possible here and where it is done. " +
		"Never say that their role or a permission is the reason, do not try another way, and do not ask for details.")
	return b.String()
}

// pageNames puts the app's own names of its pages, in the user's language, in place of "{finance}" and
// the others in a catalogue's texts.
var pageNames = mustPageNames()

func mustPageNames() map[string]*strings.Replacer {
	all, err := languages.Load()
	if err != nil {
		panic(err)
	}
	pages := map[string]*strings.Replacer{}
	for _, l := range all {
		var names []string
		for _, page := range []struct{ placeholder, section, key string }{
			{"{finance}", "patients", "records.finance.title"},
			{"{employees}", "nav", "employees"},
			{"{roles}", "nav", "roles"},
		} {
			texts, err := languages.Texts(l.Code, page.section)
			if err != nil || texts[page.key] == "" {
				panic(fmt.Sprintf("language file %s: no %s.%s: %v", l.Code, page.section, page.key, err))
			}
			names = append(names, page.placeholder, texts[page.key])
		}
		pages[l.Code] = strings.NewReplacer(names...)
	}
	return pages
}
