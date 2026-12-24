package embed_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/embed"
)

// WO-424@v2: an embedded server authenticates workers from a token file, alone or beside a verification key
func TestServeLocalWithTokensFile(t *testing.T) {
	verifyKey, signedKey := signedKeyFor(t, "operator")
	for name, key := range map[string]string{"alone": "", "with a verify key": verifyKey} {
		t.Run(name, func(t *testing.T) {
			root := shortSocketRoot(t)
			sock := filepath.Join(root, "hb.sock")
			hash := sha256.Sum256([]byte("from-the-file"))
			tokens := filepath.Join(root, "tokens.json ")
			entry := `[{"id":"embed-worker","role":"worker","key_hash":"` + hex.EncodeToString(hash[:]) + `"}]`
			if err := os.WriteFile(tokens, []byte(entry), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
			cfg := newConfig(t, root)
			cfg.AuthDisabled = false
			cfg.APIVerifyKey = key
			cfg.TokensFile = tokens

			srv, err := embed.ServeLocal(context.Background(), unixListener(t, sock), cfg)
			if err != nil {
				t.Fatalf("ServeLocal: %v", err)
			}
			t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

			signedWant := http.StatusUnauthorized
			if key != "" {
				signedWant = http.StatusNotFound
			}
			for bearer, want := range map[string]int{
				"": http.StatusUnauthorized, "from-the-file": http.StatusNotFound, signedKey: signedWant,
			} {
				code, err := unixGetWithAuth(t, sock, "/v0/agents/sessions/missing/inbox", bearer)
				if err != nil || code != want {
					t.Errorf("inbox = %d, %v, want %d", code, err, want)
				}
			}
			if code, err := unixGetWithAuth(t, sock, "/v0/threads/missing", "from-the-file"); err != nil ||
				code != http.StatusForbidden {
				t.Errorf("worker on an operator route = %d, %v, want 403", code, err)
			}
		})
	}
}

// WO-424@v2: any path that is set is a token file, as in serve
func TestServeLocalOpensABlankLookingTokensPath(t *testing.T) {
	root := shortSocketRoot(t)
	cfg := newConfig(t, root)
	cfg.TokensFile = "   "

	ln := unixListener(t, filepath.Join(root, "hb.sock"))
	defer func() { _ = ln.Close() }()
	_, err := embed.ServeLocal(context.Background(), ln, cfg)
	if err == nil || !strings.Contains(err.Error(), "AuthDisabled cannot be combined") {
		t.Fatalf("ServeLocal() error = %v, want the path refused with auth disabled", err)
	}
}

// WO-424@v2: auth off takes no token file
func TestServeLocalRefusesTokensFileWithAuthDisabled(t *testing.T) {
	root := shortSocketRoot(t)
	cfg := newConfig(t, root)
	cfg.TokensFile = filepath.Join(root, "tokens.json")

	ln := unixListener(t, filepath.Join(root, "hb.sock"))
	defer func() { _ = ln.Close() }()
	_, err := embed.ServeLocal(context.Background(), ln, cfg)
	if err == nil || !strings.Contains(err.Error(), "AuthDisabled cannot be combined") {
		t.Fatalf("ServeLocal() error = %v, want the token file refused with auth disabled", err)
	}
}
