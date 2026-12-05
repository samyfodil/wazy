//go:build !linux && !darwin && !windows

package mapped

import "testing"

func mappedFiles(testing.TB) ([]string, bool) { return nil, false }
