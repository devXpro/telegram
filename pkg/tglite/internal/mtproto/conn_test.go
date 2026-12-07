package mtproto

// tglite: tg-dependent test code removed, see UPSTREAM.md (imports of newCorpusTracer)
import (
	"context"
	"math/rand"
	"time"

	"github.com/gotd/log"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/rpc"
)

type testHandler func(msgID int64, seqNo int32, body bin.Encoder) (bin.Encoder, error)

type testClientOption func(o Options)

func newTestClient(h testHandler, opts ...testClientOption) *Conn {
	var engine *rpc.Engine

	engine = rpc.New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
		if response, err := h(msgID, seqNo, in); err != nil {
			engine.NotifyError(msgID, err)
		} else {
			var b bin.Buffer
			if err := b.Encode(response); err != nil {
				return err
			}
			return engine.NotifyResult(msgID, &b)
		}
		return nil
	}, rpc.Options{})

	opt := Options{
		Logger:    log.Nop,
		Random:    rand.New(rand.NewSource(1)),
		Key:       crypto.Key{}.WithID(),
		MessageID: proto.NewMessageIDGen(time.Now),

		engine: engine,
	}
	for _, o := range opts {
		o(opt)
	}

	return New(nil, opt)
}

// tglite: tg-dependent test code removed, see UPSTREAM.md (newCorpusTracer)
