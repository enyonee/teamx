package proc

import (
	"os"
	"testing"
)

func TestAncestors(t *testing.T) {
	a := Ancestors(4)
	if len(a) == 0 || a[0] != os.Getppid() {
		t.Fatalf("ancestors %v, parent %d", a, os.Getppid())
	}
	for _, p := range a {
		if p <= 1 {
			t.Fatalf("ancestors %v list pid %d", a, p)
		}
	}
	if len(Ancestors(1)) != 1 {
		t.Fatal("n not respected")
	}
}
