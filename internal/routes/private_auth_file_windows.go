//go:build windows

package routes

import "os"

// No Unix mode-bit approximation of Windows ACL authority. Until a native ACL
// verifier is implemented this optional file-backed operator broker fails closed.
func privateAuthFileOwned(os.FileInfo) bool { return false }
