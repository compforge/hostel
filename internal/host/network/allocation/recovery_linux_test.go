//go:build linux

package allocation

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestAllocationStoreCarrierChangeAndMalformedRecord(t *testing.T) {
	root := t.TempDir()
	cleanup := func(context.Context, Record) error {
		t.Fatal("untrusted or foreign record reached kernel cleanup")
		return nil
	}
	store, err := Open(t.Context(), root, cleanup)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.Add(Record{Kind: "uid", Key: "bed-owner", Name: "hu_0123456789abcdef", UID: 4294967294})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	record.Boot = "previous-boot"
	raw, _ := json.Marshal(record)
	path := filepath.Join(root, record.Name+".json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	// A changed carrier must not require nft or mutate the current namespace.

	recovered, err := Open(t.Context(), root, cleanup)
	if err != nil {
		t.Fatal(err)
	}
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stale carrier record remains: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"kind":"uid","owner":"bed","name":"../../foreign"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if recovered, err := Open(t.Context(), root, cleanup); err == nil {
		recovered.Close()
		t.Fatal("malformed ownership record was ignored")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("malformed record was discarded:", err)
	}
}
