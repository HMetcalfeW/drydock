//go:build !darwin

package prreview

import "os"

// resolvedPath reports no filesystem spelling off darwin, so only the spelling the caller wrote is
// checked.
func resolvedPath(*os.File) (string, error) {
	return "", nil
}
