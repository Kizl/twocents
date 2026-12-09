package glob

import "testing"

func TestMatch(t *testing.T) {
	cases := []struct {
		pat, name string
		want      bool
	}{
		{"**/*.py", "app.py", true},
		{"**/*.py", "a/b/app.py", true},
		{"**/*.py", "app.go", false},
		{"migrations/**", "migrations/001.sql", true},
		{"migrations/**", "migrations", true},
		{"migrations/**", "src/migrations/001.sql", false},
		{"**/migrations/*.sql", "db/migrations/001.sql", true},
		{"**", "anything/at/all", true},
		{"src/*.go", "src/a/b.go", false},
	}
	for _, c := range cases {
		if got := Match(c.pat, c.name); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.pat, c.name, got, c.want)
		}
	}
}
