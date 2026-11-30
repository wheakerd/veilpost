package nodes_test

import (
	"context"
	"testing"
)

// Node names and IDs reject NUL before any query.
func TestNULIsRejectedBeforeStorage(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, _, err := f.nodes.Create(ctx, f.session, "edge\x00", testPassword)
	expectCode(t, err, "INVALID_NAME")
	_, err = f.nodes.Revoke(ctx, f.session, "node\x00", testPassword)
	expectCode(t, err, "NODE_NOT_FOUND")
}
