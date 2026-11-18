package native

import "github.com/samyfodil/wazy/internal/engine/native/backend/isa/arm64"

func init() { onePassDeclinedReason = func() string { return arm64.OnePassDeclined } }
