//go:build !unix && !(windows && go1.27)

// Windows maps only when built with Go 1.27 or later: before it, os.RemoveAll
// asked for FILE_DISPOSITION_FORCE_IMAGE_SECTION_CHECK, which refuses to
// delete a file with an executable view, so removing a cache directory failed
// until the garbage collector finalized every module mapped from it.

package platform

import (
	"errors"
	"os"
)

func mapCodeSegmentFromFile(*os.File, int64, int) ([]byte, error) {
	return nil, errors.ErrUnsupported
}
