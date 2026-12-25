package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/devXpro/family-hub/pkg/contract"
)

// usageTTL is how long an answer of the hub's GET /hub/v1/usage (family-hub docs/CONTRACT.md, "Usage") is kept:
// the hub asks at most every 10 minutes, and one scan of the database serves every ask within it.
const usageTTL = 5 * time.Minute

// usageSource measures the store (core.Service.Usage).
type usageSource interface {
	Usage(ctx context.Context) (map[string]int64, int64, error)
}

// usageCache keeps the last answer for usageTTL. One scan runs at a time; a failed one is not kept.
type usageCache struct {
	src usageSource
	now func() time.Time

	mu   sync.Mutex
	at   time.Time
	last *contract.Usage
}

func (u *usageCache) get(ctx context.Context) (contract.Usage, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.last != nil && u.now().Sub(u.at) < usageTTL {
		return *u.last, nil
	}
	accounts, shared, err := u.src.Usage(ctx)
	if err != nil {
		return contract.Usage{}, err
	}
	out := contract.Usage{Accounts: make([]contract.AccountUsage, 0, len(accounts)), Shared: shared}
	for acc, n := range accounts {
		out.Accounts = append(out.Accounts, contract.AccountUsage{Account: acc, Bytes: n})
	}
	slices.SortFunc(out.Accounts, func(a, b contract.AccountUsage) int { return strings.Compare(a.Account, b.Account) })
	u.last, u.at = &out, u.now()
	return out, nil
}

func (s *server) serveUsage(w http.ResponseWriter, r *http.Request) {
	u, err := s.usage.get(r.Context())
	if err != nil {
		s.log.Error("the usage could not be measured", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	writeJSON(w, http.StatusOK, u)
}
