package tglitetest

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"math/big"

	"github.com/gotd/td/crypto/srp"

	"github.com/devXpro/telegram/pkg/tl"
)

// prime is Telegram's 2048-bit safe prime of the cloud password parameters, with generator 3
// (core.telegram.org/api/srp).
var prime = mustHex("C71CAEB9C6B1C9048E6C522F70F13F73980D40238E3E21C14934D037563D930F" +
	"48198A0AA7C14058229493D22530F4DBFA336F6E0AC925139543AED44CCE7C37" +
	"20FD51F69458705AC68CD4FE6B6B13ABDC9746512969328454F18FAF8C595F64" +
	"2477FE96BB2A941D5BCD1D4AC8CC49880708FA9B378E3C4F3A9060BEE67CF9A4" +
	"A4A695811051907E162753B56B0F6B410DBA74D8A84B2A14B3144E0EF1284754" +
	"FD17ED950D5965B4B9DD46582DB1178D169C6BC465B0D6FF9CA3928FEF5B9AE4" +
	"E418FC15E83EBEA0F87FA9FF5EED70050DED2849F47BF959D956850CE929851F" +
	"0D8115F635B105EE2E4E15D04B2454BF6F4FADF034B10403119CD8E3B92FCC5B")

const generator = 3

// srpAlgo is the cloud password algorithm Telegram uses.
const srpAlgo = "passwordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow"

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

// srpParams is the server side of an account's cloud password: the salts and the verifier v = g^x mod p. The password
// itself is not kept.
type srpParams struct {
	salt1, salt2 []byte
	v            *big.Int
}

// challenge is one account.getPassword answer: the server's secret b and its public B.
type challenge struct {
	id int64
	b  *big.Int
	gb []byte // B, padded to 256 bytes
}

func newSRP(password []byte) *srpParams {
	in := srp.Input{Salt1: randBytes(8), Salt2: randBytes(16), G: generator, P: prime}
	v, salt1, err := srp.NewSRP(rand.Reader).NewHash(password, in)
	if err != nil {
		panic(err)
	}
	return &srpParams{salt1: salt1, salt2: in.Salt2, v: new(big.Int).SetBytes(v)}
}

func (s *srpParams) algo() *tl.Object {
	return tl.Obj(srpAlgo, tl.F("salt1", s.salt1), tl.F("salt2", s.salt2), tl.F("g", generator), tl.F("p", prime))
}

func pad256(b []byte) []byte {
	if len(b) >= 256 {
		return b
	}
	out := make([]byte, 256)
	copy(out[256-len(b):], b)
	return out
}

func sha(data ...[]byte) []byte {
	s := sha256.New()
	for _, d := range data {
		s.Write(d)
	}
	return s.Sum(nil)
}

func gBytes() []byte { return pad256(big.NewInt(generator).Bytes()) }

// challenge makes B = (k*v + g^b) mod p with k = H(p | g), redrawn until B is in Telegram's safe range (the client
// checks it).
func (s *srpParams) challenge() *challenge {
	p := new(big.Int).SetBytes(prime)
	low := new(big.Int).Lsh(big.NewInt(1), 2048-64)
	high := new(big.Int).Sub(p, low)
	k := new(big.Int).SetBytes(sha(prime, gBytes()))
	for {
		b := new(big.Int).SetBytes(randBytes(256))
		gb := new(big.Int).Exp(big.NewInt(generator), b, p)
		B := new(big.Int).Mul(k, s.v)
		B.Add(B, gb).Mod(B, p)
		if B.Cmp(low) > 0 && B.Cmp(high) < 0 {
			return &challenge{id: randInt64(), b: b, gb: pad256(B.Bytes())}
		}
	}
}

// check verifies the client's proof M1 for its A: S = (A * v^u)^b mod p with u = H(A | B), K = H(S), and
// M1 = H(H(p) xor H(g) | H(salt1) | H(salt2) | A | B | K).
func (s *srpParams) check(c *challenge, a, m1 []byte) bool {
	p := new(big.Int).SetBytes(prime)
	A := new(big.Int).SetBytes(a)
	if A.Sign() <= 0 || A.Cmp(p) >= 0 {
		return false
	}
	ga := pad256(a)
	u := new(big.Int).SetBytes(sha(ga, c.gb))
	S := new(big.Int).Exp(s.v, u, p)
	S.Mul(S, A).Mod(S, p)
	S.Exp(S, c.b, p)
	K := sha(pad256(S.Bytes()))
	hp, hg := sha(prime), sha(gBytes())
	x := make([]byte, len(hp))
	for i := range hp {
		x[i] = hp[i] ^ hg[i]
	}
	want := sha(x, sha(s.salt1), sha(s.salt2), ga, c.gb, K)
	return hmac.Equal(want, m1)
}
