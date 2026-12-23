package runtime

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-27: two roles keep operator and worker powers apart
type Role string

// WO-27: the operator and worker role names
const (
	RoleOperator Role = "operator"
	RoleWorker   Role = "worker"
)

// WO-17: marks signed keys so they are verified, not looked up
const signedTokenPrefix = "hbk1."

// BuiltInAPIVerifyKey is set at build time via -ldflags for release builds.
// WO-17: a key a build may embed to verify signed API keys
var BuiltInAPIVerifyKey string

// WO-27: one credential, stored as a hash with its role
type TokenEntry struct {
	ID      string `json:"id"`
	KeyHash string `json:"key_hash,omitempty"`
	Role    Role   `json:"role"`
	// WO-418: what the operator grants this ID; a worker cannot state any of it.
	Handles      []HandleGrant `json:"handles,omitempty"`
	ChannelRoles []string      `json:"channel_roles,omitempty"`
	Capabilities []string      `json:"capabilities,omitempty"`
}

// WO-27: the set of credentials the server accepts
type KeyStore struct {
	keys      map[string]*TokenEntry
	publicKey ed25519.PublicKey
}

// WO-17: subject, role and expiry carried inside a signed key
type SignedTokenClaims struct {
	Subject   string `json:"sub"`
	Role      Role   `json:"role"`
	ExpiresAt int64  `json:"exp"`
	NotBefore int64  `json:"nbf,omitempty"`
	IssuedAt  int64  `json:"iat,omitempty"`
	KeyID     string `json:"kid,omitempty"`
}

// WO-27: credentials load from a file at startup
func LoadKeyStore(path string) (*KeyStore, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read token file: %w", err)
	}

	return ParseKeyStore(data)
}

// WO-27: rejects malformed credential entries up front
func ParseKeyStore(data []byte) (*KeyStore, error) {
	// WO-414: a field the server does not know may be a grant it would silently ignore.
	var entries []TokenEntry
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("parse token store: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("parse token store: unexpected data after the list")
	}
	if err := refuseRepeatedFields(data); err != nil {
		return nil, fmt.Errorf("parse token store: %w", err)
	}

	keys := make(map[string]*TokenEntry, len(entries))
	roles := make(map[string]Role, len(entries))
	grants := newGrantSet()
	for i := range entries {
		if strings.TrimSpace(entries[i].ID) == "" {
			return nil, fmt.Errorf("token entry %d is missing id", i)
		}
		if strings.TrimSpace(entries[i].KeyHash) == "" {
			return nil, fmt.Errorf("token entry %q is missing key_hash", entries[i].ID)
		}
		if entries[i].Role != RoleOperator && entries[i].Role != RoleWorker {
			return nil, fmt.Errorf("token entry %q has unsupported role %q", entries[i].ID, entries[i].Role)
		}

		// WO-414: one ID form; one meaning per key and per ID. Two keys for one ID are for rotation.
		if !model.ValidID(entries[i].ID) {
			return nil, fmt.Errorf("token entry %d: id %q is not a valid ID (letters, digits and . _ : @ / -, 1 to 128)", i, entries[i].ID)
		}
		if _, repeated := keys[entries[i].KeyHash]; repeated {
			return nil, fmt.Errorf("token entry %q repeats a key_hash", entries[i].ID)
		}
		if role, seen := roles[entries[i].ID]; seen && role != entries[i].Role {
			return nil, fmt.Errorf("token entries for %q differ in role", entries[i].ID)
		}
		roles[entries[i].ID] = entries[i].Role
		if err := grants.add(entries[i]); err != nil {
			return nil, err
		}
		keys[entries[i].KeyHash] = &entries[i]
	}

	return &KeyStore{keys: keys}, nil
}

// WO-414: the decoder keeps the last of two equal fields, matching names without case, so a file could
// read one way and load another. Run after a successful decode, so every value is a single token.
// WO-418: at every depth, because an entry holds lists and objects.
func refuseRepeatedFields(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if first, err := decoder.Token(); err != nil || first != json.Delim('[') {
		return errors.New("a list of entries is required")
	}
	return refuseRepeatedIn(decoder, json.Delim('['))
}

// WO-418: reads to the end of the object or list that was just opened.
func refuseRepeatedIn(decoder *json.Decoder, opened json.Delim) error {
	var seen []string
	for decoder.More() {
		if opened == json.Delim('{') {
			name, err := decoder.Token()
			if err != nil {
				return err
			}
			key, _ := name.(string)
			// EqualFold, because that is how the decoder matches a name to a field.
			if slices.ContainsFunc(seen, func(other string) bool { return strings.EqualFold(other, key) }) {
				return fmt.Errorf("field %q appears twice in one object", key)
			}
			seen = append(seen, key)
		}
		value, err := decoder.Token()
		if err != nil {
			return err
		}
		if delim, ok := value.(json.Delim); ok {
			if err := refuseRepeatedIn(decoder, delim); err != nil {
				return err
			}
		}
	}
	_, err := decoder.Token() // the closing bracket
	return err
}

