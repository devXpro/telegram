// Package tldiff holds differential tests of package tl against gotd's generated tg package, which is too heavy to
// compile in the main module (see heavy/README.md).
//
// The constructors and functions whose id both TDLib's schema (layer 234) and gotd's (layer 236) declare are the same
// declarations. Random values of every one of them, built only from shared constructors, must encode to bytes gotd
// decodes completely and re-encodes unchanged; and where random bytes decode with both, the two re-encodings must
// agree.
package tldiff
