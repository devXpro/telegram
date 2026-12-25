package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/devXpro/family-hub/pkg/contract"
)

// fakeUsage is a store's usage that counts its scans.
type fakeUsage struct {
	accounts map[string]int64
	shared   int64
	err      error
	scans    int
}

func (f *fakeUsage) Usage(context.Context) (map[string]int64, int64, error) {
	f.scans++
	return f.accounts, f.shared, f.err
}

func TestUsage(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	src := &fakeUsage{accounts: map[string]int64{"acc_b": 300, "acc_a": 1200}, shared: 40}
	s := &server{log: zap.NewNop(), usage: &usageCache{src: src, now: func() time.Time { return now }}}
	get := func() (int, string) {
		w := httptest.NewRecorder()
		s.serveUsage(w, httptest.NewRequest(http.MethodGet, contract.PathUsage, nil))
		return w.Code, w.Body.String()
	}

	code, body := get()
	require.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `{"accounts":[{"account":"acc_a","bytes":1200},{"account":"acc_b","bytes":300}],"shared":40}`, body,
		"the bytes of each account, sorted by account, and the rest")
	assert.Equal(t, 1, src.scans)

	src.accounts = map[string]int64{"acc_a": 5}
	now = now.Add(usageTTL - time.Second)
	_, again := get()
	assert.Equal(t, body, again, "kept for 5 minutes")
	assert.Equal(t, 1, src.scans, "one scan serves every ask within them")

	now = now.Add(time.Second)
	_, body = get()
	assert.JSONEq(t, `{"accounts":[{"account":"acc_a","bytes":5}],"shared":40}`, body, "scanned again after them")
	assert.Equal(t, 2, src.scans)

	src.accounts, src.shared = nil, 0
	now = now.Add(usageTTL)
	_, body = get()
	var u contract.Usage
	require.NoError(t, json.Unmarshal([]byte(body), &u))
	assert.JSONEq(t, `{"accounts":[],"shared":0}`, body, "accounts is never null")

	src.err = errors.New("store: the database does not answer")
	now = now.Add(usageTTL)
	code, body = get()
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.NotContains(t, body, "database", "no detail")
	src.err = nil
	code, _ = get()
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, 5, src.scans, "a failed scan is not kept")
}
