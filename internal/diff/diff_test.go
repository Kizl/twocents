package diff

import (
	"strings"
	"testing"
)

func TestAddedLinesAndUnified(t *testing.T) {
	old := "a\nb\nc\nd\ne\nf\ng\nh\n"
	nu := "a\nb\nX\nc\nd\ne\nf\ng\nY\n"
	r := Lines(old, nu)
	if len(r.Added) != 2 || r.Added[0] != (AddedLine{3, "X"}) || r.Added[1] != (AddedLine{9, "Y"}) {
		t.Fatalf("added = %+v", r.Added)
	}
	u := r.Unified("f.txt", 1)
	for _, want := range []string{"--- a/f.txt", "+X", "-h", "+Y", "@@ -2,2 +2,3 @@"} {
		if !strings.Contains(u, want) {
			t.Errorf("unified missing %q:\n%s", want, u)
		}
	}
}

func TestNewFileAndNoChange(t *testing.T) {
	r := Lines("", "x\ny\n")
	if len(r.Added) != 2 || r.Added[1].Line != 2 {
		t.Fatalf("added = %+v", r.Added)
	}
	if !strings.Contains(r.Unified("n", 3), "@@ -0,0 +1,2 @@") {
		t.Errorf("bad header: %s", r.Unified("n", 3))
	}
	if Lines("same\n", "same\n").Unified("s", 3) != "" {
		t.Error("expected empty diff")
	}
}

func TestLargeMiddleFallsBack(t *testing.T) {
	var a, b strings.Builder
	for i := 0; i < 3000; i++ {
		a.WriteString("old\n")
		b.WriteString("new\n")
	}
	r := Lines(a.String(), b.String())
	if len(r.Added) != 3000 {
		t.Fatalf("added = %d", len(r.Added))
	}
}
