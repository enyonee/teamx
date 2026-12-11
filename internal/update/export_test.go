package update

import "context"

// Get exposes Source.get to the tests.
func Get(s Source, ctx context.Context, url string) ([]byte, error) { return s.get(ctx, url, 1<<20) }
