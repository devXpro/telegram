package tldiff

import (
	"bytes"
	"fmt"
	"sort"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
	"github.com/devXpro/telegram/pkg/tl/tltest"
)

// valuesPer is how many random values every shared constructor and function goes through.
const valuesPer = 20

type diffCounts struct {
	shared      int      // combinators gotd declares too
	unbuildable []string // shared, but a required field's type has no shared constructor
	compared    int      // combinators compared
	values      int      // values compared
	gotdBug     int      // values that differ only by gotd's vector<IpPort> encoding bug (see TestGotdBareVectorBug)
	mismatches  []string // values that differ otherwise
}

// diffAll runs every combinator of cs that gotd shares through ours → gotd → gotd, valuesPer values each.
func diffAll(t *testing.T, s *tl.Schema, cs []*tl.Combinator) diffCounts {
	t.Helper()
	var n diffCounts
	g := tltest.New(s, 1, tltest.Options{Allow: shared})
	for _, c := range cs {
		if !shared(c) {
			continue
		}
		n.shared++
		if _, ok := g.Height(c); !ok {
			n.unbuildable = append(n.unbuildable, c.Name)
			continue
		}
		n.compared++
		for i := range valuesPer {
			g.Seed(uint64(c.ID)<<16 | uint64(i))
			o, err := g.Object(c)
			require.NoError(t, err, c.Name)
			var b bin.Buffer
			require.NoError(t, s.Encode(&b, o), c.Name)
			n.values++
			got, err := viaGotd(s, o, b.Buf)
			switch {
			case err != nil:
				n.mismatches = append(n.mismatches, fmt.Sprintf("%s, value %d: %v", c.Name, i, err))
			case bytes.Equal(got, b.Buf):
			case holdsIPs(o):
				n.gotdBug++
			default:
				n.mismatches = append(n.mismatches, fmt.Sprintf("%s, value %d: gotd re-encodes %d bytes differently, "+
					"from offset %d", c.Name, i, len(b.Buf), firstDiff(got, b.Buf)))
			}
		}
	}
	return n
}

// holdsIPs reports whether v holds an accessPointRule with a non-empty ips (a vector<IpPort>).
func holdsIPs(v tl.Value) bool {
	switch x := v.(type) {
	case *tl.Object:
		if ips, ok := x.List("ips"); ok && x.Is("accessPointRule") && len(ips) > 0 {
			return true
		}
		for _, f := range x.Fields {
			if holdsIPs(f.Value) {
				return true
			}
		}
	case []tl.Value:
		for _, e := range x {
			if holdsIPs(e) {
				return true
			}
		}
	}
	return false
}

