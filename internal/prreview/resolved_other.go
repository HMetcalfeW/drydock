//go:build !darwin

package prreview

import "os"

// resolvedPath is a no-op where the filesystems are case-sensitive: the spelling checked is the
// spelling opened.
func resolvedPath(*os.File) (string, error) {
	return "", nil
}
