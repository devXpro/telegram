package store_test

import (
	"testing"

	"github.com/devXpro/telegram/internal/store"
	"github.com/devXpro/telegram/internal/store/storetest"
)

func TestMemory(t *testing.T) {
	storetest.Run(t, func(*testing.T) store.Store { return store.NewMemory() })
}
