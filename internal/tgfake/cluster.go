package tgfake

import (
	"strconv"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgtest"
	"github.com/gotd/td/tgtest/cluster"
)

// Register serves the fake from the DCs dcs of gotd's in-process test cluster: the methods the fake answers reach it
// with the DC and the auth key of the request, decoded from MTProto as Telegram's servers decode them. The cluster
// listens on the loopback interface only.
func (t *Telegram) Register(c *cluster.Cluster, dcs ...int) {
	ctors := tg.TypesConstructorMap()
	for _, dc := range dcs {
		d := c.Dispatch(dc, "dc"+strconv.Itoa(dc))
		for _, id := range handled {
			newReq := ctors[id]
			d.HandleFunc(id, func(s *tgtest.Server, req *tgtest.Request) error {
				r := newReq()
				if err := r.Decode(req.Buf); err != nil {
					return err
				}
				res, err := t.handle(req.Session.AuthKey.IntID(), req.DC, r)
				if err != nil {
					return err
				}
				return s.SendResult(req, res)
			})
		}
	}
}
