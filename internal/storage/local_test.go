package storage

import (
	"context"
	"testing"
)

func TestLocalDeleteOfMissingObjectSucceeds(t *testing.T) {
	store := &Local{root: t.TempDir()}
	if err := store.Delete(context.Background(), "files/missing"); err != nil {
		t.Fatal(err)
	}
}
