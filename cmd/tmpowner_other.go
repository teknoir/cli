//go:build !unix

package cmd

import "os"

// ownedByMe reports whether fi belongs to this user. Platforms without a uid check rely on the
// filesystem's own permissions: a directory this process may not remove fails to remove.
func ownedByMe(os.FileInfo) bool { return true }
