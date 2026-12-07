package tglite

import (
	"errors"
	"fmt"
	"net"
	"time"

	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tl"
)

// refreshDCs takes the DC list from help.getConfig, asked of the home DC in the background after the run's first
// connection to it. On failure the next connection to the home DC asks again; meanwhile the list stays as it was.
func (c *Client) refreshDCs(rs *runState) {
	defer rs.wg.Done()
	cfg, err := c.call(rs.ctx, request{}, "help.getConfig")
	if err == nil {
		err = c.takeConfig(cfg)
	}
	if err == nil {
		return
	}
	if !errors.Is(err, ErrNotRunning) {
		c.log.Warn("DC list not refreshed", errField(err))
	}
	rs.mu.Lock()
	rs.refreshing = false
	rs.mu.Unlock()
}

// takeConfig replaces the DC list with a config's, if it has an address for the home DC.
func (c *Client) takeConfig(cfg *tl.Object) error {
	opts, expires, err := dcOptionsOf(cfg, c.cfg.Env)
	if err != nil {
		return err
	}
	if home := c.homeDC(); len(usable(opts, home)) == 0 {
		return fmt.Errorf("tglite: the config has no address for the home DC %d", home)
	}
	c.dcs.replace(opts, expires)
	c.configRefreshes.Add(1)
	c.log.Info("DC list refreshed", zap.Int("addresses", len(opts)), zap.Time("expires", expires))
	return nil
}

// dcOptionsOf reads the DC list of a config (help.getConfig) and when it expires. Entries that are not a usable
// address are skipped; IPv6 is told from the address itself.
func dcOptionsOf(cfg *tl.Object, env Env) ([]DCOption, time.Time, error) {
	if !cfg.Is("config") {
		return nil, time.Time{}, errors.New("tglite: help.getConfig returned no config")
	}
	// Both ways: a production client refuses a test config, and a test client refuses any config that does not say
	// test_mode (a missing field counts as production).
	if test, _ := cfg.Bool("test_mode"); test != (env == Test) {
		return nil, time.Time{}, fmt.Errorf("tglite: the config is for the other environment (test mode %t)", test)
	}
	list, _ := cfg.List("dc_options")
	var opts []DCOption
	for _, v := range list {
		o, ok := v.(*tl.Object)
		if !ok || !o.Is("dcOption") {
			continue
		}
		id, _ := o.Int("id")
		ip, _ := o.Str("ip_address")
		port, _ := o.Int("port")
		addr := net.ParseIP(ip)
		if id <= 0 || addr == nil || port <= 0 || port > 65535 {
			continue
		}
		opt := DCOption{ID: int(id), IP: ip, Port: int(port), IPv6: addr.To4() == nil}
		opt.MediaOnly, _ = o.Bool("media_only")
		opt.CDN, _ = o.Bool("cdn")
		opt.TCPOOnly, _ = o.Bool("tcpo_only")
		opt.Static, _ = o.Bool("static")
		opts = append(opts, opt)
	}
	if len(opts) == 0 {
		return nil, time.Time{}, errors.New("tglite: the config lists no DC address")
	}
	var expires time.Time
	if e, ok := cfg.Int("expires"); ok && e > 0 {
		expires = time.Unix(int64(e), 0)
	}
	return opts, expires, nil
}
