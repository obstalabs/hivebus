package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// WO-445@v3: every byte of an event counts towards its limit, whichever way its lines end
func TestWatchCountsEveryByteOfAnEvent(t *testing.T) {
	const limit = 64
	for name, line := range map[string]string{"lines ending in LF": ":a\n", "lines ending in CRLF": ":\r\n"} {
		clientLimits(t, time.Minute, time.Minute, limit)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, strings.Repeat(line, limit/len(line)+1))
		}))
		err := endsWithin(t, context.Background(), 5*time.Second, newWatchCommand(), "thread", "--addr", server.URL)
		server.Close()
		if err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Errorf("%s: watch = %v, want the size refused", name, err)
		}
	}
}
