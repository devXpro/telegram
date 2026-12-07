package server_test

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"runtime/metrics"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/core"
	"github.com/devXpro/telegram/pkg/tglite/tglitetest"
)

// heapPeak runs f and returns the peak of the heap's object bytes above the level before it (sampled every
// millisecond, garbage not yet collected included) and the bytes f allocated.
func heapPeak(f func()) (peak, allocated uint64) {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/gc/heap/allocs:bytes"}}
	read := func() (uint64, uint64) {
		metrics.Read(sample)
		return sample[0].Value.Uint64(), sample[1].Value.Uint64()
	}
	runtime.GC()
	base, allocs0 := read()
	var (
		mu  sync.Mutex
		top = base
	)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if h, _ := read(); h > top {
					mu.Lock()
					top = h
					mu.Unlock()
				}
			}
		}
	})
	f()
	close(stop)
	wg.Wait()
	h, allocs1 := read()
	top = max(top, h)
	return top - base, allocs1 - allocs0
}

// TestMediaHeap measures one telegram_media call of a 5 MiB image (SR-tglite I3): the module's download path (the
// core's Media, over the real client and MTProto, with the in-memory Telegram in the same process), then the server's
// encoding of the answer (the MCP result as JSON, the image in base64). Both include what is not the module's (the
// fake's side of the transfer), so they are upper bounds. Set TG_MEASURE_HEAP=1 to run it.
func TestMediaHeap(t *testing.T) {
	if os.Getenv("TG_MEASURE_HEAP") != "1" {
		t.Skip("set TG_MEASURE_HEAP=1 to measure")
	}
	r := newRig(t, rigOptions{})
	a := r.fake.AddAccount("+99966 2 0001", "Anna", "Test", "")
	bob := r.fake.AddUser("Bob", "Builder", false)
	img := make([]byte, 5<<20) // the most telegram_media hands over as an image
	copy(img, "\x89PNG\r\n\x1a\nsynthetic")
	doc := r.fake.AddDocument("big.png", "image/png", img, nil)
	id := r.fake.Say(a, bob.Peer(), bob, "", tglitetest.WithFile(doc))
	r.connect("per_anna", a)
	ref := bob.Ref() + "/" + strconv.Itoa(id)
	c := core.Caller{Acc: acc, Sub: "per_anna"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err := r.svc.Media(ctx, c, ref, "") // warm: the client, its links and the peer cache
	require.NoError(t, err)

	var ans core.MediaAnswer
	peak, allocated := heapPeak(func() {
		ans, err = r.svc.Media(ctx, c, ref, "")
	})
	require.NoError(t, err)
	require.Len(t, ans.Image, 5<<20)
	t.Logf("core Media, one 5 MiB image: heap peak +%.1f MiB, allocated %.1f MiB", mib(peak), mib(allocated))

	var out []byte
	peak, allocated = heapPeak(func() {
		out, err = json.Marshal(&mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: ans.Text},
			&mcp.ImageContent{Data: ans.Image, MIMEType: ans.ImageMIME}}})
	})
	require.NoError(t, err)
	t.Logf("the answer as JSON (%.1f MiB): heap peak +%.1f MiB, allocated %.1f MiB", mib(uint64(len(out))), mib(peak),
		mib(allocated))

	// Four people at once, the module's bound (DefaultMaxMediaCalls): the download and the JSON of each.
	callers := []core.Caller{c}
	for i := 2; i <= core.DefaultMaxMediaCalls; i++ {
		sub := "per_" + strconv.Itoa(i)
		other := r.fake.AddAccount("+99966 2 000"+strconv.Itoa(i), "Person", strconv.Itoa(i), "")
		r.fake.Say(other, bob.Peer(), bob, "", tglitetest.WithFile(doc))
		r.connect(sub, other)
		callers = append(callers, core.Caller{Acc: acc, Sub: sub})
	}
	refs := make([]string, len(callers))
	for i, cl := range callers {
		page, err := r.svc.Read(ctx, cl, bob.Ref(), 0, 1) // warm, and find each one's own message id
		require.NoError(t, err)
		var read struct {
			Messages []struct{ ID int } `json:"messages"`
		}
		require.NoError(t, json.Unmarshal([]byte(page), &read))
		refs[i] = bob.Ref() + "/" + strconv.Itoa(read.Messages[0].ID)
		_, err = r.svc.Media(ctx, cl, refs[i], "")
		require.NoError(t, err)
	}
	peak, allocated = heapPeak(func() {
		var wg sync.WaitGroup
		for i, cl := range callers {
			wg.Go(func() {
				a, err := r.svc.Media(ctx, cl, refs[i], "")
				if !assert.NoError(t, err) {
					return
				}
				_, err = json.Marshal(&mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: a.Text},
					&mcp.ImageContent{Data: a.Image, MIMEType: a.ImageMIME}}})
				assert.NoError(t, err)
			})
		}
		wg.Wait()
	})
	t.Logf("%d calls at once, download and JSON: heap peak +%.1f MiB, allocated %.1f MiB", len(callers), mib(peak),
		mib(allocated))
}

func mib(n uint64) float64 { return float64(n) / (1 << 20) }