// WO-17: accepts signed keys using only a public key
func NewSignedKeyStore(encodedPublicKey string) (*KeyStore, error) {
	publicKey, err := parseVerifyKey(encodedPublicKey)
	if err != nil {
		return nil, err
	}

	return &KeyStore{publicKey: publicKey}, nil
}

// WO-27: tokens are looked up by their hash
func HashToken(raw string) string {
	hash := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(hash[:])
}

// WO-27: resolves a presented token to its entry
func (ks *KeyStore) Lookup(rawToken string) *TokenEntry {
	return ks.LookupAt(rawToken, time.Now().UTC())
}

// WO-17: lookup at a given time, so expiry is testable
func (ks *KeyStore) LookupAt(rawToken string, now time.Time) *TokenEntry {
	if ks == nil {
		return nil
	}

	if strings.HasPrefix(rawToken, signedTokenPrefix) {
		entry, err := ks.lookupSignedToken(rawToken, now)
		if err != nil {
			return nil
		}
		return entry
	}

	return ks.keys[HashToken(rawToken)]
}

// WO-27: a bearer token is required when auth is on
func authenticateRequest(ks *KeyStore, w http.ResponseWriter, r *http.Request) (*TokenEntry, bool) {
	if ks == nil {
		return nil, true
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		writeError(w, http.StatusUnauthorized, fmt.Errorf("missing or invalid Authorization header"))
		return nil, false
	}

	entry := ks.Lookup(strings.TrimPrefix(auth, "Bearer "))
	if entry == nil {
		writeError(w, http.StatusUnauthorized, fmt.Errorf("invalid bearer token"))
		return nil, false
	}

	return entry, true
}

// WO-17: checks the signature before trusting any claim
func (ks *KeyStore) lookupSignedToken(rawToken string, now time.Time) (*TokenEntry, error) {
	if ks == nil || len(ks.publicKey) == 0 {
		return nil, fmt.Errorf("signed api key verification is not configured")
	}

	rest := strings.TrimPrefix(rawToken, signedTokenPrefix)
	parts := strings.Split(rest, ".")
	if len(parts) != 2 {
		return nil, fmt.Errorf("signed api key must contain payload and signature")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("decode signed api key payload: %w", err)
	}

	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("decode signed api key signature: %w", err)
	}

	if !ed25519.Verify(ks.publicKey, payloadBytes, signature) {
		return nil, fmt.Errorf("signed api key signature verification failed")
	}

	var claims SignedTokenClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, fmt.Errorf("parse signed api key claims: %w", err)
	}
	if err := claims.Validate(now); err != nil {
		return nil, err
	}

	return &TokenEntry{
		ID:   claims.Subject,
		Role: claims.Role,
	}, nil
}

// WO-17: incomplete or expired claims are refused
func (claims SignedTokenClaims) Validate(now time.Time) error {
	switch {
	case strings.TrimSpace(claims.Subject) == "":
		return fmt.Errorf("signed api key is missing subject")
	case !slices.Contains([]Role{RoleOperator, RoleWorker}, claims.Role):
		return fmt.Errorf("signed api key has unsupported role %q", claims.Role)
	case claims.ExpiresAt <= 0:
		return fmt.Errorf("signed api key is missing expiry")
	}

	if now.IsZero() {
		now = time.Now().UTC()
	}

	nowUnix := now.Unix()
	if claims.NotBefore != 0 && nowUnix < claims.NotBefore {
		return fmt.Errorf("signed api key is not valid yet")
	}
	if nowUnix >= claims.ExpiresAt {
		return fmt.Errorf("signed api key is expired")
	}

	return nil
}

// WO-17: accepts only a well-formed public key
func parseVerifyKey(value string) (ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil, fmt.Errorf("api verify key is required")
	}

	for _, encoding := range []*base64.Encoding{
		base64.RawStdEncoding,
		base64.StdEncoding,
		base64.RawURLEncoding,
		base64.URLEncoding,
	} {
		publicKey, err := encoding.DecodeString(trimmed)
		if err != nil {
			continue
		}
		if len(publicKey) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("api verify key must decode to %d bytes", ed25519.PublicKeySize)
		}
		return ed25519.PublicKey(publicKey), nil
	}

	return nil, fmt.Errorf("api verify key must be base64 encoded")
}
