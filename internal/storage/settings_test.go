package storage

import (
	"bytes"
	"context"
	"sync"
	"testing"
)

func TestSessionKeyGeneratesAndPersists(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	first, err := db.SessionKey(ctx, nil)
	if err != nil {
		t.Fatalf("first SessionKey: %v", err)
	}
	if len(first) != keyLen {
		t.Fatalf("key length = %d, want %d", len(first), keyLen)
	}

	second, err := db.SessionKey(ctx, nil)
	if err != nil {
		t.Fatalf("second SessionKey: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("SessionKey returned a different key on the second call")
	}
}

func TestDataKeyOverridePersists(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	override := bytes.Repeat([]byte{0xAB}, keyLen)
	got, err := db.DataKey(ctx, override)
	if err != nil {
		t.Fatalf("DataKey override: %v", err)
	}
	if !bytes.Equal(got, override) {
		t.Fatal("override not returned")
	}

	stored, err := db.DataKey(ctx, nil)
	if err != nil {
		t.Fatalf("DataKey nil: %v", err)
	}
	if !bytes.Equal(stored, override) {
		t.Fatal("override not persisted for later nil read")
	}
}

func TestSessionKeyConcurrentCallersConverge(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	const n = 16
	keys := make([][]byte, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			k, err := db.SessionKey(ctx, nil)
			if err != nil {
				t.Errorf("goroutine %d: %v", i, err)
				return
			}
			keys[i] = k
		}(i)
	}
	wg.Wait()

	first := keys[0]
	if len(first) != keyLen {
		t.Fatalf("key length = %d, want %d", len(first), keyLen)
	}
	for i, k := range keys {
		if !bytes.Equal(k, first) {
			t.Fatalf("goroutine %d got a divergent key: %x != %x", i, k, first)
		}
	}
	// And a fresh read returns the same persisted key.
	stored, err := db.SessionKey(ctx, nil)
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if !bytes.Equal(stored, first) {
		t.Fatal("persisted key differs from the one racers converged on")
	}
}

func TestSessionAndDataKeyAreIndependent(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	sk, _ := db.SessionKey(ctx, nil)
	dk, _ := db.DataKey(ctx, nil)
	if bytes.Equal(sk, dk) {
		t.Fatal("session and data keys should differ")
	}
}
