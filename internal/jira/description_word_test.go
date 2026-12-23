package jira

import "testing"

func TestDescriptionWord(t *testing.T) {
	for _, c := range []struct{ text, root, want string }{
		{"Code-review completed", "code-review", "Code-review"},
		{"after the code reviews", "code review", "code reviews"},
		{"Прошло гейтом", "Гейт", "гейтом"},
		{"the gate", "gate", "gate"},
		{"navigate the aggregate", "gate", ""},
		{"code", "code-review", ""},
	} {
		if got, ok := DescriptionWord(c.text, c.root); got != c.want || ok != (c.want != "") {
			t.Errorf("DescriptionWord(%q, %q) = %q, %v; want %q", c.text, c.root, got, ok, c.want)
		}
	}
}
