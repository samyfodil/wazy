package native

import "github.com/samyfodil/wazy/internal/engine/native/backend/isa/amd64"

func init() { onePassDeclinedReason = func() string { return amd64.OnePassDeclined } }
