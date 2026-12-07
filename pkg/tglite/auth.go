package tglite

import (
	"context"
	"errors"
	"fmt"

	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tl"
)

// needsImport reports whether a request to dc needs the authorization imported there first: the session is logged
// in, dc is not the home DC, and dc's key has no import yet.
func (c *Client) needsImport(dc int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sess.UserID != 0 && dc != c.sess.HomeDC && !c.sess.DCs[dc].Imported
}

// authorize makes sure dc accepts the session. A logged-in session's authorization lives on its home DC; another DC
// gets it exported from there (auth.exportAuthorization) and imported (auth.importAuthorization), once per DC and
// auth key, marked in the session. Requests to the same DC wait for one import.
func (c *Client) authorize(ctx context.Context, rs *runState, dc int) error {
	if !c.needsImport(dc) {
		return nil
	}
	token := rs.importToken(dc)
	select {
	case <-token:
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	defer func() { token <- struct{}{} }()
	if !c.needsImport(dc) {
		return nil
	}

	// Both go to a fixed DC, so neither follows a migration nor imports anything itself.
	exported, err := c.call(ctx, request{dc: c.homeDC(), noAuth: true}, "auth.exportAuthorization", tl.F("dc_id", dc))
	if err != nil {
		return fmt.Errorf("tglite: export the authorization to DC %d: %w", dc, err)
	}
	id, okID := exported.Long("id")
	data, okData := exported.Bytes("bytes")
	if !exported.Is("auth.exportedAuthorization") || !okID || !okData {
		return fmt.Errorf("tglite: export the authorization to DC %d: %w", dc, errors.New("unexpected answer"))
	}
	// The exported bytes are good for one import: the import is not repeated blindly.
	if _, err := c.call(ctx, request{dc: dc, noAuth: true, once: true}, "auth.importAuthorization",
		tl.F("id", id), tl.F("bytes", data)); err != nil {
		return fmt.Errorf("tglite: import the authorization on DC %d: %w", dc, err)
	}
	c.authImports.Add(1)
	c.setImported(rs, dc, true)
	return nil
}

// forgetImport drops dc's import mark: the DC refused the key.
func (c *Client) forgetImport(rs *runState, dc int) {
	c.setImported(rs, dc, false)
}

// setImported marks or unmarks the import of the authorization to dc's key and has the session saved.
func (c *Client) setImported(rs *runState, dc int, imported bool) {
	c.mu.Lock()
	a, ok := c.sess.DCs[dc]
	changed := ok && a.Imported != imported
	if changed {
		a.Imported = imported
		c.sess.DCs[dc] = a
		c.version++
	}
	c.mu.Unlock()
	switch {
	case changed:
		c.log.Info("authorization import", zap.Int("dc", dc), zap.Bool("imported", imported))
		rs.kickSave()
	case !ok && imported:
		// The import went out over a connection whose key the session does not hold: it cannot be marked, and the
		// next request to dc imports again.
		c.log.Warn("authorization imported for a key the session does not hold", zap.Int("dc", dc))
	}
}
