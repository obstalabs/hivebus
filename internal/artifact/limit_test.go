package artifact

import (
	"context"
	"testing"
)

// WO-488@v2: an upload has the limit a read has, so nothing is stored that can never be read back
func TestPutRefusesWhatGetWouldNotReturn(t *testing.T) {
	was := maxBodyBytes
	t.Cleanup(func() { maxBodyBytes = was })
	maxBodyBytes = 8

	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(context.Background(), PutInput{Body: []byte("12345678")}); err != nil {
		t.Errorf("at the limit: %v", err)
	}
	over := PutInput{Body: []byte("123456789")}
	if _, err := Describe(over); err == nil {
		t.Error("Describe accepts a body over the limit")
	}
	if manifest, err := store.Put(context.Background(), over); err == nil {
		t.Errorf("stored a body over the limit: %+v", manifest)
	}
}

// WO-488@v3: the same at the limit in force, without storing a gigabyte: one byte more is refused
func TestPutRefusesOverTheRealLimit(t *testing.T) {
	over := PutInput{Body: make([]byte, maxBodyBytes+1)}
	if _, err := Describe(over); err == nil {
		t.Error("Describe accepts a body over the limit")
	}
}
