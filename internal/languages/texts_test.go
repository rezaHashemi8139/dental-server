package languages

import "testing"

func TestTexts(t *testing.T) {
	texts, err := Texts("en", "aiStatement")
	if err != nil || texts["fields.totalDue"] != "Total due" {
		t.Errorf("texts = %v, %v", texts, err)
	}
	for _, c := range [][2]string{{"xx", "aiStatement"}, {"en", "nothing"}} {
		if texts, err := Texts(c[0], c[1]); err == nil {
			t.Errorf("%s, %s: no error, got %v", c[0], c[1], texts)
		}
	}
}
