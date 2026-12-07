package tglite

import "errors"

// ErrProtectedContent is S4's sentinel, defined here only until the merge (the orchestrator deletes this file).
var ErrProtectedContent = errors.New("tglite: protected content")