func firstDiff(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

func TestDiffConstructors(t *testing.T) {
	s := tdlib.Schema()
	cs := s.Constructors()
	n := diffAll(t, s, cs)
	t.Logf("constructors: TDLib %d, shared with gotd %d, compared %d (%d values), not buildable from shared "+
		"constructors %d %v, gotd's vector<IpPort> bug %d values, mismatched %d", len(cs), n.shared, n.compared,
		n.values, len(n.unbuildable), n.unbuildable, n.gotdBug, len(n.mismatches))
	for _, m := range n.mismatches {
		t.Log(m)
	}
	require.Empty(t, n.mismatches)
	// users.userFull needs a UserFull, and TDLib 234's userFull#b90c2afd is not gotd 236's userFull#12c774ad.
	require.Equal(t, []string{"users.userFull"}, n.unbuildable)
	require.Positive(t, n.gotdBug)
	require.Greater(t, n.shared, 1500, "layers 234 and 236 share most constructors")
}

func TestDiffFunctions(t *testing.T) {
	s := tdlib.Schema()
	var fns []*tl.Combinator
	for _, fn := range s.Functions() {
		if s.FunctionByID(fn.ID) == fn { // not one of TDLib's …Prefix helpers
			fns = append(fns, fn)
		}
	}
	n := diffAll(t, s, fns)
	t.Logf("functions: TDLib %d ids, shared with gotd %d, compared %d (%d values), not buildable %d %v, "+
		"mismatched %d", len(fns), n.shared, n.compared, n.values, len(n.unbuildable), n.unbuildable,
		len(n.mismatches))
	for _, m := range n.mismatches {
		t.Log(m)
	}
	require.Empty(t, n.mismatches)
	require.Empty(t, n.unbuildable)
	require.Greater(t, n.shared, 700)
}

// TestGotdBareVectorBug pins the one difference the difftest finds, on gotd's side alone: in a bare vector of a boxed
// type, accessPointRule's ips:vector<IpPort>, gotd decodes the elements boxed (with their constructor ids, as TL
// says and as we and TDLib write them) but encodes them bare, so gotd cannot read back its own encoding. If gotd fixes
// it, this test fails and the exception in diffAll can go.
func TestGotdBareVectorBug(t *testing.T) {
	rule := &tg.AccessPointRule{PhonePrefixRules: "", DCID: 2, IPs: []tg.IPPortClass{&tg.IPPort{Ipv4: 1, Port: 443}}}
	var b bin.Buffer
	require.NoError(t, rule.Encode(&b))
	// id, empty string, dc_id, count 1, then ipv4 and port with no ipPort#d433ad73 in front.
	require.Equal(t, []byte{
		0x5f, 0xb6, 0x79, 0x46, 0, 0, 0, 0, 2, 0, 0, 0, 1, 0, 0, 0,
		1, 0, 0, 0, 0xbb, 0x01, 0, 0,
	}, b.Buf)
	require.Error(t, new(tg.AccessPointRule).Decode(&b), "gotd reads the elements boxed")

	// Ours writes the element boxed, and gotd decodes that completely.
	s := tdlib.Schema()
	var ours bin.Buffer
	require.NoError(t, s.Encode(&ours, tl.Obj("accessPointRule", tl.F("phone_prefix_rules", ""), tl.F("dc_id", 2),
		tl.F("ips", []tl.Value{tl.Obj("ipPort", tl.F("ipv4", 1), tl.F("port", 443))}))))
	require.Equal(t, []byte{0x73, 0xad, 0x33, 0xd4}, ours.Buf[16:20])
	got := new(tg.AccessPointRule)
	require.NoError(t, got.Decode(&ours))
	require.Zero(t, ours.Len())
	require.Equal(t, rule, got)
}

// TestDiffInventory counts what only one side declares.
func TestDiffInventory(t *testing.T) {
	s := tdlib.Schema()
	ours := map[uint32]bool{}
	var onlyOurs, renamed []string
	for _, c := range append(s.Constructors(), s.Functions()...) {
		if ours[c.ID] {
			continue // a …Prefix helper's id, counted once
		}
		ours[c.ID] = true
		name, ok := gotdNames[c.ID]
		if fn := s.FunctionByID(c.ID); fn != nil {
			c = fn // the call an id declared twice resolves to
		}
		switch {
		case !ok:
			onlyOurs = append(onlyOurs, c.Name)
		case name != c.Name:
			renamed = append(renamed, c.Name+" = gotd's "+name)
		}
	}
	var onlyGotd []string
	for id := range registry {
		if !ours[id] {
			onlyGotd = append(onlyGotd, gotdNames[id])
		}
	}
	sort.Strings(onlyGotd)
	t.Logf("ids: TDLib %d, gotd %d (layer %d), shared %d", len(ours), len(registry), tg.Layer, len(ours)-len(onlyOurs))
	t.Logf("only TDLib 234: %d %v", len(onlyOurs), onlyOurs)
	t.Logf("only gotd 236: %d %v", len(onlyGotd), onlyGotd)
	t.Logf("shared ids named differently: %d %v", len(renamed), renamed)
	require.Equal(t, 236, tg.Layer)
	require.Empty(t, renamed)
}
