package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/runtime"
)

// WO-424@v2: a token file and a verification key work together; signed operator keys are unchanged
func TestLoadKeyStoreTakesTokenFileAndVerifyKey(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}
	data, err := json.Marshal([]runtime.TokenEntry{
		{ID: "worker.file", KeyHash: runtime.HashToken("from-the-file"), Role: runtime.RoleWorker},
	})
	if err != nil {
		t.Fatalf("Marshal(entries) error = %v", err)
	}
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	signed := func(subject string, role runtime.Role) string {
		return mustSignedToken(t, privateKey, runtime.SignedTokenClaims{
			Subject: subject, Role: role, ExpiresAt: time.Now().Add(time.Hour).Unix(),
		})
	}

	for name, source := range map[string]struct{ flag, file, inline string }{
		"flag":      {flag: path},
		"file name": {file: path},
		"inline":    {inline: string(data)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HIVEBUS_API_VERIFY_KEY", base64.StdEncoding.EncodeToString(publicKey))
			t.Setenv("HIVEBUS_TOKENS_FILE", source.file)
			t.Setenv("HIVEBUS_TOKENS_JSON", source.inline)

			keys, err := loadKeyStore(source.flag, false)
			if err != nil {
				t.Fatalf("loadKeyStore() error = %v", err)
			}
			if entry := keys.Lookup("from-the-file"); entry == nil || entry.ID != "worker.file" {
				t.Errorf("file token = %#v", entry)
			}
			if entry := keys.Lookup(signed("operator.sig", runtime.RoleOperator)); entry == nil {
				t.Errorf("signed operator key refused")
			}
			if entry := keys.Lookup(signed("worker.file", runtime.RoleOperator)); entry == nil {
				t.Errorf("a signed operator key under a worker's ID refused")
			}
			if entry := keys.Lookup(signed("worker.other", runtime.RoleWorker)); entry != nil {
				t.Errorf("signed worker key = %#v, want refused", entry)
			}
		})
	}
}

// WO-424@v2: a built-in verification key is not added to configured tokens
func TestLoadKeyStoreKeepsBuiltInKeyOutOfTokens(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}
	restore := runtime.BuiltInAPIVerifyKey
	runtime.BuiltInAPIVerifyKey = base64.StdEncoding.EncodeToString(publicKey)
	defer func() { runtime.BuiltInAPIVerifyKey = restore }()
	t.Setenv("HIVEBUS_API_VERIFY_KEY", "")
	t.Setenv("HIVEBUS_TOKENS_FILE", "")
	t.Setenv("HIVEBUS_TOKENS_JSON", "[]")

	keys, err := loadKeyStore("", false)
	if err != nil {
		t.Fatalf("loadKeyStore() error = %v", err)
	}
	signed := mustSignedToken(t, privateKey, runtime.SignedTokenClaims{
		Subject: "operator.sig", Role: runtime.RoleOperator, ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	if entry := keys.Lookup(signed); entry != nil {
		t.Errorf("a key signed for the built-in key = %#v, want refused", entry)
	}
}

// WO-424@v2: a verification key that does not parse stops the start even beside a token file
func TestLoadKeyStoreRefusesBadVerifyKeyBesideTokens(t *testing.T) {
	t.Setenv("HIVEBUS_API_VERIFY_KEY", "not-a-key")
	t.Setenv("HIVEBUS_TOKENS_FILE", "")
	t.Setenv("HIVEBUS_TOKENS_JSON", "[]")

	if _, err := loadKeyStore("", false); err == nil {
		t.Fatal("loadKeyStore() expected an error")
	}
}
