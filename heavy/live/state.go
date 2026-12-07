package live

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/devXpro/telegram/pkg/tglite"
)

// The labels of the messages a run sends. Every text is "<marker> #<label> …", so B finds each message of the run.
const (
	lText      = "text"
	lReply     = "reply"
	lLinkOn    = "link-on"
	lLinkCard  = "link-card"
	lLinkOff   = "link-off"
	lPhotoURL  = "photo-url"
	lPhotoUp   = "photo-up"
	lFileSmall = "file-small"
	lFile512K  = "file-512k"
	lFile12M   = "file-12m"
	lDup       = "dup"
	lResend    = "resend"
	lProtected = "protected"
)

// Sizes of the uploaded files.
const (
	size512K = 512 << 10
	size12M  = 12 << 20
)

// sentItem is a message A sent.
type sentItem struct {
	label string
	sent  tglite.Sent
}

// state is what the steps hand to each other.
type state struct {
	// peerB is B as A reaches it; peerA is A as B reaches it.
	peerB, peerA tglite.Peer
	// sent are A's messages by label, in order.
	sent  map[string]sentItem
	order []string
	// uploads are the files that went up, by label.
	uploads map[string]tglite.FileInfo
	// onB are B's copies of the run's messages, by label.
	onB map[string]tglite.Message
	// fileDCs says which DC served each download.
	fileDCs []string
	// group is B's protected group; zero when there is none.
	group tglite.Peer
	// privateProtected: A turned content protection on in the private chat with B (6.4); privateAccepted: B
	// accepted A's request (6.5). The cleanup turns them off.
	privateProtected, privateAccepted bool
	// passwordSet: the run set A's cloud password (2.1), so the cleanup removes it.
	passwordSet bool
	// unsafe: a server did not say it is a test DC; nothing more is sent anywhere.
	unsafe bool
}

func (s *state) init() {
	s.sent = map[string]sentItem{}
	s.uploads = map[string]tglite.FileInfo{}
	s.onB = map[string]tglite.Message{}
}

// text is the text of a labelled message of the run.
func (h *Harness) text(label, rest string) string {
	t := h.marker + " #" + label + " synthetic L0 message"
	if rest != "" {
		t += " " + rest
	}
	return t
}

// labelOf returns the label of a message of this run, "" for any other message.
func (h *Harness) labelOf(text string) string {
	f := strings.Fields(text)
	for i := 0; i+1 < len(f); i++ {
		if f[i] == h.marker && strings.HasPrefix(f[i+1], "#") {
			return f[i+1][1:]
		}
	}
	return ""
}

// knownPassword is A's cloud password as the run knows it: the environment's, else the one an earlier run made.
func (h *Harness) knownPassword() (string, error) {
	if h.cfg.Password != "" {
		return h.cfg.Password, nil
	}
	b, err := os.ReadFile(filepath.Join(h.cfg.Dir, passwordFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("live: the password file: %w", errors.Unwrap(err))
	}
	return strings.TrimSpace(string(b)), nil
}

func sizeOf(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
