package spaces

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"petalbook.app/core/engine/space"
)

// The time for a connection can end between two commands of Git: the person is
// told that, not that something unknown went wrong.
func TestAConnectionThatRanOutOfTimeSaysSo(t *testing.T) {
	t.Parallel()
	err := asConnectFailure(fmt.Errorf("upload: %w", context.DeadlineExceeded))
	var ue *space.UnavailableError
	if !errors.As(err, &ue) || !strings.Contains(ue.Msg, "took too long") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	if err := asConnectFailure(context.Canceled); !errors.Is(err, context.Canceled) || errors.As(err, &ue) {
		t.Fatalf("a connection that was given up: %v", err)
	}
}
