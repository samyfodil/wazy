//go:build !windows

package mapped

func longPath(p string) string { return p }
