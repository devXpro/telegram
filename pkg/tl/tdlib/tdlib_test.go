package tdlib_test

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

func TestPin(t *testing.T) {
	src := tdlib.Source()
	sum := sha256.Sum256(src)
	require.Equal(t, "d0fac4a5a2e2a4ace78dafaed2416179db54362671dddefa370429e41cce69d5", hex.EncodeToString(sum[:]))
	require.Equal(t, tdlib.SHA256, hex.EncodeToString(sum[:]))
	require.Len(t, src, 304909)
	require.Equal(t, 234, tdlib.Layer)
	require.Equal(t, "5d2c992b045cbe2cb17116b64d7dad36cadce16e", tdlib.Commit)

	src[0] ^= 0xff // Source is a copy
	again := sha256.Sum256(tdlib.Source())
	require.Equal(t, sum, again)
}

// declRe matches a declaration with an explicit id at the start of a line.
var declRe = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_.]*)#[0-9a-f]+[ ;]`)

// TestCounts checks the parsed schema against a count made on the raw text, line by line, without the parser.
func TestCounts(t *testing.T) {
	s, err := tdlib.Load()
	require.NoError(t, err)
	require.Same(t, s, tdlib.Schema())

	var types, funcs, noIDFuncs int
	function := false
	sc := bufio.NewScanner(bytes.NewReader(tdlib.Source()))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "---functions---":
			function = true
		case line == "---types---":
			function = false
		case line == "":
		case declRe.MatchString(line):
			if function {
				funcs++
				require.NotNil(t, s.Function(declRe.FindStringSubmatch(line)[1]), line)
			} else {
				types++
				if name := declRe.FindStringSubmatch(line)[1]; name != "vector" {
					require.NotNil(t, s.Constructor(name), line)
				}
			}
		case function:
			noIDFuncs++
		}
	}
	require.NoError(t, sc.Err())

	// The raw text: 1,762 type declarations with an id (vector#1cb5c415 among them), 883 functions with an id and 2
	// without one (test.useConfigSimple, test.parseInputAppEvent).
	require.Equal(t, 1762, types)
	require.Equal(t, 883, funcs)
	require.Equal(t, 2, noIDFuncs)

	// The schema: vector is built in, so 1,761 constructors; 885 functions, with 881 distinct ids, because TDLib's
	// four invokeWith…Prefix helpers reuse the ids of the generic calls.
	require.Len(t, s.Constructors(), 1761)
	require.Len(t, s.Functions(), 885)
	ids := map[uint32]bool{}
	for _, f := range s.Functions() {
		ids[f.ID] = true
	}
	require.Len(t, ids, 881)
	require.Len(t, s.Types(), 671)
	for id, name := range map[uint32]string{
		0xdd289f8e: "invokeWithBusinessConnection",
		0x1df92984: "invokeWithGooglePlayIntegrity",
		0x0dae54f8: "invokeWithApnsSecret",
		0xadbb0f94: "invokeWithReCaptcha",
		0xf9b7b23d: "test.useConfigSimple",    // implicit id: CRC32("test.useConfigSimple = help.ConfigSimple")
		0xbb0d87f1: "test.parseInputAppEvent", // implicit id
		0xda9b0d0d: "invokeWithLayer",
		0xc1cd5ea9: "initConnection",
		0xc4f9186b: "help.getConfig",
	} {
		require.Equal(t, name, s.FunctionByID(id).Name)
	}

	// Every boxed type has at least one constructor, and every constructor belongs to its type.
	for _, typ := range s.Types() {
		require.NotEmpty(t, typ.Constructors(), typ.Name())
		for _, c := range typ.Constructors() {
			require.Same(t, typ, c.Result)
		}
	}
	require.Equal(t, tl.KindBool, s.Constructor("boolTrue").Result.Kind())
}
