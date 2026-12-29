package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/obstalabs/hivebus/internal/outbound"
)

// WO-445@v1: every call the client makes to a bus ends. One call, connecting, sending and reading its reply together,
// takes at most clientRequestLimit; near the end of a command's --timeout it takes what is left of it, but never less
// than clientCallFloor. A reply is read up to clientReplyLimit. `watch` limits connecting and the headers only, since
// its stream stays open. Variables so tests can lower them.
var (
	clientRequestLimit       = 30 * time.Second
	clientCallFloor          = 2 * time.Second
	clientReplyLimit   int64 = 64 << 20
)

// WO-482@v1: the client of every command but say, inbox and listen, which have their own dialer; none follows a
// redirect.
var plainClient = outbound.Client(nil)

// WO-445@v1: the context of one call; remaining is what is left of the command's --timeout, and a command without
// one passes clientRequestLimit
func boundCall(ctx context.Context, remaining time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	limit := clientRequestLimit
	if remaining < limit {
		limit = max(remaining, clientCallFloor)
	}
	return context.WithTimeout(ctx, limit)
}

// WO-445@v1: reads a whole reply, or refuses one larger than clientReplyLimit instead of cutting it
func readReply(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, clientReplyLimit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > clientReplyLimit {
		return nil, fmt.Errorf("the reply is larger than %d bytes", clientReplyLimit)
	}
	return data, nil
}
