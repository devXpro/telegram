package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// The hub's GET /hub/v1/usage (family-hub docs/CONTRACT.md, "Usage"; manifest `usage: true`): the bytes the module
// keeps for each account and the bytes of no account, sizes only. The hub signs it with scope "usage"; the names are
// kept here rather than taken from the hub's package.
const (
	scopeUsage = "usage"
	pathUsage  = "/hub/v1/usage"
	// usageTTL is how long an answer is kept: the hub asks at most every 10 minutes, and one scan of the database
	// serves every ask within it.
	usageTTL = 5 * time.Minute
)

// usage is the answer of GET /hub/v1/usage.
type usage struct {
	Accounts []accountUsage `json:"accounts"`
	Shared   int64          `json:"shared"`
}

// accountUsage is one account's bytes.
type accountUsage struct {
	Account string `json:"account"`
	Bytes   int64  `json:"bytes"`
}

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
	last *usage
}

func (u *usageCache) get(ctx context.Context) (usage, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.last != nil && u.now().Sub(u.at) < usageTTL {
		return *u.last, nil
	}
	accounts, shared, err := u.src.Usage(ctx)
	if err != nil {
		return usage{}, err
	}
	out := usage{Accounts: make([]accountUsage, 0, len(accounts)), Shared: shared}
	for acc, n := range accounts {
		out.Accounts = append(out.Accounts, accountUsage{Account: acc, Bytes: n})
	}
	slices.SortFunc(out.Accounts, func(a, b accountUsage) int { return strings.Compare(a.Account, b.Account) })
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
