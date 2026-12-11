package core

import "testing"

// Migrations live in one list and apply in list order; the versions must be 1..N with no gaps,
// so that every server applies them in the same order.
func TestMigrationsOrdered(t *testing.T) {
	for i, m := range migrations {
		if m.version != i+1 {
			t.Fatalf("migration #%d has version %d, want %d", i, m.version, i+1)
		}
	}
	if len(migrations) != 12 {
		t.Fatalf("got %d migrations, want 12", len(migrations))
	}
}
