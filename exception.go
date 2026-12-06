package wazy

import (
	"errors"
	"fmt"
	"slices"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/wasm"
)

// NewException returns an exception of tag carrying params, one per type in tag.ParamTypes() and two for a
// v128, its low half first, for a host function to throw by panicking with it. See api.Exception.
//
// tag is one a module exports (api.Module.ExportedTag); a host module exports one with
// HostModuleBuilder.ExportTag. The values are encoded as the params of a host function are: see
// api.ValueType.
func NewException(tag api.Tag, params ...uint64) (api.Exception, error) {
	t, ok := tag.(*wasm.TagInstance)
	if !ok || t == nil {
		return nil, errors.New("exception without a tag")
	}
	if want := t.ValueCount(); len(params) != want {
		return nil, fmt.Errorf("tag takes %d values, not %d", want, len(params))
	}
	return &wasm.Exception{TagInstance: t, Values: slices.Clone(params)}, nil
}
